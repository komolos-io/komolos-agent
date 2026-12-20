package tui

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/komolos-io/komolos-agent/internal/sessions"
	"github.com/komolos-io/komolos-agent/internal/ui"
	"github.com/komolos-io/komolos-agent/internal/workspace"
)

// Options are what the interface calls out to. The binary passes the real
// detection, checks and guided flow; tests pass fakes.
type Options struct {
	Version string
	// Dir holds the move's komolos.yaml.
	Dir string
	// Discover reads the logins on this machine.
	Discover func(ctx context.Context) *sessions.Report
	// Check confirms each login with its provider, in place.
	Check func(ctx context.Context, r *sessions.Report)
	// Run runs the guided flow for one source in job j.
	Run func(ctx context.Context, j *Job, c *sessions.Choice) error
	// Load reads the move, to show what other terminals have saved.
	Load func(dir string) (*workspace.State, error)
	// NoAnimation draws each frame without the welcome animation, for
	// CI logs and screenshots.
	NoAnimation bool
}

type (
	tickMsg   struct{}
	reportMsg struct {
		r     *sessions.Report
		check bool
	}
	execMsg struct {
		job  *Job
		cmd  *exec.Cmd
		done chan error
	}
	execDoneMsg struct{}
	loadedMsg   struct{ s *workspace.State }
)

const tick = 80 * time.Millisecond

// focus is what the right-hand pane shows: Choose source, a job, or a part
// of the move saved by another terminal or an earlier run.
type focus struct {
	job  *Job
	part string
}

// Model is the whole screen.
type Model struct {
	o      Options
	ctx    context.Context
	cancel context.CancelFunc
	send   func(tea.Msg)
	wg     sync.WaitGroup

	w, h  int
	frame int
	start time.Time

	jobs   []*Job
	nextID int
	focus  focus

	report      *sessions.Report
	discovering bool
	cursor      int
	homeTop     int

	inputs   map[*prompt]*input
	reveal   map[*Job]int
	saved    []workspace.Part
	loading  bool
	loadedAt time.Time

	flash     string
	flashAt   time.Time
	quitArmed bool
	// showAddr shows users and hosts in full (ctrl+r); passwords never.
	showAddr bool
}

type input struct {
	cursor int
	text   []rune
	sent   bool
}

// New makes the screen. send is set by Run, or by a test.
func New(ctx context.Context, o Options) *Model {
	ctx, cancel := context.WithCancel(ctx)
	m := &Model{o: o, ctx: ctx, cancel: cancel, w: 100, h: 32, start: time.Now(),
		inputs: map[*prompt]*input{}, reveal: map[*Job]int{}, send: func(tea.Msg) {}}
	return m
}

// SetSend sets how jobs reach the screen: Program.Send.
func (m *Model) SetSend(send func(tea.Msg)) { m.send = send }

// Run shows the screen until the engineer quits, then waits for the jobs to
// stop and save.
func Run(ctx context.Context, o Options) error {
	m := New(ctx, o)
	p := tea.NewProgram(m, tea.WithAltScreen(), tea.WithContext(ctx))
	m.SetSend(p.Send)
	_, err := p.Run()
	m.cancel()
	waitTimeout(&m.wg, 3*time.Second)
	if err != nil && ctx.Err() == nil {
		return err
	}
	return nil
}

func waitTimeout(wg *sync.WaitGroup, d time.Duration) {
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(d):
	}
}

// Init starts reading the logins, as the first job.
func (m *Model) Init() tea.Cmd {
	m.startDiscover(false)
	return tea.Batch(tickCmd(), m.loadCmd())
}

func tickCmd() tea.Cmd { return tea.Tick(tick, func(time.Time) tea.Msg { return tickMsg{} }) }

func (m *Model) loadCmd() tea.Cmd {
	if m.o.Load == nil || m.loading {
		return nil
	}
	m.loading = true
	dir := m.o.Dir
	return func() tea.Msg {
		s, _ := m.o.Load(dir)
		return loadedMsg{s}
	}
}

func (m *Model) newJob(kind, title string) *Job {
	m.nextID++
	j := newJob(m.ctx, m.nextID, kind, title, func(msg tea.Msg) { go m.send(msg) })
	m.jobs = append(m.jobs, j)
	return j
}

func (m *Model) goJob(j *Job, f func() error) {
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		j.finish(f())
	}()
}

