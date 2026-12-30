package tui

import (
	"bytes"
	"context"
	"errors"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"

	"github.com/komolos-io/komolos-agent/internal/sessions"
	"github.com/komolos-io/komolos-agent/internal/ui"
	"github.com/komolos-io/komolos-agent/internal/workspace"
)

// waitFor runs the screen on what the jobs send until ok.
func (h *harness) waitFor(what string, ok func() bool) {
	h.t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			h.t.Fatalf("waited for %s", what)
		}
		h.m.Update(tickMsg{1})
		time.Sleep(2 * time.Millisecond)
	}
}

// A fault in the drawing leaves the question on the screen, answerable, and
// the job untouched.
func TestDrawingFaultKeepsTheMove(t *testing.T) {
	got := make(chan string, 1)
	h := newHarness(t, func(_ context.Context, j *Job, _ *sessions.Choice) error {
		got <- j.Ask("Where is the database?", "host or address")
		return nil
	})
	h.press("1")
	h.waitPrompt(h.m.focus.job)
	h.press("db")
	faults := 0
	h.m.probe = func() { faults++; panic("index out of range [-1]") }
	v := h.m.View()
	if faults != 2 || !strings.Contains(v, "Where is the database?") || !strings.Contains(v, "> db") || !strings.Contains(v, "needs you") {
		t.Fatalf("%d tries:\n%s", faults, v)
	}
	h.press("1")
	h.m.probe = nil
	if v := h.m.View(); !strings.Contains(v, "db1") || !h.m.still {
		t.Errorf("not back to the full screen, still:\n%s", v)
	}
	h.press("enter")
	if a := <-got; a != "db1" {
		t.Errorf("answer %q", a)
	}
}

// A fault while handling a tick does not stop the clock.
func TestUpdateFaultKeepsTheClock(t *testing.T) {
	h := newHarness(t, nil)
	h.m.jobs = append(h.m.jobs, nil) // reading it faults
	h.m.frame = 10_000
	if _, cmd := h.m.Update(tickMsg{1}); cmd == nil || h.m.faults != 1 {
		t.Errorf("the clock stopped at the fault, %d faults", h.m.faults)
	}
	h.m.jobs = h.m.jobs[:len(h.m.jobs)-1]
	if _, cmd := h.m.Update(tickMsg{1}); cmd == nil {
		t.Error("the clock stopped")
	}
}

// A fault in one job fails that job. The others go on.
func TestJobFaultStaysInTheJob(t *testing.T) {
	h := newHarness(t, func(_ context.Context, j *Job, c *sessions.Choice) error {
		if c.Kind == "server" {
			panic("at postgresql://app:" + secret + "@db1/shop")
		}
		j.Ask("Where?", "")
		return nil
	})
	h.press("1")
	db := h.m.focus.job
	h.waitPrompt(db)
	h.press("esc", "3")
	bad := h.m.focus.job
	h.waitFor("the fault", func() bool { return bad.brief().state == Failed })
	if db.brief().state != Waiting {
		t.Error("the other job stopped")
	}
	if v := h.view(); strings.Contains(v, secret) || !strings.Contains(v, "stopped by a fault") {
		t.Errorf("shown:\n%s", v)
	}
}

// What a job sends arrives in order and is not lost when the terminal
// program is replaced before it was handled.
func TestMailboxKeepsOrder(t *testing.T) {
	var b mailbox
	b.connect(func(tea.Msg) {}) // a program that dies with the wake
	for i := range 500 {
		b.post(i)
	}
	woken := make(chan tea.Msg, 4)
	b.connect(func(m tea.Msg) { woken <- m })
	select {
	case <-woken:
	case <-time.After(time.Second):
		t.Fatal("the new program was not told")
	}
	q := b.take()
	if len(q) != 500 {
		t.Fatalf("%d of 500", len(q))
	}
	for i, m := range q {
		if m != i {
			t.Fatalf("%v at %d", m, i)
		}
	}
}

func TestOlderReadDoesNotReplaceNewer(t *testing.T) {
	h := newHarness(t, nil)
	newer, older := testReport(), &sessions.Report{}
	h.m.Update(reportMsg{r: newer, seq: 9})
	h.m.Update(reportMsg{r: older, seq: 8})
	if h.m.report != newer {
		t.Error("replaced by an older read")
	}
}

