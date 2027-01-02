package tui

import (
	"context"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/komolos-io/komolos-agent/internal/sessions"
	"github.com/komolos-io/komolos-agent/internal/ui"
	"github.com/komolos-io/komolos-agent/internal/workspace"
)

const secret = "S3CRET-pw"

func testReport() *sessions.Report {
	return &sessions.Report{Sessions: []sessions.Session{
		{Provider: sessions.Kubernetes, Name: "eks-prod", Status: sessions.Unverified},
		{Provider: sessions.AWS, Name: "prod", Status: sessions.Active},
	}}
}

type harness struct {
	t    *testing.T
	m    *Model
	msgs chan tea.Msg
}

func newHarness(t *testing.T, run func(ctx context.Context, j *Job, c *sessions.Choice) error) *harness {
	t.Helper()
	// Faults caused on purpose are written here, not to the real folder.
	dir := t.TempDir()
	for _, k := range []string{"TMP", "TEMP", "TMPDIR"} {
		t.Setenv(k, dir)
	}
	h := &harness{t: t, msgs: make(chan tea.Msg, 32)}
	h.m = New(context.Background(), Options{
		Version: "test", Dir: "move", NoAnimation: true,
		Discover: func(context.Context) *sessions.Report { return testReport() },
		Check:    func(context.Context, *sessions.Report) {},
		Run:      run,
	})
	h.m.SetSend(func(msg tea.Msg) { h.msgs <- msg })
	h.m.Update(tea.WindowSizeMsg{Width: 110, Height: 34})
	h.m.Init()
	for n := 0; h.m.report == nil && n < 10; n++ {
		h.deliver()
	}
	if h.m.report == nil {
		t.Fatal("logins not read")
	}
	t.Cleanup(func() { h.m.cancel(); waitTimeout(&h.m.wg, time.Second) })
	return h
}

// deliver passes one message a job sent on to the screen.
func (h *harness) deliver() {
	h.t.Helper()
	select {
	case msg := <-h.msgs:
		h.m.Update(msg)
	case <-time.After(2 * time.Second):
		h.t.Fatal("no message from the jobs")
	}
}

func (h *harness) press(keys ...string) {
	for _, k := range keys {
		var msg tea.KeyMsg
		switch k {
		case "enter":
			msg = tea.KeyMsg{Type: tea.KeyEnter}
		case "down":
			msg = tea.KeyMsg{Type: tea.KeyDown}
		case "up":
			msg = tea.KeyMsg{Type: tea.KeyUp}
		case "tab":
			msg = tea.KeyMsg{Type: tea.KeyTab}
		case "esc":
			msg = tea.KeyMsg{Type: tea.KeyEsc}
		case "left":
			msg = tea.KeyMsg{Type: tea.KeyLeft}
		case "right":
			msg = tea.KeyMsg{Type: tea.KeyRight}
		case "backspace":
			msg = tea.KeyMsg{Type: tea.KeyBackspace}
		default:
			msg = tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(k)}
		}
		h.m.Update(msg)
	}
}

// waitPrompt waits until job j asks something.
func (h *harness) waitPrompt(j *Job) *prompt {
	h.t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if p := j.snap().prompt; p != nil && h.m.inputs[p] == nil {
			return p
		}
		time.Sleep(5 * time.Millisecond)
	}
	h.t.Fatal("no question")
	return nil
}

func (h *harness) view() string {
	for i := 0; i < 20; i++ {
		h.m.advance()
	}
	return h.m.View()
}

func TestAnswersReachTheFlowAndSecretsStayHidden(t *testing.T) {
	type result struct {
		addr string
		k    int
	}
	got := make(chan result, 1)
	h := newHarness(t, func(ctx context.Context, j *Job, c *sessions.Choice) error {
		if c.Kind != "database" {
			t.Errorf("kind %q", c.Kind)
		}
		addr := j.Ask("Where is the database?", "host or a connection string")
		j.Row(ui.OK, "Source", "PostgreSQL 16.4")
		k, _ := j.Pick("Move what?", "", []ui.Option{{Label: "Just shop"}, {Label: "The whole server"}})
		got <- result{addr, k}
		return nil
	})
	// Choose source: A database is 1, the Kubernetes context 2, Servers 3;
	// the AWS account has no number.
	h.press("1")
	j := h.m.focus.job
	if j == nil {
		t.Fatal("no job opened")
	}
	h.waitPrompt(j)
	h.press("postgresql://app:"+secret+"@db1/shop", "enter")
	p := h.waitPrompt(j)
	if len(p.options) != 2 {
		t.Fatalf("options %v", p.options)
	}
	v := h.view()
	// The password is never shown; the user is shortened too (ctrl+r).
	if strings.Contains(v, secret) || !strings.Contains(v, "postgresql://ap•••@db1/shop") {
		t.Errorf("answer shown as typed:\n%s", v)
	}
	if !strings.Contains(v, "❯ 1") || !strings.Contains(v, "The whole server") {
		t.Errorf("no list to pick from:\n%s", v)
	}
	h.press("down", "enter")
	r := <-got
	if r.addr != "postgresql://app:"+secret+"@db1/shop" || r.k != 2 {
		t.Errorf("flow got %+v", r)
	}
}

