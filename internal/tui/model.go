package tui

import (
	"context"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/komolos-io/komolos-agent/internal/estate"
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
	// NoAnimation keeps everything still: for people who prefer it
	// (KOMOLOS_REDUCE_MOTION), CI logs and screenshots.
	NoAnimation bool
	// Consent, when set, is asked before anything else runs.
	Consent *Consent
	// Estate, when set, makes the home screen the estate: every database
	// found with the logins on this machine, read as soon as it opens.
	Estate *estate.Env
}

type (
	// tickMsg moves the clock on by n frames.
	tickMsg   struct{ n int }
	reportMsg struct {
		r     *sessions.Report
		check bool
		// seq is the order the reads were started in: a slow older one does
		// not replace a newer one.
		seq int
	}
	execMsg struct {
		job  *Job
		cmd  *exec.Cmd
		done chan error
	}
	execDoneMsg struct{}
	loadedMsg   struct {
		s   *workspace.State
		err error
	}
)

// tick is one frame. When nothing moves the screen is drawn every idleFrames,
// so a window left open costs next to nothing.
const (
	tick       = 60 * time.Millisecond
	idleFrames = 5
)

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
	box    mailbox
	// wg holds every job, flows only the moves, which may have to undo.
	wg, flows sync.WaitGroup
	err       error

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
	born     map[*Job][]int // the frame each line was first shown at
	saved    []workspace.Part
	loading  bool
	loadedAt time.Time

	// reads counts the reads of the logins started, readSeen the last shown.
	reads, readSeen int

	// scroll is how many lines up from the newest the view is; page is how
	// many fit, and above how many are out of sight, as last drawn.
	scroll, page, above int

	consent *consentView
	// palette, when open, is the list of commands (ctrl+k).
	palette *paletteView
	// still keeps everything from moving; stopping is after quit, while the
	// moves undo; faults counts what was caught.
	still, stopping bool
	faults          int
	probe           func() // called before drawing, for tests
	size            func() (w, h int, err error)

	flash     string
	flashAt   time.Time
	quitArmed bool
	// showAddr shows users and hosts in full (ctrl+r); passwords never.
	showAddr bool
	// showAll shows every step of a job, not one line for each stage that is
	// done (ctrl+o); showLogins lists every login on Choose source (l).
	showAll, showLogins bool

	// est is the estate, the home screen, when Options.Estate is set.
	est *estateState
}

type input struct {
	cursor int
	text   []rune
	pos    int // of the caret in text
	sent   bool
}

// New makes the screen. SetSend connects it, by Run or by a test.
func New(ctx context.Context, o Options) *Model {
	ctx, cancel := context.WithCancel(ctx)
	m := &Model{o: o, ctx: ctx, cancel: cancel, w: 100, h: 32, start: time.Now(), still: o.NoAnimation,
		inputs: map[*prompt]*input{}, reveal: map[*Job]int{}, born: map[*Job][]int{}}
	if o.Consent != nil {
		m.consent = &consentView{c: o.Consent}
	}
	if o.Estate != nil {
		m.est = &estateState{env: *o.Estate, es: estate.New(m.box.wake)}
	}
	return m
}

// SetSend sets how the screen is woken: Program.Send.
func (m *Model) SetSend(send func(tea.Msg)) { m.box.connect(send) }

// Init starts reading the logins, as the first job, once the terms are
// accepted. It runs again when the terminal program is started again, and
// then only sets the clock going.
func (m *Model) Init() tea.Cmd {
	m.loading = false
	if m.consent == nil && len(m.jobs) == 0 {
		m.startDiscover(false)
	}
	return tea.Batch(m.tickCmd(), m.loadCmd())
}

func (m *Model) tickCmd() tea.Cmd {
	n := 1
	if !m.moving() {
		n = idleFrames
	}
	return tea.Tick(time.Duration(n)*tick, func(time.Time) tea.Msg { return tickMsg{n} })
}

// moving reports whether anything on the screen is animated now.
func (m *Model) moving() bool {
	if m.still {
		return false
	}
	if m.consent == nil && m.report == nil || m.stopping || m.frame < introFrames {
		return true
	}
	if m.est != nil && m.est.scanning {
		return true
	}
	if m.est != nil {
		for _, l := range m.est.es.View().Live {
			if l.State == "connecting" {
				return true
			}
		}
	}
	for _, j := range m.jobs {
		s := j.brief()
		if s.state == Running || m.reveal[j] < s.n {
			return true
		}
		if s.state == Failed && time.Since(s.ended) < stormFrames*tick {
			return true // the storm is passing
		}
		if b := m.born[j]; len(b) > 0 && m.frame-b[len(b)-1] < fadeFrames {
			return true
		}
	}
	return false
}

