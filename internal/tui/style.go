package tui

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"

	"github.com/komolos-io/komolos-agent/internal/ui"
)

// The Komolos palette: one accent, aqua, on the terminal's own background and
// in its own text colour. Green is done, amber needs you, coral failed.
// Orange-red (cFinal) is kept for the point of no return, such as the cutover
// question, and is used for nothing else.
//
// Each colour has a shade for a light and for a dark terminal, and every one
// used for text keeps a contrast of at least 4.5 to 1 on it (WCAG AA); a test
// checks this. The font and its size are the terminal's to set.
var (
	cAccent = lipgloss.AdaptiveColor{Light: "#0B6E6A", Dark: "#4FD6CF"}
	cBright = lipgloss.AdaptiveColor{Light: "#101820", Dark: "#F2F7FA"}
	cDim    = lipgloss.AdaptiveColor{Light: "#3F4B57", Dark: "#B4C0CC"}
	cFaint  = lipgloss.AdaptiveColor{Light: "#5B6875", Dark: "#8E9CAA"}
	cGreen  = lipgloss.AdaptiveColor{Light: "#17703F", Dark: "#63DB94"}
	cAmber  = lipgloss.AdaptiveColor{Light: "#8A5000", Dark: "#F7BE5C"}
	cRed    = lipgloss.AdaptiveColor{Light: "#B3261E", Dark: "#FF8A80"}
	cFinal  = lipgloss.AdaptiveColor{Light: "#B93A0B", Dark: "#FF7847"}
	// cLine is for borders and empty tracks, never for words.
	cLine = lipgloss.AdaptiveColor{Light: "#B8C2CC", Dark: "#3D4955"}

	sDim    = lipgloss.NewStyle().Foreground(cDim)
	sFaint  = lipgloss.NewStyle().Foreground(cFaint)
	sLine   = lipgloss.NewStyle().Foreground(cLine)
	sBold   = lipgloss.NewStyle().Bold(true)
	sTitle  = lipgloss.NewStyle().Bold(true).Foreground(cBright)
	sAccent = lipgloss.NewStyle().Foreground(cAccent)
	sStrong = lipgloss.NewStyle().Foreground(cAccent).Bold(true)
	sGreen  = lipgloss.NewStyle().Foreground(cGreen)
	sAmber  = lipgloss.NewStyle().Foreground(cAmber)
	sRed    = lipgloss.NewStyle().Foreground(cRed)
	sFinal  = lipgloss.NewStyle().Foreground(cFinal).Bold(true)
)

const (
	fadeFrames  = 4  // how long a new line takes to come up
	introFrames = 34 // one pass of light over the wordmark
)

func mark(m ui.Mark) string {
	switch m {
	case ui.OK:
		return sGreen.Bold(true).Render("✓")
	case ui.Warn:
		return sAmber.Bold(true).Render("!")
	case ui.Fail:
		return sRed.Bold(true).Render("✗")
	}
	return sFaint.Render("·")
}

func valueStyle(m ui.Mark) lipgloss.Style {
	switch m {
	case ui.Warn:
		return sAmber
	case ui.Fail:
		return sRed
	}
	return sDim
}

// shade is c on this terminal's background.
func shade(c lipgloss.AdaptiveColor) string {
	if lipgloss.HasDarkBackground() {
		return c.Dark
	}
	return c.Light
}

func rgb(hex string) (r, g, b float64) {
	n, _ := strconv.ParseUint(strings.TrimPrefix(hex, "#"), 16, 32)
	return float64(n >> 16 & 255), float64(n >> 8 & 255), float64(n & 255)
}

// blend is the colour t of the way from a to b, with t held to 0..1.
func blend(a, b lipgloss.AdaptiveColor, t float64) lipgloss.Color {
	t = min(max(t, 0), 1)
	ar, ag, ab := rgb(shade(a))
	br, bg, bb := rgb(shade(b))
	mix := func(x, y float64) int { return int(math.Round(x + (y-x)*t)) }
	return lipgloss.Color(fmt.Sprintf("#%02X%02X%02X", mix(ar, br), mix(ag, bg), mix(ab, bb)))
}

// near is 1 at the centre of a band of light and falls to 0 at its edge.
func near(distance, width float64) float64 {
	if d := math.Abs(distance) / width; d < 1 {
		return (1 + math.Cos(math.Pi*d)) / 2
	}
	return 0
}

// phase is where frame stands in a cycle of n frames: 0 to n-1, however long
// the screen has been open.
func phase(frame, n int) int {
	if n <= 0 {
		return 0
	}
	return ((frame % n) + n) % n
}

