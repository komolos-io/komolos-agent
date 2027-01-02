package tui

import (
	"strings"
	"unicode"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

// paletteView is the list of what can be done from here, found by typing a
// few letters of it: ctrl+k, or ? when no answer is being typed. Each line
// also gives its key, so it is where the keys are written down.
type paletteView struct {
	query  []rune
	cursor int
}

type command struct {
	label, key string
	run        func() tea.Cmd
}

func (m *Model) commands() []command {
	var out []command
	home := "Choose source"
	if m.est != nil {
		home = "Estate"
	}
	if m.focus != (focus{}) || m.est != nil && m.est.manual {
		out = append(out, command{home, "esc", func() tea.Cmd {
			m.focus, m.scroll = focus{}, 0
			if m.est != nil {
				m.est.manual = false
			}
			return nil
		}})
	}
	if m.est != nil && !m.est.manual {
		key := func(k string) func() tea.Cmd {
			return func() tea.Cmd {
				m.focus, m.scroll = focus{}, 0
				cmd, _ := m.estateKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(k)})
				return cmd
			}
		}
		out = append(out,
			command{"Connect to the database under the cursor", "c", key("c")},
			command{"Read every place again", "r", key("r")},
			command{"Sort the databases another way", "s", key("s")},
			command{"Filter the databases", "/", key("/")},
			command{"Start a move of the database under the cursor", "m", key("m")},
			command{"Start a move by hand: pick the source yourself", "", func() tea.Cmd {
				m.focus, m.est.manual = focus{}, true
				return nil
			}},
			command{"Show every key", "?", key("?")})
	}
	for _, j := range m.jobs {
		if (j.Kind != KindFlow && j.Kind != KindSignIn) || m.focus.job == j {
			continue
		}
		s := j.brief()
		label := "Open " + m.addr(s.title)
		if s.state == Waiting {
			label += " (needs you)"
		}
		out = append(out, command{label, "tab", func() tea.Cmd { m.show(j); return nil }})
	}
	homeKey := func(key string) func() tea.Cmd {
		return func() tea.Cmd { m.focus, m.scroll = focus{}, 0; return m.homeKey(key) }
	}
	if m.report != nil && (m.est == nil || m.est.manual) {
		logins := "Show every login"
		if m.showLogins {
			logins = "Hide the logins"
		}
		out = append(out,
			command{logins, "l", homeKey("l")},
			command{"Check each login with its provider", "c", homeKey("c")},
			command{"Read the logins again", "r", homeKey("r")})
	}
	steps, hosts := "Show every step", "Show hosts in full"
	if m.showAll {
		steps = "Fold finished steps"
	}
	if m.showAddr {
		hosts = "Shorten hosts"
	}
	press := func(t tea.KeyType) func() tea.Cmd { return func() tea.Cmd { return m.key(tea.KeyMsg{Type: t}) } }
	return append(out,
		command{steps, "ctrl+o", press(tea.KeyCtrlO)},
		command{hosts, "ctrl+r", press(tea.KeyCtrlR)},
		command{"Quit", "q", press(tea.KeyCtrlC)})
}

// found are the commands with every word typed somewhere in their name.
func (m *Model) found() []command {
	words := strings.Fields(strings.ToLower(string(m.palette.query)))
	var out []command
	for _, c := range m.commands() {
		name := strings.ToLower(c.label + " " + c.key)
		ok := true
		for _, w := range words {
			ok = ok && strings.Contains(name, w)
		}
		if ok {
			out = append(out, c)
		}
	}
	return out
}

func (m *Model) paletteKey(k tea.KeyMsg) tea.Cmd {
	p := m.palette
	list := m.found()
	switch s := k.String(); s {
	case "esc", "ctrl+k":
		m.palette = nil
	case "ctrl+c":
		m.palette = nil
		return m.key(k)
	case "up", "ctrl+p":
		if len(list) > 0 {
			p.cursor = (p.cursor - 1 + len(list)) % len(list)
		}
	case "down", "ctrl+n", "tab":
		if len(list) > 0 {
			p.cursor = (p.cursor + 1) % len(list)
		}
	case "enter":
		m.palette = nil
		if p.cursor < len(list) {
			return list[p.cursor].run()
		}
	case "backspace":
		if len(p.query) > 0 {
			p.query, p.cursor = p.query[:len(p.query)-1], 0
		}
	default:
		if k.Type == tea.KeyRunes || k.Type == tea.KeySpace {
			for _, r := range k.Runes {
				if !unicode.IsControl(r) {
					p.query = append(p.query, r)
				}
			}
			if k.Type == tea.KeySpace {
				p.query = append(p.query, ' ')
			}
			p.cursor = 0
		}
	}
	return nil
}

// paletteBox is the list, boxed, at most h lines.
func (m *Model) paletteBox(w, h int) []string {
	inner := min(w-8, 60)
	list := m.found()
	p := m.palette
	p.cursor = min(p.cursor, max(len(list)-1, 0))
	query := sStrong.Render("❯ ") + string(p.query) + lipgloss.NewStyle().Reverse(true).Render(" ")
	if len(p.query) == 0 {
		query = sStrong.Render("❯ ") + lipgloss.NewStyle().Reverse(true).Render(" ") + sFaint.Render("Type to find a command")
	}
	c := []string{query, ""}
	room := max(h-6, 3)
	from := min(max(p.cursor-room+1, 0), max(len(list)-room, 0))
	for i := from; i < min(len(list), from+room); i++ {
		cur, label := "  ", sDim.Render(list[i].label)
		if i == p.cursor {
			cur, label = sStrong.Render("❯ "), sTitle.Render(list[i].label)
		}
		c = append(c, spread(cur+label, sFaint.Render(list[i].key), inner))
	}
	if len(list) == 0 {
		c = append(c, sFaint.Render("  Nothing by that name."))
	}
	box := lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(cAccent).Padding(0, 1).Width(inner + 2)
	return strings.Split(box.Render(strings.Join(c, "\n")), "\n")
}
