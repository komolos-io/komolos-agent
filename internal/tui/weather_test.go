package tui

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"

	"github.com/komolos-io/komolos-agent/internal/sessions"
)

// The mark is drawn from the logo's shapes: a cloud, three drops and the
// ground, each line as wide as the others, in every weather and size.
func TestMarkIsTheLogo(t *testing.T) {
	for _, h := range []int{4, 5, 9} {
		for _, sky := range []weather{calm, drizzle, downpour, storm} {
			for frame := range stormCycle {
				ls := drawMark(h, sky, frame, false)
				if len(ls) != h {
					t.Fatalf("%d lines for %d", len(ls), h)
				}
				for _, l := range ls {
					if w := lipgloss.Width(l); w != markCells(h) {
						t.Fatalf("height %d, weather %d, frame %d: line %d wide, not %d", h, sky, frame, w, markCells(h))
					}
				}
			}
		}
	}
	calm9 := ansi.Strip(strings.Join(drawMark(9, calm, 0, false), "\n"))
	rows := strings.Split(calm9, "\n")
	if !strings.Contains(rows[2], "██") || strings.TrimSpace(rows[0]) == "" {
		t.Errorf("no cloud at the top:\n%s", calm9)
	}
	if last := strings.TrimSpace(rows[8]); len([]rune(last)) < markCells(9)-2 {
		t.Errorf("no ground at the foot:\n%s", calm9)
	}
	drops := 0
	for _, r := range rows[5] + rows[6] {
		if r != ' ' {
			drops++
		}
	}
	if drops < 3 {
		t.Errorf("fewer than three drops:\n%s", calm9)
	}
}

// Rain moves; with motion turned off nothing does, and a storm keeps its bolt.
func TestWeatherMovesOnlyWhenAllowed(t *testing.T) {
	a := strings.Join(drawMark(5, drizzle, 3, false), "\n")
	b := strings.Join(drawMark(5, drizzle, 9, false), "\n")
	if a == b {
		t.Error("the rain does not fall")
	}
	for f := range 30 {
		if strings.Join(drawMark(5, downpour, f, true), "\n") != strings.Join(drawMark(5, downpour, 0, true), "\n") {
			t.Fatal("moves with motion turned off")
		}
	}
	// Lightning flashes at most twice a cycle, and no cycle is under 4 s,
	// well below the rate at which flashing harms people.
	strokes := 0
	for f := range stormCycle {
		if flash(f) > 0.5 && flash(f-1) <= 0.5 {
			strokes++
		}
	}
	if strokes > 2 || time.Duration(stormCycle)*tick < 4*time.Second {
		t.Errorf("%d strokes every %v", strokes, time.Duration(stormCycle)*tick)
	}
}

// A job that fails shows the storm beside what went wrong, said once.
func TestFailedJobShowsTheStorm(t *testing.T) {
	h := newHarness(t, func(ctx context.Context, j *Job, c *sessions.Choice) error {
		return errors.New("the destination refused the login")
	})
	h.press("1")
	j := h.m.focus.job
	for j.brief().state != Failed {
		time.Sleep(5 * time.Millisecond)
	}
	v := ansi.Strip(h.view())
	if strings.Count(v, "the destination refused the login") != 1 { // at the foot, not also above it
		t.Errorf("said %d times:\n%s", strings.Count(v, "the destination refused the login"), v)
	}
	if !strings.Contains(v, "▄") {
		t.Errorf("no mark:\n%s", v)
	}
}

// ctrl+k lists what can be done; typing finds it, Enter does it, and ? in
// an answer is only a letter.
func TestCommands(t *testing.T) {
	got := make(chan string, 1)
	h := newHarness(t, func(ctx context.Context, j *Job, c *sessions.Choice) error {
		got <- j.Ask("Which servers?", "")
		return nil
	})
	h.m.Update(tea.KeyMsg{Type: tea.KeyCtrlK})
	if h.m.palette == nil || !strings.Contains(ansi.Strip(h.view()), "Show hosts in full") {
		t.Fatal("no commands")
	}
	h.press("hosts", "enter")
	if h.m.palette != nil || !h.m.showAddr {
		t.Error("show hosts did not run")
	}
	h.press("?", "esc")
	if h.m.palette != nil {
		t.Error("esc did not close the list")
	}
	h.press("3")
	h.waitPrompt(h.m.focus.job)
	h.press("?", "x", "enter")
	if s := <-got; s != "?x" {
		t.Errorf("typed %q", s)
	}
}

func TestSmallWindowSaysSo(t *testing.T) {
	h := newHarness(t, func(context.Context, *Job, *sessions.Choice) error { return nil })
	h.m.Update(tea.WindowSizeMsg{Width: 30, Height: 8})
	if v := h.view(); !strings.Contains(v, "Make the window larger") || len(strings.Split(v, "\n")) != 8 {
		t.Errorf("%q", v)
	}
}

// In a narrow window the keys give way one at a time, so how to quit is
// still said while a job runs.
func TestNarrowWindowStillSaysHowToQuit(t *testing.T) {
	h := newHarness(t, func(ctx context.Context, j *Job, c *sessions.Choice) error {
		live := j.Start("Copying", "0.8 GB of 9.0 GB")
		<-ctx.Done()
		live.Done(0, "")
		return ctx.Err()
	})
	h.press("1")
	for h.m.focus.job.brief().state != Running {
		time.Sleep(5 * time.Millisecond)
	}
	for _, w := range []int{40, 46, 60, 80} {
		h.m.Update(tea.WindowSizeMsg{Width: w, Height: 16})
		ls := strings.Split(ansi.Strip(h.view()), "\n")
		if last := ls[len(ls)-1]; !strings.Contains(last, "q quit") || lipgloss.Width(last) > w {
			t.Errorf("at %d: %q", w, last)
		}
	}
	if got := fitKeys([]string{"↑↓", "move", "⏎", "pick", "ctrl+o", "all steps", "esc", "home", "ctrl+k", "more"}, 24); got != keyHint("↑↓", "move", "⏎", "pick") {
		t.Errorf("%q", ansi.Strip(got))
	}
}

// A path longer than a line is cut after a slash, and fills the line it
// starts on.
func TestLongPathBreaksAtASlash(t *testing.T) {
	got := wrap(`Report: C:\Users\ada\AppData\Local\Temp\show\move2\komolos-aws-lagos.md`, 40)
	want := []string{`Report: C:\Users\ada\AppData\Local\Temp\`, `show\move2\komolos-aws-lagos.md`}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("%q", got)
	}
	if got := wrap("postgresql://app@db1:5432/shop is there", 20); got[0] != "postgresql://" || got[1] != "app@db1:5432/shop is" {
		t.Errorf("%q", got)
	}
	if got := wrap(strings.Repeat("x", 25), 10); len(got) != 3 || got[0] != strings.Repeat("x", 10) {
		t.Errorf("%q", got)
	}
}
