package tui

import (
	"fmt"
	"strings"
	"time"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"

	"github.com/komolos-io/komolos-agent/internal/estate"
)

// The estate, drawn: the places read on the left, the databases found in
// a table, and the one under the cursor below it, in four tabs. Every
// number on it was read; what was not read says so.

const placesW = 32

// estateBody is the whole body of the home screen, h lines.
func (m *Model) estateBody(w, h int) []string {
	v := m.est
	view := v.es.View()
	pw := 0
	if w >= 118 {
		pw = placesW
	}
	rw := w - pw
	if pw > 0 {
		rw -= 2
	}
	var right []string
	if pw == 0 && v.places {
		right = m.placesPanel(view, rw, h)
	} else {
		right = m.databasesPane(view, rw, h)
	}
	right = rows(right, h)
	if pw == 0 {
		return right
	}
	left := rows(m.placesPanel(view, pw, h), h)
	out := make([]string, h)
	for i := range out {
		out[i] = fit(left[i], pw) + sLine.Render("│ ") + fit(right[i], rw)
	}
	return out
}

func sourceTag(kind string) string {
	switch kind {
	case estate.Kubernetes:
		return "k8s"
	case estate.AWS:
		return "aws"
	case estate.Machine:
		return ""
	case estate.Server:
		return "ssh"
	}
	return kind
}

func (m *Model) sourceIcon(s estate.Source) string {
	switch s.State {
	case estate.Read:
		return sGreen.Render("●")
	case estate.Partial:
		return sAmber.Render("●")
	case estate.Scanning, estate.Waiting:
		return m.spin()
	case estate.SignIn:
		return sAmber.Bold(true).Render("!")
	case estate.Failed:
		return sRed.Bold(true).Render("✗")
	}
	return sFaint.Render("○")
}

// placesPanel lists every place read, with what it found, then the jobs.
func (m *Model) placesPanel(view estate.View, w, h int) []string {
	v := m.est
	head := "  " + sFaint.Render("PLACES")
	if v.places {
		head = "  " + sStrong.Render("PLACES")
	}
	out := []string{head}
	places := placeList(view)
	v.placeCursor = min(v.placeCursor, max(len(places)-1, 0))
	for i, s := range places {
		bar, name := " ", sTitle.Render(s.Name)
		if v.place == s.ID {
			name = sStrong.Render(s.Name)
		}
		if v.places && i == v.placeCursor {
			bar = sStrong.Render("▌")
		}
		count := sFaint.Render("—")
		switch {
		case s.State == estate.SignIn:
			count = sAmber.Render("sign in")
		case s.State == estate.NotScanned && s.Kind == estate.Server:
			count = sFaint.Render("⏎ read")
		case s.State == estate.NotScanned:
			count = sFaint.Render("listed")
		case s.State == estate.Failed:
			count = sRed.Render("failed")
		case s.State == estate.Scanning:
			count = sFaint.Render("reading")
		case s.Found > 0:
			count = sTitle.Render(fmt.Sprint(s.Found))
		case len(s.Also) > 0 && s.State == estate.Read:
			count = sFaint.Render("same")
		case s.State == estate.Read || s.State == estate.Partial:
			count = sFaint.Render("0")
		}
		tag := ""
		if t := sourceTag(s.Kind); t != "" {
			tag = sFaint.Render(padR(t, 4))
		}
		left := bar + m.sourceIcon(s) + " " + tag + name
		out = append(out, spread(fit(left, w-lipgloss.Width(count)-2), count+" ", w))
		sub := s.Detail
		if s.Note != "" {
			sub = s.Note
		}
		if sub != "" {
			out = append(out, fit("       "+sFaint.Render(m.addr(sub)), w))
		}
	}
	if len(places) == 0 {
		out = append(out, "  "+m.spin()+sFaint.Render(" reading the logins"))
	}
	var jobs []string
	for _, j := range m.jobs {
		if j.Kind != KindFlow && j.Kind != KindSignIn {
			continue
		}
		s := j.brief()
		sub := s.status
		if s.state == Waiting {
			sub = sAmber.Render("needs you")
		}
		jobs = append(jobs, fit(" "+m.jobIcon(s)+" "+sDim.Render(m.addr(s.title))+"  "+sFaint.Render(sub), w))
	}
	if len(jobs) > 0 {
		out = append(out, "", "  "+sFaint.Render("JOBS")+sFaint.Render("  ctrl+k opens one"))
		out = append(out, jobs...)
	}
	if len(out) > h {
		out = out[:h]
	}
	return out
}

