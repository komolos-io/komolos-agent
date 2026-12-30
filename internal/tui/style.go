package tui

import (
	"strings"

	"github.com/charmbracelet/lipgloss"

	"github.com/komolos-io/komolos-agent/internal/ui"
)

// The Komolos palette: deep teal to aqua, green for done, amber for "needs
// you", coral for failures. The same colours as line mode. Orange-red
// (cFinal) is kept for the point of no return, such as the cutover
// question, and is used for nothing else.
var (
	cTeal   = lipgloss.Color("37")
	cAqua   = lipgloss.Color("44")
	cDeep   = lipgloss.Color("23")
	cGreen  = lipgloss.Color("42")
	cAmber  = lipgloss.Color("214")
	cRed    = lipgloss.Color("203")
	cDim    = lipgloss.Color("250")
	cFaint  = lipgloss.Color("242")
	cFinal  = lipgloss.Color("202")
	cBright = lipgloss.Color("255")

	gradient = []lipgloss.Color{"23", "30", "37", "44", "51", "44", "37", "30"}

	sDim     = lipgloss.NewStyle().Foreground(cDim)
	sFaint   = lipgloss.NewStyle().Foreground(cFaint)
	sBold    = lipgloss.NewStyle().Bold(true)
	sTitle   = lipgloss.NewStyle().Bold(true).Foreground(cBright)
	sTeal    = lipgloss.NewStyle().Foreground(cTeal)
	sSection = lipgloss.NewStyle().Foreground(cTeal).Bold(true)
	sAqua    = lipgloss.NewStyle().Foreground(cAqua)
	sKey     = lipgloss.NewStyle().Foreground(cAqua).Bold(true)
	sGreen   = lipgloss.NewStyle().Foreground(cGreen)
	sAmber   = lipgloss.NewStyle().Foreground(cAmber)
	sRed     = lipgloss.NewStyle().Foreground(cRed)
	sCursor  = lipgloss.NewStyle().Foreground(cAqua).Bold(true)
	sBar     = lipgloss.NewStyle().Foreground(cTeal)
	sFinal   = lipgloss.NewStyle().Foreground(cFinal).Bold(true)
)

var spinner = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

func mark(m ui.Mark) string {
	switch m {
	case ui.OK:
		return sGreen.Bold(true).Render("✓")
	case ui.Warn:
		return sAmber.Bold(true).Render("!")
	case ui.Fail:
		return sRed.Bold(true).Render("✗")
	}
	return sDim.Render("·")
}

func valueStyle(m ui.Mark) lipgloss.Style {
	switch m {
	case ui.Warn:
		return sAmber
	case ui.Fail:
		return sRed
	case ui.Item:
		return lipgloss.NewStyle()
	}
	return sDim
}

// shimmer paints s with the palette moving along it, frame by frame.
func shimmer(s string, frame int) string {
	var b strings.Builder
	i := 0
	for _, r := range s {
		b.WriteString(lipgloss.NewStyle().Foreground(shade(i, frame)).Bold(true).Render(string(r)))
		i++
	}
	return b.String()
}

// shade is the palette colour of letter i at a frame. frame grows for as long
// as the screen is open, so it is reduced first: Go's % keeps the sign, and a
// negative index stops the program.
func shade(i, frame int) lipgloss.Color {
	n := len(gradient)
	return gradient[(i+n-frame%n)%n]
}

// Short status words shown beside a running job's spinner. They change
// every few seconds, so a long read never looks stuck.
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
	return p[(frame/30)%len(p)]
}