// Quitting waits until the move has put the source back, and says so.
func TestQuitWaitsForTheUndo(t *testing.T) {
	undo, undone := make(chan struct{}), false
	h := newHarness(t, func(ctx context.Context, j *Job, _ *sessions.Choice) error {
		j.Start("Copying rows", "3.0 GB of 9.0 GB")
		<-ctx.Done()
		<-undo
		undone = true
		return nil
	})
	h.press("1")
	h.press("ctrl")
	h.m.focus = focus{}
	h.press("q")
	_, cmd := h.m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("q")})
	if cmd == nil {
		t.Fatal("did not quit")
	}
	if v := h.m.View(); !strings.Contains(v, "Stopping. Putting things back") {
		t.Errorf("does not say it is stopping:\n%s", v)
	}
	left := make(chan tea.Msg, 1)
	go func() { left <- cmd() }()
	select {
	case <-left:
		t.Fatal("left before the undo")
	case <-time.After(100 * time.Millisecond):
	}
	close(undo)
	if _, ok := (<-left).(tea.QuitMsg); !ok || !undone {
		t.Error("did not leave after the undo")
	}
}

// A file that cannot be read for a moment does not empty the screen.
func TestUnreadableFileKeepsWhatWasRead(t *testing.T) {
	h := newHarness(t, nil)
	h.m.Update(loadedMsg{s: &workspace.State{Parts: []workspace.Part{{ID: "a", Source: workspace.Source{Kind: "kubernetes", Name: "x"}}}}})
	h.m.Update(loadedMsg{err: errors.New("busy")})
	if len(h.m.saved) != 1 || !strings.Contains(h.m.flash, "could not be read") {
		t.Errorf("%v %q", h.m.saved, h.m.flash)
	}
}

func consentHarness(t *testing.T) (*Model, *int, *int) {
	asked, read := new(int), new(int)
	m := New(context.Background(), Options{Dir: "move", NoAnimation: true,
		Discover: func(context.Context) *sessions.Report { *read++; return testReport() },
		Consent: &Consent{Title: "Before you start", Points: []string{"One.", "Two."}, Question: "Do you accept?",
			Terms: "# Terms of use\n\n" + strings.Repeat("A paragraph.\n\n", 60) + "The end.", Privacy: "# Privacy notice\n\nNothing.",
			Accept: func() error { *asked++; return nil }, Declined: errors.New("declined")}})
	m.Init()
	t.Cleanup(func() { m.cancel(); waitTimeout(&m.wg, time.Second) })
	return m, asked, read
}

func key(s string) tea.KeyMsg {
	switch s {
	case "enter":
		return tea.KeyMsg{Type: tea.KeyEnter}
	case "right":
		return tea.KeyMsg{Type: tea.KeyRight}
	case "esc":
		return tea.KeyMsg{Type: tea.KeyEsc}
	case "pgdown":
		return tea.KeyMsg{Type: tea.KeyPgDown}
	}
	return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(s)}
}

// Nothing is read before a yes; Enter alone, n and esc are a no.
func TestConsentComesFirst(t *testing.T) {
	for _, no := range []string{"enter", "n", "esc"} {
		m, accepted, read := consentHarness(t)
		if v := m.View(); !strings.Contains(v, "Do you accept?") || !strings.Contains(v, "❯ No, quit") {
			t.Fatalf("not asked:\n%s", v)
		}
		_, cmd := m.Update(key(no))
		if cmd == nil || m.err == nil || *accepted != 0 || *read != 0 || len(m.jobs) != 0 {
			t.Errorf("%s: err %v, accepted %d, read %d", no, m.err, *accepted, *read)
		}
	}
	for _, yes := range [][]string{{"y"}, {"right", "enter"}} {
		m, accepted, _ := consentHarness(t)
		for _, k := range yes {
			m.Update(key(k))
		}
		if m.consent != nil || *accepted != 1 || len(m.jobs) != 1 {
			t.Errorf("%v: accepted %d, jobs %d", yes, *accepted, len(m.jobs))
		}
	}
}