func (m *Model) startDiscover(check bool) {
	m.discovering = m.report == nil
	if check {
		j := m.newJob(KindCheck, "Check logins")
		base := copyReport(m.report)
		m.goJob(j, func() error {
			l := j.Start("Checking", fmt.Sprintf("%d logins, each with its provider's own CLI", len(base.Sessions)))
			m.o.Check(j.ctx, base)
			l.Done(ui.OK, fmt.Sprintf("%d logins checked", len(base.Sessions)))
			for _, s := range base.Sessions {
				mk, v := sessions.Describe(s, base.CollectedAt)
				j.Row(mk, sessions.Info(s.Provider).Name+" "+s.Name, v)
			}
			j.send(reportMsg{r: base, check: true})
			return nil
		})
		return
	}
	j := m.newJob(KindDiscover, "Read logins")
	m.goJob(j, func() error {
		l := j.Start("Logins", "reading the CLI logins on this machine")
		r := m.o.Discover(j.ctx)
		l.Done(ui.OK, plural(len(r.Sessions), "login", "logins")+" found, nothing sent anywhere")
		j.send(reportMsg{r: r})
		return nil
	})
}

func copyReport(r *sessions.Report) *sessions.Report {
	if r == nil {
		return &sessions.Report{}
	}
	c := *r
	c.Sessions = append([]sessions.Session(nil), r.Sessions...)
	return &c
}

// startFlow opens a job for a source and shows it.
func (m *Model) startFlow(c *sessions.Choice) {
	title := map[string]string{"server": "Servers", "database": "A database"}[c.Kind]
	if c.Kind == "session" {
		title = sessions.Info(c.Session.Provider).Name + " " + c.Session.Name
	}
	j := m.newJob(KindFlow, title)
	m.goJob(j, func() error { return m.o.Run(j.ctx, j, c) })
	m.show(j)
}

func (m *Model) startSignIn(s sessions.Session) {
	j := m.newJob(KindSignIn, "Sign in: "+s.Name)
	m.goJob(j, func() error {
		j.Text("This opens the provider's own sign-in. komolos does not see what you type:")
		j.Line("", strings.Join(s.SignIn, " "))
		k, _ := j.Pick("Run it now?", "it takes the whole terminal until it finishes",
			[]ui.Option{{Label: "Run it", Mark: ui.Item}, {Label: "Not now", Mark: ui.Item}})
		if k != 1 {
			j.Text("Not run.")
			return nil
		}
		if err := j.Exec(exec.CommandContext(j.ctx, s.SignIn[0], s.SignIn[1:]...)); err != nil {
			return fmt.Errorf("sign-in did not finish: %w", err)
		}
		j.Note(ui.OK, "Signed in. Reading the logins again.")
		m.send(rediscoverMsg{})
		return nil
	})
	m.show(j)
}

type rediscoverMsg struct{}

func (m *Model) show(j *Job) {
	m.focus = focus{job: j}
	m.reveal[j] = max(0, len(j.snap().lines)-14)
}

func (m *Model) setFlash(s string) { m.flash, m.flashAt = s, time.Now() }

// Update handles keys, ticks and what jobs send.
func (m *Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.w, m.h = msg.Width, msg.Height
	case tickMsg:
		m.frame++
		m.advance()
		var cmds []tea.Cmd
		cmds = append(cmds, tickCmd())
		if time.Since(m.loadedAt) > 1500*time.Millisecond {
			cmds = append(cmds, m.loadCmd())
		}
		return m, tea.Batch(cmds...)
	case loadedMsg:
		m.loading, m.loadedAt = false, time.Now()
		if msg.s != nil {
			m.saved = msg.s.Parts
		}
	case reportMsg:
		if m.report == nil {
			m.reveal[nil] = 0
		}
		m.report, m.discovering = msg.r, false
		m.cursor = min(m.cursor, max(len(m.selectable())-1, 0))
		if msg.check {
			m.setFlash("Logins checked with each provider.")
		}
	case rediscoverMsg:
		m.startDiscover(false)
	case execMsg:
		m.focus = focus{job: msg.job}
		return m, tea.ExecProcess(msg.cmd, func(err error) tea.Msg {
			msg.done <- err
			return execDoneMsg{}
		})
	case tea.KeyMsg:
		return m.key(msg)
	}
	return m, nil
}

// advance reveals a job's new lines one per frame, so each step slides in.
func (m *Model) advance() {
	if m.report != nil {
		m.reveal[nil] += 3
	}
	for _, j := range m.jobs {
		n := len(j.snap().lines)
		shown := m.reveal[j]
		switch {
		case shown >= n:
			m.reveal[j] = n
		case n-shown > 10:
			m.reveal[j] = n - 10
		default:
			m.reveal[j] = shown + 1
		}
	}
}

func (m *Model) busy() (running, waiting int) {
	for _, j := range m.jobs {
		switch j.snap().state {
		case Running:
			running++
		case Waiting:
			waiting++
		}
	}
	return
}

