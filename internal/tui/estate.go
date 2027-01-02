package tui

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/komolos-io/komolos-agent/internal/estate"
	"github.com/komolos-io/komolos-agent/internal/sessions"
)

// The estate is the home screen: every database found on the logins on
// this machine, where and how it was found, and its numbers, read by
// itself as soon as the screen opens. Nothing is asked. A connection, when
// one is wanted for the database's own numbers, is one form.

// estateState is the home screen's own state. It is changed only by the
// screen's goroutine.
type estateState struct {
	es  *estate.Estate
	env estate.Env

	scanning bool
	scans    int
	ticking  bool
	tickedAt time.Time

	// selected is the database under the cursor, by ID, so it stays
	// selected when the list is re-sorted or grows.
	selected string
	// chosen is set once a key has moved the cursor; until then it stays
	// on the top row while the scan adds databases above it.
	chosen bool
	top    int
	// places has the keys: the list of places, not the databases.
	places      bool
	placeCursor int
	// place filters the databases to one source, by ID.
	place     string
	filter    []rune
	filtering bool
	sort      int
	tab       int
	form      *connForm
	help      bool
	// manual shows the old list of sources, to start a move by hand.
	manual bool
}

// Sort orders.
var sortNames = []string{"what moves, then size", "size", "name", "place"}

// Detail tabs.
var tabNames = []string{"Overview", "Metrics", "How found", "Live"}

type scanDoneMsg struct{ err error }
type tickDoneMsg struct{}

// estateHome reports whether the home screen is the estate.
func (m *Model) estateHome() bool {
	return m.est != nil && !m.est.manual && m.focus == (focus{})
}

// startScan reads every place there is a login for. It runs beside the
// screen; each answer is drawn as it comes.
func (m *Model) startScan(r *sessions.Report) {
	v := m.est
	if v.scanning {
		return
	}
	v.scanning = true
	v.scans++
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		var err error
		defer func() {
			if x := recover(); x != nil {
				err = fmt.Errorf("the scan stopped: %v", x)
			}
			m.box.post(scanDoneMsg{err})
		}()
		estate.Scan(m.ctx, v.env, v.es, r)
	}()
}

// tickEstate reads again what changes by the minute, every 15 seconds.
func (m *Model) tickEstate() {
	v := m.est
	if v == nil || v.scanning || v.ticking || time.Since(v.tickedAt) < 15*time.Second || m.report == nil {
		return
	}
	v.ticking, v.tickedAt = true, time.Now()
	r := m.report
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		defer func() {
			recover()
			m.box.post(tickDoneMsg{})
		}()
		estate.Tick(m.ctx, v.env, v.es, r)
	}()
}