// glow passes a band of light along s: the words that are being worked on.
func (m *Model) glow(s string) string {
	if m.still {
		return sStrong.Render(s)
	}
	const width = 6.0
	rs := []rune(s)
	at := float64(phase(m.frame, len(rs)+24)) - width
	var b strings.Builder
	for i, r := range rs {
		c := blend(cAccent, cBright, near(float64(i)-at, width))
		b.WriteString(lipgloss.NewStyle().Foreground(c).Bold(true).Render(string(r)))
	}
	return b.String()
}

// pulse is the Komolos mark, breathing while something runs.
func (m *Model) pulse() string {
	if m.still {
		return sStrong.Render("◆")
	}
	const n = 26
	t := (1 + math.Cos(2*math.Pi*float64(phase(m.frame, n))/n)) / 2
	return lipgloss.NewStyle().Bold(true).Foreground(blend(cLine, cAccent, 0.25+0.75*t)).Render("◆")
}

var spinner = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

func (m *Model) spin() string {
	if m.still {
		return sAccent.Render("•")
	}
	return sAccent.Render(spinner[phase(m.frame, len(spinner))])
}

// wordmark is the logo, lighter to the right, with one pass of light when the
// screen opens.
func (m *Model) wordmark() []string {
	ls := strings.Split(ui.Logo, "\n")
	w := 0
	for _, l := range ls {
		w = max(w, len([]rune(l)))
	}
	var out []string
	for y, l := range ls {
		var b strings.Builder
		for x, r := range []rune(l) {
			c := blend(cAccent, cBright, 0.45*float64(x)/float64(w))
			if !m.still && m.frame < introFrames {
				at := float64(m.frame)/introFrames*float64(w+24) - 12
				if near(float64(x+y)-at, 9) > 0 {
					c = blend(cAccent, cBright, 0.45+near(float64(x+y)-at, 9))
				}
			}
			b.WriteString(lipgloss.NewStyle().Foreground(c).Bold(true).Render(string(r)))
		}
		out = append(out, b.String())
	}
	return out
}

// fade is a line that has just arrived: quiet first, then in its colours.
func (m *Model) fade(ls []string, born int) []string {
	age := m.frame - born
	if m.still || age < 0 || age >= fadeFrames {
		return ls
	}
	st := lipgloss.NewStyle().Foreground(blend(cLine, cDim, float64(age+1)/(fadeFrames+1)))
	out := make([]string, len(ls))
	for i, l := range ls {
		out[i] = st.Render(ansi.Strip(l))
	}
	return out
}

var measured = regexp.MustCompile(`^([\d.]+)(?: (B|KB|MB|GB))? of ([\d.]+)(?: (B|KB|MB|GB))?\b`)

// share reads how far a step is from what it measured: "3.1 GB of 9.0 GB",
// "12 of 40 tables". ok is false when nothing was measured; then no bar is
// drawn, because Komolos does not guess.
func share(status string) (t float64, ok bool) {
	p := measured.FindStringSubmatch(strings.TrimPrefix(status, "rows  ·  "))
	if p == nil {
		return 0, false
	}
	unit := map[string]float64{"": 1, "B": 1, "KB": 1e3, "MB": 1e6, "GB": 1e9}
	a, err1 := strconv.ParseFloat(p[1], 64)
	b, err2 := strconv.ParseFloat(p[3], 64)
	if err1 != nil || err2 != nil || b*unit[p[4]] == 0 {
		return 0, false
	}
	return min(a*unit[p[2]]/(b*unit[p[4]]), 1), true
}

// bar is a measured share, w cells wide.
func bar(t float64, w int) string {
	n := int(t * float64(w))
	return sAccent.Render(strings.Repeat("━", n)) + sLine.Render(strings.Repeat("━", w-n))
}

// Short words shown while a job works and has nothing measured to say yet.
var phrases = map[string][]string{
	KindFlow: {
		"Charting the route", "Reading the manifest", "Weighing the tables", "Tracing the path home",
		"Counting what moves", "Checking the moorings", "Packing the crates", "Sounding the depths",
	},
	KindDiscover: {"Looking around this machine", "Reading CLI logins", "Checking kubeconfig", "Taking stock"},
	KindCheck:    {"Asking each provider", "Knocking politely", "Confirming logins", "Waiting on replies"},
	KindSignIn:   {"Handing over to the provider"},
}

func phrase(kind string, frame int) string {
	p := phrases[kind]
	if len(p) == 0 {
		p = phrases[KindFlow]
	}
	return p[phase(frame/60, len(p))]
}
