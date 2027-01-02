package tui

import (
	"strconv"
	"strings"
	"unicode"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/komolos-io/komolos-agent/internal/estate"
)

// The connection form: every field the database's own numbers need, at
// once, filled in from what the scan found. Tab or the arrows move between
// fields, left and right change a choice, Enter connects. The password is
// typed here only when there is no other way, is shown as dots, and is
// dropped once the session has signed in.

type field struct {
	key, label string
	text       []rune
	pos        int
	choices    []string
	choice     int
	secret     bool
	// typed is the choice, in a field with choices, that takes text.
	typed int
	hint  string
	off   bool
}

func (f *field) value() string { return string(f.text) }

func (f *field) typing() bool { return len(f.choices) == 0 || f.choice == f.typed }

type connForm struct {
	id, name, path string
	engine         string
	fields         []*field
	at             int
	err            string
	// forward is the port-forward choice's place among the ways in.
	forward bool
}

func textField(key, label, v string) *field {
	return &field{key: key, label: label, text: []rune(v), pos: len([]rune(v)), typed: -1}
}

// openForm fills the form from what the scan found.
func (m *Model) openForm(d estate.Database) {
	f := &connForm{id: d.ID, name: d.Name, path: strings.Join(d.Place.Path(), " › "), engine: d.Engine}
	way := &field{key: "way", label: "Way in", typed: -1}
	if d.Route.Forward != "" {
		way.choices = append(way.choices, "kubectl port-forward "+d.Route.Forward)
		f.forward = true
	}
	if d.Route.Host != "" && d.Place.Kind != estate.Kubernetes {
		way.choices = append(way.choices, "direct, to the host below")
	}
	if len(way.choices) == 0 {
		way.choices = []string{"direct"}
	}
	host := textField("host", "Host", d.Route.Host)
	port := d.Route.Port
	if port == 0 {
		port = 5432
	}
	user, db := d.Login.User, d.Login.Database
	pass := &field{key: "password", label: "Password", secret: true, typed: 0, choices: []string{"type it"}}
	if d.Login.Secret != nil {
		pass.choices = append(pass.choices, "read from "+d.Login.PasswordIn)
		pass.choice = 1
	}
	if s, ok := estate.SavedLogin(m.est.env, d.Route.Host, port, user, db); ok && s.HasPassword() {
		pass.choices = append(pass.choices, "saved on this machine ("+s.From+")")
		pass.choice = len(pass.choices) - 1
		if user == "" {
			user = s.User
		}
		if db == "" {
			db = s.Database
		}
	}
	tls := &field{key: "tls", label: "TLS", choices: []string{"prefer", "require", "verify-full", "disable"}, typed: -1}
	if strings.Contains(d.Login.TLS, "RDS") {
		tls.choice = 1
	}
	f.fields = []*field{way, host, textField("port", "Port", strconv.Itoa(port)),
		textField("database", "Database", db), textField("user", "User", user), pass, tls}
	f.sync()
	// Start where something is missing.
	f.at = 0
	for i, x := range f.fields {
		if !x.off && x.typing() && len(x.text) == 0 && x.key != "host" {
			f.at = i
			break
		}
	}
	m.est.form = f
}

func (f *connForm) get(key string) *field {
	for _, x := range f.fields {
		if x.key == key {
			return x
		}
	}
	return &field{}
}

// sync turns the host off while port-forward opens the way.
func (f *connForm) sync() {
	fw := f.forward && f.get("way").choice == 0
	h := f.get("host")
	h.off = fw
	h.hint = ""
	if fw {
		h.hint = "127.0.0.1, opened by port-forward"
	}
}

func (m *Model) formKey(k tea.KeyMsg) tea.Cmd {
	f := m.est.form
	x := f.fields[f.at]
	next := func(n int) {
		for i := 0; i < len(f.fields); i++ {
			f.at = (f.at + n + len(f.fields)) % len(f.fields)
			if !f.fields[f.at].off {
				return
			}
		}
	}
	f.err = ""
	switch s := k.String(); s {
	case "esc":
		m.est.form = nil
	case "tab", "down":
		next(1)
	case "shift+tab", "up":
		next(-1)
	case "left", "right":
		if len(x.choices) > 1 {
			d := 1
			if s == "left" {
				d = -1
			}
			x.choice = (x.choice + d + len(x.choices)) % len(x.choices)
			f.sync()
		} else if x.typing() {
			if s == "left" {
				x.pos = max(x.pos-1, 0)
			} else {
				x.pos = min(x.pos+1, len(x.text))
			}
		}
	case "backspace":
		if x.typing() && x.pos > 0 {
			x.text = append(x.text[:x.pos-1], x.text[x.pos:]...)
			x.pos--
		}
	case "ctrl+u":
		if x.typing() {
			x.text, x.pos = nil, 0
		}
	case "enter":
		return m.submitForm()
	default:
		if x.typing() && !x.off && (k.Type == tea.KeyRunes || k.Type == tea.KeySpace) {
			rs := k.Runes
			if k.Type == tea.KeySpace {
				rs = []rune{' '}
			}
			for _, r := range rs {
				if unicode.IsControl(r) {
					continue
				}
				x.text = append(x.text[:x.pos], append([]rune{r}, x.text[x.pos:]...)...)
				x.pos++
			}
		}
	}
	return nil
}