func TestTermsCanBeReadToTheEnd(t *testing.T) {
	m, accepted, _ := consentHarness(t)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	m.Update(key("t"))
	if v := m.View(); !strings.Contains(v, "Terms of use") {
		t.Fatalf("not shown:\n%s", v)
	}
	for range 40 {
		m.Update(key("pgdown"))
		m.View()
	}
	if v := m.View(); !strings.Contains(v, "The end.") {
		t.Errorf("no end:\n%s", v)
	}
	m.Update(key("esc"))
	if v := m.View(); !strings.Contains(v, "Do you accept?") || *accepted != 0 {
		t.Errorf("not back:\n%s", v)
	}
	for _, size := range [][2]int{{72, 20}, {80, 24}, {200, 50}} {
		m.Update(tea.WindowSizeMsg{Width: size[0], Height: size[1]})
		ls := strings.Split(m.View(), "\n")
		if len(ls) != size[1] || !strings.Contains(m.View(), "╰") {
			t.Errorf("%v: %d lines, or cut:\n%s", size, len(ls), m.View())
		}
		for _, l := range ls {
			if lipgloss.Width(l) > size[0] {
				t.Errorf("%v: too wide: %q", size, l)
			}
		}
	}
}

func luminance(hex string) float64 {
	f := func(v float64) float64 {
		if v /= 255; v <= 0.03928 {
			return v / 12.92
		} else {
			return math.Pow((v+0.055)/1.055, 2.4)
		}
	}
	r, g, b := rgb(hex)
	return 0.2126*f(r) + 0.7152*f(g) + 0.0722*f(b)
}

// Every colour used for words can be read on the usual backgrounds: 4.5 to 1
// or better.
func TestColoursAreLegible(t *testing.T) {
	ratio := func(a, b string) float64 {
		x, y := luminance(a), luminance(b)
		return (max(x, y) + 0.05) / (min(x, y) + 0.05)
	}
	for name, c := range map[string]lipgloss.AdaptiveColor{"accent": cAccent, "bright": cBright, "dim": cDim, "faint": cFaint,
		"green": cGreen, "amber": cAmber, "red": cRed, "final": cFinal} {
		for _, bg := range []string{"#000000", "#0C0C0C", "#1E1E1E", "#282C34"} {
			if r := ratio(c.Dark, bg); r < 4.5 {
				t.Errorf("%s on %s: %.1f", name, bg, r)
			}
		}
		for _, bg := range []string{"#FFFFFF", "#F5F5F5"} {
			if r := ratio(c.Light, bg); r < 4.5 {
				t.Errorf("%s on %s: %.1f", name, bg, r)
			}
		}
	}
}

// Wherever the caret stands, no letter of a password shows.
func TestCaretNeverShowsAPassword(t *testing.T) {
	h := newHarness(t, nil)
	in := &input{}
	in.insert([]rune("postgresql://app:" + secret + "@db1/shop")...)
	for in.pos = 0; in.pos <= len(in.text); in.pos++ {
		for _, w := range []int{60, 24} {
			v := ansi.Strip(h.m.typed(in, w))
			if strings.Contains(v, "S3") || strings.Contains(v, "CRET") || strings.Contains(v, "-pw") {
				t.Fatalf("caret at %d: %q", in.pos, v)
			}
			if lipgloss.Width(v) > w {
				t.Fatalf("%d wide, want %d: %q", lipgloss.Width(v), w, v)
			}
		}
	}
}

func TestEditingAnAnswer(t *testing.T) {
	got := make(chan string, 1)
	h := newHarness(t, func(_ context.Context, j *Job, _ *sessions.Choice) error { got <- j.Ask("Where?", ""); return nil })
	h.press("1")
	h.waitPrompt(h.m.focus.job)
	h.press("d1\n")
	h.m.Update(tea.KeyMsg{Type: tea.KeyLeft})
	h.press("b")
	h.m.Update(tea.KeyMsg{Type: tea.KeyHome})
	h.press("x")
	h.m.Update(tea.KeyMsg{Type: tea.KeyBackspace})
	h.m.Update(tea.KeyMsg{Type: tea.KeyEnd})
	h.press("0", "enter")
	if a := <-got; a != "db10" {
		t.Errorf("%q", a)
	}
}

