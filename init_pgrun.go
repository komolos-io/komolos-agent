package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"os/user"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/komolos-io/komolos-agent/internal/dbcheck"
	"github.com/komolos-io/komolos-agent/internal/pglive"
	"github.com/komolos-io/komolos-agent/internal/pgverify"
	"github.com/komolos-io/komolos-agent/internal/setup"
	"github.com/komolos-io/komolos-agent/internal/ui"
	"github.com/komolos-io/komolos-agent/internal/workspace"
)

// pgConn is one side of a server copy. pglive.Server in real runs; tests
// can replace newPGConn.
type pgConn interface {
	pglive.Conn
	ClientVersion(ctx context.Context) (int, error)
}

// newPGConn opens a side of a server copy: psql and pg_dump on this machine,
// connecting to t's database db.
var newPGConn = func(t dbcheck.Target, db string, source bool) pgConn {
	return pglive.Server{Target: t, Database: db, Source: source}
}

// pgDestination settles which database on the destination server the copy
// goes into: the one named in its address, or one with the source's name.
// When the server has none by that name yet, create is true and the copy
// creates it when it starts.
func (f *flow) pgDestination(src dbcheck.Side, dst *dbcheck.Side) (create bool) {
	if dst.Target.Database != "" || src.Target.Database == "" {
		return false
	}
	name := src.Target.Database
	dst.Target.Database = name
	if !dst.Catalog.Read {
		return false
	}
	if !slices.Contains(dst.Catalog.Databases, name) {
		return true
	}
	live := f.t.Start("Destination", "reading "+name+", read-only")
	dst.Catalog = dbcheck.ReadCatalog(f.ctx, f.db, dst.Target)
	mark := ui.OK
	if !dst.Catalog.Read {
		mark = ui.Warn
	}
	live.Done(mark, dst.Target.String())
	return false
}

// createCheck replaces the destination's "empty" check, which read another
// database, when the database is created at the start.
func createCheck(checks []dbcheck.Check, dst dbcheck.Side) []dbcheck.Check {
	c := dbcheck.Check{Name: "New database", Status: dbcheck.Pass,
		Detail: dst.Target.Database + " does not exist on the destination yet; it is created, empty, when the copy starts"}
	if dst.Catalog.Facts[dbcheck.FactCanCreateDB] == "false" {
		c.Status = dbcheck.Fail
		c.Detail = dst.Target.Database + " does not exist on the destination, and " + userOr(dst.Target) + " cannot create databases"
		c.Fix = "create it yourself (CREATE DATABASE " + pglive.QuoteIdent(dst.Target.Database) + "), or connect as a user with CREATEDB"
	}
	out := checks[:0:0]
	for _, x := range checks {
		if x.Name == "Destination empty" {
			x = c
		}
		out = append(out, x)
	}
	return out
}

func userOr(t dbcheck.Target) string {
	if t.User != "" {
		return t.User
	}
	return "the user you connected as"
}

// runnable says whether this build can run the plan for this pair, and if
// not, why. Everything else stays a saved plan.
func runnable(src, dst dbcheck.Side, whole bool, checks []dbcheck.Check) (bool, string) {
	switch {
	case src.Target.Engine != dbcheck.PostgreSQL || dst.Target.Engine != dbcheck.PostgreSQL:
		return false, dbcheck.NotBuilt(src.Target.Engine)
	case whole:
		return false, "This version moves one database at a time. Start again and pick one."
	case !src.Catalog.Read || !dst.Catalog.Read:
		return false, "Komolos needs to sign in to both databases with psql. Install the PostgreSQL client tools, or give a user and password that sign in, then start again."
	}
	if _, _, fail, _ := dbcheck.Counts(checks); fail > 0 {
		return false, "Fix what is marked, then start again."
	}
	return true, ""
}

// splitEndpoint reads host[:port] as the destination should dial it.
func splitEndpoint(s string, port int) (string, int, error) {
	s = strings.TrimSpace(s)
	if h, p, err := net.SplitHostPort(s); err == nil {
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > 65535 {
			return "", 0, fmt.Errorf("%q is not a port", p)
		}
		return h, n, nil
	}
	if strings.ContainsAny(s, " /@=") || s == "" {
		return "", 0, fmt.Errorf("%q is not host[:port]", s)
	}
	return strings.Trim(s, "[]"), port, nil
}

