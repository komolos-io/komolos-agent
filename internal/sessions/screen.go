package sessions

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/komolos-io/komolos-agent/internal/ui"
)

// Choice is what the engineer picked on the Choose source screen.
type Choice struct {
	// Kind is "session" (a Kubernetes context), "server" (servers over SSH)
	// or "database" (a database the engineer points at).
	Kind    string
	Session Session
	// Address is the database's address, when it was found for the
	// engineer (from the estate) rather than typed.
	Address string
	// Report is what the screen showed when the choice was made, so the
	// next stage can offer the other sessions (a destination cluster).
	Report *Report
}

// Screen is the Choose source stage in the terminal: what can be moved (a
// database, each Kubernetes context, servers), then on l the cloud logins on
// this machine, which cannot be picked. c checks each login, r reads them
// again. Picking an expired context runs its provider's own sign-in, then
// reads the logins again.
type Screen struct {
	UI *ui.UI
	// In is read a line at a time. Pass a *bufio.Reader to share it with
	// the stages that follow.
	In      io.Reader
	Env     Env
	Version string
	// Interactive asks the engineer to pick. When false the screen is
	// printed once.
	Interactive bool
	// CheckFirst runs Check before the first draw.
	CheckFirst bool
	// Initial, when set, is shown first instead of a fresh read.
	Initial  *Report
	Parallel int
	Timeout  time.Duration
	// SignIn hands the terminal to a provider's CLI and waits for it.
	SignIn func(ctx context.Context, argv []string) error

	drawn, logins bool
}

type entry struct {
	kind    string // session, server, database
	session Session
}

// Run draws the screen and, when interactive, returns the engineer's choice
// (nil if they quit).
func (sc *Screen) Run(ctx context.Context) (*Choice, error) {
	r := sc.Initial
	if r == nil {
		r = sc.read(ctx, sc.CheckFirst)
	}
	in, ok := sc.In.(*bufio.Reader)
	if !ok {
		in = bufio.NewReader(sc.In)
	}
	for {
		entries := sc.draw(r)
		if !sc.Interactive {
			return nil, nil
		}
		sc.UI.Ask("Choose a source", "number, l for logins, q to quit")
		line, err := in.ReadString('\n')
		answer := strings.ToLower(strings.TrimSpace(line))
		if err != nil && answer == "" {
			sc.UI.Blank()
			return nil, nil
		}
		switch answer {
		case "q", "quit", "exit":
			return nil, nil
		case "l", "logins":
			sc.logins = !sc.logins
			continue
		case "c", "check":
			r = sc.read(ctx, true)
			continue
		case "r", "":
			r = sc.read(ctx, r.Checked)
			continue
		}
		n, convErr := strconv.Atoi(answer)
		if convErr != nil || n < 1 || n > len(entries) {
			sc.UI.Note(ui.Warn, fmt.Sprintf("Type a number from 1 to %d, or q.", len(entries)))
			continue
		}
		e := entries[n-1]
		switch {
		case e.kind != "session":
			return sc.chosen(&Choice{Kind: e.kind, Report: r}), nil
		case e.session.Status.Usable():
			return sc.chosen(&Choice{Kind: "session", Session: e.session, Report: r}), nil
		case e.session.Status == Unreachable:
			sc.UI.Note(ui.Warn, "The check could not reach "+e.session.Name+". Check your network or VPN, then press c.")
			continue
		}
		if len(e.session.SignIn) == 0 {
			sc.UI.Note(ui.Warn, "Sign in to "+e.session.Name+" with its own CLI, then press r to read again.")
			continue
		}
		if sc.signIn(ctx, in, e.session.SignIn) {
			r = sc.read(ctx, r.Checked)
		}
	}
}

// Pickable reports whether a session can be picked as a source in this
// build: Kubernetes contexts can, cloud accounts not yet.
func Pickable(s Session) bool { return s.Provider == Kubernetes }

// read detects sessions and, when asked, checks them.
func (sc *Screen) read(ctx context.Context, check bool) *Report {
	r := Detect(ctx, sc.Env)
	if check {
		var l *ui.Live
		if sc.Interactive {
			l = sc.UI.Start("Checking", fmt.Sprintf("%d sessions with their providers", len(r.Sessions)))
		}
		Check(ctx, sc.Env, r, sc.Parallel, sc.Timeout)
		if l != nil {
			l.Clear()
		}
	}
	return r
}

func (sc *Screen) signIn(ctx context.Context, in *bufio.Reader, argv []string) bool {
	u := sc.UI
	u.Blank()
	u.Text("This opens the provider's own sign-in. komolos does not see what you type:")
	u.Line("", strings.Join(argv, " "))
	u.Prompt("Run it now?")
	line, _ := in.ReadString('\n')
	if strings.ToLower(strings.TrimSpace(line)) != "yes" {
		u.Text("Not run.")
		return false
	}
	u.Blank()
	if err := sc.SignIn(ctx, argv); err != nil {
		u.Note(ui.Fail, "Sign-in did not finish: "+firstLine(err.Error()))
		return false
	}
	u.Note(ui.OK, "Signed in. Reading logins again.")
	return true
}