func (m *Model) key(k tea.KeyMsg) (tea.Model, tea.Cmd) {
	s := k.String()
	armed := m.quitArmed
	m.quitArmed = false
	if s == "ctrl+c" || (s == "q" && !m.typing()) {
		running, waiting := m.busy()
		if (running > 0 || waiting > 0) && !armed {
			m.quitArmed = true
			m.setFlash(fmt.Sprintf("%s still going. Press %s again to stop and quit; what each saved stays in komolos.yaml.",
				plural(running+waiting, "job", "jobs"), s))
			return m, nil
		}
		m.cancel()
		return m, tea.Quit
	}
	switch s {
	case "ctrl+r":
		m.showAddr = !m.showAddr
		if m.showAddr {
			m.setFlash("Users and hosts shown in full; ctrl+r hides them again. Passwords are never shown.")
		} else {
			m.setFlash("Users and hosts shortened again.")
		}
		return m, nil
	case "tab", "shift+tab":
		m.cycle(s == "tab")
		return m, nil
	case "esc":
		m.focus = focus{}
		return m, nil
	}
	if m.focus.job != nil {
		return m.jobKey(m.focus.job, k)
	}
	if m.focus.part != "" {
		return m, nil
	}
	return m.homeKey(s)
}

// typing is true when the focused job is waiting for a typed answer, so
// letters go into the answer.
func (m *Model) typing() bool {
	if m.focus.job == nil {
		return false
	}
	p := m.focus.job.snap().prompt
	return p != nil && len(p.options) == 0
}

// items are what Tab moves through: Choose source, the jobs, then parts of
// the move saved elsewhere.
func (m *Model) items() []focus {
	out := []focus{{}}
	for _, j := range m.jobs {
		out = append(out, focus{job: j})
	}
	for _, p := range m.others() {
		out = append(out, focus{part: p.ID})
	}
	return out
}

// others are the parts of komolos.yaml no job here is writing: saved by
// another terminal, or by an earlier run.
func (m *Model) others() []workspace.Part {
	mine := map[string]bool{}
	for _, j := range m.jobs {
		if id := j.snap().partID; id != "" {
			mine[id] = true
		}
	}
	var out []workspace.Part
	for _, p := range m.saved {
		if !mine[p.ID] {
			out = append(out, p)
		}
	}
	return out
}

func (m *Model) cycle(forward bool) {
	items := m.items()
	i := 0
	for n, f := range items {
		if f == m.focus {
			i = n
		}
	}
	if forward {
		i = (i + 1) % len(items)
	} else {
		i = (i - 1 + len(items)) % len(items)
	}
	if j := items[i].job; j != nil {
		m.show(j)
		return
	}
	m.focus = items[i]
}

func (m *Model) jobKey(j *Job, k tea.KeyMsg) (tea.Model, tea.Cmd) {
	snap := j.snap()
	p := snap.prompt
	if p == nil {
		return m, nil
	}
	in := m.inputs[p]
	if in == nil {
		in = &input{}
		m.inputs[p] = in
	}
	if in.sent {
		return m, nil
	}
	reply := func(a answer) {
		in.sent = true
		p.reply <- a
	}
	s := k.String()
	if len(p.options) > 0 {
		switch s {
		case "up", "k":
			in.cursor = (in.cursor - 1 + len(p.options)) % len(p.options)
		case "down", "j":
			in.cursor = (in.cursor + 1) % len(p.options)
		case "enter", " ":
			reply(answer{k: in.cursor + 1, text: p.options[in.cursor].Label})
		default:
			if n := digit(s); n >= 1 && n <= len(p.options) {
				in.cursor = n - 1
				reply(answer{k: n, text: p.options[n-1].Label})
			}
		}
		return m, nil
	}
	switch k.Type {
	case tea.KeyEnter:
		reply(answer{text: strings.TrimSpace(string(in.text))})
	case tea.KeyBackspace:
		if len(in.text) > 0 {
			in.text = in.text[:len(in.text)-1]
		}
	case tea.KeyCtrlU:
		in.text = nil
	case tea.KeyCtrlW:
		t := strings.TrimRight(string(in.text), " ")
		if i := strings.LastIndexAny(t, " /@:"); i >= 0 {
			in.text = []rune(t[:i+1])
		} else {
			in.text = nil
		}
	case tea.KeySpace:
		in.text = append(in.text, ' ')
	case tea.KeyRunes:
		in.text = append(in.text, k.Runes...)
	}
	return m, nil
}

func digit(s string) int {
	if len(s) == 1 && s[0] >= '1' && s[0] <= '9' {
		return int(s[0] - '0')
	}
	return 0
}