func TestJobsRunSideBySide(t *testing.T) {
	release := make(chan struct{})
	h := newHarness(t, func(ctx context.Context, j *Job, c *sessions.Choice) error {
		if c.Kind == "server" {
			l := j.Start("Collecting", "web1, read-only")
			select {
			case <-release:
			case <-ctx.Done():
			}
			l.Done(ui.OK, "1 host")
			return nil
		}
		j.Ask("Where is the database?", "")
		return nil
	})
	h.press("3") // Servers: runs in the background
	servers := h.m.focus.job
	h.press("esc", "1") // back to Choose source, then a database
	db := h.m.focus.job
	h.waitPrompt(db)
	running, waiting := h.m.busy()
	if running != 1 || waiting != 1 {
		t.Fatalf("running %d, waiting %d", running, waiting)
	}
	v := h.view()
	for _, want := range []string{"1 running", "Servers", "A database", "needs you"} {
		if !strings.Contains(v, want) {
			t.Errorf("missing %q in:\n%s", want, v)
		}
	}
	// The header counts only the jobs not in view, so it doesn't repeat the
	// pane's own badge.
	if strings.Contains(v, "more needs you") {
		t.Errorf("header repeats the job in view:\n%s", v)
	}
	// Tab moves between them without stopping either.
	h.press("tab")
	if v := h.view(); h.m.focus.job != db && !strings.Contains(v, "1 more needs you") {
		t.Errorf("header does not count the job out of view:\n%s", v)
	}
	if h.m.focus.job == db {
		t.Error("tab did not move")
	}
	close(release)
	deadline := time.Now().Add(2 * time.Second)
	for servers.snap().state != Done && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if servers.snap().state != Done || db.snap().state != Waiting {
		t.Errorf("servers %v, database %v", servers.snap().state, db.snap().state)
	}
}

func TestQuitAsksAgainWhileJobsRun(t *testing.T) {
	h := newHarness(t, func(ctx context.Context, j *Job, c *sessions.Choice) error {
		j.Ask("Where?", "")
		return nil
	})
	h.press("1")
	h.waitPrompt(h.m.focus.job)
	h.press("esc")
	if _, cmd := h.m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("q")}); cmd != nil {
		t.Fatal("quit with a job waiting, without asking")
	}
	if !strings.Contains(h.m.flash, "1 job still going") {
		t.Errorf("flash %q", h.m.flash)
	}
	_, cmd := h.m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("q")})
	if cmd == nil {
		t.Fatal("second q did not quit")
	}
	if _, ok := cmd().(tea.QuitMsg); !ok {
		t.Error("not a quit")
	}
	if h.m.ctx.Err() == nil {
		t.Error("jobs not told to stop")
	}
}

func TestQWhileTypingIsALetter(t *testing.T) {
	got := make(chan string, 1)
	h := newHarness(t, func(ctx context.Context, j *Job, c *sessions.Choice) error {
		got <- j.Ask("Which servers?", "")
		return nil
	})
	h.press("3")
	h.waitPrompt(h.m.focus.job)
	h.press("q", "a", "enter")
	if s := <-got; s != "qa" {
		t.Errorf("typed %q", s)
	}
}

func TestCloudAccountsAreListedNotPickable(t *testing.T) {
	h := newHarness(t, func(context.Context, *Job, *sessions.Choice) error { return nil })
	sel := h.m.selectable()
	if len(sel) != 3 || sel[1].session.Name != "eks-prod" || sel[2].kind != "server" || sel[0].kind != "database" {
		t.Fatalf("selectable %+v", sel)
	}
	// Only what can be moved is on the screen; every login is one key away.
	if v := h.view(); strings.Contains(v, "AWS") || !strings.Contains(v, "eks-prod") {
		t.Errorf("not only what can be moved:\n%s", v)
	}
	h.press("l")
	if v := h.view(); !strings.Contains(v, "AWS  prod") || !strings.Contains(v, "Nothing was sent anywhere") || len(h.m.selectable()) != 3 {
		t.Errorf("cloud account not listed:\n%s", v)
	}
}

// A stage that is done is one line; ctrl+o brings its steps back. A step
// that went well and says nothing leaves no line.
func TestDoneStagesFold(t *testing.T) {
	h := newHarness(t, func(ctx context.Context, j *Job, c *sessions.Choice) error {
		j.Section("Source")
		j.Row(ui.OK, "Catalog", "a step nobody needs now")
		j.Start("Quiet step", "working").(interface{ Clear() }).Clear()
		j.Fold(ui.OK, "Source", "PostgreSQL 16.4")
		j.Section("Scope")
		j.Pick("Move what?", "", []ui.Option{{Label: "Just shop"}})
		return nil
	})
	h.press("1")
	h.waitPrompt(h.m.focus.job)
	v := h.view()
	if strings.Contains(v, "nobody needs") || !strings.Contains(v, "PostgreSQL 16.4") || !strings.Contains(v, "Just shop") || strings.Contains(v, "Quiet step") {
		t.Errorf("not folded:\n%s", v)
	}
	h.m.Update(tea.KeyMsg{Type: tea.KeyCtrlO})
	if v := h.view(); !strings.Contains(v, "nobody needs") || strings.Contains(v, "Quiet step") {
		t.Errorf("ctrl+o does not bring it back:\n%s", v)
	}
}