// column is one column of the table.
type column struct {
	head  string
	w     int
	right bool
}

func (m *Model) columns(rw int, rows []estate.Database) []column {
	nameW := 10
	for _, d := range rows {
		nameW = max(nameW, lipgloss.Width(d.Name))
	}
	nameW = min(nameW, 22)
	cols := []column{{"", 3, false}, {"ENGINE", 18, false}, {"NAME", nameW + 2, false}, {"FOUND IN", 0, false},
		{"SIZE", 10, true}, {"CPU", 14, false}, {"STATUS", 12, false}}
	fixed := func() int {
		n := 0
		for _, c := range cols {
			n += c.w
		}
		return n
	}
	for _, drop := range []string{"CPU", "STATUS", "SIZE"} {
		if rw-fixed() >= 26 {
			break
		}
		for i, c := range cols {
			if c.head == drop {
				cols = append(cols[:i], cols[i+1:]...)
				break
			}
		}
	}
	for i := range cols {
		if cols[i].head == "FOUND IN" {
			cols[i].w = max(rw-fixed(), 12)
		}
	}
	return cols
}

func (m *Model) cell(col column, d estate.Database, selected bool) string {
	switch col.head {
	case "":
		bar := " "
		if selected {
			bar = sStrong.Render("▌")
		}
		return bar + statusDot(d) + " "
	case "ENGINE":
		e := estate.EngineName(d.Engine)
		if d.Version != "" {
			e += " " + d.Version
		}
		if !d.Moves {
			return sDim.Render(e)
		}
		return sAccent.Render(e)
	case "NAME":
		if selected {
			return sStrong.Render(d.Name)
		}
		return sTitle.Render(d.Name)
	case "FOUND IN":
		// The name is in its own column: the path's last step keeps only
		// what kind of workload it is.
		path := d.Place.Path()
		if n := len(path); n > 1 {
			path[n-1] = strings.TrimSuffix(path[n-1], "/"+d.Name)
		}
		tag := sourceTag(d.Place.Kind)
		if tag == "" {
			return m.trail(path)
		}
		return sFaint.Render(padR(tag, 4)) + m.trail(path)
	case "SIZE":
		if d.SizeBytes <= 0 {
			return sFaint.Render("—")
		}
		return sTitle.Render(estate.Bytes(d.SizeBytes))
	case "CPU":
		sr, ok := d.Metric("cpu")
		if !ok || len(sr.Points) == 0 {
			return sFaint.Render("—")
		}
		last, _ := sr.Last()
		if len(sr.Points) < 2 {
			return strings.Repeat(" ", 8) + sDim.Render(amount(last, sr.Unit))
		}
		return spark(sr.Points, 7, sr.Max) + " " + sDim.Render(amount(last, sr.Unit))
	case "STATUS":
		st := sDim
		switch {
		case !d.Healthy && (strings.Contains(d.Status, "Crash") || d.Status == "failed" || d.Status == "incompatible-parameters"):
			st = sRed
		case !d.Healthy:
			st = sAmber
		}
		return st.Render(d.Status)
	}
	return ""
}

func statusDot(d estate.Database) string {
	switch {
	case d.Healthy:
		return sGreen.Render("●")
	case strings.Contains(d.Status, "Crash") || d.Status == "failed":
		return sRed.Render("●")
	}
	return sAmber.Render("●")
}

// trail is a place's path, each step apart.
func (m *Model) trail(path []string) string {
	parts := make([]string, len(path))
	for i, p := range path {
		parts[i] = sDim.Render(m.addr(p))
	}
	return strings.Join(parts, sLine.Render(" › "))
}