func (m *Model) submitForm() tea.Cmd {
	f := m.est.form
	port, err := strconv.Atoi(strings.TrimSpace(f.get("port").value()))
	if err != nil || port < 1 || port > 65535 {
		f.err = "The port is a number from 1 to 65535."
		return nil
	}
	user := strings.TrimSpace(f.get("user").value())
	if user == "" {
		f.err = "A user is needed."
		return nil
	}
	fw := f.forward && f.get("way").choice == 0
	host := strings.TrimSpace(f.get("host").value())
	if !fw && host == "" {
		f.err = "A host is needed."
		return nil
	}
	p := f.get("password")
	form := estate.Form{Host: host, Port: port, User: user, Database: strings.TrimSpace(f.get("database").value()),
		SSLMode: f.get("tls").choices[f.get("tls").choice], Forward: fw}
	switch c := p.choices[p.choice]; {
	case p.choice == 0:
		form.Password = p.value()
	case strings.HasPrefix(c, "read from"):
		form.UseSecret = true
	default:
		form.UseSaved = true
	}
	if form.Database == "" {
		form.Database = user
	}
	// The typed password goes to the connection and nowhere else.
	p.text, p.pos = nil, 0
	m.est.env.Connect(m.ctx, m.est.es, f.id, form)
	m.est.form, m.est.tab = nil, 3
	return nil
}

// formBox is the form, boxed.
func (m *Model) formBox(w int) []string {
	f := m.est.form
	inner := min(max(w-8, 40), 72)
	title := sTitle.Render("Connect to "+f.name) + "  " + sFaint.Render(f.path)
	c := []string{fit(title, inner), ""}
	lw := 10
	for i, x := range f.fields {
		cur := "  "
		label := sDim.Render(padR(x.label, lw))
		if i == f.at {
			cur, label = sStrong.Render("❯ "), sStrong.Render(padR(x.label, lw))
		}
		var val string
		switch {
		case x.off:
			val = sFaint.Render(x.hint)
		case len(x.choices) > 0 && !x.typing():
			val = choiceText(x, i == f.at)
		default:
			text := string(x.text)
			if x.secret {
				text = strings.Repeat("•", len(x.text))
			}
			if i == f.at {
				rs := []rune(text)
				caret := lipgloss.NewStyle().Reverse(true)
				if x.pos < len(rs) {
					text = string(rs[:x.pos]) + caret.Render(string(rs[x.pos])) + string(rs[x.pos+1:])
				} else {
					text += caret.Render(" ")
				}
			}
			val = sTitle.Render(text)
			if len(x.choices) > 1 {
				val += "  " + sFaint.Render("←→ other ways")
			} else if len(x.text) == 0 && i != f.at {
				val = sFaint.Render("empty")
			}
		}
		c = append(c, fit(cur+label+val, inner))
	}
	c = append(c, "")
	note := "A read-only session. Nothing is written, and nothing is sent to Komolos."
	if f.engine != "postgresql" {
		note = estate.EngineName(f.engine) + ": this version reads live numbers from PostgreSQL only."
	}
	for _, l := range wrap(note, inner) {
		c = append(c, sFaint.Render(l))
	}
	if f.err != "" {
		c = append(c, "", sRed.Bold(true).Render("✗ ")+sRed.Render(f.err))
	}
	box := lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(cAccent).Padding(0, 1).Width(inner + 2)
	return strings.Split(box.Render(strings.Join(c, "\n")), "\n")
}

func choiceText(x *field, focused bool) string {
	v := x.choices[x.choice]
	if len(x.choices) == 1 {
		return sTitle.Render(v)
	}
	if focused {
		return sStrong.Render("‹ ") + sTitle.Render(v) + sStrong.Render(" ›")
	}
	return sTitle.Render(v) + sFaint.Render("  ·  "+strconv.Itoa(len(x.choices)-1)+" more")
}
