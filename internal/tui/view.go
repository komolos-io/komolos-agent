package tui

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"

	"github.com/komolos-io/komolos-agent/internal/ui"
	"github.com/komolos-io/komolos-agent/internal/workspace"
)

const (
	// minW and minH are the smallest window the screen is drawn in.
	minW, minH = 40, 12
	panelW     = 30
	labelW     = 22
	// measureW is as wide as a view gets: longer lines are hard to read.
	measureW = 112
)

// fit makes s exactly w cells wide.
func fit(s string, w int) string {
	if w <= 0 {
		return ""
	}
	if lipgloss.Width(s) > w {
		s = ansi.Truncate(s, w, "…")
	}
	return s + strings.Repeat(" ", max(0, w-lipgloss.Width(s)))
}

// rows makes ls exactly n lines.
func rows(ls []string, n int) []string {
	if len(ls) > n {
		ls = ls[:n]
	}
	for len(ls) < n {
		ls = append(ls, "")
	}
	return ls
}

func padR(s string, n int) string {
	if c := lipgloss.Width(s); c < n {
		return s + strings.Repeat(" ", n-c)
	}
	return s + " "
}

// wrap breaks s into lines of at most w cells, at spaces only, so an
// address is never split at its dots or dashes. A word longer than a line,
// such as a path, is cut after a slash where it has one, filling the line
// it starts on; only a word without one is cut at the edge.
func wrap(s string, w int) []string {
	if w < 8 {
		w = 8
	}
	var out []string
	cur := ""
	for _, word := range strings.Fields(s) {
		for lipgloss.Width(word) > w {
			room := w
			if cur != "" {
				room = w - lipgloss.Width(cur) - 1
			}
			n := cutAfterSlash(word, room)
			if n == 0 && cur != "" {
				out, cur = append(out, cur), ""
				continue
			}
			if n == 0 {
				n = w
			}
			head := ansi.Truncate(word, n, "")
			if cur != "" {
				head = cur + " " + head
			}
			out, cur = append(out, head), ""
			word = ansi.TruncateLeft(word, n, "")
		}
		switch {
		case cur == "":
			cur = word
		case lipgloss.Width(cur)+1+lipgloss.Width(word) <= w:
			cur += " " + word
		default:
			out, cur = append(out, cur), word
		}
	}
	if cur != "" || len(out) == 0 {
		out = append(out, cur)
	}
	return out
}