// runPostgres runs a one-database PostgreSQL plan between two servers: the
// destination subscribes to the source and copies every row straight from
// it, keeps up with new writes, then cuts over when the engineer types yes.
// It reuses the live copy the Kubernetes path runs (pglive.Copy); only how
// writes pause differs: here the source database is set read-only and its
// other sessions are ended, and it stays read-only as the fallback.
func (f *flow) runPostgres(src, dst dbcheck.Side, createDB bool, checked string) error {
	db := src.Target.Database
	f.t.Section("Copy")

	def := src.Target.Address()
	a := f.ask("Address the destination uses to reach the source?", "Enter for "+def+", or host:port")
	if a == "" {
		a = def
	}
	host, port, err := splitEndpoint(a, src.Target.Port)
	if err != nil {
		f.t.Note(ui.Fail, err.Error())
		return f.stop("Not started. Nothing was changed.")
	}
	opts := connOptions(src.Target)
	if link := (setup.Link{Mode: src.Target.Params["sslmode"], CA: src.Target.Params["sslrootcert"]}); link.Checks() {
		var ok bool
		if host, port, opts, ok = f.checkSource(src, dst, createDB, host, port, link); !ok {
			return f.stop("Not started. Nothing was changed.")
		}
	}
	endpoint := net.JoinHostPort(host, strconv.Itoa(port))

	id, owner := newRunID(), runOwner()
	if r, ok := f.t.(interface{ SetRun(string) }); ok {
		r.SetRun("run " + id)
	} else {
		f.t.Row(ui.Item, "Run", id+" · "+owner)
	}
	for _, c := range runChanges(db, createDB) {
		f.t.Row(ui.Item, c[0], c[1])
	}
	f.t.Text("Don't change the source's tables until the move is done. Its rows can change.")
	f.t.Text("Every statement, with its undo, is in " + workspace.Path(f.dir) + ".")
	if !confirmMove(f.t, db) {
		return f.stop("Not started. Nothing was changed.")
	}
	confirmed := time.Now().UTC()
	if f.ask("Type "+db+" to start", "anything else stops here, with nothing changed") != db {
		return f.stop("Not started. Nothing was changed.")
	}
	if _, warn, _, _ := dbcheck.Counts(f.part.Checks); warn > 0 {
		f.foldAs(ui.Warn, "Checks", checked)
	} else {
		f.fold("Checks", checked)
	}

	srcConn := newPGConn(src.Target, db, true)
	g := &guard{src: newPGReader(src.Target, db), dst: newPGReader(dst.Target, db), db: db}
	dstConn := g.watch(newPGConn(dst.Target, db, false))
	if v, err := srcConn.ClientVersion(f.ctx); err != nil {
		f.t.Note(ui.Fail, err.Error())
		return f.stop("Not started. Nothing was changed.")
	} else if need := dbcheck.Major(src.Version()); v > 0 && need > 0 && v < need {
		f.t.Note(ui.Fail, fmt.Sprintf("pg_dump on this machine is version %d and the source runs %d; pg_dump reads only servers up to its own version. Install PostgreSQL %d client tools or newer.", v, need, need))
		return f.stop("Not started. Nothing was changed.")
	}

	started := time.Now().UTC()
	run := &workspace.Run{ID: id, Owner: owner, Started: started, Result: "failed", Endpoint: endpoint, Confirmed: confirmed}
	f.part.Run = run
	record := func(stage string, c *pglive.Copy) error {
		if c != nil {
			run.SourceBytes, run.CopySeconds, run.ChangesDuring = c.SourceBytes, c.CopySeconds, c.ChangesDuring
			run.PauseSeconds, run.Sequences, run.Verified = c.PauseSeconds, c.Sequences, c.Verified
		}
		return f.save(stage)
	}
	// ended records a run that did not move the database, with its report.
	ended := func(stage string, c *pglive.Copy, err error) {
		run.Error = ""
		if err != nil {
			run.Error = err.Error()
		}
		run.Finished = time.Now().UTC()
		if len(run.Checks) == 0 && len(g.ready)+len(g.rows) > 0 {
			run.Checks = append(append(run.Checks, g.ready...), g.rows...)
			run.Verdict = string(pgverify.Verdict(run.Checks))
		}
		_ = record(stage, c)
		f.writeReport(run, g, c, dst)
		_ = f.save(stage)
	}

	// Saved before the first change and taken back when the run ends: if this
	// program is killed or the machine loses power, the file says what to look
	// for on the source.
	run.Error = "the program ended before the move did"
	run.SourceLeft = []string{"a temporary login (komolos_repl) and change stream (komolos_pub) may be left on " + db + ". The plan has the statements that remove them."}
	if err := record(workspace.StagePlan, nil); err != nil {
		return err
	}

	if createDB {
		l := f.t.Start("Destination", "creating database "+db)
		if err := createDatabase(f.ctx, dst.Target, db); err != nil {
			l.Done(ui.Fail, firstLine(err.Error()))
			run.Error, run.SourceLeft = err.Error(), nil
			_ = record(workspace.StagePlan, nil)
			return f.stop("Nothing was changed on the source.")
		}
		l.Done(ui.OK, "created "+db+", empty")
	}

	failed := ""
	c := &pglive.Copy{Source: srcConn, Dest: dstConn, Name: src.Target.String(), Database: db,
		Endpoint:    func(context.Context) (string, int, error) { return host, port, nil },
		ConnOptions: opts, Out: quiet{f.t, copySteps, &failed},
		Lease: id + " by " + owner + " since " + started.Format("2006-01-02T15:04:05Z")}

	l := f.t.Start("Source", "reading")
	warns, err := c.Check(f.ctx)
	if err == nil {
		// Nothing is copied that could not be checked afterwards.
		if err = g.begin(f.ctx); err != nil {
			err = fmt.Errorf("the source's structure could not be read: %w", err)
		}
	}
	if err != nil {
		l.Done(ui.Fail, firstLine(checkError(err).Error()))
		run.Error, run.SourceLeft = checkError(err).Error(), nil
		_ = record(workspace.StagePlan, nil)
		return f.stop("Nothing was changed on the source.")
	}
	run.StructureAtStart = g.start.Fingerprint()
	l.Done(ui.OK, plural(g.start.Count("table"), "", "table", "tables")+"  ·  "+ui.Bytes(c.SourceBytes))
	for _, w := range warns {
		if !strings.HasPrefix(w, "tables without a primary key") { // said under Checks
			f.t.Note(ui.Warn, w)
		}
	}

	// From here the source is changed, so a fault in this program undoes the
	// copy before it goes any further up.
	paused, undone := false, false
	defer func() {
		if v := recover(); v != nil {
			if !undone {
				run.SourceLeft = f.undoCopy(c, srcConn, paused && !c.CutoverDone)
				ended(f.part.Stage, c, fmt.Errorf("stopped by a fault in komolos: %v", v))
			}
			panic(v)
		}
	}()

	if err := g.during(f.ctx, c.Sync); err != nil {
		err = interrupted(err)
		if err.Error() != failed {
			f.t.Note(ui.Fail, err.Error())
		}
		run.SourceLeft, undone = f.undoCopy(c, srcConn, false), true
		ended(workspace.StagePlan, c, err)
		return f.stop("Stopped. The source is as it was. Empty " + db + " on the destination before you start again.")
	}
	g.fill(f.ctx, dstConn, f.t)
	if err := record(workspace.StageSync, c); err != nil {
		return err
	}
	f.fold("Copy", ui.Bytes(c.SourceBytes)+" in "+ui.Duration(time.Duration(c.CopySeconds*float64(time.Second)))+", in sync")

	f.t.Section("Cut over")
	switch f.cutoverGate(c, g, db) {
	case gateAbort:
		run.SourceLeft, undone = f.undoCopy(c, srcConn, false), true
		run.Result = "stopped"
		ended(workspace.StageSync, c, nil)
		return f.stop("Not cut over. The source takes writes as before. Empty " + db + " on the destination before you start again.")
	case gateInterrupted:
		f.t.Note(ui.Fail, "stopped at the cutover question: interrupted (Ctrl-C), or no more input")
		run.SourceLeft, undone = f.undoCopy(c, srcConn, false), true
		run.Result = "stopped"
		ended(workspace.StageSync, c, errors.New("interrupted at the cutover question"))
		return f.stop("Not cut over. The source takes writes as before.")
	}
	run.StructureAtCutover = g.now.Fingerprint()

	undo := "ALTER DATABASE " + pglive.QuoteIdent(db) + " RESET default_transaction_read_only;"
	// Saved before writes pause, for the same reason as above.
	run.SourceLeft = append(run.SourceLeft, db+" may be read-only on the source. Undo: "+undo)
	if err := record(workspace.StageSync, c); err != nil {
		run.SourceLeft, undone = f.undoCopy(c, srcConn, false), true
		return err
	}
	pause := pglive.Step{Label: "Pause writes", Status: "making " + db + " read-only on the source",
		Run: func(ctx context.Context, l ui.Progress) (string, error) {
			at, err := srcConn.Query(ctx, "SELECT statement_timestamp()")
			if err != nil {
				return "", err
			}
			// Set first: if the answer is lost on the way, the pause may still
			// have been made, and undoing one that was not does no harm.
			paused = true
			if err := srcConn.Exec(ctx, pglive.SQLPauseWrites); err != nil {
				return "", err
			}
			if err := srcConn.Exec(ctx, pglive.SQLEndSessions); err != nil {
				return "", err
			}
			deadline := time.Now().Add(15 * time.Second)
			for {
				n, err := srcConn.Query(ctx, fmt.Sprintf(pglive.SQLSessionsBefore, pglive.Quote(at)))
				if err == nil && n == "0" {
					return db + " is read-only on the source", nil
				}
				if time.Now().After(deadline) {
					return "", fmt.Errorf("%s sessions opened before the pause are still connected and may still write", n)
				}
				l.Set("waiting for " + n + " sessions to end")
				select {
				case <-ctx.Done():
					return "", ctx.Err()
				case <-time.After(300 * time.Millisecond):
				}
			}
		}}
	// The destination opens only when it holds what the source holds. This
	// runs while writes are paused, so an error here still turns them back on
	// at the source.
	open := pglive.Step{Label: "Compare", Status: "rows", Run: g.compare}

	if err := c.Cutover(f.ctx, pause, open); err != nil {
		if s := cutoverError(err).Error(); s != failed {
			f.t.Note(ui.Fail, s)
		}
		run.SourceLeft, undone = f.undoCopy(c, srcConn, paused && !c.CutoverDone), true
		ended(workspace.StageSync, c, cutoverError(err))
		if c.CutoverDone {
			return f.stop("The destination is open, but checking it did not finish.")
		}
		return f.stop("Not cut over. The source takes writes as before.")
	}

	undone = true // the move is made: a fault from here on does not take it back
	run.Error = ""
	run.SourceLeft = []string{db + " is read-only on the source, kept as the fallback. Undo: " + undo}
	if err := c.Cleanup(); err != nil {
		f.t.Note(ui.Warn, err.Error())
		run.SourceLeft = append(run.SourceLeft, err.Error())
	}
	v, all := g.verdict(c)
	run.Verdict, run.Checks = string(v), all
	run.Result, run.Finished = "moved", time.Now().UTC()
	if v == pgverify.Fail || v == pgverify.NotChecked {
		run.Result = "moved-not-fully-checked"
	}
	if err := record(workspace.StageCutover, c); err != nil {
		return err
	}
	f.writeReport(run, g, c, dst)
	if err := f.save(workspace.StageCutover); err != nil {
		return err
	}

	f.fold("Cut over", g.rows[0].Detail)
	f.t.Section("Done")
	done := fmt.Sprintf("Moved %s. Writes were paused for %.1f s.", db, c.PauseSeconds)
	switch v {
	case pgverify.Fail:
		f.t.Note(ui.Fail, done+" Don't use the destination yet: the last count differs.")
	case pgverify.NotChecked:
		f.t.Note(ui.Warn, done+" Not everything could be checked.")
	default:
		f.t.Note(ui.OK, done)
	}
	for _, x := range left(all) {
		m := ui.Warn
		if x.Status == pgverify.Fail {
			m = ui.Fail
		}
		f.t.Row(m, x.Name, x.Detail)
	}
	f.t.Row(ui.Item, "Point the app at", dst.Target.String())
	f.t.Row(ui.Item, "Way back", "the source, until the app writes to the destination")
	if run.Report != "" {
		f.t.Row(ui.Item, "Report", run.Report)
	}
	f.t.Blank()
	return nil
}