// draw prints the screen and returns its entries in number order: what can
// be moved, then, when asked for or when nobody is there to ask, the logins.
func (sc *Screen) draw(r *Report) []entry {
	u := sc.UI
	if !sc.drawn {
		u.Banner("Choose source", sc.Version)
		sc.drawn = true
	} else {
		u.Blank()
	}
	provW, width := 0, utf8.RuneCountInString("A database")
	for _, p := range Providers {
		provW = max(provW, utf8.RuneCountInString(p.Name))
	}
	logins := sc.logins || !sc.Interactive || r.Checked
	for _, s := range r.Sessions {
		n := utf8.RuneCountInString(s.Name)
		if !Pickable(s) {
			n += provW + 2
		}
		if Pickable(s) || logins {
			width = max(width, n)
		}
	}
	width = min(width, 40)
	var entries []entry
	add := func(e entry, mark ui.Mark, label, value string) {
		entries = append(entries, e)
		u.Choice(strconv.Itoa(len(entries)), mark, label, width, value)
	}

	add(entry{kind: "database"}, ui.Item, "A database", "PostgreSQL")
	for _, s := range r.Sessions {
		if Pickable(s) {
			mark, value := describe(s, r.CollectedAt)
			add(entry{kind: "session", session: s}, mark, s.Name, Info(s.Provider).Name+"  ·  "+value)
			if !s.Status.Usable() && s.Detail != "" {
				u.Detail(width, s.Detail)
			}
		}
	}
	add(entry{kind: "server"}, ui.Item, "Servers", "over SSH, plan only")
	if !logins {
		return entries
	}

	u.Section("Cloud logins")
	for _, s := range r.Sessions {
		if Pickable(s) {
			continue
		}
		mark, value := describe(s, r.CollectedAt)
		u.Choice("", mark, padRunes(Info(s.Provider).Name, provW+2)+s.Name, width, value)
		if !s.Status.Usable() {
			detail := s.Detail
			if len(s.SignIn) > 0 {
				detail = joinDetail(detail, "sign in with "+strings.Join(s.SignIn, " "))
			}
			if detail != "" {
				u.Detail(width, detail)
			}
		}
	}
	for _, p := range r.Providers {
		if p.Sessions == 0 && p.ID != Kubernetes {
			value := "sign in: " + strings.Join(p.SignIn, " ")
			if !p.CLIInstalled {
				value = p.CLI + " not installed"
			}
			u.Choice("", ui.Item, p.Name, width, value)
		}
	}
	for _, g := range r.Gaps {
		u.Note(ui.Warn, Info(g.Provider).Name+": "+g.Detail)
	}
	u.Blank()
	if r.Checked {
		u.Text("Each was checked read-only with its provider's own tool. No password or key is shown or stored.")
	} else {
		u.Text("Nothing was sent anywhere, and no password or key is shown or stored.")
	}
	return entries
}

// chosen prints the choice. The stage that follows is driven by the caller.
func (sc *Screen) chosen(c *Choice) *Choice {
	u := sc.UI
	u.Section("Chosen")
	switch c.Kind {
	case "server":
		u.Row(ui.OK, "Servers", "over SSH")
	case "database":
		u.Row(ui.OK, "A database", "you point at")
	default:
		s := c.Session
		u.Row(ui.OK, label(s), firstNonEmpty(s.Account, s.Identity))
	}
	return c
}

func padRunes(s string, n int) string {
	return s + strings.Repeat(" ", max(n-utf8.RuneCountInString(s), 1))
}

func label(s Session) string {
	return Info(s.Provider).Name + " · " + s.Name
}

// describe gives a session's mark and value text.
func describe(s Session, now time.Time) (ui.Mark, string) {
	var parts []string
	if who := firstNonEmpty(s.Account, s.Identity); who != "" && who != s.Name {
		parts = append(parts, who)
	}
	if s.Kind != "" {
		parts = append(parts, s.Kind)
	}
	if s.Default {
		parts = append(parts, "default")
	}
	var mark ui.Mark
	switch s.Status {
	case Active:
		mark = ui.OK
		state := "active"
		if s.Expires != nil {
			state = "active, expires in " + Until(s.Expires.Sub(now))
		}
		parts = append(parts, state)
	case Unverified:
		mark = ui.Item
		parts = append(parts, "not checked")
	case Expired:
		mark = ui.Warn
		state := "sign in again"
		if s.Expires != nil {
			state = "expired " + Until(now.Sub(*s.Expires)) + " ago, sign in again"
		}
		parts = append(parts, state)
	case Unreachable:
		mark = ui.Warn
		parts = append(parts, "could not check")
	}
	return mark, strings.Join(parts, " · ")
}

// Until formats a duration for people: 45m, 6h, 3 days.
func Until(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "under a minute"
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
	return fmt.Sprintf("%d days", int(d.Hours()/24))
}

func firstNonEmpty(s ...string) string {
	for _, x := range s {
		if x != "" {
			return x
		}
	}
	return ""
}

// Describe is a session's mark and the words shown beside it on Choose
// source: who it signs in as, how, and whether it is active.
func Describe(s Session, now time.Time) (ui.Mark, string) { return describe(s, now) }