func (m *Model) databasesPane(view estate.View, w, h int) []string {
	v := m.est
	rows := m.rowsNow(view)
	cur := m.cursorIn(rows)
	out := []string{m.summary(view, rows, w)}
	if len(rows) == 0 {
		msg := "Nothing found yet."
		switch {
		case v.scanning:
			msg = "Reading every place there is a login for…"
		case len(v.filter) > 0 || v.place != "":
			msg = "None match. esc shows all."
		case view.Done:
			msg = "No database was found where this machine has a login. The places read are on the left; tab moves to them."
		}
		out = append(out, "")
		for _, l := range wrap(msg, w-4) {
			out = append(out, "  "+sDim.Render(l))
		}
		return out
	}
	cols := m.columns(w, rows)
	var head strings.Builder
	for _, c := range cols {
		t := c.head
		if c.right {
			t = strings.Repeat(" ", max(c.w-len(t)-2, 0)) + t
		}
		head.WriteString(fit(sFaint.Render(t), c.w))
	}
	out = append(out, head.String())
	tableH := min(len(rows), max((h-2)*2/5, 3))
	if h < 16 {
		tableH = min(len(rows), max(h-8, 2))
	}
	if cur < v.top {
		v.top = cur
	}
	if cur >= v.top+tableH {
		v.top = cur - tableH + 1
	}
	v.top = max(min(v.top, len(rows)-tableH), 0)
	for i := v.top; i < v.top+tableH && i < len(rows); i++ {
		var b strings.Builder
		for _, c := range cols {
			s := m.cell(c, rows[i], i == cur)
			if c.head == "" {
				b.WriteString(fit(s, c.w))
				continue
			}
			if c.right {
				s = strings.Repeat(" ", max(c.w-2-lipgloss.Width(s), 0)) + s
			}
			b.WriteString(fit(s, c.w-2) + "  ")
		}
		out = append(out, b.String())
	}
	more := ""
	if len(rows) > tableH {
		more = fmt.Sprintf(" %d–%d of %d ", v.top+1, min(v.top+tableH, len(rows)), len(rows))
	}
	out = append(out, sLine.Render(strings.Repeat("─", max(w-lipgloss.Width(more)-2, 0)))+sFaint.Render(more))
	if cur >= 0 {
		out = append(out, m.detail(view, rows[cur], w, h-len(out))...)
	}
	return out
}

// summary is the line above the table: what was found, and how it is
// being looked at.
func (m *Model) summary(view estate.View, rows []estate.Database, w int) string {
	v := m.est
	places := 0
	for _, s := range view.Sources {
		if s.State == estate.Read || s.State == estate.Partial {
			places++
		}
	}
	moves := 0
	var size int64
	for _, d := range view.Databases {
		if d.Moves {
			moves++
		}
		size += max(d.SizeBytes, 0)
	}
	parts := []string{sTitle.Render(plural(len(view.Databases), "database", "databases")) + sDim.Render(" in "+plural(places, "place", "places"))}
	if moves > 0 {
		parts = append(parts, sDim.Render(fmt.Sprintf("%d moved by this version", moves)))
	}
	if size > 0 {
		parts = append(parts, sDim.Render(estate.Bytes(size)+" in all"))
	}
	if v.place != "" {
		for _, s := range view.Sources {
			if s.ID == v.place {
				parts = append(parts, sStrong.Render("only "+s.Name)+sFaint.Render(" (esc: all)"))
			}
		}
	}
	if v.sort != 0 {
		parts = append(parts, sFaint.Render("by "+sortNames[v.sort]))
	}
	left := " " + strings.Join(parts, sLine.Render("  ·  "))
	if v.filtering || len(v.filter) > 0 {
		f := sStrong.Render("/") + string(v.filter)
		if v.filtering {
			f += lipgloss.NewStyle().Reverse(true).Render(" ")
		}
		return spread(left, f+fmt.Sprintf(sFaint.Render("  %d shown "), len(rows)), w)
	}
	return fit(left, w)
}

// detail is the database under the cursor, in tabs.
func (m *Model) detail(view estate.View, d estate.Database, w, h int) []string {
	v := m.est
	live, connected := view.Live[d.ID]
	title := " " + sTitle.Render(d.Name) + "  " + sDim.Render(estate.EngineName(d.Engine)+" "+d.Version+" · "+d.Kind)
	var tabs []string
	for i, t := range tabNames {
		label := sFaint.Render(t)
		if i == v.tab {
			label = sStrong.Underline(true).Render(t)
		}
		if i == 3 && connected {
			label = liveDot(m, live) + " " + label
		}
		tabs = append(tabs, label)
	}
	// The tabs always show; a long title gives way.
	right := strings.Join(tabs, "   ") + " "
	out := []string{spread(fit(title, max(w-lipgloss.Width(right)-2, 8)), right, w), ""}
	var body []string
	switch v.tab {
	case 0:
		body = m.overview(view, d, w)
	case 1:
		body = m.metrics(d, w)
	case 2:
		body = m.howFound(view, d, w)
	case 3:
		body = m.liveTab(d, live, connected, w)
	}
	return append(out, rows(body, max(h-2, 0))...)
}