// runChanges says what starting the copy changes, and where, in a line each.
// The plan in komolos.yaml names every statement and its undo.
func runChanges(db string, createDB bool) [][2]string {
	made := "gets the tables, then every row straight from the source"
	if createDB {
		made = "gets " + db + ", its tables, then every row straight from the source"
	}
	return [][2]string{
		{"Source", "a temporary login and a change stream, removed at the end"},
		{"Destination", made},
		{"At cutover", db + " on the source becomes read-only"},
	}
}

type gate int

const (
	gateCutover gate = iota
	gateAbort
	gateInterrupted
)

// cutoverGate checks both sides and asks for the cutover. It fails closed:
// only "cutover <db>" cuts over, only "abort" stops the copy; Enter checks
// again, and anything else is refused and asked again, with nothing changed.
// A check that failed, or could not be made, holds the question back. What
// passed is one line; only what needs a decision is spelled out.
func (f *flow) cutoverGate(c *pglive.Copy, g *guard, db string) gate {
	want := "cutover " + db
	for {
		l := f.t.Start("Ready", "checking both sides")
		facts, checks := c.Preflight(f.ctx), g.check(f.ctx)
		if f.ctx.Err() != nil {
			l.Done(ui.Fail, "interrupted")
			return gateInterrupted
		}
		blocked := pglive.Blocked(facts) || len(pgverify.Holds(checks)) > 0
		if blocked {
			l.Done(ui.Fail, "not yet")
		} else {
			l.Done(ui.OK, "in sync, same structure, "+plural(len(g.plan.Tables), "", "table", "tables"))
		}
		for _, x := range facts {
			if x.Mark == ui.Fail || x.Mark == ui.Warn {
				f.t.Row(x.Mark, strings.ToUpper(x.Key[:1])+x.Key[1:], x.Value)
			}
		}
		for _, x := range left(checks) {
			if x.Follows {
				continue
			}
			m := ui.Warn
			if len(pgverify.Holds([]pgverify.Check{x})) > 0 {
				m = ui.Fail
			}
			f.t.Row(m, x.Name, x.Detail)
			if x.Fix != "" {
				f.t.Line("", x.Fix)
			}
		}
		var a string
		if blocked {
			a = f.ask("Cutover is held back until that is fixed", "Enter: check again  ·  abort: stop and undo")
		} else {
			m, s := g.promise()
			f.t.Row(m, "At cutover", s)
			a = f.askFinal("Type "+want, "Writes on the source stop. Enter: check again  ·  abort: stop and undo")
		}
		a = strings.TrimSpace(a)
		closed := false
		if c, ok := f.t.(interface{ Closed() bool }); ok {
			closed = c.Closed()
		}
		switch {
		case f.ctx.Err() != nil || closed && a == "":
			return gateInterrupted
		case a == want && !blocked:
			return gateCutover
		case strings.EqualFold(a, "abort"):
			return gateAbort
		case a == "":
			continue
		case a == want:
			f.t.Note(ui.Warn, "Not cut over: a check above failed. The copy keeps running.")
			continue
		}
		f.t.Note(ui.Warn, fmt.Sprintf("%q is not %q or abort. Nothing changed.", a, want))
	}
}