// What another terminal saves shows in the jobs panel and can be opened.
func TestPartsSavedElsewhereShow(t *testing.T) {
	h := newHarness(t, func(context.Context, *Job, *sessions.Choice) error { return nil })
	h.m.Update(loadedMsg{s: &workspace.State{Parts: []workspace.Part{{
		ID: "other1", Stage: workspace.StageChecks, Updated: time.Now(),
		Source: workspace.Source{Kind: "database", Database: "mysql://shop@db9:3306/orders"},
		Checks: nil, Next: "Copy is not in this build yet.",
	}}}})
	if v := h.view(); !strings.Contains(v, "SAVED") || !strings.Contains(v, "db db9/orders") {
		t.Fatalf("not listed:\n%s", v)
	}
	h.press("tab", "tab") // past Read logins
	if h.m.focus.part != "other1" {
		t.Fatalf("focus %+v", h.m.focus)
	}
	if v := h.view(); !strings.Contains(v, "Copy is not in this build yet.") || !strings.Contains(v, "Saved by another run") {
		t.Errorf("part not shown:\n%s", v)
	}
}

func TestViewFitsTheWindow(t *testing.T) {
	h := newHarness(t, func(ctx context.Context, j *Job, c *sessions.Choice) error {
		j.Section("A database")
		j.Row(ui.OK, "Source", strings.Repeat("a-long-value ", 20))
		j.Text(strings.Repeat("words ", 60))
		j.Ask("Where is the database?", strings.Repeat("hint ", 30))
		return nil
	})
	h.press("1")
	h.waitPrompt(h.m.focus.job)
	for _, size := range [][2]int{{30, 8}, {40, 12}, {72, 20}, {80, 24}, {96, 24}, {120, 36}, {200, 50}} {
		h.m.Update(tea.WindowSizeMsg{Width: size[0], Height: size[1]})
		for _, state := range []string{"job", "home", "commands"} {
			switch state {
			case "home":
				h.press("esc")
			case "commands":
				h.m.Update(tea.KeyMsg{Type: tea.KeyCtrlK})
			}
			lines := strings.Split(h.view(), "\n")
			if len(lines) != size[1] {
				t.Errorf("%v: %d lines", size, len(lines))
			}
			for _, l := range lines {
				if lipgloss.Width(l) > size[0] {
					t.Errorf("%v %s: line %d wide: %q", size, state, lipgloss.Width(l), l)
				}
			}
		}
		h.press("esc", "tab", "tab")
	}
}

func TestMaskSecrets(t *testing.T) {
	for in, want := range map[string]string{
		"postgresql://app:pw@db1:5432/shop": "postgresql://app:•••@db1:5432/shop",
		"mysql://root:p@ss@db1/x":           "mysql://root:•••@db1/x",
		"host=db1 password=pw user=app":     "host=db1 password=••• user=app",
		"app@db1/shop":                      "app@db1/shop",
		"postgresql://app:pw":               "postgresql://app:pw",
	} {
		if got := MaskSecrets(in); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
}

func TestTitle(t *testing.T) {
	for want, s := range map[string]workspace.Source{
		"db db1/shop":      {Kind: "database", Database: "postgresql://app@db1:5432/shop"},
		"db db1:6000/shop": {Kind: "database", Database: "postgresql://db1:6000/shop"},
		"k8s eks-prod":     {Kind: "kubernetes", Name: "eks-prod"},
		"ssh web1 +2":      {Kind: "servers", Hosts: []string{"web1", "web2", "web3"}},
	} {
		if got := Title(s); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}

// The screen stays open for hours during a large copy. v0.3.0 crashed after
// about a minute with a job running, and two minutes without one, because
// the moving colours ran off the start of the palette.
func TestScreenStaysOpen(t *testing.T) {
	release := make(chan struct{})
	h := newHarness(t, func(ctx context.Context, j *Job, _ *sessions.Choice) error {
		j.Start("Copying rows", "working")
		select {
		case <-release:
		case <-ctx.Done():
		}
		return nil
	})
	defer close(release)
	const day = int(24 * time.Hour / tick)
	check := func(what string) {
		t.Helper()
		for _, from := range []int{0, 780, 1580, day} {
			for f := from; f < from+40; f++ {
				h.m.frame = f
				if h.m.View() == "" {
					t.Fatalf("%s: empty screen at frame %d", what, f)
				}
			}
		}
	}
	check("choose source")
	h.press("enter")
	if n, _ := h.m.busy(); n != 1 {
		t.Fatalf("%d jobs running, want 1", n)
	}
	check("job running")
}