func liveDot(m *Model, l estate.LiveView) string {
	switch l.State {
	case "live":
		return sGreen.Render("●")
	case "connecting":
		return m.spin()
	case "failed":
		return sRed.Render("✗")
	}
	return sFaint.Render("○")
}

// kv is a labelled line, its value wrapped under itself.
func kv(label, value string, w int) []string {
	const lw = 12
	var out []string
	for i, l := range wrap(value, max(w-lw-2, 10)) {
		lab := strings.Repeat(" ", lw)
		if i == 0 {
			lab = sFaint.Render(padR(label, lw))
		}
		out = append(out, "  "+lab+l)
	}
	return out
}

func (m *Model) overview(view estate.View, d estate.Database, w int) []string {
	leftW := w
	var charts []string
	if w >= 100 && len(d.Series) > 0 {
		leftW = w * 3 / 5
		charts = m.sideCharts(d, w-leftW-2)
	}
	var out []string
	out = append(out, kv("Where", ansi.Strip(m.trail(d.Place.Path())), leftW)...)
	if where := placeDetail(d.Place); where != "" {
		out = append(out, kv("", m.addr(where), leftW)...)
	}
	if way := wayIn(d); way != "" {
		out = append(out, kv("Way in", m.addr(way), leftW)...)
	}
	if l := loginLine(d.Login); l != "" {
		out = append(out, kv("Login", l, leftW)...)
	}
	out = append(out, kv("Status", d.Status, leftW)...)
	for _, f := range d.Facts {
		if f.Name == "Endpoint" || f.Name == "Service" && strings.Contains(wayIn(d), "svc/") {
			continue // said under Way in
		}
		val := m.addr(f.Value)
		if f.Use >= 0 {
			val = meter(f.Use, 10) + " " + val
		}
		out = append(out, kv(f.Name, val, leftW)...)
	}
	if !d.Moves {
		out = append(out, "", "  "+sAmber.Render("!")+" "+sDim.Render(estate.EngineName(d.Engine)+" is found and listed; this version moves PostgreSQL."))
	}
	if len(charts) == 0 {
		return out
	}
	n := max(len(out), len(charts))
	merged := make([]string, n)
	for i := range merged {
		l, r := "", ""
		if i < len(out) {
			l = out[i]
		}
		if i < len(charts) {
			r = charts[i]
		}
		merged[i] = fit(l, leftW) + "  " + r
	}
	return merged
}

func placeDetail(p estate.Place) string {
	var parts []string
	switch p.Kind {
	case estate.Kubernetes:
		if p.Cluster != "" {
			parts = append(parts, "cluster "+p.Cluster)
		}
		if p.Server != "" {
			parts = append(parts, "API "+p.Server)
		}

	case estate.AWS:
		parts = append(parts, "account "+p.Account)
		if p.Zone != "" {
			parts = append(parts, "zone "+p.Zone)
		}
		if p.Network != "" {
			parts = append(parts, p.Network)
		}
	case estate.Server, estate.Machine:
		if p.Host != "" {
			parts = append(parts, p.Host)
		}
	}
	return strings.Join(parts, " · ")
}

func wayIn(d estate.Database) string {
	r := d.Route
	switch {
	case r.Forward != "" && strings.HasPrefix(r.Forward, "svc/"):
		return fmt.Sprintf("%s:%d in the cluster; from here through kubectl port-forward", r.Forward, r.Port)
	case r.Forward != "":
		return fmt.Sprintf("%s port %d; from here through kubectl port-forward", r.Forward, r.Port)
	case r.Host != "":
		s := r.Address()
		if r.Public != nil {
			if *r.Public {
				s += " · reachable from the internet"
			} else {
				s += " · inside its network only"
			}
		}
		return s
	}
	return ""
}

func loginLine(l estate.Login) string {
	var parts []string
	if l.User != "" {
		s := l.User
		if l.Database != "" {
			s += " on " + l.Database
		}
		parts = append(parts, s)
	}
	if l.PasswordIn != "" {
		parts = append(parts, "password in "+l.PasswordIn)
	}
	return strings.Join(parts, " · ")
}

