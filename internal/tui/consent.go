package tui

import (
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

// Consent is the question asked before Komolos is used for the first time,
// and again when the terms change. Nothing is read or run until it is
// answered with yes.
type Consent struct {
	Title    string
	Points   []string // what it comes down to, a line each
	Question string
	Terms    string // the whole texts, to read here
	Privacy  string
	// Accept records the yes. Declined is told of a no.
	Accept   func() error
	Declined error
}

type consentView struct {
	c   *Consent
	yes bool   // where the cursor is; it starts on No
	doc string // the text being read, or ""
	top int
	err string
}

func (m *Model) consentKey(s string) tea.Cmd {
	v := m.consent
	if s == "ctrl+c" {
		m.err = v.c.Declined
		return m.quit()
	}
	if v.doc != "" {
		step := max(m.h-8, 1)
		switch s {
		case "esc", "q", "enter":
			v.doc, v.top = "", 0
		case "down", "j":
			v.top++
		case "up", "k":
			v.top--
		case "pgdown", " ":
			v.top += step
		case "pgup":
			v.top -= step
		}
		v.top = max(v.top, 0)
		return nil
	}
	switch s {
	case "left", "right", "up", "down", "tab", "shift+tab", "h", "j", "k", "l":
		v.yes = !v.yes
	case "t":
		v.doc = v.c.Terms
	case "p":
		v.doc = v.c.Privacy
	case "y":
		return m.accept()
	case "n", "q", "esc":
		m.err = v.c.Declined
		return m.quit()
	case "enter":
		if v.yes {
			return m.accept()
		}
		m.err = v.c.Declined
		return m.quit()
	}
	return nil
}

func (m *Model) accept() tea.Cmd {
	v := m.consent
	if err := v.c.Accept(); err != nil {
		v.err = "Your answer could not be saved, so it will be asked again next time: " + firstLine(err.Error())
		m.setFlash(v.err)
	}
	m.consent = nil
	m.startDiscover(false)
	return nil
}

// popup is the question in the middle of the screen, or the text being read.
func (m *Model) popup(w, h int) []string {
	v := m.consent
	inner := min(w-8, 72)
	if v.doc != "" {
		return m.reader(w, h)
	}
	c := []string{sStrong.Render("◆ ") + sTitle.Render(v.c.Title), ""}
	for _, p := range v.c.Points {
		for i, l := range wrap(p, inner-2) {
			dot := "  "
			if i == 0 {
				dot = sAccent.Render("• ")
			}
			c = append(c, dot+l)
		}
	}
	c = append(c, "")
	for _, l := range wrap(v.c.Question, inner) {
		c = append(c, sBold.Render(l))
	}
	button := func(on bool, s string) string {
		if on {
			return sStrong.Render("❯ " + s)
		}
		return sDim.Render("  " + s)
	}
	c = append(c, "", button(!v.yes, "No, quit")+"     "+button(v.yes, "Yes, I accept"), "",
		keyHint("t", "read the terms", "p", "read the privacy notice"))
	box := strings.Split(lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(cAccent).
		Padding(1, 2).Width(inner+4).Render(strings.Join(c, "\n")), "\n")
	if len(box) > h { // a short window: no padding
		box = strings.Split(lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(cAccent).
			Padding(0, 2).Width(inner+4).Render(strings.Join(c, "\n")), "\n")
	}
	pad := strings.Repeat(" ", max((w-inner-6)/2, 0))
	out := make([]string, max((h-len(box))/2, 0))
	for _, l := range box {
		out = append(out, pad+l)
	}
	return out
}

func (m *Model) reader(w, h int) []string {
	v := m.consent
	tw := min(w-4, 80)
	var ls []string
	for _, para := range strings.Split(strings.ReplaceAll(v.doc, "\r\n", "\n"), "\n\n") {
		para = strings.TrimSpace(para)
		switch {
		case strings.HasPrefix(para, "#"):
			ls = append(ls, sTitle.Render(strings.TrimLeft(para, "# ")), "")
		case strings.HasPrefix(para, "- "):
			for _, item := range strings.Split(para, "\n- ") {
				for i, l := range wrap(strings.TrimPrefix(item, "- "), tw-2) {
					dot := "  "
					if i == 0 {
						dot = sAccent.Render("• ")
					}
					ls = append(ls, dot+l)
				}
			}
			ls = append(ls, "")
		default:
			ls = append(append(ls, wrap(para, tw)...), "")
		}
	}
	room := max(h-1, 1)
	v.top = min(v.top, max(len(ls)-room, 0))
	out := []string{""}
	for _, l := range ls[v.top:min(v.top+room, len(ls))] {
		out = append(out, "  "+l)
	}
	return out
}
