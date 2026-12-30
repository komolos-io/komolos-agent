package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/komolos-io/komolos-agent/internal/dbcheck"
	"github.com/komolos-io/komolos-agent/internal/pglive"
	"github.com/komolos-io/komolos-agent/internal/pgverify"
	"github.com/komolos-io/komolos-agent/internal/precheck"
	"github.com/komolos-io/komolos-agent/internal/ui"
	"github.com/komolos-io/komolos-agent/internal/workspace"
)

// The independent check around a server-to-server move. The copy
// (internal/pglive) is one thing; whether it may be believed is another, and
// is decided here from what is read off both databases (internal/pgverify):
//
//   - before the copy, the source's structure is read and fingerprinted;
//   - while it copies, a change to the source's tables stops it;
//   - at the cutover question, the two structures are compared and anything
//     missing, different or not being copied holds the cutover back;
//   - with writes paused and before the destination is opened, the rows are
//     compared. A difference ends the cutover and the source takes writes
//     again;
//   - the outcome of each is written to a report.

// newPGReader reads one side for the check; tests can replace it.
var newPGReader = func(t dbcheck.Target, db string) pgverify.Reader {
	return pgverify.Server{Target: t, Database: db}
}

// driftEvery is how often the source's structure is read while it copies;
// compareLimit is how many bytes are read whole at cutover (0: the default).
var (
	driftEvery   = 20 * time.Second
	compareLimit = int64(0)
)

// comparePerSecond is a careful guess at how fast rows are compared, for the
// pause shown before the cutover.
const comparePerSecond = 60 << 20

type guard struct {
	src, dst      pgverify.Reader
	db            string
	start, loaded *pgverify.Inventory
	now, dest     *pgverify.Inventory
	plan          pgverify.RowPlan
	ready, rows   []pgverify.Check
	tables        []pgverify.TableRows
}

// loadWatcher reads the destination's structure right after it is made, so a
// change someone makes to it later is seen.
type loadWatcher struct {
	pgConn
	after func(context.Context)
}

func (w loadWatcher) LoadSchema(ctx context.Context, r io.Reader) error {
	err := w.pgConn.LoadSchema(ctx, r)
	if err == nil {
		w.after(ctx)
	}
	return err
}

// watch wraps the destination of the copy.
func (g *guard) watch(dst pgConn) pgConn {
	return loadWatcher{dst, func(ctx context.Context) {
		if inv, err := pgverify.Take(ctx, g.dst); err == nil {
			g.loaded = inv
		}
	}}
}

// begin reads the source before anything is copied.
func (g *guard) begin(ctx context.Context) (err error) {
	g.start, err = pgverify.Take(ctx, g.src)
	return err
}

// errChanged is a change to the source's tables while it was being copied.
type errChanged struct{ what []pgverify.Change }

func (e errChanged) Error() string {
	names := make([]string, len(e.what))
	for i, c := range e.what {
		names[i] = c.String()
	}
	return "the source's tables changed during the copy: " + pgverify.Few(names) + ". Leave them as they are until the move is done"
}

// during runs f, the copy, and stops it when the source's tables change:
// rows of a table or column the destination does not have cannot arrive, and
// the copy would wait for them for ever.
func (g *guard) during(ctx context.Context, f func(context.Context) error) error {
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(driftEvery):
			}
			now, err := pgverify.Take(ctx, g.src)
			if err != nil {
				continue // the source is busy or away; the copy itself says so
			}
			if ch := pgverify.BreaksCopy(pgverify.Drift(g.start, now)); len(ch) > 0 {
				stop(errChanged{ch})
				return
			}
		}
	}()
	err := f(ctx)
	var changed errChanged
	if err != nil && errors.As(context.Cause(ctx), &changed) {
		return changed
	}
	return err
}