func (m *Model) loadCmd() tea.Cmd {
	if m.o.Load == nil || m.loading {
		return nil
	}
	m.loading = true
	dir := m.o.Dir
	return func() (msg tea.Msg) {
		defer func() {
			if v := recover(); v != nil {
				msg = loadedMsg{err: fmt.Errorf("%v", v)}
			}
		}()
		s, err := m.o.Load(dir)
		return loadedMsg{s, err}
	}
}

func (m *Model) newJob(kind, title string) *Job {
	m.nextID++
	j := newJob(m.ctx, m.nextID, kind, title, m.box.post)
	j.changed = m.box.wake
	m.jobs = append(m.jobs, j)
	return j
}

func (m *Model) goJob(j *Job, f func() error) {
	m.wg.Add(1)
	if j.Kind == KindFlow {
		m.flows.Add(1)
	}
	go func() {
		defer m.wg.Done()
		if j.Kind == KindFlow {
			defer m.flows.Done()
		}
		j.run1(f)
	}()
}

func (m *Model) startDiscover(check bool) {
	m.discovering = m.report == nil
	m.reads++
	seq := m.reads
	if check {
		j := m.newJob(KindCheck, "Check logins")
		base := copyReport(m.report)
		m.goJob(j, func() error {
			l := j.Start("Checking", fmt.Sprintf("%d logins", len(base.Sessions)))
			m.o.Check(j.ctx, base)
			l.Done(ui.OK, fmt.Sprintf("%d logins checked", len(base.Sessions)))
			for _, s := range base.Sessions {
				mk, v := sessions.Describe(s, base.CollectedAt)
				j.Row(mk, sessions.Info(s.Provider).Name+" "+s.Name, v)
			}
			j.send(reportMsg{r: base, check: true, seq: seq})
			return nil
		})
		return
	}
	j := m.newJob(KindDiscover, "Read logins")
	m.goJob(j, func() error {
		l := j.Start("Logins", "reading")
		r := m.o.Discover(j.ctx)
		l.Done(ui.OK, plural(len(r.Sessions), "login", "logins")+" found")
		j.send(reportMsg{r: r, seq: seq})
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
		j.send(rediscoverMsg{})
		return nil
	})
	m.show(j)
}

type rediscoverMsg struct{}

func (m *Model) show(j *Job) {
	m.focus, m.scroll = focus{job: j}, 0
	m.reveal[j] = max(m.reveal[j], j.brief().n-14)
}

func (m *Model) setFlash(s string) { m.flash, m.flashAt = s, time.Now() }

func (m *Model) update(msg tea.Msg) tea.Cmd {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		if m.w == msg.Width && m.h == msg.Height {
			return nil
		}
		m.w, m.h = msg.Width, msg.Height
		return tea.ClearScreen // or the old picture stays beside the new one
	case wakeMsg:
		return m.drain()
	case tickMsg:
		m.frame += max(msg.n, 1)
		m.advance()
		if m.est != nil {
			m.tickEstate()
		}
		cmds := []tea.Cmd{m.drain(), m.tickCmd()}
		if time.Since(m.loadedAt) > 1500*time.Millisecond {
			cmds = append(cmds, m.loadCmd())
		}
		// Windows does not always tell of a new size, so it is looked at too.
		if m.size != nil {
			if w, h, err := m.size(); err == nil && (w != m.w || h != m.h) {
				cmds = append(cmds, tea.WindowSize())
			}
		}
		return tea.Batch(cmds...)
	case loadedMsg:
		m.loading, m.loadedAt = false, time.Now()
		if msg.s != nil {
			m.saved = msg.s.Parts
		} else if msg.err != nil {
			// What was read last stays on the screen.
			m.setFlash("komolos.yaml could not be read: " + firstLine(msg.err.Error()))
		}
	case reportMsg:
		if msg.seq < m.readSeen {
			return nil
		}
		m.readSeen = msg.seq
		m.report, m.discovering = msg.r, false
		m.cursor = min(m.cursor, max(len(m.selectable())-1, 0))
		if msg.check {
			m.setFlash("Logins checked with each provider.")
		}
		if m.est != nil && !msg.check {
			m.startScan(msg.r)
		}
	case scanDoneMsg:
		if m.est != nil {
			m.est.scanning = false
			if msg.err != nil {
				m.setFlash(msg.err.Error())
			}
		}
	case tickDoneMsg:
		if m.est != nil {
			m.est.ticking = false
		}
	case rediscoverMsg:
		m.startDiscover(false)
	case execMsg:
		m.focus, m.scroll = focus{job: msg.job}, 0
		return tea.ExecProcess(msg.cmd, func(err error) tea.Msg {
			msg.done <- err
			return execDoneMsg{}
		})
	case tea.KeyMsg:
		return m.key(msg)
	}
	return nil
}