// rowsNow are the databases shown, filtered and in order.
func (m *Model) rowsNow(view estate.View) []estate.Database {
	v := m.est
	var out []estate.Database
	words := strings.Fields(strings.ToLower(string(v.filter)))
	for _, d := range view.Databases {
		if v.place != "" && d.Place.Source != v.place {
			continue
		}
		hay := strings.ToLower(strings.Join([]string{d.Name, d.Engine, estate.EngineName(d.Engine), d.Version, d.Kind, d.Status,
			strings.Join(d.Place.Path(), " "), d.Place.Account, d.Place.Cluster, d.Route.Host}, " "))
		ok := true
		for _, w := range words {
			ok = ok && strings.Contains(hay, w)
		}
		if ok {
			out = append(out, d)
		}
	}
	switch v.sort {
	case 1:
		sort.SliceStable(out, func(i, j int) bool { return out[i].SizeBytes > out[j].SizeBytes })
	case 2:
		sort.SliceStable(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	case 3:
		sort.SliceStable(out, func(i, j int) bool {
			return strings.Join(out[i].Place.Path(), "/") < strings.Join(out[j].Place.Path(), "/")
		})
	}
	return out
}

// cursorIn is where the selected database is in rows, keeping it in range.
func (m *Model) cursorIn(rows []estate.Database) int {
	v := m.est
	i := slices.IndexFunc(rows, func(d estate.Database) bool { return d.ID == v.selected })
	if !v.chosen && len(rows) > 0 {
		i, v.selected = 0, rows[0].ID
	}
	if i < 0 && len(rows) > 0 {
		i = 0
		v.selected = rows[0].ID
	}
	return i
}

func (m *Model) current() (estate.Database, bool) {
	rows := m.rowsNow(m.est.es.View())
	if i := m.cursorIn(rows); i >= 0 {
		return rows[i], true
	}
	return estate.Database{}, false
}

// placeList is the sources in the order the panel shows them.
func placeList(view estate.View) []estate.Source {
	out := slices.Clone(view.Sources)
	rank := map[string]int{estate.Kubernetes: 0, estate.AWS: 1, estate.Machine: 2, estate.Server: 3}
	sort.SliceStable(out, func(i, j int) bool {
		ri, ok := rank[out[i].Kind]
		if !ok {
			ri = 4
		}
		rj, ok := rank[out[j].Kind]
		if !ok {
			rj = 4
		}
		return ri < rj
	})
	return out
}

// estateKey handles a key on the estate. It reports false for the keys the
// whole screen handles: quit, the command list, showing hosts.
func (m *Model) estateKey(k tea.KeyMsg) (tea.Cmd, bool) {
	v := m.est
	s := k.String()
	if s == "ctrl+c" {
		return nil, false
	}
	if v.form != nil {
		return m.formKey(k), true
	}
	if v.help {
		v.help = false
		return nil, true
	}
	if v.filtering {
		switch s {
		case "esc":
			v.filtering, v.filter = false, nil
		case "enter", "down", "up":
			v.filtering = false
		case "backspace":
			if len(v.filter) > 0 {
				v.filter = v.filter[:len(v.filter)-1]
			}
		default:
			if k.Type == tea.KeyRunes || k.Type == tea.KeySpace {
				for _, r := range k.Runes {
					if !unicode.IsControl(r) {
						v.filter = append(v.filter, r)
					}
				}
				if k.Type == tea.KeySpace {
					v.filter = append(v.filter, ' ')
				}
			}
		}
		v.top = 0
		return nil, true
	}
	view := v.es.View()
	if v.places {
		places := placeList(view)
		switch s {
		case "up", "k":
			v.placeCursor = max(v.placeCursor-1, 0)
		case "down", "j":
			v.placeCursor = min(v.placeCursor+1, max(len(places)-1, 0))
		case "tab", "esc", "left":
			v.places = false
		case "enter", "right":
			if v.placeCursor < len(places) {
				p := places[v.placeCursor]
				switch {
				case p.State == estate.NotScanned && p.Kind == estate.Server:
					m.scanServer(p.ID)
				case p.State == estate.SignIn && p.Fix != "":
					m.signInFor(p)
				default:
					if v.place == p.ID {
						v.place = ""
					} else {
						v.place = p.ID
					}
					v.places = false
				}
			}
		case "a":
			v.place, v.places = "", false
		case "r":
			m.rescan()
		case "?":
			v.help = true
		default:
			return nil, s != "q" && s != "ctrl+k" && s != "ctrl+r"
		}
		return nil, true
	}
	rows := m.rowsNow(view)
	i := m.cursorIn(rows)
	move := func(n int) {
		if len(rows) == 0 {
			return
		}
		i = min(max(i+n, 0), len(rows)-1)
		v.selected, v.chosen = rows[i].ID, true
	}
	switch s {
	case "up", "k":
		move(-1)
	case "down", "j":
		move(1)
	case "pgup":
		move(-10)
	case "pgdown":
		move(10)
	case "home", "g":
		move(-len(rows))
	case "end", "G":
		move(len(rows))
	case "tab":
		v.places = true
	case "left", "h":
		v.tab = (v.tab + len(tabNames) - 1) % len(tabNames)
	case "right", "l":
		v.tab = (v.tab + 1) % len(tabNames)
	case "1", "2", "3", "4":
		v.tab = int(s[0] - '1')
	case "/":
		v.filtering = true
	case "s":
		v.sort = (v.sort + 1) % len(sortNames)
		m.setFlash("Sorted by " + sortNames[v.sort] + ".")
	case "r":
		m.rescan()
	case "esc":
		switch {
		case len(v.filter) > 0:
			v.filter = nil
		case v.place != "":
			v.place = ""
		}
	case "enter", "c":
		if i < 0 {
			return nil, true
		}
		d := rows[i]
		if l, ok := view.Live[d.ID]; ok && s == "enter" && l.State != "failed" {
			v.tab = 3
			return nil, true
		}
		m.openForm(d)
	case "x":
		if i >= 0 {
			if _, ok := view.Live[rows[i].ID]; ok {
				v.es.Disconnect(rows[i].ID)
				m.setFlash("Disconnected from " + rows[i].Name + ".")
			}
		}
	case "m":
		if i >= 0 {
			m.startMove(rows[i])
		}
	case "?":
		v.help = true
	default:
		return nil, false
	}
	return nil, true
}

func (m *Model) rescan() {
	if m.est.scanning || m.discovering {
		m.setFlash("Still reading.")
		return
	}
	m.startDiscover(false)
	m.setFlash("Reading every place again.")
}

func (m *Model) scanServer(id string) {
	v := m.est
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		defer func() { recover() }()
		v.env.ScanServer(m.ctx, v.es, id)
	}()
}