// A bar is drawn only for what was measured.
func TestShare(t *testing.T) {
	for s, want := range map[string]float64{"4.5 GB of 9.0 GB  ·  2 of 7 tables done": 0.5, "500.0 MB of 1.0 GB": 0.5, "3 of 12 tables": 0.25, "rows  ·  1 of 4 tables done": 0.25} {
		if got, ok := share(s); !ok || math.Abs(got-want) > 0.001 {
			t.Errorf("%q: %v %v", s, got, ok)
		}
	}
	for _, s := range []string{"", "behind by 3.0 MB", "0 B of 0 B", "waiting for 3 sessions to end"} {
		if _, ok := share(s); ok {
			t.Errorf("%q has a bar", s)
		}
	}
}

func TestEarlierLinesCanBeReached(t *testing.T) {
	h := newHarness(t, func(_ context.Context, j *Job, _ *sessions.Choice) error {
		j.Row(ui.OK, "The first", "line")
		for range 80 {
			j.Row(ui.OK, "Another", "line")
		}
		j.Ask("Next?", "")
		return nil
	})
	h.press("1")
	h.waitPrompt(h.m.focus.job)
	if strings.Contains(h.view(), "The first") {
		t.Fatal("already shown")
	}
	for range 10 {
		h.m.Update(tea.KeyMsg{Type: tea.KeyPgUp})
		h.m.View()
	}
	if v := h.view(); !strings.Contains(v, "The first") || !strings.Contains(v, "Next?") {
		t.Errorf("not reached:\n%s", v)
	}
}

// The clock runs slowly when nothing moves.
func TestIdleScreenIsQuiet(t *testing.T) {
	h := newHarness(t, func(ctx context.Context, _ *Job, _ *sessions.Choice) error { <-ctx.Done(); return nil })
	h.m.still = false
	h.m.frame = 10_000
	h.waitFor("the read to end", func() bool { return h.m.jobs[0].brief().state == Done })
	h.waitFor("the last line", func() bool { h.m.frame += 10; return !h.m.moving() })
	h.press("1")
	if !h.m.moving() {
		t.Error("still while a job runs")
	}
}

// When the window changes size the old picture is wiped first. Without it,
// what a wider window showed stays beside the new one.
func TestResizeWipesTheOldPicture(t *testing.T) {
	h := newHarness(t, nil)
	var out lockedBuffer
	p := tea.NewProgram(h.m, tea.WithOutput(&out), tea.WithInput(nil), tea.WithoutSignalHandler(), tea.WithAltScreen())
	h.m.SetSend(p.Send)
	ended := make(chan struct{})
	go func() { defer close(ended); _, _ = p.Run() }()
	wait := func(what string, ok func(string) bool) {
		t.Helper()
		for end := time.Now().Add(3 * time.Second); !ok(out.String()); time.Sleep(5 * time.Millisecond) {
			if time.Now().After(end) {
				t.Errorf("waited for %s", what)
				return
			}
		}
	}
	p.Send(tea.WindowSizeMsg{Width: 120, Height: 30})
	wait("the first picture", func(s string) bool { return strings.Contains(s, "What are you moving?") })
	time.Sleep(50 * time.Millisecond)
	out.Reset()
	p.Send(tea.WindowSizeMsg{Width: 90, Height: 40})
	wait("the wipe", func(s string) bool {
		i := strings.LastIndex(s, ansi.EraseEntireScreen)
		return i >= 0 && strings.Contains(s[i:], "What are you moving?")
	})
	p.Quit()
	<-ended
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}
func (l *lockedBuffer) String() string { l.mu.Lock(); defer l.mu.Unlock(); return l.b.String() }
func (l *lockedBuffer) Reset()         { l.mu.Lock(); defer l.mu.Unlock(); l.b.Reset() }

// A flow that ended before anything was picked did nothing, and no tick says
// otherwise.
func TestNothingDoneIsNotDone(t *testing.T) {
	h := newHarness(t, func(_ context.Context, j *Job, _ *sessions.Choice) error { j.Text("No database given."); return nil })
	h.press("1")
	j := h.m.focus.job
	h.waitFor("the end", func() bool { return j.brief().state == Done })
	if v := h.view(); strings.Contains(v, "✓") || !strings.Contains(v, "not started") {
		t.Errorf("shown as done:\n%s", v)
	}
}