// fill fills the saved views on the destination: only their definition is
// copied. One can read from another, so it goes round until none is left or
// none can be filled; what stays empty is said at the cutover question.
func (g *guard) fill(ctx context.Context, dst pgConn, t term) {
	inv, err := pgverify.Take(ctx, g.dst)
	if err != nil {
		return
	}
	left := pgverify.Empty(g.start, inv)
	if len(left) == 0 {
		return
	}
	l := t.Start("Saved views", "filling "+pgverify.Few(left))
	total := len(left)
	for again := true; again && len(left) > 0; {
		again = false
		var still []string
		for _, v := range left {
			if dst.Exec(ctx, "REFRESH MATERIALIZED VIEW "+v) == nil {
				again = true
			} else {
				still = append(still, v)
			}
		}
		left = still
	}
	if len(left) > 0 {
		l.Done(ui.Warn, "still empty: "+pgverify.Few(left))
		return
	}
	l.Done(ui.OK, fmt.Sprintf("%d filled", total))
}

// check compares both sides as they are now, for the cutover question.
func (g *guard) check(ctx context.Context) []pgverify.Check {
	var err1, err2 error
	g.now, err1 = pgverify.Take(ctx, g.src)
	g.dest, err2 = pgverify.Take(ctx, g.dst)
	if err := errors.Join(err1, err2); err != nil {
		g.ready = []pgverify.Check{{Name: "Structure", Status: pgverify.NotChecked, Detail: "could not be read: " + firstLine(err.Error())}}
		return g.ready
	}
	g.ready = pgverify.Ready(pgverify.Before{Start: g.start, Now: g.now, Loaded: g.loaded, Dest: g.dest, Database: g.db})
	g.plan = pgverify.PlanRows(g.now, g.dest, compareLimit)
	return g.ready
}

// promise says what will be compared while writes are paused, and about how
// long that takes.
func (g *guard) promise() (ui.Mark, string) {
	sampled, counted := g.plan.By(pgverify.Sampled), g.plan.By(pgverify.Counted)
	pause := "about " + ui.Duration((2+time.Duration(g.plan.Bytes/comparePerSecond))*time.Second)
	s := "writes pause " + pause + " while every row is compared"
	if len(sampled)+len(counted) == 0 {
		return ui.Item, s
	}
	s = "writes pause " + pause + " while rows are compared"
	if len(sampled) > 0 {
		s += fmt.Sprintf(" · only the first and last %d of %s", pgverify.SampleRows, pgverify.Few(sampled))
	}
	if len(counted) > 0 {
		s += " · " + pgverify.Few(counted) + " only counted"
	}
	return ui.Warn, s
}

// compare reads the rows of both sides. Writes are paused on the source and
// the destination is not open yet, so any difference is a real one, and an
// error here ends the cutover.
func (g *guard) compare(ctx context.Context, l ui.Progress) (string, error) {
	tables, checks, err := pgverify.Rows(ctx, g.src, g.dst, g.plan, func(done, total int) {
		l.Set(fmt.Sprintf("rows  ·  %d of %d tables", done, total))
	})
	g.tables, g.rows = tables, checks
	if err != nil {
		return "", fmt.Errorf("the rows could not be compared: %w", err)
	}
	for _, c := range pgverify.Holds(checks) {
		if c.Name != pgverify.CountedTables {
			return "", fmt.Errorf("the destination does not match: %s, %s", strings.ToLower(c.Name), c.Detail)
		}
	}
	return checks[0].Detail, nil
}

// verdict is the outcome of everything that was checked. counts is the copy's
// own count of each table after the destination opened.
func (g *guard) verdict(c *pglive.Copy) (pgverify.Status, []pgverify.Check) {
	all := append(append([]pgverify.Check{}, g.ready...), g.rows...)
	skip := map[string]bool{}
	if g.now != nil {
		for _, t := range g.now.Unlogged() {
			skip[t] = true
		}
	}
	var off []string
	for _, t := range c.Tables {
		if t.SourceRows != t.DestRows && !skip[t.Table] {
			off = append(off, fmt.Sprintf("%s (%d and %d)", t.Table, t.SourceRows, t.DestRows))
		}
	}
	n := pgverify.Check{Name: "Second count", Status: pgverify.Pass, Detail: "every table has the same number of rows"}
	switch {
	case len(off) > 0:
		n.Status, n.Detail, n.Items = pgverify.Fail, "different: "+pgverify.Few(off), off
	case c.Verified == "not-checked" || c.Verified == "":
		n.Status, n.Optional, n.Detail = pgverify.NotChecked, true, "could not be repeated after opening"
	}
	all = append(all, n)
	return pgverify.Verdict(all), all
}

