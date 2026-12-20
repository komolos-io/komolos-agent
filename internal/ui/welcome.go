package ui

import (
	"fmt"
	"os"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// The welcome scene: a source anywhere, a line of packets, an onshore rack.
// The packet line (row pathRow) is the part that moves.
var (
	sceneLeft = []string{
		"     .--~~--.     ",
		"  .-(        )-.  ",
		" (   anywhere   ) ",
		"  `-.________.-'  ",
		"                  ",
		"                  ",
	}
	sceneRight = []string{
		"┌──────────┐",
		"│ ▪▪ ▪▪ ▪▪ │",
		"│ ▪▪ ▪▪ ▪▪ │",
		"│ ▪▪ ▪▪ ▪▪ │",
		"└──────────┘",
		"  onshore",
	}
)

const (
	pathRow      = 2
	pathRowConst = pathRow
	pathDots     = 8
	sceneMinW    = 52
)

// path draws the packet line with the packet at position p; p < 0 draws the
// finished line.
func (u *UI) path(p int) string {
	var b strings.Builder
	b.WriteString("  ")
	for i := 0; i < pathDots; i++ {
		switch {
		case p < 0:
			b.WriteString(u.paint(aqua, "━━"))
			continue
		case i == p:
			b.WriteString(u.paint(aqua+bold, "●"))
		case i == p-1:
			b.WriteString(u.paint(teal, "•"))
		default:
			b.WriteString(u.paint(dim, "∙"))
		}
		b.WriteString(" ")
	}
	if p < 0 {
		b.WriteString(u.paint(aqua, "▶ "))
	} else {
		b.WriteString(u.paint(dim, "▸ "))
	}
	return b.String()
}

func (u *UI) sceneRow(i, p int) string {
	mid := strings.Repeat(" ", 2+2*pathDots+2)
	if i == pathRow {
		mid = u.path(p)
	}
	right := u.paint(teal, sceneRight[i])
	if i == len(sceneRight)-1 {
		right = u.paint(dim, sceneRight[i])
	}
	return "  " + u.paint(gradient[min(i, len(gradient)-1)], sceneLeft[i]) + mid + right
}

// Intro is the welcome screen of komolos-agent init: the logo, the scene and
// a live line while the first read runs. On a terminal the packets travel
// from the source to the rack until Done; elsewhere it prints nothing.
type Intro struct {
	u       *UI
	animate bool
	up      int // lines from the live line up to the packet line
	quit    chan struct{}
	done    chan struct{}
	once    sync.Once
	status  string
}

// Welcome draws the welcome screen and starts its animation. Call Done when
// the work it covers has finished.
func (u *UI) Welcome(version, status string) *Intro {
	in := &Intro{u: u, quit: make(chan struct{}), done: make(chan struct{}), status: status}
	if !u.live || os.Getenv("KOMOLOS_NO_BANNER") != "" {
		close(in.done)
		return in
	}
	logoShown.Store(true)
	versionShown.Store(true)
	wide := u.width == 0 || u.width >= sceneMinW
	in.animate = wide && os.Getenv("CI") == ""
	u.println("")
	if wide {
		for i, line := range strings.Split(banner, "\n") {
			u.println("  " + u.paint(gradient[i%len(gradient)]+bold, line))
			if in.animate {
				time.Sleep(35 * time.Millisecond)
			}
		}
		u.println("")
		for i := range sceneLeft {
			u.println(u.sceneRow(i, 0))
		}
	}
	tag := "Welcome to Komolos. Let's bring your systems home."
	gap := max(Width-utf8.RuneCountInString(tag)-utf8.RuneCountInString(version), 2)
	u.println("")
	u.println("  " + u.paint(bold, tag) + strings.Repeat(" ", gap) + u.paint(dim, version))
	u.println("")
	// From the live line: the blank, the tagline, the blank, then the scene
	// rows below the packet line.
	in.up = 3 + len(sceneLeft) - pathRow
	go in.loop()
	return in
}

func (in *Intro) loop() {
	defer close(in.done)
	t := time.NewTicker(90 * time.Millisecond)
	defer t.Stop()
	u := in.u
	for i := 0; ; i++ {
		select {
		case <-in.quit:
			return
		case <-t.C:
		}
		u.mu.Lock()
		line := clearL + "  " + u.paint(aqua, spinner[i%len(spinner)]) + "  " + u.paint(dim, in.status)
		if in.animate {
			// Save the cursor, redraw the packet line, come back.
			line += "\x1b7" + fmt.Sprintf(esc+"%dA", in.up) + clearL + u.sceneRow(pathRow, i%(pathDots+2)) + "\x1b8"
		}
		fmt.Fprint(u.w, line)
		u.mu.Unlock()
	}
}

// Done stops the animation, draws the finished packet line and replaces the
// live line with a row.
func (in *Intro) Done(mark Mark, label, value string) {
	in.once.Do(func() {
		if !in.u.live || os.Getenv("KOMOLOS_NO_BANNER") != "" {
			return
		}
		close(in.quit)
		<-in.done
		u := in.u
		u.mu.Lock()
		out := clearL
		if in.animate {
			out += "\x1b7" + fmt.Sprintf(esc+"%dA", in.up) + clearL + u.sceneRow(pathRow, -1) + "\x1b8"
		}
		fmt.Fprint(u.w, out)
		u.mu.Unlock()
		u.Row(mark, label, value)
	})
}
