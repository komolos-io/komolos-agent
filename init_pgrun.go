package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/komolos-io/komolos-agent/internal/dbcheck"
	"github.com/komolos-io/komolos-agent/internal/pglive"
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
		return false, "Moving a whole server at once is not in this build yet; run init again with one database as the scope, once for each database."
	case !src.Catalog.Read || !dst.Catalog.Read:
		return false, "Running the plan needs psql on this machine signed in to both databases, so both catalogs can be read first. Install the PostgreSQL client tools, or give users and passwords that sign in, then run init again."
	}
	if _, _, fail, _ := dbcheck.Counts(checks); fail > 0 {
		return false, "Fix the blocking checks above, then run init again to run the plan."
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
func (f *flow) runPostgres(src, dst dbcheck.Side, createDB bool) error {
	db := src.Target.Database
	f.t.Section("Copy")

	def := src.Target.Address()
	a := f.ask("Address the destination uses to reach the source?", "Enter for "+def+", or host[:port] as the destination sees it")
	if a == "" {
		a = def
	}
	host, port, err := splitEndpoint(a, src.Target.Port)
	if err != nil {
		f.t.Note(ui.Fail, err.Error())
		return f.stop("The copy was not started. Nothing was changed.")
	}
	endpoint := net.JoinHostPort(host, strconv.Itoa(port))

	f.t.Text("Nothing has changed yet. Starting the copy makes these changes and no others:")
	for _, c := range runChanges(db, dst, createDB) {
		f.t.Row(ui.Item, c[0], c[1])
	}
	f.t.Text("The destination pulls rows straight from the source at " + endpoint + ", not through this machine; only the schema passes through it.")
	f.t.Blank()
	if f.ask("Type the source database's name ("+db+") to start the copy", "anything else stops here, with nothing changed") != db {
		return f.stop("The copy was not started. Nothing was changed.")
	}

	srcConn := newPGConn(src.Target, db, true)
	dstConn := newPGConn(dst.Target, db, false)
	if v, err := srcConn.ClientVersion(f.ctx); err != nil {
		f.t.Note(ui.Fail, err.Error())
		return f.stop("The copy was not started. Nothing was changed.")
	} else if need := dbcheck.Major(src.Version()); v > 0 && need > 0 && v < need {
		f.t.Note(ui.Fail, fmt.Sprintf("pg_dump on this machine is version %d and the source runs %d; pg_dump reads only servers up to its own version. Install PostgreSQL %d client tools or newer.", v, need, need))
		return f.stop("The copy was not started. Nothing was changed.")
	}

	run := &workspace.Run{Started: time.Now().UTC(), Result: "failed", Endpoint: endpoint}
	f.part.Run = run
	record := func(stage string, c *pglive.Copy) error {
		if c != nil {
			run.SourceBytes, run.CopySeconds, run.ChangesDuring = c.SourceBytes, c.CopySeconds, c.ChangesDuring
			run.PauseSeconds, run.Sequences, run.Verified = c.PauseSeconds, c.Sequences, c.Verified
		}
		return f.save(stage)
	}

	if createDB {
		l := f.t.Start("Destination", "creating database "+db)
		if err := createDatabase(f.ctx, dst.Target, db); err != nil {
			l.Done(ui.Fail, firstLine(err.Error()))
			run.Error = err.Error()
			_ = record(workspace.StagePlan, nil)
			return f.stop("Nothing was changed on the source.")
		}
		l.Done(ui.OK, "created "+db+", empty")
	}

	c := &pglive.Copy{Source: srcConn, Dest: dstConn, Name: src.Target.String(), Database: db,
		Endpoint:    func(context.Context) (string, int, error) { return host, port, nil },
		ConnOptions: connOptions(src.Target), Out: f.t}

	l := f.t.Start("Source", "reading what the copy needs, read-only")
	warns, err := c.Check(f.ctx)
	if err != nil {
		l.Done(ui.Fail, firstLine(checkError(err).Error()))
		run.Error = checkError(err).Error()
		_ = record(workspace.StagePlan, nil)
		return f.stop("Nothing was changed on the source.")
	}
	l.Done(ui.OK, "wal_level logical  ·  "+ui.Bytes(c.SourceBytes)+" of tables")
	for _, w := range warns {
		f.t.Note(ui.Warn, w)
	}

	if err := c.Sync(f.ctx); err != nil {
		err = interrupted(err)
		f.t.Note(ui.Fail, err.Error())
		f.undoCopy(c, srcConn, false)
		run.Error = err.Error()
		_ = record(workspace.StagePlan, c)
		return f.stop("The copy stopped. What it made on the source was removed. The destination keeps what was copied so far (at least the schema), no longer in sync; empty it before running again.")
	}
	if err := record(workspace.StageSync, c); err != nil {
		return err
	}

	f.t.Section("Cut over")
	f.t.Text("The destination is in sync and keeps up with every write to the source. Cutting over:")
	f.t.Row(ui.Item, "1", "sets "+db+" read-only on the source and ends its other sessions, so the app's writes stop there")
	f.t.Row(ui.Item, "2", "waits until the destination has every change, then moves the sequences and stops the subscription")
	f.t.Row(ui.Item, "3", "compares row counts table by table; you then point the app at "+dst.Target.String())
	f.t.Text("If any step fails before the destination opens, writes go back on at the source on their own.")
	if !strings.EqualFold(f.ask("Type yes to cut over", "anything else stops the copy and removes what it made on the source"), "yes") {
		f.undoCopy(c, srcConn, false)
		run.Result = "stopped"
		_ = record(workspace.StageSync, c)
		return f.stop("Not cut over. The subscription and what the copy made on the source were removed, and the source takes writes as before. The destination keeps the rows copied so far, no longer in sync; empty it before running again.")
	}

	paused := false
	pause := pglive.Step{Label: "Pause writes", Status: "setting " + db + " read-only and ending its other sessions",
		Run: func(ctx context.Context, l ui.Progress) (string, error) {
			at, err := srcConn.Query(ctx, "SELECT statement_timestamp()")
			if err != nil {
				return "", err
			}
			if err := srcConn.Exec(ctx, pglive.SQLPauseWrites); err != nil {
				return "", err
			}
			paused = true
			if err := srcConn.Exec(ctx, pglive.SQLEndSessions); err != nil {
				return "", err
			}
			deadline := time.Now().Add(15 * time.Second)
			for {
				n, err := srcConn.Query(ctx, fmt.Sprintf(pglive.SQLSessionsBefore, pglive.Quote(at)))
				if err == nil && n == "0" {
					return db + " is read-only  ·  other sessions ended", nil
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
	open := pglive.Step{Label: "Destination", Status: "opening",
		Run: func(ctx context.Context, l ui.Progress) (string, error) {
			return "takes writes: point the app at " + dst.Target.String(), nil
		}}

	if err := c.Cutover(f.ctx, pause, open); err != nil {
		f.t.Note(ui.Fail, cutoverError(err).Error())
		f.undoCopy(c, srcConn, paused && !c.CutoverDone)
		run.Error = cutoverError(err).Error()
		_ = record(workspace.StageSync, c)
		if c.CutoverDone {
			return f.stop("The destination is open, but checking it did not finish.")
		}
		return f.stop("Not cut over. The source takes writes as before.")
	}

	undo := "ALTER DATABASE " + pglive.QuoteIdent(db) + " RESET default_transaction_read_only;"
	run.SourceLeft = []string{db + " is read-only on the source, kept as the fallback. Undo: " + undo}
	if err := c.Cleanup(); err != nil {
		f.t.Note(ui.Warn, err.Error())
		run.SourceLeft = append(run.SourceLeft, err.Error())
	} else {
		f.t.Row(ui.OK, "Source", "replication role and publication removed")
	}
	run.Result, run.Finished = "moved", time.Now().UTC()
	if err := record(workspace.StageCutover, c); err != nil {
		return err
	}

	f.t.Blank()
	if c.Verified == "mismatch" {
		f.t.Note(ui.Warn, "Row counts differ on the tables named above. The source is still read-only, so look before you point the app at the destination.")
	}
	f.t.Text(fmt.Sprintf("Moved %s to %s; writes were paused for %.1f s.", db, dst.Target.String(), c.PauseSeconds))
	f.t.Text("Point the app at the destination. The source stays read-only as the fallback; to take writes there again, run on the source: " + undo)
	f.t.Text("What was done is saved in " + workspace.Path(f.dir) + ".")
	f.t.Blank()
	return nil
}

// runChanges lists what starting the copy changes, where, and how it is
// undone: the source's first.
func runChanges(db string, dst dbcheck.Side, createDB bool) [][2]string {
	out := [][2]string{
		{"source", "role " + pglive.ReplRole + ": LOGIN REPLICATION, read access to the tables, a password made for this run (never shown or saved). Removed at the end; by hand: DROP OWNED BY " + pglive.ReplRole + "; DROP ROLE " + pglive.ReplRole + ";"},
		{"source", "publication " + pglive.PubName + " for every table in " + db + ". Removed at the end; by hand: DROP PUBLICATION " + pglive.PubName + ";"},
		{"source", "replication slot " + pglive.SubName + ", made by the subscription and removed with it"},
		{"source", "only after you type yes to cut over: " + db + " set read-only and its other sessions ended. Kept as the fallback; undo: ALTER DATABASE " + pglive.QuoteIdent(db) + " RESET default_transaction_read_only;"},
	}
	if createDB {
		out = append(out, [2]string{"destination", "create database " + db})
	}
	return append(out,
		[2]string{"destination", "the source's schema, then subscription " + pglive.SubName + " in " + dst.Target.String()})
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
// take writes again. It runs even after an interrupt.
func (f *flow) undoCopy(c *pglive.Copy, src pgConn, resume bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if resume {
		if err := src.Exec(ctx, pglive.SQLResumeWrites); err != nil {
			f.t.Note(ui.Fail, "Writes are still paused on the source. Run there: ALTER DATABASE "+pglive.QuoteIdent(c.Database)+" RESET default_transaction_read_only;")
		} else {
			f.t.Row(ui.OK, "Source", "takes writes again")
		}
	}
	c.DropSubscription()
	if err := c.Cleanup(); err != nil {
		f.t.Note(ui.Warn, err.Error())
	} else {
		f.t.Row(ui.OK, "Source", "replication role and publication removed")
	}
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