// drain handles everything the jobs sent, in the order they sent it.
func (m *Model) drain() tea.Cmd {
	var cmds []tea.Cmd
	for _, msg := range m.box.take() {
		if c := m.update(msg); c != nil {
			cmds = append(cmds, c)
		}
	}
	return tea.Batch(cmds...)
}

// advance reveals a job's new lines one per frame, so each step arrives by
// itself, and forgets the answers to questions that are gone.
func (m *Model) advance() {
	open := map[*prompt]bool{}
	for _, j := range m.jobs {
		s := j.brief()
		if s.prompt != nil {
			open[s.prompt] = true
		}
		shown := m.reveal[j]
		switch {
		case shown >= s.n:
			m.reveal[j] = s.n
		case s.n-shown > 10 || m.still:
			m.reveal[j] = s.n
		default:
			m.reveal[j] = shown + 1
		}
		for len(m.born[j]) < m.reveal[j] {
			at := m.frame
			if m.reveal[j]-len(m.born[j]) > 1 {
				at = -fadeFrames // many at once are not faded in
			}
			m.born[j] = append(m.born[j], at)
		}
	}
	for p := range m.inputs {
		if !open[p] {
			delete(m.inputs, p)
		}
	}
}

func (m *Model) busy() (running, waiting int) {
	for _, j := range m.jobs {
		switch j.brief().state {
		case Running:
			running++
		case Waiting:
			waiting++
		}
	}
	return
}

func (m *Model) key(k tea.KeyMsg) tea.Cmd {
	s := k.String()
	if m.stopping {
		return nil // what is being undone is not interrupted
	}
	if m.consent != nil {
		return m.consentKey(s)
	}
	if m.palette != nil {
		return m.paletteKey(k)
	}
	if m.estateHome() {
		if cmd, ok := m.estateKey(k); ok {
			return cmd
		}
	}
	if s == "ctrl+k" || (s == "?" && !m.typing()) {
		m.palette = &paletteView{}
		return nil
	}
	armed := m.quitArmed
	m.quitArmed = false
	if s == "ctrl+c" || (s == "q" && !m.typing()) {
		running, waiting := m.busy()
		if (running > 0 || waiting > 0) && !armed {
			m.quitArmed = true
			m.setFlash(fmt.Sprintf("%s still going. Press %s again to stop and quit.",
				plural(running+waiting, "job", "jobs"), s))
			return nil
		}
		return m.quit()
	}
	switch s {
	case "ctrl+r":
		m.showAddr = !m.showAddr
		if m.showAddr {
			m.setFlash("Hosts shown. Passwords never are.")
		} else {
			m.setFlash("Hosts shortened.")
		}
		return nil
	case "ctrl+o":
		m.showAll = !m.showAll
		return nil
	case "tab", "shift+tab":
		m.cycle(s == "tab")
		return nil
	case "esc":
		m.focus, m.scroll = focus{}, 0
		if m.est != nil {
			m.est.manual = false
		}
		return nil
	case "pgup":
		m.scroll += min(max(m.page-2, 1), m.above)
		return nil
	case "pgdown":
		m.scroll = max(m.scroll-max(m.page-2, 1), 0)
		return nil
	}
	if m.focus.job != nil {
		return m.jobKey(m.focus.job, k)
	}
	if m.focus.part != "" {
		return nil
	}
	return m.homeKey(s)
}