func (m *Model) homeKey(s string) (tea.Model, tea.Cmd) {
	sel := m.selectable()
	switch s {
	case "up", "k":
		if len(sel) > 0 {
			m.cursor = (m.cursor - 1 + len(sel)) % len(sel)
		}
	case "down", "j":
		if len(sel) > 0 {
			m.cursor = (m.cursor + 1) % len(sel)
		}
	case "enter", " ":
		if m.cursor < len(sel) {
			m.choose(sel[m.cursor])
		}
	case "c":
		for _, j := range m.jobs {
			if j.Kind == KindCheck && j.snap().state == Running {
				m.setFlash("A check is already running; it's in the jobs panel.")
				return m, nil
			}
		}
		if m.report != nil {
			m.startDiscover(true)
			m.setFlash("Checking each login in the background; the list updates when it's done.")
		}
	case "r":
		m.startDiscover(false)
		m.setFlash("Reading the logins again.")
	default:
		if n := digit(s); n >= 1 && n <= len(sel) {
			m.cursor = n - 1
			m.choose(sel[n-1])
		}
	}
	return m, nil
}

func (m *Model) choose(e homeEntry) {
	switch e.kind {
	case "server", "database":
		m.startFlow(&sessions.Choice{Kind: e.kind, Report: m.report})
	case "session":
		s := e.session
		switch {
		case s.Status.Usable():
			m.startFlow(&sessions.Choice{Kind: "session", Session: s, Report: m.report})
		case s.Status == sessions.Unreachable:
			m.setFlash("The check could not reach " + s.Name + ". Check your network or VPN, then press c.")
		case len(s.SignIn) > 0:
			m.startSignIn(s)
		default:
			m.setFlash("Sign in to " + s.Name + " with its own CLI, then press r to read again.")
		}
	}
}

// homeEntry is one line of Choose source.
type homeEntry struct {
	kind       string // section, session, cloud, missing, server, database, text, blank
	session    sessions.Session
	label      string
	value      string
	mark       ui.Mark
	selectable bool
}

func (m *Model) entries() []homeEntry {
	r := m.report
	if r == nil {
		return nil
	}
	var out []homeEntry
	out = append(out, homeEntry{kind: "section", label: "Signed in"})
	if len(r.Sessions) == 0 {
		out = append(out, homeEntry{kind: "text", label: "No cloud or Kubernetes logins found on this machine."})
	}
	provW := 0
	for _, p := range sessions.Providers {
		provW = max(provW, len(p.Name))
	}
	clouds := 0
	for _, pickable := range []bool{true, false} {
		for _, s := range r.Sessions {
			if sessions.Pickable(s) != pickable {
				continue
			}
			mk, v := sessions.Describe(s, r.CollectedAt)
			e := homeEntry{kind: "session", session: s, label: padR(sessions.Info(s.Provider).Name, provW+1) + s.Name, value: v, mark: mk, selectable: pickable}
			if !pickable {
				e.kind = "cloud"
				clouds++
			}
			out = append(out, e)
		}
	}
	if clouds > 0 {
		out = append(out, homeEntry{kind: "text", label: "Cloud accounts are listed so you can see what this machine reaches; picking one comes later."})
	}
	var missing []homeEntry
	for _, p := range r.Providers {
		if p.Sessions == 0 && p.ID != sessions.Kubernetes {
			v := "sign in with " + strings.Join(p.SignIn, " ")
			if !p.CLIInstalled {
				v = p.CLI + " CLI not installed"
			}
			missing = append(missing, homeEntry{kind: "missing", label: p.Name, value: v, mark: ui.Item})
		}
	}
	if len(missing) > 0 {
		out = append(out, homeEntry{kind: "blank"}, homeEntry{kind: "section", label: "Not signed in"})
		out = append(out, missing...)
	}
	out = append(out, homeEntry{kind: "blank"}, homeEntry{kind: "section", label: "On-premises and bare metal"},
		homeEntry{kind: "server", label: "Servers", value: "Linux servers over SSH, read-only", mark: ui.Item, selectable: true},
		homeEntry{kind: "database", label: "A database", value: "host or connection string, read-only", mark: ui.Item, selectable: true})
	for _, g := range r.Gaps {
		out = append(out, homeEntry{kind: "note", label: sessions.Info(g.Provider).Name + ": " + g.Detail, mark: ui.Warn})
	}
	return out
}

func (m *Model) selectable() []homeEntry {
	var out []homeEntry
	for _, e := range m.entries() {
		if e.selectable {
			out = append(out, e)
		}
	}
	return out
}

func plural(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	if n == 0 {
		return "no " + many
	}
	return fmt.Sprintf("%d %s", n, many)
}
