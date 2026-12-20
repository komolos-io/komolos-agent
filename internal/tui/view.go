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
	panelW = 30
	labelW = 20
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
// address is never split at its dots or dashes; a word longer than a line
// is cut.
func wrap(s string, w int) []string {
	if w < 8 {
		w = 8
	}
	var out []string
	cur := ""
	for _, word := range strings.Fields(s) {
		for lipgloss.Width(word) > w {
			if cur != "" {
				out, cur = append(out, cur), ""
			}
			out = append(out, ansi.Truncate(word, w, ""))
			word = ansi.TruncateLeft(word, w, "")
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

// shownPath is the move's file as the engineer would type it.
func shownPath(dir string) string {
	p := workspace.Path(dir)
	if !filepath.IsAbs(p) && !strings.HasPrefix(p, ".") {
		p = "./" + p
	}
	return p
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

func (m *Model) spin() string { return sAqua.Render(spinner[m.frame%len(spinner)]) }

// View draws the whole screen: the header, the jobs panel, the focused
// pane and the status line.
func (m *Model) View() string {
	w, h := max(m.w, 40), max(m.h, 12)
	bodyH := h - 4
	var left []string
	pw := 0
	if w >= 96 {
		pw = panelW
		left = rows(m.panel(pw), bodyH)
	}
	paneW := w - pw
	if pw > 0 {
		paneW -= 2
	}
	right := rows(m.pane(paneW, bodyH), bodyH)

	var b strings.Builder
	b.WriteString(fit(m.header(w), w) + "\n")
	b.WriteString(sFaint.Render(strings.Repeat("─", w)) + "\n")
	for i := 0; i < bodyH; i++ {
		if pw > 0 {
			b.WriteString(fit(left[i], pw) + sFaint.Render("│ "))
		}
		b.WriteString(fit(right[i], paneW) + "\n")
	}
	b.WriteString(sFaint.Render(strings.Repeat("─", w)) + "\n")
	b.WriteString(fit(m.status(w), w))
	return b.String()
}

func (m *Model) header(w int) string {
	brand := " " + shimmer("◆ komolos", m.frame/2) + "  " + sDim.Render("move ") + sAqua.Render(moveName(m.o.Dir))
	running, waiting := m.busy()
	// The job in view shows its own state; the header counts the others.
	if j := m.focus.job; j != nil && j.snap().state == Waiting {
		waiting--
	}
	var parts []string
	if running > 0 {
		parts = append(parts, m.spin()+" "+sAqua.Render(strconv.Itoa(running)+" running"))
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

// status is the line at the bottom: where you are, then the keys that work
// here.
func (m *Model) status(w int) string {
	var where []string
	switch {
	case m.focus.job != nil:
		s := m.focus.job.snap()
		where = append(where, m.addr(s.title))
		if s.run != "" {
			where = append(where, sDim.Render(s.run))
		}
	case m.focus.part != "":
		where = append(where, sDim.Render("saved part "+m.focus.part))
	default:
		where = append(where, sAqua.Render("Choose source"))
	}
	left := " " + strings.Join(where, sFaint.Render(" · "))
	if m.flash != "" && time.Since(m.flashAt) < 6*time.Second {
		left = " " + sAmber.Render(m.flash)
	}
	return spread(left, m.keys()+" ", w)
}

func keyHint(pairs ...string) string {
	var out []string
	for i := 0; i+1 < len(pairs); i += 2 {
		out = append(out, sKey.Render(pairs[i])+" "+sDim.Render(pairs[i+1]))
	}
	return strings.Join(out, "  ")
}

func (m *Model) keys() string {
	if j := m.focus.job; j != nil {
		p := j.snap().prompt
		switch {
		case p != nil && len(p.options) > 0:
			return keyHint("↑↓", "move", "⏎", "pick", "1-"+strconv.Itoa(len(p.options)), "", "esc", "home", "tab", "jobs")
		case p != nil && p.final:
			return keyHint("⏎", "send", "ctrl+r", m.revealWord(), "tab", "jobs", "ctrl+c", "abort")
		case p != nil:
			return keyHint("⏎", "send", "ctrl+r", m.revealWord(), "esc", "home", "tab", "jobs", "ctrl+c", "quit")
		}
		return keyHint("ctrl+r", m.revealWord(), "esc", "home", "tab", "jobs", "q", "quit")
	}
	if m.focus.part != "" {
		return keyHint("esc", "home", "tab", "jobs", "q", "quit")
	}
	return keyHint("↑↓", "move", "⏎", "pick", "c", "check", "r", "read again", "tab", "jobs", "q", "quit")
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
	out := []string{"", " " + sFaint.Render("JOBS")}
	item := func(focused bool, icon, title, sub string) {
		bar := " "
		if focused {
			bar = sBar.Render("▌")
			title = sBold.Render(title)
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
	item(home, sTeal.Render("◆"), "Choose source", "add a source")
	for _, j := range m.jobs {
		s := j.snap()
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
			sub = s.summary()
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
		out = append(out, "", " "+sFaint.Render("SAVED IN KOMOLOS.YAML"))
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
		if (m.frame/6)%2 == 0 {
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
		return m.welcome(w)
	}
	r := m.report
	ready, needs := 0, 0
	for _, s := range r.Sessions {
		if s.Status.Usable() {
			ready++
		} else {
			needs++
		}
	}
	summary := strconv.Itoa(ready) + " ready"
	if needs > 0 {
		summary += ", " + strconv.Itoa(needs) + " to sign in"
	}
	how := "read from this machine's CLI logins"
	if r.Checked {
		how = "checked with each provider's own CLI"
	}
	out := []string{"", spread(" "+sTitle.Render("Choose source"), sAqua.Render(summary)+" ", w), " " + sDim.Render(how)}

	entries := m.entries()
	lw := 0
	for _, e := range entries {
		if e.kind == "session" || e.kind == "cloud" || e.kind == "missing" || e.kind == "server" || e.kind == "database" {
			lw = max(lw, lipgloss.Width(e.label))
		}
	}
	lw = min(lw, 34) + 2
	var list []string
	cursorAt, n := 0, 0
	for _, e := range entries {
		switch e.kind {
		case "section":
			list = append(list, "", " "+sFaint.Render("── ")+sSection.Render(e.label)+" "+sFaint.Render(strings.Repeat("─", max(3, min(w-8, 52)-lipgloss.Width(e.label)))))
		case "blank":
		case "text":
			for _, l := range wrap(e.label, w-8) {
				list = append(list, "       "+sDim.Render(l))
			}
		case "note":
			list = append(list, "       "+mark(e.mark)+" "+sAmber.Render(e.label))
		default:
			key, cur := "  ", "  "
			label, value := padR(e.label, lw), valueStyle(e.mark).Render(e.value)
			if e.selectable {
				key = fmt.Sprintf("%2d", n+1)
				if n == m.cursor {
					cur = sCursor.Render("❯ ")
					label = sBold.Render(label)
					key = sKey.Render(key)
					cursorAt = len(list)
				} else {
					key = sDim.Render(key)
				}
				n++
			} else {
				label, value = sDim.Render(label), sFaint.Render(e.value)
			}
			list = append(list, " "+cur+key+"  "+mark(e.mark)+"  "+label+value)
		}
	}
	foot := []string{""}
	if r.Checked {
		foot = append(foot, " "+sDim.Render("Each login was checked read-only through its provider's CLI."))
	} else {
		foot = append(foot, " "+sDim.Render("Nothing was sent anywhere. Press ")+sKey.Render("c")+sDim.Render(" to check each login with its provider."))
	}
	foot = append(foot, " "+sDim.Render("No credentials are copied, shown or stored."))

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
	all := append(append(out, list...), foot...)
	// Slide the list in, a few lines a frame, when it first appears.
	if shown := m.reveal[nil]; shown < len(all) {
		for i := shown; i < len(all); i++ {
			all[i] = ""
		}
	}
	return all
}

// welcome is the logo and the moving packets, shown while the first read
// runs.
func (m *Model) welcome(w int) []string {
	out := []string{""}
	for i, l := range strings.Split(ui.Logo, "\n") {
		c := gradient[(i+m.frame/3)%len(gradient)]
		if m.o.NoAnimation {
			c = gradient[i%len(gradient)]
		}
		out = append(out, "  "+lipgloss.NewStyle().Foreground(c).Bold(true).Render(l))
	}
	out = append(out, "")
	left, right, pathRow, dots := ui.Scene()
	p := m.frame % (dots + 2)
	if m.o.NoAnimation {
		p = 2
	}
	for i := range left {
		mid := strings.Repeat(" ", 2+2*dots+2)
		if i == pathRow {
			var b strings.Builder
			b.WriteString("  ")
			for d := 0; d < dots; d++ {
				switch {
				case d == p:
					b.WriteString(sAqua.Bold(true).Render("●"))
				case d == p-1:
					b.WriteString(sTeal.Render("•"))
				default:
					b.WriteString(sFaint.Render("∙"))
				}
				b.WriteString(" ")
			}
			b.WriteString(sDim.Render("▸ "))
			mid = b.String()
		}
		rc := sTeal
		if i == len(right)-1 {
			rc = sDim
		}
		out = append(out, "  "+lipgloss.NewStyle().Foreground(gradient[min(i, 4)]).Render(left[i])+mid+rc.Render(right[i]))
	}
	out = append(out, "", "  "+sTitle.Render("Welcome to Komolos. Let's bring your systems home."), "",
		"  "+m.spin()+"  "+shimmer(phrase(KindDiscover, m.frame)+"…", m.frame)+"  "+sDim.Render("the cloud and Kubernetes logins on this machine"))
	return out
}

// tracker is the stages of a source, filled in as each is saved.
func (m *Model) tracker(s snapshot) string {
	done := -1
	for i, st := range workspace.Stages {
		if st == s.stage {
			done = i
		}
	}
	var b strings.Builder
	b.WriteString(" ")
	for i, st := range workspace.Stages {
		name := stageName(st)
		if i > 0 {
			if i <= done {
				b.WriteString(sGreen.Render(" ━━ "))
			} else {
				b.WriteString(sFaint.Render(" ┄┄ "))
			}
		}
		switch {
		case i <= done:
			b.WriteString(sGreen.Render("● " + name))
		case i == done+1 && (s.state == Running || s.state == Waiting):
			dot := "◉"
			if (m.frame/5)%2 == 1 {
				dot = "○"
			}
			st := sAqua.Bold(true)
			if s.prompt != nil && s.prompt.final {
				st = sFinal
			}
			b.WriteString(st.Render(dot + " " + name))
		default:
			b.WriteString(sFaint.Render("○ " + name))
		}
	}
	return b.String()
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
		badge = m.spin() + " " + sDim.Render(ui.Duration(elapsed.Truncate(time.Second)))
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
		case j.Kind == KindFlow && s.stage == workspace.StagePlan:
			what = "plan saved"
		}
		badge = sGreen.Render("✓ "+what) + sDim.Render(" in "+ui.Duration(elapsed.Truncate(time.Second)))
	case Failed:
		badge = sRed.Render("✗ failed")
	}
	top := []string{"", spread(" "+sTitle.Render(m.addr(s.title)), badge+" ", w)}
	if j.Kind == KindFlow {
		top = append(top, m.tracker(s))
	}

	bottom := m.bottom(j, s, w)
	room := h - len(top) - len(bottom) - 1
	shown := min(m.reveal[j], len(s.lines))
	var body []string
	for _, l := range s.lines[:shown] {
		body = append(body, m.renderLine(l, w)...)
	}
	if len(body) > room {
		body = body[len(body)-max(room, 0):]
	}
	out := append(top, body...)
	for len(out) < h-len(bottom) {
		out = append(out, "")
	}
	return append(out, bottom...)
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
		return []string{"", " " + sFaint.Render("── ") + sSection.Render(l.label) + " " + sFaint.Render(strings.Repeat("─", max(3, min(w-8, 52)-lipgloss.Width(l.label))))}
	case kRow:
		return withValue("  "+mark(l.mark)+"  "+padR(l.label, labelW), valueStyle(l.mark), l.value)
	case kLine:
		return withValue("     "+sDim.Render(padR(l.label, labelW)), lipgloss.NewStyle(), l.value)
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
		return []string{"  " + sAqua.Render("❯") + "  " + sDim.Render(l.label) + "  " + sAqua.Bold(true).Render(l.value)}
	case kLive:
		return []string{"  " + m.spin() + "  " + padR(l.label, labelW) + sDim.Render(l.value)}
	}
	return []string{""}
}

// bottom is what sits under a job's lines: its question, its spinner, or
// how it ended.
func (m *Model) bottom(j *Job, s snapshot, w int) []string {
	if p := s.prompt; p != nil {
		return m.promptBox(p, w)
	}
	switch s.state {
	case Running:
		elapsed := ui.Duration(time.Since(s.started).Truncate(time.Second))
		line := " " + m.spin() + " " + shimmer(phrase(j.Kind, m.frame)+"…", m.frame)
		if s.status != "" {
			line += "  " + sDim.Render(s.status)
		}
		return []string{fit(line, w), " " + sFaint.Render("  "+elapsed+" · it keeps going while you look at other jobs (tab) or add a source (esc)")}
	case Done:
		if j.Kind == KindFlow {
			return []string{" " + sDim.Render("Press ") + sKey.Render("esc") + sDim.Render(" to add another source to this move, or ") + sKey.Render("tab") + sDim.Render(" for the other jobs.")}
		}
	}
	return nil
}

func (m *Model) promptBox(p *prompt, w int) []string {
	in := m.inputs[p]
	if in == nil {
		in = &input{}
		m.inputs[p] = in
	}
	inner := max(w-6, 20)
	var c []string
	title, border := sTitle, cTeal
	if p.final {
		title, border = sFinal, cFinal
	}
	c = append(c, title.Render(m.addr(p.question)))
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
			key := sDim.Render(strconv.Itoa(i + 1))
			if i == in.cursor {
				cur, label, key = sCursor.Render("❯ "), sCursor.Render(label), sKey.Render(strconv.Itoa(i+1))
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
		caret := sAqua.Render("█")
		if (m.frame/6)%2 == 1 {
			caret = " "
		}
		text := MaskSecrets(string(in.text))
		if lipgloss.Width(text) > inner-4 {
			text = "…" + ansi.TruncateLeft(text, lipgloss.Width(text)-(inner-5), "")
		}
		c = append(c, title.Render("› ")+text+caret)
		for _, l := range wrap(m.addr(p.hint), inner) {
			c = append(c, sDim.Render(l))
		}
	}
	bs := lipgloss.RoundedBorder()
	if p.final {
		bs = lipgloss.ThickBorder()
	}
	box := lipgloss.NewStyle().Border(bs).BorderForeground(border).Padding(0, 1).Width(inner + 2)
	return append(strings.Split(box.Render(strings.Join(c, "\n")), "\n"), "")
}

// partPane shows a part of the move that another terminal, or an earlier
// run, saved. It follows the file as that run saves.
func (m *Model) partPane(p workspace.Part, w int) []string {
	s := snapshot{title: p.Source.Label(), stage: p.Stage, state: Done}
	out := []string{"", spread(" "+sTitle.Render(p.Source.Label()), sDim.Render("saved "+ago(p.Updated))+" ", w), m.tracker(s), ""}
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
	for i, st := range p.Plan {
		row(strconv.Itoa(i+1)+"  "+st.Where, st.Text)
	}
	if p.Next != "" {
		out = append(out, "")
		out = append(out, m.renderLine(line{kind: kText, value: p.Next}, w)...)
	}
	out = append(out, "", " "+sFaint.Render("Saved by another run of komolos-agent on this move, in "+filepath.Base(workspace.Path(m.o.Dir))+". It updates here as that run saves."))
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