// cutAfterSlash is how many cells of word come up to and with its last
// slash or backslash within room cells, or 0 when there is none.
func cutAfterSlash(word string, room int) int {
	if room < 1 {
		return 0
	}
	plain := ansi.Strip(ansi.Truncate(word, room, ""))
	i := strings.LastIndexAny(plain, `/\`)
	if i < 0 {
		return 0
	}
	return lipgloss.Width(plain[:i+1])
}

// spread puts right at the far end of a line w wide.
func spread(left, right string, w int) string {
	gap := w - lipgloss.Width(left) - lipgloss.Width(right)
	if gap < 1 {
		return fit(left, w)
	}
	return left + strings.Repeat(" ", gap) + right
}

// addr shows the users and hosts in s shortened, or in full after ctrl+r.
func (m *Model) addr(s string) string {
	if m.showAddr {
		return ShowAddresses(s)
	}
	return MaskAddresses(s)
}

// moveName is the move's folder by name, not a path: the header is not the
// place for scratch paths.
func moveName(dir string) string {
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	return filepath.Base(dir)
}

// draw is the whole screen: a line of header, the focused view with the list
// of jobs beside it when there are several, and a line of keys. Space, not
// rules, keeps them apart.
func (m *Model) draw() string {
	if m.probe != nil {
		m.probe()
	}
	if m.w > 0 && m.h > 0 && (m.w < minW || m.h < minH) {
		return m.tooSmall()
	}
	w, h := max(m.w, minW), max(m.h, minH)
	bodyH := h - 2
	var b strings.Builder
	b.WriteString(fit(m.header(w), w) + "\n")
	if m.consent != nil {
		for _, l := range rows(m.popup(w, bodyH), bodyH) {
			b.WriteString(fit(l, w) + "\n")
		}
		b.WriteString(fit(m.status(w), w))
		return b.String()
	}
	if m.estateHome() {
		body := m.estateBody(w, bodyH)
		switch {
		case m.est.form != nil:
			body = overlay(body, m.formBox(w), w)
		case m.est.help:
			body = overlay(body, m.helpBox(w), w)
		case m.palette != nil:
			body = overlay(body, m.paletteBox(w, bodyH), w)
		}
		for _, l := range rows(body, bodyH) {
			b.WriteString(fit(l, w) + "\n")
		}
		b.WriteString(fit(m.status(w), w))
		return b.String()
	}
	var left []string
	pw := 0
	if w >= 96 && m.several() {
		pw = panelW
		left = rows(m.panel(pw), bodyH)
	}
	paneW := w - pw
	if pw > 0 {
		paneW -= 2
	}
	right := rows(m.pane(min(paneW, measureW), bodyH), bodyH)
	if m.palette != nil {
		body := make([]string, bodyH)
		for i := range body {
			if pw > 0 {
				body[i] = fit(left[i], pw) + "  "
			}
			body[i] += right[i]
		}
		for _, l := range overlay(body, m.paletteBox(w, bodyH), w) {
			b.WriteString(fit(l, w) + "\n")
		}
		b.WriteString(fit(m.status(w), w))
		return b.String()
	}
	for i := 0; i < bodyH; i++ {
		if pw > 0 {
			b.WriteString(fit(left[i], pw) + sLine.Render("│ "))
		}
		b.WriteString(fit(right[i], paneW) + "\n")
	}
	b.WriteString(fit(m.status(w), w))
	return b.String()
}

// several reports whether there is more than one thing to switch between.
// With one move on the screen, a list of one only takes room.
func (m *Model) several() bool {
	n := 0
	for _, j := range m.jobs {
		if j.Kind == KindFlow || j.Kind == KindSignIn {
			n++
		}
	}
	return n > 1 || len(m.others()) > 0
}

func (m *Model) header(w int) string {
	brand := " " + cloudMark + sTitle.Render(" Komolos") + "  " + sDim.Render(moveName(m.o.Dir))
	running, waiting := m.busy()
	// The job in view shows its own state; the header counts the others.
	if j := m.focus.job; j != nil && j.brief().state == Waiting {
		waiting--
	}
	var parts []string
	if m.est != nil && m.est.scanning {
		reading := 0
		for _, s := range m.est.es.View().Sources {
			if s.State == "scanning" {
				reading++
			}
		}
		parts = append(parts, m.spin()+" "+sDim.Render("reading "+plural(reading, "place", "places")))
	}
	if running > 0 {
		parts = append(parts, m.spin()+" "+sDim.Render(strconv.Itoa(running)+" running"))
	}
	if waiting > 0 {
		parts = append(parts, sAmber.Render("● "+strconv.Itoa(waiting)+" more "+plural0(waiting, "needs", "need")+" you"))
	}
	if n := len(m.others()); n > 0 {
		parts = append(parts, sDim.Render(strconv.Itoa(n)+" saved elsewhere"))
	}
	parts = append(parts, sFaint.Render(m.o.Version)+" ")
	return spread(brand, strings.Join(parts, sFaint.Render("  ·  ")), w)
}

// status is the line at the bottom: the run, then the keys that work here.
func (m *Model) status(w int) string {
	if m.stopping {
		return " " + m.spin() + " " + sAmber.Render("Stopping. Putting things back as they were; don't close this window.")
	}
	left := " "
	if m.focus.job != nil {
		left += sFaint.Render(m.focus.job.brief().run)
	}
	pairs := m.keys()
	if m.palette == nil && m.consent == nil && !m.final() {
		pairs = append(pairs, "ctrl+k", "more")
	}
	if m.flash != "" && time.Since(m.flashAt) < 6*time.Second {
		left = " " + sAmber.Render(m.flash) // what was just said, whole, before the keys
	}
	keys := fitKeys(pairs, w-lipgloss.Width(left)-2)
	if keys != "" {
		keys += " "
	}
	return spread(left, keys, w)
}

// spare is the order in which keys give way when the line is too narrow
// for all of them. What is not here, such as q and ⏎, stays longest.
var spare = []string{"ctrl+k", "?", "s", "/", "←→", "m", "ctrl+r", "ctrl+o", "c", "r", "pgdn", "tab", "pgup", "l", "esc", "↑↓", "space"}

// fitKeys is as many of the key and word pairs as fit in room cells,
// giving way in the order of spare, then from the left.
func fitKeys(pairs []string, room int) string {
	for len(pairs) > 0 && lipgloss.Width(keyHint(pairs...)) > room {
		drop := 0
	find:
		for _, k := range spare {
			for i := 0; i+1 < len(pairs); i += 2 {
				if pairs[i] == k {
					drop = i
					break find
				}
			}
		}
		pairs = append(pairs[:drop:drop], pairs[drop+2:]...)
	}
	return keyHint(pairs...)
}

func keyHint(pairs ...string) string {
	var out []string
	for i := 0; i+1 < len(pairs); i += 2 {
		out = append(out, sBold.Render(pairs[i])+" "+sFaint.Render(pairs[i+1]))
	}
	return strings.Join(out, sLine.Render("  ·  "))
}

// keys are the keys that work here, as key and word pairs.
func (m *Model) keys() []string {
	var tab []string
	if m.several() {
		tab = []string{"tab", "jobs"}
	}
	if m.above > 0 && m.focus.job != nil {
		tab = append([]string{"pgup", "earlier"}, tab...)
	}
	if m.scroll > 0 {
		tab = append([]string{"pgdn", "newer"}, tab...)
	}
	hint := func(pairs ...string) []string { return append(pairs, tab...) }
	if m.palette != nil {
		return []string{"↑↓", "move", "⏎", "run", "esc", "close"}
	}
	if m.estateHome() {
		return m.estateKeys()
	}
	if v := m.consent; v != nil {
		if v.doc != "" {
			return []string{"↑↓", "scroll", "space", "next page", "esc", "back"}
		}
		return []string{"←→", "choose", "⏎", "confirm", "y", "yes", "n", "no"}
	}
	if j := m.focus.job; j != nil {
		p := j.brief().prompt
		switch {
		case p != nil && len(p.options) > 0:
			return hint("↑↓", "move", "⏎", "pick", "ctrl+o", m.allWord(), "esc", "home")
		case p != nil && p.final:
			return hint("⏎", "send", "ctrl+o", m.allWord(), "ctrl+c", "abort")
		case p != nil:
			return hint("⏎", "send", "ctrl+o", m.allWord(), "ctrl+r", m.revealWord(), "esc", "home")
		}
		return hint("ctrl+o", m.allWord(), "ctrl+r", m.revealWord(), "esc", "home", "q", "quit")
	}
	if m.focus.part != "" {
		return hint("esc", "home", "q", "quit")
	}
	if m.report == nil {
		return hint("q", "quit")
	}
	logins := "logins"
	if m.showLogins {
		logins = "hide logins"
		return hint("⏎", "pick", "l", logins, "c", "check them", "r", "read again", "q", "quit")
	}
	return hint("↑↓", "move", "⏎", "pick", "l", logins, "q", "quit")
}

func (m *Model) allWord() string {
	if m.showAll {
		return "less"
	}
	return "all steps"
}

func (m *Model) revealWord() string {
	if m.showAddr {
		return "hide hosts"
	}
	return "show hosts"
}

func plural0(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

func stageName(s string) string {
	switch s {
	case workspace.StageSource:
		return "source"
	case workspace.StageCutover:
		return "cut over"
	}
	return s
}

// panel is the jobs list on the left.
func (m *Model) panel(w int) []string {
	out := []string{"", "  " + sFaint.Render("JOBS")}
	item := func(focused bool, icon, title, sub string) {
		bar := " "
		if focused {
			bar = sStrong.Render("▌")
			title = sTitle.Render(title)
		}
		out = append(out, fit(bar+icon+" "+title, w))
		if sub != "" {
			// Two lines, so a status is not cut where it matters.
			ls := wrap(sub, w-3)
			if len(ls) > 2 {
				ls = append(ls[:1], ansi.Truncate(strings.Join(ls[1:], " "), w-3, "…"))
			}
			for _, l := range ls {
				out = append(out, fit("   "+sDim.Render(l), w))
			}
		}
	}
	home := m.focus.job == nil && m.focus.part == ""
	homeName := "Choose source"
	if m.est != nil {
		homeName = "Estate"
	}
	item(home, sAccent.Render("◆"), homeName, "")
	for _, j := range m.jobs {
		s := j.brief()
		if (j.Kind == KindDiscover || j.Kind == KindCheck) && s.state == Done {
			continue // the list on Choose source is its result
		}
		icon, sub := m.jobIcon(s), ""
		switch s.state {
		case Waiting:
			sub = sAmber.Render("needs you")
		case Running:
			sub = s.status
			if j.Kind == KindFlow && s.stage != "" && sub == "" {
				sub = stageName(s.stage) + " done"
			}
		case Done:
			sub = j.summary()
			if j.Kind == KindFlow && s.stage == "" {
				icon, sub = sFaint.Render("○"), "not started"
			}
			if j.Kind == KindFlow && s.stage == workspace.StagePlan {
				sub = "plan saved"
			} else if j.Kind == KindFlow && s.stage == workspace.StageCutover {
				sub = "moved"
			} else if j.Kind == KindFlow && s.stage != "" {
				sub = "stopped after " + stageName(s.stage)
			}
		case Failed:
			sub = sRed.Render(s.err)
		}
		item(m.focus.job == j, icon, m.addr(s.title), sub)
	}
	if others := m.others(); len(others) > 0 {
		out = append(out, "", "  "+sFaint.Render("SAVED"))
		for _, p := range others {
			item(m.focus.part == p.ID, sDim.Render("◇"), Title(p.Source), stageName(p.Stage)+" · "+ago(p.Updated))
		}
	}
	return out
}

func ago(t time.Time) string {
	d := time.Since(t)
	switch {
	case t.IsZero():
		return "saved"
	case d < 10*time.Second:
		return "just now"
	case d < time.Minute:
		return fmt.Sprintf("%ds ago", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	}
	return t.Local().Format("Jan 2 15:04")
}

func (m *Model) jobIcon(s snapshot) string {
	switch s.state {
	case Waiting:
		if m.still || phase(m.frame, 20) < 12 {
			return sAmber.Bold(true).Render("●")
		}
		return sAmber.Render("○")
	case Done:
		return sGreen.Bold(true).Render("✓")
	case Failed:
		return sRed.Bold(true).Render("✗")
	}
	return m.spin()
}

func (m *Model) pane(w, h int) []string {
	switch {
	case m.focus.job != nil:
		return m.jobPane(m.focus.job, w, h)
	case m.focus.part != "":
		for _, p := range m.saved {
			if p.ID == m.focus.part {
				return m.partPane(p, w)
			}
		}
		m.focus = focus{}
	}
	return m.homePane(w, h)
}

// homePane is Choose source, or the welcome while the logins are read.
func (m *Model) homePane(w, h int) []string {
	if m.report == nil {
		return m.welcome(w, h)
	}
	r := m.report
	out := m.masthead(w, h)
	out = append(out, "", "  "+sTitle.Render("What are you moving?"), "")

	entries := m.entries()
	lw := 0
	for _, e := range entries {
		if e.kind != "section" && e.kind != "note" {
			lw = max(lw, lipgloss.Width(e.label))
		}
	}
	lw = min(lw, 34) + 2
	var list []string
	cursorAt, n := 0, 0
	for _, e := range entries {
		switch e.kind {
		case "section":
			list = append(list, "", "  "+sStrong.Render(e.label))
		case "note":
			list = append(list, "       "+mark(e.mark)+" "+sAmber.Render(e.label))
		default:
			key, cur := "  ", "  "
			label, value := padR(e.label, lw), valueStyle(e.mark).Render(e.value)
			if e.selectable {
				key = fmt.Sprintf("%2d", n+1)
				if n == m.cursor {
					cur = sStrong.Render("❯ ")
					label = sStrong.Render(label)
					key = sStrong.Render(key)
					cursorAt = len(list)
				} else {
					key = sDim.Render(key)
				}
				n++
			} else {
				label, value = sDim.Render(label), sFaint.Render(e.value)
			}
			mk := " "
			if e.mark != ui.Item {
				mk = mark(e.mark)
			}
			list = append(list, " "+cur+key+" "+mk+" "+label+value)
		}
	}
	var foot []string
	if m.showLogins {
		how := "Read from this machine. Nothing was sent anywhere, and no password or key is shown or stored."
		if r.Checked {
			how = "Each was checked read-only with its provider's own tool. No password or key is shown or stored."
		}
		foot = append(foot, "")
		for _, l := range wrap(how, w-4) {
			foot = append(foot, "  "+sFaint.Render(l))
		}
	}

	// Keep the cursor in view when the list is taller than the pane.
	room := h - len(out) - len(foot)
	if len(list) > room && room > 3 {
		if cursorAt < m.homeTop {
			m.homeTop = cursorAt
		}
		if cursorAt >= m.homeTop+room {
			m.homeTop = cursorAt - room + 1
		}
		m.homeTop = min(m.homeTop, len(list)-room)
		list = list[m.homeTop : m.homeTop+room]
	} else {
		m.homeTop = 0
	}
	return append(append(out, list...), foot...)
}

// masthead is the mark and the wordmark, where there is room for them. The
// cloud rains while any job runs.
func (m *Model) masthead(w, h int) []string {
	if w < 60 || h < 24 {
		return nil
	}
	sky := calm
	if running, _ := m.busy(); running > 0 {
		sky = drizzle
	}
	out := []string{""}
	for _, l := range beside(m.markArt(5, sky), m.wordmark(), 3) {
		out = append(out, "  "+l)
	}
	return out
}

// welcome is the mark, raining, and the wordmark, shown while the first
// read runs. A small window has the words and a falling drop.
func (m *Model) welcome(w, h int) []string {
	hello := sTitle.Render("Welcome to Komolos. Let's bring your systems home.")
	doing := m.rain1() + " " + m.glow(phrase(KindDiscover, m.frame))
	if h < 20 || w < 40 {
		return []string{"", "  " + hello, "", "  " + doing}
	}
	art := m.markArt(9, drizzle)
	if w < 2+markCells(9)+4+44 {
		out := []string{""}
		for _, l := range art {
			out = append(out, "  "+l)
		}
		return append(out, "", "  "+hello, "", "  "+doing)
	}
	words := append([]string{""}, m.wordmark()...)
	words = append(words, "", "", hello, "", doing)
	out := []string{"", ""}
	for _, l := range beside(art, words, 4) {
		out = append(out, "  "+l)
	}
	return out
}

// tracker names the stages: those done, the one under way, those to come. A
// narrow window has room for the name of one only.
func (m *Model) tracker(s snapshot, w int) string {
	done := -1
	for i, st := range workspace.Stages {
		if st == s.stage {
			done = i
		}
	}
	names := w >= 84
	out := "  "
	for i, st := range workspace.Stages {
		if i > 0 {
			out += sLine.Render(map[bool]string{true: " ─ ", false: " "}[names])
		}
		name := ""
		if names {
			name = " " + stageName(st)
		}
		switch {
		case i <= done:
			out += sGreen.Render("●") + sDim.Render(name)
		case i == done+1 && (s.state == Running || s.state == Waiting):
			style := sStrong
			if s.prompt != nil && s.prompt.final {
				style = sFinal
			}
			out += style.Render("◆ " + stageName(st))
		default:
			out += sFaint.Render("○" + name)
		}
	}
	return out
}

func (m *Model) jobPane(j *Job, w, h int) []string {
	s := j.snap()
	badge := ""
	elapsed := time.Since(s.started)
	if !s.ended.IsZero() {
		elapsed = s.ended.Sub(s.started)
	}
	switch s.state {
	case Running:
		badge = "" // the line at the foot says it
	case Waiting:
		badge = sAmber.Bold(true).Render("● needs you")
		if s.stage == workspace.StageSync {
			badge = sGreen.Render("in sync") + sDim.Render(" · ") + badge
		}
		if s.prompt != nil && s.prompt.final {
			badge = sFinal.Render("● cut over?")
		}
	case Done:
		what := "done"
		switch {
		case j.Kind == KindFlow && s.stage == workspace.StageCutover:
			what = "moved"
		case j.Kind == KindFlow && (s.result == "failed" || s.result == "stopped" || s.result == "blocked"):
			what = "not moved"
		case j.Kind == KindFlow && s.stage == workspace.StagePlan:
			what = "plan saved"
		}
		if j.Kind == KindFlow && s.stage == "" {
			badge = sFaint.Render("not started")
			break
		}
		if what == "not moved" {
			badge = sAmber.Render("! " + what)
			break
		}
		badge = sGreen.Render("✓ "+what) + sDim.Render(" in "+ui.Duration(elapsed.Truncate(time.Second)))
	case Failed:
		badge = sRed.Render("✗ failed")
	}
	top := []string{"", spread("  "+sTitle.Render(m.addr(s.title)), badge+" ", w)}
	if j.Kind == KindFlow {
		top = append(top, m.tracker(s, w))
	}

	bottom := m.bottom(j, s, w)
	room := h - len(top) - len(bottom) - 1
	shown := min(m.reveal[j], len(s.lines))
	live := lastLive(s)
	var body []string
	folded := false
	for i, l := range s.lines[:shown] {
		born := -fadeFrames
		if b := m.born[j]; i < len(b) {
			born = b[i]
		}
		if l.kind == kSection {
			folded = l.folded != nil && !m.showAll
			if folded {
				if len(body) == 0 {
					body = append(body, "")
				}
				body = append(body, m.renderLine(*l.folded, w)...)
			}
		}
		if s.state == Failed && i == len(s.lines)-1 && l.kind == kNote && l.value == s.err {
			continue // the storm at the foot says it
		}
		if !folded && i != live { // the live step is the line at the foot
			body = append(body, m.fade(m.renderLine(l, w), born)...)
		}
	}
	room = max(room, 0)
	m.page = room
	m.scroll = min(m.scroll, max(len(body)-room, 0))
	end := len(body) - m.scroll
	from := max(end-room, 0)
	m.above = from
	out := append(top, body[from:end]...)
	for len(out) < h-len(bottom) {
		out = append(out, "")
	}
	return append(out, bottom...)
}

// lastLive is the newest step still under way, or -1.
func lastLive(s snapshot) int {
	if s.state != Running {
		return -1
	}
	for i := len(s.lines) - 1; i >= 0; i-- {
		if s.lines[i].kind == kLive {
			return i
		}
	}
	return -1
}

func (m *Model) renderLine(l line, w int) []string {
	l.label, l.value = m.addr(l.label), m.addr(l.value)
	valW := max(w-5-labelW-1, 16)
	cont := strings.Repeat(" ", 5+labelW)
	withValue := func(prefix string, st lipgloss.Style, v string) []string {
		var out []string
		for i, part := range wrap(v, valW) {
			if i == 0 {
				out = append(out, prefix+st.Render(part))
			} else {
				out = append(out, cont+st.Render(part))
			}
		}
		return out
	}
	switch l.kind {
	case kSection:
		return []string{"", "  " + sStrong.Render(l.label)}
	case kRow:
		return withValue("  "+mark(l.mark)+"  "+padR(l.label, labelW), valueStyle(l.mark), l.value)
	case kLine:
		return withValue("     "+sFaint.Render(padR(l.label, labelW)), sDim, l.value)
	case kNote:
		var out []string
		for i, part := range wrap(l.value, w-6) {
			p := "     "
			if i == 0 {
				p = "  " + mark(l.mark) + "  "
			}
			out = append(out, p+valueStyle(l.mark).Render(part))
		}
		return out
	case kText:
		var out []string
		for _, part := range wrap(l.value, w-4) {
			out = append(out, "  "+sDim.Render(part))
		}
		return out
	case kAnswer:
		return []string{"  " + sAccent.Render("❯") + "  " + sDim.Render(l.label) + "  " + sTitle.Render(l.value)}
	case kGone:
		return nil
	case kLive:
		return []string{"  " + m.spin() + "  " + padR(l.label, labelW) + sDim.Render(l.value)}
	}
	return []string{""}
}

// bottom is what sits under a job's lines: its question, the mark raining
// while it works, or a storm when it failed.
func (m *Model) bottom(j *Job, s snapshot, w int) []string {
	if p := s.prompt; p != nil {
		return m.promptBox(p, w)
	}
	if s.state == Failed {
		return m.stormFoot(s, w)
	}
	if s.state != Running {
		return nil
	}
	elapsed := ui.Duration(time.Since(s.started).Truncate(time.Second))
	if time.Since(s.started) < time.Second {
		elapsed = ""
	}
	what, status := phrase(j.Kind, m.frame), s.status
	if i := lastLive(s); i >= 0 {
		what, status = s.lines[i].label, s.lines[i].value
	}
	// The weather is what the work is doing: drizzle while it reads and
	// checks, a downpour while data moves by a measured share, a storm while
	// things are being put back.
	sky := drizzle
	t, measured := share(status)
	if measured {
		sky = downpour
	}
	if m.stopping {
		sky, what = storm, "Putting things back"
	}
	progress := sDim.Render(m.addr(status))
	if measured {
		progress = bar(t, 16) + "  " + progress
	}
	if m.h < 22 || w < 50 {
		line := "  " + m.rain1() + " " + m.glow(m.addr(what)) + "  " + progress
		right := sFaint.Render(elapsed) + " "
		return []string{"", fit(line, w-lipgloss.Width(right)-1) + " " + right, ""}
	}
	textW := w - 2 - markCells(loaderH) - 3
	head := m.glow(m.addr(what))
	if elapsed != "" {
		head += sFaint.Render("  ·  " + elapsed)
	}
	words := []string{"", fit(head, textW), fit(progress, textW), ""}
	out := []string{""}
	for _, l := range beside(m.markArt(loaderH, sky), words, 3) {
		out = append(out, "  "+l)
	}
	return append(out, "")
}

// loaderH is how tall the mark is at the foot of a job that works.
const loaderH = 4

// stormFoot is a job that failed: the mark in a storm that passes, and what
// went wrong beside it.
func (m *Model) stormFoot(s snapshot, w int) []string {
	age := int(time.Since(s.ended) / tick)
	still := m.still || age >= stormFrames
	textW := max(w-2-markCells(loaderH)-3, 16)
	words := []string{""}
	for i, l := range wrap(s.err, textW-2) {
		p := "  "
		if i == 0 {
			p = mark(ui.Fail) + " "
		}
		words = append(words, p+sRed.Render(l))
	}
	if m.h < 22 || w < 50 {
		out := []string{""}
		for _, l := range words[1:] {
			out = append(out, "  "+l)
		}
		return append(out, "")
	}
	words = words[:min(len(words), loaderH)]
	out := []string{""}
	for _, l := range beside(drawMark(loaderH, storm, age, still), words, 3) {
		out = append(out, "  "+l)
	}
	return append(out, "")
}

func (m *Model) promptBox(p *prompt, w int) []string {
	in := m.inputs[p]
	if in == nil {
		in = &input{}
		m.inputs[p] = in
	}
	inner := max(w-8, 20)
	var c []string
	title, border := sTitle, cAccent
	if p.final {
		title, border = sFinal, cFinal
	}
	for _, l := range wrap(m.addr(p.question), inner) {
		c = append(c, title.Render(l))
	}
	hint := p.hint
	if len(p.options) > 0 {
		lw := 0
		for _, o := range p.options {
			lw = max(lw, lipgloss.Width(o.Label))
		}
		lw = min(lw, 34) + 2
		// A window of at most 8 options around the cursor.
		from, to := 0, len(p.options)
		if to > 8 {
			from = min(max(in.cursor-3, 0), to-8)
			to = from + 8
		}
		for i := from; i < to; i++ {
			o := p.options[i]
			cur, label := "  ", padR(o.Label, lw)
			key := sFaint.Render(strconv.Itoa(i + 1))
			if i == in.cursor {
				cur, label, key = sStrong.Render("❯ "), sStrong.Render(label), sStrong.Render(strconv.Itoa(i+1))
			}
			mk := ""
			if o.Mark == ui.Warn || o.Mark == ui.Fail {
				mk = mark(o.Mark) + " "
			}
			c = append(c, fit(cur+key+"  "+mk+label+sDim.Render(o.Detail), inner))
		}
		if from > 0 || to < len(p.options) {
			c = append(c, sFaint.Render(fmt.Sprintf("   %d more, ↑↓ to see them", len(p.options)-(to-from))))
		}
	} else {
		arrow := sStrong
		if p.final {
			arrow = sFinal
		}
		c = append(c, arrow.Render("❯ ")+m.typed(in, inner-3))
	}
	bs := lipgloss.RoundedBorder()
	if p.final {
		bs = lipgloss.ThickBorder()
	}
	box := lipgloss.NewStyle().Border(bs).BorderForeground(border).Padding(0, 1).Width(inner + 2)
	out := []string{""}
	for _, l := range strings.Split(box.Render(strings.Join(c, "\n")), "\n") {
		out = append(out, "  "+l)
	}
	if hint != "" {
		for _, l := range wrap(m.addr(hint), inner) {
			out = append(out, "    "+sFaint.Render(l))
		}
	}
	return append(out, "")
}

// typed is the answer so far with the caret in it, at most w cells. A
// password in it is hidden whole, and the caret never splits it, so no part
// of it shows.
func (m *Model) typed(in *input, w int) string {
	text := []rune(MaskSecrets(string(in.text)))
	pos := min(in.pos, len(in.text))
	if string(text) != string(in.text) {
		same := 0
		for same < len(text) && same < len(in.text) && text[same] == in.text[same] {
			same++
		}
		if pos > same {
			// Past the hidden part, count from the end; in it, stand after it.
			pos = max(len(text)-(len(in.text)-pos), same)
		}
	}
	pos = min(max(pos, 0), len(text))
	under := " "
	rest := ""
	if pos < len(text) {
		under, rest = string(text[pos]), string(text[pos+1:])
	}
	caret := lipgloss.NewStyle().Reverse(true).Render(under)
	if !m.still && phase(m.frame, 20) >= 12 {
		caret = under
	}
	before := string(text[:pos])
	if over := lipgloss.Width(before) - (w - 2); over > 0 {
		before = "…" + ansi.TruncateLeft(before, over+1, "")
	}
	return ansi.Truncate(before+caret+rest, w, "…")
}

// partPane shows a part of the move that another terminal, or an earlier
// run, saved. It follows the file as that run saves.
func (m *Model) partPane(p workspace.Part, w int) []string {
	s := snapshot{title: p.Source.Label(), stage: p.Stage, state: Done}
	out := []string{"", spread("  "+sTitle.Render(p.Source.Label()), sDim.Render("saved "+ago(p.Updated))+" ", w), m.tracker(s, w), ""}
	row := func(label, v string) {
		out = append(out, m.renderLine(line{kind: kRow, mark: ui.Item, label: label, value: v}, w)...)
	}
	if p.Scope != nil {
		row("Scope", strings.TrimSpace(p.Scope.Kind+" "+strings.Join(p.Scope.Items, ", ")))
	}
	if d := p.Destination; d != nil {
		row("Destination", strings.Join(nonEmpty(d.Kind, d.Database, d.Context, d.Namespace, d.Host), " · "))
	}
	if len(p.Checks) > 0 {
		pass, warn, fail := 0, 0, 0
		for _, c := range p.Checks {
			switch c.Status {
			case "pass":
				pass++
			case "warn":
				warn++
			case "fail":
				fail++
			}
		}
		row("Checks", fmt.Sprintf("%d passed, %d to look at, %d blocking", pass, warn, fail))
	}
	if r := p.Run; r != nil {
		// How the last run ended, and what it may have left on the source.
		if r.Error != "" {
			out = append(out, m.renderLine(line{kind: kRow, mark: ui.Fail, label: "Last run", value: firstLine(r.Error)}, w)...)
		}
		for _, l := range r.SourceLeft {
			out = append(out, m.renderLine(line{kind: kRow, mark: ui.Warn, label: "On the source", value: l}, w)...)
		}
	}
	if p.Next != "" {
		out = append(out, "")
		out = append(out, m.renderLine(line{kind: kText, value: p.Next}, w)...)
	}
	out = append(out, "", "  "+sFaint.Render("Saved by another run, in "+filepath.Base(workspace.Path(m.o.Dir))+"."))
	return out
}

func nonEmpty(ss ...string) []string {
	var out []string
	for _, s := range ss {
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

// tooSmall is the whole screen when the window is smaller than minW by minH:
// one line, in the middle, saying so. Nothing stops meanwhile.
func (m *Model) tooSmall() string {
	msg := []string{"Make the window larger.", fmt.Sprintf("%d by %d at least.", minW, minH)}
	var out []string
	for range max((m.h-len(msg))/2, 0) {
		out = append(out, "")
	}
	for _, l := range msg {
		pad := max((m.w-lipgloss.Width(l))/2, 0)
		out = append(out, fit(strings.Repeat(" ", pad)+sDim.Render(l), m.w))
	}
	return strings.Join(rows(out, m.h), "\n")
}

// overlay puts box over the middle of body, a third of the way down, with
// the lines behind it greyed out.
func overlay(body, box []string, w int) []string {
	bw := 0
	for _, l := range box {
		bw = max(bw, lipgloss.Width(l))
	}
	x := max((w-bw)/2, 0)
	y := max(min((len(body)-len(box))/3, len(body)-len(box)), 0)
	out := make([]string, len(body))
	for i, l := range body {
		out[i] = sLine.Render(ansi.Strip(l))
		if k := i - y; k >= 0 && k < len(box) {
			plain := ansi.Strip(l)
			left := sLine.Render(ansi.Truncate(plain, x, ""))
			left += strings.Repeat(" ", max(x-lipgloss.Width(left), 0))
			right := sLine.Render(ansi.TruncateLeft(plain, x+lipgloss.Width(box[k]), ""))
			out[i] = left + box[k] + right
		}
	}
	return out
}

// final reports whether the job in view is asking the question that cannot
// be taken back: nothing else is offered then.
func (m *Model) final() bool {
	if m.focus.job == nil {
		return false
	}
	p := m.focus.job.brief().prompt
	return p != nil && p.final
}