// askFinal asks the question that cannot be taken back, marked as such
// where the screen can show it.
func (f *flow) askFinal(q, hint string) string {
	if a, ok := f.t.(interface{ AskFinal(q, hint string) string }); ok {
		return a.AskFinal(q, hint)
	}
	return f.ask(q, hint)
}

// newRunID names one run: 8 hex digits.
func newRunID() string {
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		return strconv.FormatInt(time.Now().UnixNano()&0xffffffff, 16)
	}
	return hex.EncodeToString(b)
}

// runOwner is who runs this copy and where, for the run lease: user@host
// pid N, with only characters a lease may hold.
func runOwner() string {
	name := "unknown"
	if u, err := user.Current(); err == nil {
		name = u.Username
		if i := strings.LastIndexAny(name, `\/`); i >= 0 {
			name = name[i+1:]
		}
	}
	host, _ := os.Hostname()
	clean := func(s string) string {
		s = strings.Map(func(r rune) rune {
			if r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '.' || r == '-' || r == '_' {
				return r
			}
			return -1
		}, s)
		if s == "" {
			return "unknown"
		}
		return s[:min(len(s), 40)]
	}
	return clean(name) + "@" + clean(host) + " pid " + strconv.Itoa(os.Getpid())
}

// createDatabase creates db on the destination server, connecting to its
// maintenance database.
func createDatabase(ctx context.Context, t dbcheck.Target, db string) error {
	var err error
	for _, maint := range []string{"postgres", "template1"} {
		err = newPGConn(t, maint, false).Exec(ctx, "CREATE DATABASE "+pglive.QuoteIdent(db))
		if err == nil || strings.Contains(err.Error(), "already exists") {
			return nil
		}
		if !strings.Contains(err.Error(), "does not exist") {
			return err
		}
	}
	return err
}