// typing is true when the focused job is waiting for a typed answer, so
// letters go into the answer.
func (m *Model) typing() bool {
	if m.focus.job == nil {
		return false
	}
	p := m.focus.job.brief().prompt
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
		if id := j.brief().partID; id != "" {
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
	m.focus, m.scroll = items[i], 0
}

func (m *Model) jobKey(j *Job, k tea.KeyMsg) tea.Cmd {
	p := j.brief().prompt
	if p == nil {
		return nil
	}
	in := m.inputs[p]
	if in == nil {
		in = &input{}
		m.inputs[p] = in
	}
	if in.sent {
		return nil
	}
	reply := func(a answer) {
		in.sent, m.scroll = true, 0
		select {
		case p.reply <- a:
		default: // answered already
		}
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
		return nil
	}
	switch k.Type {
	case tea.KeyEnter:
		reply(answer{text: strings.TrimSpace(string(in.text))})
	case tea.KeyBackspace:
		if in.pos > 0 {
			in.text = slices.Delete(in.text, in.pos-1, in.pos)
			in.pos--
		}
	case tea.KeyDelete:
		if in.pos < len(in.text) {
			in.text = slices.Delete(in.text, in.pos, in.pos+1)
		}
	case tea.KeyLeft:
		in.pos = max(in.pos-1, 0)
	case tea.KeyRight:
		in.pos = min(in.pos+1, len(in.text))
	case tea.KeyHome, tea.KeyCtrlA:
		in.pos = 0
	case tea.KeyEnd, tea.KeyCtrlE:
		in.pos = len(in.text)
	case tea.KeyCtrlU:
		in.text, in.pos = in.text[in.pos:], 0
	case tea.KeyCtrlW:
		t := strings.TrimRight(string(in.text[:in.pos]), " ")
		keep := 0
		if i := strings.LastIndexAny(t, " /@:"); i >= 0 {
			keep = len([]rune(t[:i+1]))
		}
		in.text, in.pos = slices.Delete(in.text, keep, in.pos), keep
	case tea.KeySpace:
		in.insert(' ')
	case tea.KeyRunes:
		in.insert(k.Runes...)
	}
	return nil
}

// insert puts r at the caret. An answer is one line: a pasted line break or
// other control character is left out.
func (in *input) insert(r ...rune) {
	for _, c := range r {
		if unicode.IsControl(c) {
			continue
		}
		in.text = slices.Insert(in.text, in.pos, c)
		in.pos++
	}
}

func digit(s string) int {
	if len(s) == 1 && s[0] >= '1' && s[0] <= '9' {
		return int(s[0] - '0')
	}
	return 0
}

func (m *Model) homeKey(s string) tea.Cmd {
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
			if j.Kind == KindCheck && j.brief().state == Running {
				m.setFlash("Already checking.")
				return nil
			}
		}
		if m.report != nil {
			m.startDiscover(true)
			m.showLogins = true
			m.setFlash("Checking each login.")
		}
	case "l":
		m.showLogins = !m.showLogins
	case "r":
		m.startDiscover(false)
		m.setFlash("Reading the logins again.")
	default:
		if n := digit(s); n >= 1 && n <= len(sel) {
			m.cursor = n - 1
			m.choose(sel[n-1])
		}
	}
	return nil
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
	kind       string // section, session, cloud, missing, server, database, note
	session    sessions.Session
	label      string
	value      string
	mark       ui.Mark
	selectable bool
}

// entries are what can be moved, then, on l, every login this machine has:
// whose it is, where it was read and what is wrong with it.
func (m *Model) entries() []homeEntry {
	r := m.report
	if r == nil {
		return nil
	}
	out := []homeEntry{{kind: "database", label: "A database", value: "PostgreSQL", mark: ui.Item, selectable: true}}
	for _, s := range r.Sessions {
		if sessions.Pickable(s) {
			mk, v := sessions.Describe(s, r.CollectedAt)
			out = append(out, homeEntry{kind: "session", session: s, label: s.Name, value: sessions.Info(s.Provider).Name + "  ·  " + v, mark: mk, selectable: true})
		}
	}
	if len(out) == 1 {
		why := "no cluster in your kubeconfig"
		for _, g := range r.Gaps {
			if g.Provider == sessions.Kubernetes {
				why = g.Detail
			}
		}
		out = append(out, homeEntry{kind: "missing", label: "Kubernetes", value: why, mark: ui.Item})
	}
	out = append(out, homeEntry{kind: "server", label: "Servers", value: "over SSH, plan only", mark: ui.Item, selectable: true})
	if !m.showLogins {
		return out
	}
	out = append(out, homeEntry{kind: "section", label: "Cloud logins"})
	for _, s := range r.Sessions {
		if !sessions.Pickable(s) {
			mk, v := sessions.Describe(s, r.CollectedAt)
			out = append(out, homeEntry{kind: "cloud", session: s, label: sessions.Info(s.Provider).Name + "  " + s.Name, value: v, mark: mk})
		}
	}
	for _, p := range r.Providers {
		if p.Sessions == 0 && p.ID != sessions.Kubernetes {
			v := "sign in: " + strings.Join(p.SignIn, " ")
			if !p.CLIInstalled {
				v = p.CLI + " not installed"
			}
			out = append(out, homeEntry{kind: "missing", label: p.Name, value: v, mark: ui.Item})
		}
	}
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