// seriesLabel names a series for people.
func seriesLabel(s estate.Series) string {
	switch s.Name {
	case "cpu":
		return "CPU"
	case "memory":
		return "Memory"
	case "connections":
		return "Connections"
	case "free storage":
		return "Free storage"
	case "volume":
		return "Volume used"
	case "read iops":
		return "Reads"
	case "write iops":
		return "Writes"
	case "transactions":
		return "Transactions"
	case "rows read":
		return "Rows read"
	case "rows written":
		return "Rows written"
	}
	return s.Name
}

// span says where a series was read and over how long; a short one says
// how many readings it has, so a graph that has barely begun is not taken
// for a flat line.
func span(s estate.Series) string {
	if len(s.Points) < 12 && s.Step > 0 {
		return fmt.Sprintf("%s · %s, every %s", s.From, plural(len(s.Points), "reading", "readings"), estate.Age(s.Step))
	}
	d := time.Duration(len(s.Points)) * s.Step
	if d <= 0 {
		return s.From
	}
	return s.From + ", last " + estate.Age(d)
}

// sideCharts are up to three small graphs beside the overview.
func (m *Model) sideCharts(d estate.Database, w int) []string {
	var out []string
	for i, s := range d.Series {
		if i == 3 {
			break
		}
		last, _ := s.Last()
		left := sDim.Render(seriesLabel(s)) + "  " + sTitle.Render(amount(last, s.Unit))
		from := span(s)
		if lipgloss.Width(left)+len(from)+2 > w {
			from = s.From
		}
		out = append(out, spread(left, sFaint.Render(from), w))
		out = append(out, graph(s.Points, w, 2, s.Max)...)
	}
	return out
}

func (m *Model) metrics(d estate.Database, w int) []string {
	if len(d.Series) == 0 {
		why := "No numbers were read for it."
		switch d.Place.Kind {
		case estate.Kubernetes:
			why += " CPU and memory come from metrics-server (kubectl top)" + factNote(d, "CPU now") + "."
		case estate.AWS:
			why += " They come from CloudWatch" + factNote(d, "Metrics") + "."
		}
		why += " Connecting (c) reads the database's own."
		var out []string
		for _, l := range wrap(why, w-4) {
			out = append(out, "  "+sDim.Render(l))
		}
		return out
	}
	gw := w - 4
	var out []string
	for _, s := range d.Series {
		last, _ := s.Last()
		lo, hi := s.Points[0], s.Points[0]
		for _, p := range s.Points {
			lo, hi = min(lo, p), max(hi, p)
		}
		head := sTitle.Render(seriesLabel(s)) + "  " + sStrong.Render(amount(last, s.Unit)) +
			sFaint.Render(fmt.Sprintf("  low %s  high %s", amount(lo, s.Unit), amount(hi, s.Unit)))
		out = append(out, spread("  "+head, sFaint.Render(span(s))+" ", w))
		for _, l := range graph(s.Points, gw, 3, s.Max) {
			out = append(out, "  "+l)
		}
	}
	return out
}

func factNote(d estate.Database, name string) string {
	if v := d.Fact(name); v != "" {
		return "; " + v
	}
	return ""
}

func (m *Model) howFound(view estate.View, d estate.Database, w int) []string {
	var src estate.Source
	for _, s := range view.Sources {
		if s.ID == d.Place.Source {
			src = s
		}
	}
	via := map[string]string{
		estate.Kubernetes: "kubeconfig context", estate.AWS: "AWS profile", estate.Machine: "this machine", estate.Server: "SSH host",
	}[d.Place.Kind]
	var out []string
	out = append(out, kv("Through", via+" "+src.Name+sep(m.addr(src.Detail)), w)...)
	for i, h := range d.How {
		label := ""
		if i == 0 {
			label = "Seen as"
		}
		out = append(out, kv(label, m.addr(h), w)...)
	}
	if len(src.Ran) > 0 {
		out = append(out, "")
		out = append(out, "  "+sFaint.Render(fmt.Sprintf("READ WITH  (%s, %s ago)", plural(len(src.Ran), "command", "commands"), estate.Age(time.Since(src.At)))))
		shown := src.Ran
		if len(shown) > 6 {
			shown = append(shown[:5:5], fmt.Sprintf("… and %d more, in komolos.yaml with --scan --json", len(src.Ran)-5))
		}
		for _, r := range shown {
			out = append(out, fit("  "+sDim.Render(m.addr(r)), w))
		}
	}
	if len(src.Also) > 0 {
		out = append(out, kv("Also", "the same place is reached by "+strings.Join(src.Also, ", "), w)...)
	}
	out = append(out, "", "  "+sFaint.Render("Read only, with this machine's own logins. Nothing was sent to Komolos."))
	return out
}