// left is what still needs the engineer after a move, from the checks that
// are not a pass.
func left(cs []pgverify.Check) []pgverify.Check {
	var out []pgverify.Check
	for _, c := range cs {
		if c.Status != pgverify.Pass {
			out = append(out, c)
		}
	}
	return out
}

// quiet shows the copy's steps on the screen one at a time: a step that is
// only a step disappears when it went well and stays when it did not. The
// report has all of them.
type quiet struct {
	term
	hide map[string]bool
	// failed is what the last step that failed said, so it is not said twice.
	failed *string
}

var copySteps = map[string]bool{"Schema": true, "Replication": true, "Catching up": true, "Drain": true, "Sequences": true, "Verify": true, "Writes paused": true}

func (q quiet) Row(m ui.Mark, label, v string) {
	if m != ui.OK || !q.hide[label] {
		q.term.Row(m, label, v)
	}
}

func (q quiet) Start(label, status string) ui.Progress {
	return step{q.term.Start(label, status), q.hide[label], q.failed}
}

type step struct {
	ui.Progress
	hide   bool
	failed *string
}

func (s step) Done(m ui.Mark, v string) {
	if c, ok := s.Progress.(interface{ Clear() }); ok && s.hide && m == ui.OK {
		c.Clear()
		return
	}
	if m == ui.Fail {
		*s.failed = v
	}
	s.Progress.Done(m, v)
}

/* ---------- the early check, inside the guided flow ---------- */

// covered are the early check's findings the guided flow's own checks say
// already, and the ones it takes care of or asks about itself.
var covered = map[string]bool{"version": true, "change-log": true, "slots": true, "rights": true, "destination-version": true,
	"destination-rights": true, "destination-tables": true, "matviews": true, "other-databases": true}