// signInFor opens the provider's own sign-in for a place whose login has
// expired.
func (m *Model) signInFor(p estate.Source) {
	if m.report == nil {
		return
	}
	for _, s := range m.report.Sessions {
		if strings.HasSuffix(p.ID, ":"+s.Name) && len(s.SignIn) > 0 {
			m.startSignIn(s)
			return
		}
	}
	m.setFlash("Sign in with: " + p.Fix)
}

// startMove opens the guided move for a database: a Kubernetes database
// moves with its namespace; any other by its address.
func (m *Model) startMove(d estate.Database) {
	if !d.Moves {
		m.setFlash(estate.EngineName(d.Engine) + " is found and listed; this version moves PostgreSQL.")
		return
	}
	c := &sessions.Choice{Kind: "database", Address: d.Route.Address(), Report: m.report}
	if d.Place.Kind == estate.Kubernetes && m.report != nil {
		for _, s := range m.report.Sessions {
			if s.Provider == sessions.Kubernetes && s.Name == d.Place.Login {
				c = &sessions.Choice{Kind: "session", Session: s, Report: m.report}
			}
		}
	}
	m.startFlow(c)
}

// estateKeys are the keys that work on the estate now, as key and word
// pairs, most needed first.
func (m *Model) estateKeys() []string {
	v := m.est
	switch {
	case v.form != nil:
		return []string{"⏎", "connect", "tab", "next field", "←→", "choose", "esc", "cancel"}
	case v.help:
		return []string{"any key", "close"}
	case v.filtering:
		return []string{"⏎", "done", "esc", "clear"}
	case v.places:
		return []string{"↑↓", "move", "⏎", "its databases", "a", "all", "tab", "databases", "r", "read again", "q", "quit"}
	}
	enter := "connect"
	if d, ok := m.current(); ok {
		if _, live := v.es.View().Live[d.ID]; live {
			enter = "live"
		}
	} else {
		return []string{"tab", "places", "r", "read again", "?", "keys", "q", "quit"}
	}
	return []string{"↑↓", "move", "⏎", enter, "←→", "tabs", "tab", "places", "/", "filter", "s", "sort", "m", "move it",
		"r", "read again", "?", "keys", "q", "quit"}
}