func sep(s string) string {
	if s == "" {
		return ""
	}
	return " · " + s
}

func (m *Model) liveTab(d estate.Database, l estate.LiveView, connected bool, w int) []string {
	if !connected {
		msg := "Not connected. c opens the form: a read-only session for the database's own numbers, every 2 seconds."
		if d.Engine != "postgresql" {
			msg = "This version reads live numbers from PostgreSQL only. " + estate.EngineName(d.Engine) + " shows what its platform reports."
		}
		var out []string
		for _, s := range wrap(msg, w-4) {
			out = append(out, "  "+sDim.Render(s))
		}
		return out
	}
	var out []string
	for _, s := range l.Steps {
		out = append(out, "  "+sGreen.Render("✓")+" "+sDim.Render(m.addr(s)))
	}
	switch l.State {
	case "connecting":
		return append(out, "  "+m.spin()+" "+sDim.Render("connecting"))
	case "failed":
		out = append(out, "  "+sRed.Bold(true).Render("✗")+" "+sRed.Render(m.addr(l.Error)))
		return append(out, "", "  "+sFaint.Render("c to try again with other details"))
	case "closed":
		return append(out, "  "+sFaint.Render("closed"))
	}
	if l.Samples == 0 {
		return append(out, "  "+m.spin()+" "+sDim.Render("reading"))
	}
	s := l.Snap
	out = out[:0]
	tls := "not encrypted"
	if l.TLS {
		tls = "TLS"
	}
	role := "primary"
	if s.InRecovery {
		role = "standby"
	}
	head := sGreen.Render("●") + " " + sTitle.Render("live") + sDim.Render(fmt.Sprintf("  read-only · %s · %s as %s · %s · up %s",
		tls, s.Database, s.User, role, estate.Age(s.Uptime)))
	out = append(out, spread(" "+head, sFaint.Render(fmt.Sprintf("%d reads, every 2 s ", l.Samples)), w))

	// row is a labelled line that is not wrapped, so columns stay in line.
	row := func(label, content string) string {
		return fit("  "+sFaint.Render(padR(label, 12))+content, w)
	}
	find := func(name string) estate.Series {
		for _, sr := range l.Series {
			if sr.Name == name {
				return sr
			}
		}
		return estate.Series{}
	}
	tx, rr, rw := find("transactions"), find("rows read"), find("rows written")
	half := max((w-6)/2, 10)
	rrNow, _ := rr.Last()
	rwNow, _ := rw.Last()
	out = append(out, "",
		fit("  "+padR(sDim.Render("Transactions  ")+sStrong.Render(count(s.TPS)+"/s"), half+2)+"  "+
			sDim.Render("Rows  ")+sStrong.Render(count(rrNow)+"/s")+sDim.Render(" read  ")+sStrong.Render(count(rwNow)+"/s")+sDim.Render(" written"), w))
	gt, gr := graph(tx.Points, half, 3, 0), graph(rr.Points, half, 3, 0)
	for i := range gt {
		right := ""
		if i < len(gr) {
			right = gr[i]
		}
		out = append(out, fit("  "+gt[i]+"  "+right, w))
	}
	out = append(out, "")

	c := s.Conns
	use := 0.0
	if c.Max > 0 {
		use = float64(c.Total) / float64(c.Max)
	}
	conns := fmt.Sprintf("%s %d of %d · %d active · %d idle", meter(use, 16), c.Total, c.Max, c.Active, c.Idle)
	if c.IdleTx > 0 {
		conns += " · " + sAmber.Render(fmt.Sprintf("%d idle in a transaction", c.IdleTx))
	}
	if c.Waiting > 0 {
		conns += " · " + sAmber.Render(fmt.Sprintf("%d waiting on a lock", c.Waiting))
	}
	out = append(out, row("Connections", conns))
	if s.CacheHit >= 0 {
		out = append(out, row("Cache hits", fmt.Sprintf("%s %.1f%%", goodMeter(s.CacheHit/100, 16), s.CacheHit)))
	}
	if len(s.Databases) > 0 {
		var parts []string
		for i, db := range s.Databases {
			if i == 4 {
				parts = append(parts, fmt.Sprintf("%d more", len(s.Databases)-4))
				break
			}
			parts = append(parts, db.Name+" "+sDim.Render(estate.Bytes(db.Bytes)))
		}
		out = append(out, row("Databases", strings.Join(parts, sLine.Render(" · "))))
	}
	if len(s.Largest) > 0 {
		top := s.Largest[0].Bytes
		nameW := 0
		for _, t := range s.Largest {
			nameW = max(nameW, lipgloss.Width(t.Name))
		}
		nameW = min(nameW, 32)
		for i, t := range s.Largest {
			label := ""
			if i == 0 {
				label = "Largest"
			}
			share := 0.0
			if top > 0 {
				share = float64(t.Bytes) / float64(top)
			}
			out = append(out, row(label, sAccent.Render(bar(share, 12))+" "+padR(fit(t.Name, nameW), nameW)+
				fmt.Sprintf(" %9s  ", estate.Bytes(t.Bytes))+sDim.Render(count(float64(t.Rows))+" rows")))
		}
	}
	out = append(out, row("Replication", fmt.Sprintf("wal_level %s · %d of %d slots · %d of %d senders",
		s.WALLevel, s.Slots, s.MaxSlots, s.Senders, s.MaxSenders)))
	for _, r := range s.Replicas {
		out = append(out, row("", sDim.Render(fmt.Sprintf("%s %s, %s behind", m.addr(r.Addr), r.State, estate.Bytes(r.LagBytes)))))
	}
	// What passed is one line of names; what needs a decision has a line
	// of its own, with what to do.
	var passed []string
	label := "For a move"
	for _, c := range s.Ready {
		if c.State == "pass" {
			passed = append(passed, c.Name)
		}
	}
	if len(passed) > 0 {
		out = append(out, row(label, sGreen.Render("✓ ")+sDim.Render(strings.Join(passed, " · "))))
		label = ""
	}
	for _, c := range s.Ready {
		mk := map[string]string{"warn": sAmber.Render("! "), "fail": sRed.Bold(true).Render("✗ ")}[c.State]
		if c.State == "pass" {
			continue
		}
		if mk == "" {
			mk = sFaint.Render("? ")
		}
		out = append(out, row(label, mk+padR(c.Name, 18)+sDim.Render(c.Value)))
		label = ""
		if c.Fix != "" {
			for _, f := range wrap(c.Fix, w-18) {
				out = append(out, row("", "  "+sFaint.Render(f)))
			}
		}
	}
	if len(s.Extensions) > 0 {
		out = append(out, kv("Extensions", strings.Join(s.Extensions, ", "), w)...)
	}
	for _, u := range s.Unread {
		out = append(out, kv("Not read", sAmber.Render(u), w)...)
	}
	return out
}

// helpBox lists every key of the estate.
func (m *Model) helpBox(w int) []string {
	inner := min(w-8, 66)
	keys := [][2]string{
		{"↑↓  j k", "move through the databases"},
		{"⏎  c", "connect: the database's own numbers, live"},
		{"x", "close that connection"},
		{"←→  1–4", "Overview, Metrics, How found, Live"},
		{"tab", "the places read; ⏎ on one shows only its databases"},
		{"/", "filter by any word: name, engine, cluster, region"},
		{"s", "sort: what moves, size, name, place"},
		{"r", "read every place again"},
		{"m", "start a move of the database under the cursor"},
		{"ctrl+r", "show hosts and users in full"},
		{"ctrl+k", "every command"},
		{"q", "quit"},
	}
	c := []string{sTitle.Render("Keys"), ""}
	for _, k := range keys {
		c = append(c, sStrong.Render(padR(k[0], 10))+sDim.Render(k[1]))
	}
	c = append(c, "", sFaint.Render("Any key closes this."))
	box := lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(cAccent).Padding(0, 1).Width(inner + 2)
	return strings.Split(box.Render(strings.Join(c, "\n")), "\n")
}