// readTrouble runs the early check's queries over both sides.
func readTrouble(ctx context.Context, src, dst dbcheck.Side) ([]precheck.Finding, error) {
	read := func(t dbcheck.Target, db, sql string) (precheck.Facts, error) {
		var b strings.Builder
		if err := newPGReader(t, db).Read(ctx, sql, func(l string) { b.WriteString(l + "\n") }); err != nil {
			return nil, err
		}
		return precheck.Parse(b.String())
	}
	a, err := read(src.Target, src.Target.Database, precheck.SourceSQL())
	if err != nil {
		return nil, err
	}
	maint := "postgres"
	if len(dst.Catalog.Databases) > 0 && !contains(dst.Catalog.Databases, maint) {
		maint = dst.Catalog.Databases[0]
	}
	b, err := read(dst.Target, maint, precheck.DestSQL(src.Target.Database))
	if err != nil {
		return nil, err
	}
	return precheck.Findings(a, b, 0), nil
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// withTrouble adds what the early check found to the guided flow's checks.
func withTrouble(cs []dbcheck.Check, found []precheck.Finding) []dbcheck.Check {
	out := make([]dbcheck.Check, 0, len(cs)+len(found))
	for _, c := range cs {
		if c.Name != "Primary keys" { // the early check names the tables
			out = append(out, c)
		}
	}
	for _, f := range found {
		if covered[f.ID] {
			continue
		}
		c := dbcheck.Check{Name: f.Title, Detail: f.What}
		var fix []string
		for _, l := range f.Fix {
			fix = append(fix, strings.TrimSpace(l))
		}
		c.Fix = strings.Join(fix, "\n")
		switch f.Level {
		case precheck.Stop:
			c.Status = dbcheck.Fail
		case precheck.During:
			c.Status = dbcheck.Warn
		case precheck.Stays:
			c.Status, c.NotCopied = dbcheck.Warn, true
		default:
			c.Status = dbcheck.Note
			if f.ID == "no-key" { // the app would notice, so it is not only worth knowing
				c.Status = dbcheck.Warn
			}
		}
		out = append(out, c)
	}
	return out
}

/* ---------- the report ---------- */

// writeReport saves everything one run did and checked, as a file to keep or
// hand over. It holds no password and no row.
func (f *flow) writeReport(run *workspace.Run, g *guard, c *pglive.Copy, dst dbcheck.Side) {
	name := "komolos-report-" + run.ID + ".md"
	if err := os.WriteFile(filepath.Join(f.dir, name), []byte(reportText(run, g, c, f.part, dst)), 0o600); err != nil {
		f.t.Note(ui.Warn, "The report could not be written: "+err.Error())
		return
	}
	run.Report = name
}

func reportText(run *workspace.Run, g *guard, c *pglive.Copy, part *workspace.Part, dst dbcheck.Side) string {
	var b strings.Builder
	p := func(s string, a ...any) { fmt.Fprintf(&b, s+"\n", a...) }
	cell := func(s string) string { return strings.ReplaceAll(strings.ReplaceAll(s, "|", `\|`), "\n", " ") }
	head := map[string]string{"moved": "Moved", "moved-not-fully-checked": "Moved, not fully checked", "stopped": "Stopped, not moved", "failed": "Not moved"}[run.Result]
	p("# Move of %s\n", c.Database)
	p("**%s.** Check: %s.\n", head, or(run.Verdict, string(pgverify.NotChecked)))
	if run.Error != "" {
		p("Reason: %s\n", run.Error)
	}
	p("| | |\n|---|---|")
	p("| From | %s |", cell(part.Source.Database))
	p("| To | %s |", cell(dst.Target.String()))
	p("| Versions | %s to %s |", cell(part.Source.Version), cell(dst.Version()))
	p("| Run | %s, by %s |", run.ID, run.Owner)
	p("| Started | %s |", run.Started.Format("2 January 2006 15:04:05 MST"))
	if !run.Finished.IsZero() {
		p("| Finished | %s |", run.Finished.Format("2 January 2006 15:04:05 MST"))
	}
	p("| Copied | %s in %s, straight from %s |", ui.Bytes(run.SourceBytes), ui.Duration(time.Duration(run.CopySeconds*float64(time.Second))), run.Endpoint)
	p("| Changes while copying | %s |", pglive.HumanInt(run.ChangesDuring))
	if c.CutoverDone {
		p("| Writes paused | %.1f s |", run.PauseSeconds)
	}
	if run.StructureAtStart != "" {
		p("| Source structure at the start | %s |", run.StructureAtStart)
	}
	if run.StructureAtCutover != "" {
		p("| Source structure at cutover | %s |", run.StructureAtCutover)
	}
	p("\nThe run was carried out by komolos-agent %s on the machine named above, in the foreground.", version)
	if len(run.Checks) > 0 {
		p("\n## Checks\n\n| Result | What | Found |\n|---|---|---|")
		for _, x := range run.Checks {
			p("| %s | %s | %s |", x.Status, cell(x.Name), cell(x.Detail))
		}
		for _, x := range left(run.Checks) {
			p("\n### %s: %s\n", x.Name, x.Detail)
			if x.Fix != "" {
				p("%s\n", x.Fix)
			}
			for _, i := range x.Items {
				p("- `%s`", strings.ReplaceAll(i, "`", "'"))
			}
		}
	}
	if len(g.tables) > 0 {
		p("\n## Rows\n\n| Table | Compared | Source | Destination | Same |\n|---|---|---|---|---|")
		for _, t := range g.tables {
			same := "yes"
			if !t.Same {
				same = "NO"
			}
			p("| %s | %s | %s | %s | %s |", cell(t.Table), t.How, t.Source, t.Dest, same)
		}
	}
	var not []dbcheck.Check
	for _, x := range part.Checks {
		if x.NotCopied {
			not = append(not, x)
		}
	}
	if len(not) > 0 {
		p("\n## Not copied")
		for _, x := range not {
			p("\n### %s\n\n%s\n\n%s", x.Name, x.Detail, x.Fix)
		}
	}
	if len(run.SourceLeft) > 0 {
		p("\n## Left on the source\n")
		for _, s := range run.SourceLeft {
			p("- %s", s)
		}
	}
	if c.CutoverDone {
		p("\n## Going back\n\nThe source was kept, read-only, as it was at cutover. Until the app writes to the destination, going back loses nothing. After that, what was written there is not on the source, and komolos does not carry it back.")
	}
	return b.String()
}

func or(s, d string) string {
	if s == "" {
		return d
	}
	return s
}
