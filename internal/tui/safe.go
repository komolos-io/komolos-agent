package tui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	xterm "github.com/charmbracelet/x/term"
)

// A move runs for hours, so a fault in the drawing must never end it. The
// jobs do the work and hold their own state; the screen only reads them.
// A fault while drawing or handling a key is caught, noted in a file, and the
// screen goes on without animation. If the terminal program itself stops, it
// is started again on the same model, with every job, answer and half-typed
// line as it was.

// undoWait is how long quitting waits for a move to put the source back. The
// undo itself gives up after a minute.
var undoWait = 90 * time.Second

// ErrNotUndone is returned when a move was still putting things back when the
// wait ended.
var ErrNotUndone = errors.New("a move was still being undone when the wait ended: komolos.yaml says what may be left on the source, with its undo")

// wakeMsg says there is something in the mailbox, or a job changed.
type wakeMsg struct{}

// mailbox carries what jobs send to the screen, in the order it was sent.
// Messages wait here, not in the terminal program, so none is lost or
// overtaken when the program is busy or is started again.
type mailbox struct {
	mu      sync.Mutex
	q       []tea.Msg
	pending bool
	send    func(tea.Msg)
}

func (b *mailbox) connect(send func(tea.Msg)) {
	b.mu.Lock()
	b.send, b.pending = send, false
	waiting := len(b.q) > 0
	b.mu.Unlock()
	if waiting {
		b.wake()
	}
}

func (b *mailbox) post(msg tea.Msg) {
	b.mu.Lock()
	b.q = append(b.q, msg)
	b.mu.Unlock()
	b.wake()
}

// wake asks for a redraw. Many changes before the next one are one wake.
func (b *mailbox) wake() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.pending || b.send == nil {
		return
	}
	b.pending = true
	go b.send(wakeMsg{})
}

func (b *mailbox) take() []tea.Msg {
	b.mu.Lock()
	defer b.mu.Unlock()
	q := b.q
	b.q, b.pending = nil, false
	return q
}

// Run shows the screen until the engineer quits, then waits for the jobs to
// stop, undo and save.
func Run(ctx context.Context, o Options) error {
	m := New(ctx, o)
	m.size = func() (int, int, error) { return xterm.GetSize(os.Stdout.Fd()) }
	var err error
	for n := 0; ; n++ {
		p := tea.NewProgram(m, tea.WithAltScreen(), tea.WithContext(ctx), tea.WithoutSignalHandler())
		m.SetSend(p.Send)
		_, err = p.Run()
		if !errors.Is(err, tea.ErrProgramPanic) || n == 3 || ctx.Err() != nil {
			break
		}
		m.recovered("terminal", err)
	}
	m.SetSend(func(tea.Msg) {})
	m.cancel()
	if !waitTimeout(&m.flows, 500*time.Millisecond) {
		fmt.Fprintln(os.Stderr, "Stopping. Putting the source back as it was; don't close this window.")
		if !waitTimeout(&m.flows, undoWait) {
			return ErrNotUndone
		}
		fmt.Fprintln(os.Stderr, "Stopped.")
	}
	waitTimeout(&m.wg, time.Second)
	if err != nil && ctx.Err() == nil {
		return err
	}
	return m.err
}

// waitTimeout reports whether wg finished within d.
func waitTimeout(wg *sync.WaitGroup, d time.Duration) bool {
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
		return true
	case <-time.After(d):
		return false
	}
}

// quit tells every job to stop and leaves once the moves have put things
// back. The screen stays on meanwhile and shows them doing it.
func (m *Model) quit() tea.Cmd {
	m.stopping = true
	m.cancel()
	return func() tea.Msg {
		waitTimeout(&m.flows, undoWait)
		return tea.QuitMsg{}
	}
}

// recovered notes a fault that was caught. The first is written to a file.
func (m *Model) recovered(where string, v any) {
	m.still = true
	m.faults++
	if m.faults > 1 {
		return
	}
	m.setFlash("The screen had a fault and recovered. Your moves were not affected.")
	path := filepath.Join(os.TempDir(), fmt.Sprintf("komolos-fault-%d.txt", os.Getpid()))
	text := fmt.Sprintf("komolos-agent %s, %s\n%s\n\n%s", m.o.Version, where, MaskSecrets(fmt.Sprint(v)), debug.Stack())
	if os.WriteFile(path, []byte(text), 0o600) == nil {
		m.setFlash("The screen had a fault and recovered. Your moves were not affected. Details: " + path)
	}
}

// Update handles keys, ticks and what jobs send.
func (m *Model) Update(msg tea.Msg) (model tea.Model, cmd tea.Cmd) {
	defer func() {
		if v := recover(); v != nil {
			m.recovered("update", v)
			model, cmd = m, nil
			if _, ok := msg.(tickMsg); ok {
				// The clock goes on, asking nothing of what just failed.
				cmd = tea.Tick(idleFrames*tick, func(time.Time) tea.Msg { return tickMsg{idleFrames} })
			}
		}
	}()
	return m, m.update(msg)
}

// View draws the screen. A fault is tried again without animation, then
// drawn as plain lines, so there is always something to read and answer.
func (m *Model) View() string {
	for range 2 {
		if s, ok := m.tryDraw(); ok {
			return s
		}
	}
	return m.plainView()
}

func (m *Model) tryDraw() (s string, ok bool) {
	defer func() {
		if v := recover(); v != nil {
			m.recovered("drawing", v)
			s, ok = "", false
		}
	}()
	return m.draw(), true
}

// plainView uses none of the drawing code.
func (m *Model) plainView() string {
	out := []string{"komolos", ""}
	for _, j := range m.jobs {
		if j == nil {
			continue
		}
		s := j.brief()
		at := " "
		if m.focus.job == j {
			at = ">"
		}
		state := map[State]string{Running: "running", Waiting: "needs you", Done: "done", Failed: "failed"}[s.state]
		out = append(out, at+" "+MaskAddresses(s.title)+"  "+state+"  "+MaskAddresses(s.status))
		if p := s.prompt; p != nil && m.focus.job == j {
			out = append(out, "", "  "+MaskAddresses(p.question))
			for i, o := range p.options {
				out = append(out, fmt.Sprintf("  %d  %s", i+1, o.Label))
			}
			if len(p.options) == 0 {
				if in := m.inputs[p]; in != nil {
					out = append(out, "  > "+MaskSecrets(string(in.text)))
				}
				out = append(out, "  "+p.hint)
			}
		}
	}
	return strings.Join(append(out, "", "tab next, ctrl+c quit"), "\n")
}