// undoCopy removes what the copy made: the subscription, then the
// publication and role on the source. With resume it first lets the source
// take writes again. It runs even after an interrupt, and returns what it
// could not undo.
func (f *flow) undoCopy(c *pglive.Copy, src pgConn, resume bool) (left []string) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if resume {
		if err := src.Exec(ctx, pglive.SQLResumeWrites); err != nil {
			s := "Writes are still paused on the source. Run there: ALTER DATABASE " + pglive.QuoteIdent(c.Database) + " RESET default_transaction_read_only;"
			left = append(left, s)
			f.t.Note(ui.Fail, s)
		} else {
			f.t.Row(ui.OK, "Source", "takes writes again")
		}
	}
	c.DropSubscription()
	if err := c.Cleanup(); err != nil {
		left = append(left, err.Error())
		f.t.Note(ui.Warn, err.Error())
	} else {
		f.t.Row(ui.OK, "Source", "temporary login and change stream removed")
	}
	return left
}

// connOptions carries the source's TLS mode into the subscription's
// connection, so the destination connects to it as this machine did.
func connOptions(t dbcheck.Target) map[string]string {
	if m := t.Params["sslmode"]; m != "" {
		return map[string]string{"sslmode": m}
	}
	return nil
}

// checkError says what to do about a source the copy cannot use.
func checkError(err error) error {
	var wl pglive.WalLevelError
	var rls pglive.RLSError
	switch {
	case errors.As(err, &wl):
		return fmt.Errorf("the source's wal_level is %s; the copy needs logical. Set wal_level = logical in postgresql.conf and restart PostgreSQL, then run again", wl.Level)
	case errors.As(err, &rls):
		return rls
	case errors.Is(err, pglive.ErrNoSession):
		return errors.New("cannot read the source with psql: " + strings.TrimPrefix(err.Error(), pglive.ErrNoSession.Error()+": "))
	}
	return err
}

// interrupted says Ctrl-C in words.
func interrupted(err error) error {
	if errors.Is(err, context.Canceled) {
		return errors.New("stopped: the copy was interrupted (Ctrl-C)")
	}
	return err
}

func cutoverError(err error) error {
	err = interrupted(err)
	if err != nil && err.Error() == "drain timed out" {
		return errors.New("the destination did not catch up within 2 minutes of pausing writes")
	}
	return err
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(s, "\n")
	return s
}
