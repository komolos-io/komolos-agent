//go:build pgintegration

package main

// Runs init's PostgreSQL plan between two real servers. Start two
// PostgreSQL 14+ servers, the source with wal_level = logical, reachable
// with psql as a superuser without a prompt (~/.pgpass), then:
//
//	KOMOLOS_PG_SOURCE=postgresql://postgres@127.0.0.1:55432 \
//	KOMOLOS_PG_DEST=postgresql://postgres@127.0.0.1:55433 \
//	go test -tags pgintegration -run TestServerCopy -v .
//
// Each test makes its own database, komolos_it, on both servers and drops
// it at the end.

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/komolos-io/komolos-agent/internal/dbcheck"
	"github.com/komolos-io/komolos-agent/internal/pglive"
	"github.com/komolos-io/komolos-agent/internal/sessions"
	"github.com/komolos-io/komolos-agent/internal/ui"
	"github.com/komolos-io/komolos-agent/internal/workspace"
)

const itDB = "komolos_it"

func itServers(t *testing.T) (src, dst string) {
	src, dst = os.Getenv("KOMOLOS_PG_SOURCE"), os.Getenv("KOMOLOS_PG_DEST")
	if src == "" || dst == "" {
		t.Skip("KOMOLOS_PG_SOURCE and KOMOLOS_PG_DEST not set")
	}
	return strings.TrimRight(src, "/"), strings.TrimRight(dst, "/")
}

func itPSQL(t *testing.T, server, db, sql string) string {
	t.Helper()
	out, err := exec.Command("psql", "-X", "-w", "-At", "-v", "ON_ERROR_STOP=1", "-d", server+"/"+db, "-c", sql).CombinedOutput()
	if err != nil {
		t.Fatalf("psql %s: %v: %s", sql, err, out)
	}
	return strings.TrimSpace(string(out))
}

// itSetup makes a fresh source database with rows and sequences, and no
// database of that name on the destination, so the run creates it.
func itSetup(t *testing.T, src, dst string) {
	for _, s := range []string{src, dst} {
		itPSQL(t, s, "postgres", "DROP DATABASE IF EXISTS "+itDB)
	}
	itPSQL(t, src, "postgres", "CREATE DATABASE "+itDB)
	itPSQL(t, src, itDB, `CREATE TABLE customers (id serial PRIMARY KEY, name text NOT NULL);
CREATE TABLE orders (id bigserial PRIMARY KEY, customer_id int REFERENCES customers(id), total numeric(12,2), note text);
CREATE SCHEMA billing;
CREATE TABLE billing.invoices (id uuid PRIMARY KEY DEFAULT md5(random()::text || random()::text || clock_timestamp()::text)::uuid, order_id bigint, amount numeric);
INSERT INTO customers(name) SELECT 'c'||g FROM generate_series(1,2000) g;
INSERT INTO orders(customer_id,total,note) SELECT 1+(g%2000), g*1.5, repeat('x',200) FROM generate_series(1,200000) g;
INSERT INTO billing.invoices(order_id,amount) SELECT g, g FROM generate_series(1,10000) g`)
	t.Cleanup(func() {
		for _, s := range []string{src, dst} {
			_, _ = exec.Command("psql", "-X", "-w", "-d", s+"/postgres", "-c", "DROP DATABASE IF EXISTS "+itDB).CombinedOutput()
		}
	})
}

// itWriter inserts and updates on the source until stop is closed, each
// statement in a new session, as an app with a pool would after the pause.
func itWriter(src string, stop <-chan struct{}) (ok, failed *atomic.Int64, wg *sync.WaitGroup) {
	ok, failed, wg = new(atomic.Int64), new(atomic.Int64), new(sync.WaitGroup)
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			case <-time.After(20 * time.Millisecond):
			}
			err := exec.Command("psql", "-X", "-w", "-q", "-d", src+"/"+itDB, "-c",
				"INSERT INTO orders(customer_id,total,note) VALUES (1, 9.99, 'live'); UPDATE customers SET name = name || '.' WHERE id = 1 + (random()*1999)::int").Run()
			if err != nil {
				failed.Add(1)
			} else {
				ok.Add(1)
			}
		}
	}()
	return
}

func itRun(t *testing.T, src, dst, input string) (string, *workspace.Part) {
	t.Helper()
	var out bytes.Buffer
	in := bufio.NewReader(strings.NewReader(input))
	f := &flow{stages: realStages, ctx: context.Background(), t: newLineTerm(ui.Plain(&out), in), in: in,
		dir: t.TempDir(), part: workspace.NewPart(time.Now())}
	if err := f.next(&sessions.Choice{Kind: "database"}); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	t.Log("\n" + out.String())
	return out.String(), f.part
}

func itLeftovers(t *testing.T, src, dst string) {
	t.Helper()
	if n := itPSQL(t, src, itDB, "SELECT (SELECT count(*) FROM pg_publication) + (SELECT count(*) FROM pg_replication_slots) + (SELECT count(*) FROM pg_roles WHERE rolname = 'komolos_repl')"); n != "0" {
		t.Errorf("%s publications, slots or roles left on the source", n)
	}
	if n := itPSQL(t, dst, itDB, "SELECT count(*) FROM pg_subscription"); n != "0" {
		t.Errorf("%s subscriptions left on the destination", n)
	}
}

func TestServerCopy(t *testing.T) {
	src, dst := itServers(t)
	itSetup(t, src, dst)
	stop := make(chan struct{})
	ok, failed, wg := itWriter(src, stop)
	time.Sleep(time.Second)

	out, part := itRun(t, src, dst, src+"/"+itDB+"\n1\n1\n"+dst+"\n\n2\n"+itDB+"\ncutover "+itDB+"\n")
	close(stop)
	wg.Wait()
	t.Logf("writer: %d writes, %d refused", ok.Load(), failed.Load())

	if !strings.Contains(out, "every row of 3 tables is the same") || part.Run.Verdict != "PASS" || part.Stage != workspace.StageCutover || part.Run == nil || part.Run.Result != "moved" || part.Run.Verified != "match" || len(part.Run.ID) != 8 || !strings.Contains(part.Run.Owner, "@") {
		t.Fatalf("not moved: stage %s run %+v", part.Stage, part.Run)
	}
	if part.Run.StructureAtStart == "" || part.Run.StructureAtStart != part.Run.StructureAtCutover || part.Run.Report == "" {
		t.Errorf("no evidence kept: %+v", part.Run)
	}
	if ok.Load() == 0 || failed.Load() == 0 {
		t.Errorf("the writer should have written during the copy and been refused after the pause: %d, %d", ok.Load(), failed.Load())
	}
	// Every write that the source took is on the destination.
	q := "SELECT (SELECT count(*) FROM orders), (SELECT sum(length(name)) FROM customers), (SELECT count(*) FROM billing.invoices), (SELECT last_value FROM orders_id_seq)"
	if a, b := itPSQL(t, src, itDB, q), itPSQL(t, dst, itDB, q); a != b {
		t.Errorf("source %s, destination %s", a, b)
	}
	if ro := itPSQL(t, src, itDB, "SHOW default_transaction_read_only"); ro != "on" {
		t.Errorf("source read-only: %s", ro)
	}
	itPSQL(t, dst, itDB, "INSERT INTO orders(customer_id,total) VALUES (1,1)") // the sequence moved: no key clash
	itLeftovers(t, src, dst)
	if len(part.Run.SourceLeft) != 1 || !strings.Contains(part.Run.SourceLeft[0], "RESET default_transaction_read_only") {
		t.Errorf("undo not recorded: %v", part.Run.SourceLeft)
	}
	itPSQL(t, src, "postgres", "ALTER DATABASE "+itDB+" RESET default_transaction_read_only")
}

// failingSetval fails the sequence step on the destination, after writes
// were paused on the source.
type failingSetval struct{ pgConn }

func (f failingSetval) Exec(ctx context.Context, stmt string) error {
	if strings.Contains(stmt, "setval") {
		return errors.New("injected failure")
	}
	return f.pgConn.Exec(ctx, stmt)
}

// A cutover that fails after the pause puts writes back on at the source
// and removes everything the copy made.
func TestServerCopyCutoverFails(t *testing.T) {
	src, dst := itServers(t)
	itSetup(t, src, dst)
	defer func(old func(dbcheck.Target, string, bool) pgConn) { newPGConn = old }(newPGConn)
	newPGConn = func(tg dbcheck.Target, db string, source bool) pgConn {
		c := pgConn(pglive.Server{Target: tg, Database: db, Source: source})
		if !source {
			c = failingSetval{c}
		}
		return c
	}
	out, part := itRun(t, src, dst, src+"/"+itDB+"\n1\n1\n"+dst+"\n\n2\n"+itDB+"\ncutover "+itDB+"\n")
	if !strings.Contains(out, "injected failure") || !strings.Contains(out, "takes writes again") || part.Run.Result != "failed" {
		t.Fatalf("run %+v", part.Run)
	}
	if ro := itPSQL(t, src, itDB, "SHOW default_transaction_read_only"); ro != "off" {
		t.Errorf("source still read-only: %s", ro)
	}
	itPSQL(t, src, itDB, "INSERT INTO customers(name) VALUES ('after')")
	itLeftovers(t, src, dst)
}

// The cutover question fails closed: a stray yes, a y or another name is
// refused and asked again with the copy still running; only abort stops it,
// and that leaves the source as it was.
func TestServerCopyDeclined(t *testing.T) {
	src, dst := itServers(t)
	itSetup(t, src, dst)
	out, part := itRun(t, src, dst, src+"/"+itDB+"\n1\n1\n"+dst+"\n\n2\n"+itDB+"\ny\nyes\ncutover shop\n\nabort\n")
	if !strings.Contains(out, "Not cut over") || part.Run.Result != "stopped" {
		t.Fatalf("run %+v", part.Run)
	}
	if n := strings.Count(out, "is not \"cutover "+itDB+"\" or abort"); n != 3 {
		t.Errorf("%d refusals, want 3", n)
	}
	if n := strings.Count(out, "Type cutover "+itDB); n != 5 {
		t.Errorf("asked %d times, want 5 (with the copy still running each time)", n)
	}
	// What passed is one line, each time it is asked.
	if n := strings.Count(out, "in sync, same structure, 3 tables"); n != 5 {
		t.Errorf("both sides checked %d times, want 5", n)
	}
	if ro := itPSQL(t, src, itDB, "SHOW default_transaction_read_only"); ro != "off" {
		t.Errorf("source read-only: %s", ro)
	}
	itLeftovers(t, src, dst)
}

// A second run against a database another run is copying stops before it
// changes anything, and names the other run.
func TestServerCopyFenced(t *testing.T) {
	src, dst := itServers(t)
	itSetup(t, src, dst)
	itPSQL(t, src, itDB, "CREATE PUBLICATION komolos_pub FOR ALL TABLES")
	itPSQL(t, src, itDB, "COMMENT ON PUBLICATION komolos_pub IS 'komolos run 0badc0de by ops@other pid 7 since 2026-12-20T09:00:00Z'")
	out, part := itRun(t, src, dst, src+"/"+itDB+"\n1\n1\n"+dst+"\n\n2\n"+itDB+"\ncutover "+itDB+"\n")
	if !strings.Contains(out, "another komolos run is copying") || !strings.Contains(out, "0badc0de by ops@other") {
		t.Fatalf("not fenced:\n%s", out)
	}
	if part.Run == nil || part.Run.Result != "failed" {
		t.Errorf("run %+v", part.Run)
	}
	if c := itPSQL(t, src, itDB, "SELECT obj_description(oid, 'pg_publication') FROM pg_publication WHERE pubname = 'komolos_pub'"); !strings.Contains(c, "0badc0de") {
		t.Errorf("the other run's publication was replaced: %q", c)
	}
	if n := itPSQL(t, src, itDB, "SELECT count(*) FROM pg_roles WHERE rolname = 'komolos_repl'"); n != "0" {
		t.Error("a replication role was made")
	}
	itPSQL(t, src, itDB, "DROP PUBLICATION komolos_pub")
}

// lineReader gives one line per Read, so the terminal reads exactly one
// answer at a time, and runs hook before handing out line i.
type lineReader struct {
	lines []string
	i     int
	hook  func(i int)
}

func (r *lineReader) Read(p []byte) (int, error) {
	if r.i >= len(r.lines) {
		return 0, io.EOF
	}
	if r.hook != nil {
		r.hook(r.i)
	}
	n := copy(p, r.lines[r.i]+"\n")
	r.i++
	return n, nil
}

// A failing pre-flight check holds the cutover back: even the exact answer
// does nothing until the check passes again.
func TestServerCopyHeldBack(t *testing.T) {
	src, dst := itServers(t)
	itSetup(t, src, dst)
	want := "cutover " + itDB
	r := &lineReader{lines: []string{src + "/" + itDB, "1", "1", dst, "", "2", itDB, "", want, "", "abort"}}
	r.hook = func(i int) {
		switch i {
		case 7: // at the first cutover question: a sequence the destination lacks
			itPSQL(t, src, itDB, "CREATE SEQUENCE it_late_seq")
		case 9: // after the refusal: put it on the destination too
			itPSQL(t, dst, itDB, "CREATE SEQUENCE it_late_seq")
		}
	}
	var out bytes.Buffer
	in := bufio.NewReader(r)
	f := &flow{stages: realStages, ctx: context.Background(), t: newLineTerm(ui.Plain(&out), in), in: in,
		dir: t.TempDir(), part: workspace.NewPart(time.Now())}
	defer itPSQL(t, src, itDB, "DROP SEQUENCE IF EXISTS it_late_seq")
	if err := f.next(&sessions.Choice{Kind: "database"}); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	s := out.String()
	t.Log("\n" + s)
	if !strings.Contains(s, "Cutover is held back") || !strings.Contains(s, "it_late_seq") {
		t.Fatalf("not held back for the missing sequence")
	}
	if !strings.Contains(s, "Not cut over: a check above failed") {
		t.Error("the exact answer was not refused while held back")
	}
	if n := strings.Count(s, "Type "+want); n != 2 {
		t.Errorf("final question asked %d times, want 2 (before and after the check failed)", n)
	}
	if f.part.Run.Result != "stopped" {
		t.Errorf("run %+v", f.part.Run)
	}
	if ro := itPSQL(t, src, itDB, "SHOW default_transaction_read_only"); ro != "off" {
		t.Errorf("source read-only: %s", ro)
	}
	itLeftovers(t, src, dst)
}

// itSteps runs the move with the answers in lines, and hook before each is
// read, counted from 0. It returns the screen, the part and the report.
func itSteps(t *testing.T, lines []string, hook func(i int)) (string, *workspace.Part, string) {
	t.Helper()
	var out bytes.Buffer
	in := bufio.NewReader(&lineReader{lines: lines, hook: hook})
	f := &flow{stages: realStages, ctx: context.Background(), t: newLineTerm(ui.Plain(&out), in), in: in,
		dir: t.TempDir(), part: workspace.NewPart(time.Now())}
	if err := f.next(&sessions.Choice{Kind: "database"}); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	t.Log("\n" + out.String())
	var report []byte
	if f.part.Run != nil && f.part.Run.Report != "" {
		report, _ = os.ReadFile(filepath.Join(f.dir, f.part.Run.Report))
	}
	return out.String(), f.part, string(report)
}

func itWritable(t *testing.T, src string) {
	t.Helper()
	if ro := itPSQL(t, src, itDB, "SHOW default_transaction_read_only"); ro != "off" {
		t.Errorf("source read-only: %s", ro)
	}
}

// A row that differs ends the cutover: the destination is not opened and the
// source takes writes again.
func TestServerCopyRowsDiffer(t *testing.T) {
	src, dst := itServers(t)
	itSetup(t, src, dst)
	want := "cutover " + itDB
	out, part, report := itSteps(t, []string{src + "/" + itDB, "1", "1", dst, "", "2", itDB, want}, func(i int) {
		if i == 7 {
			itPSQL(t, dst, itDB, "UPDATE orders SET note = 'not what the source has' WHERE id = 777")
		}
	})
	if !strings.Contains(out, "the destination does not match") || !strings.Contains(out, "public.orders (same number of rows, different content)") || !strings.Contains(out, "The source takes writes as before") {
		t.Errorf("not refused")
	}
	if part.Run.Result != "failed" || part.Run.Verdict != "FAIL" || !strings.Contains(report, "**Not moved.** Check: FAIL.") || !strings.Contains(report, "| public.orders | every row | 200000 | 200000 | NO |") {
		t.Errorf("run %+v\n%s", part.Run, report)
	}
	itWritable(t, src)
	itPSQL(t, src, itDB, "INSERT INTO customers(name) VALUES ('after')")
	itLeftovers(t, src, dst)
}

// A table made on the source after the copy began is not being copied, so
// the cutover is held back until it is gone or the move starts again.
func TestServerCopyNewTableHoldsBack(t *testing.T) {
	src, dst := itServers(t)
	itSetup(t, src, dst)
	want := "cutover " + itDB
	out, part, report := itSteps(t, []string{src + "/" + itDB, "1", "1", dst, "", "2", itDB, "", want, "abort"}, func(i int) {
		if i == 7 {
			itPSQL(t, src, itDB, "CREATE TABLE late (id int PRIMARY KEY)")
		}
	})
	for _, s := range []string{"Cutover is held back", "changed since the copy began: public.late added", "missing: public.late", "not being copied: public.late", "Not cut over: a check above failed"} {
		if !strings.Contains(out, s) {
			t.Errorf("output lacks %q", s)
		}
	}
	if part.Run.Result != "stopped" || part.Run.Verdict != "FAIL" || !strings.Contains(report, "public.late") {
		t.Errorf("run %+v\n%s", part.Run, report)
	}
	itWritable(t, src)
	itLeftovers(t, src, dst)
}

// What the copy cannot bring is said before it starts, and the cutover waits
// for the stored files. Saved views are filled on the way.
func TestServerCopyLeftBehind(t *testing.T) {
	src, dst := itServers(t)
	itSetup(t, src, dst)
	itPSQL(t, src, itDB, `CREATE UNLOGGED TABLE cache (k text PRIMARY KEY); INSERT INTO cache VALUES ('a');
CREATE MATERIALIZED VIEW per_customer AS SELECT customer_id, sum(total) AS total FROM orders GROUP BY 1;
CREATE MATERIALIZED VIEW best AS SELECT max(total) AS m FROM per_customer; SELECT lo_from_bytea(0, 'hello')`)
	want := "cutover " + itDB
	out, part, report := itSteps(t, []string{src + "/" + itDB, "1", "1", dst, "", "2", itDB, want, "", want}, func(i int) {
		if i == 8 {
			sh := "pg_dump -w -a -b -T '*.*' -d '" + src + "/" + itDB + "' | psql -X -w -q -d '" + dst + "/" + itDB + "'"
			if b, err := exec.Command("bash", "-o", "pipefail", "-c", sh).CombinedOutput(); err != nil {
				t.Errorf("%v: %s", err, b)
			}
		}
	})
	for _, s := range []string{"Not copied", "large objects", "2 filled", "1 file in the source, 0 in the destination", "Cutover is held back", "arrive empty: public.cache", "Moved " + itDB} {
		if !strings.Contains(out, s) {
			t.Errorf("output lacks %q", s)
		}
	}
	if part.Run.Result != "moved" || part.Run.Verdict != "WARNING" || !strings.Contains(report, "## Not copied") || !strings.Contains(report, "| PASS | Stored files | the same on both sides |") {
		t.Errorf("run %+v\n%s", part.Run, report)
	}
	if n := itPSQL(t, dst, itDB, "SELECT m FROM best"); n == "" {
		t.Error("the saved view is empty")
	}
	itLeftovers(t, src, dst)
	itPSQL(t, src, "postgres", "ALTER DATABASE "+itDB+" RESET default_transaction_read_only")
}

// Tables that are too large to compare whole are said before the cutover,
// and a move with one that was only counted is not called fully checked.
func TestServerCopyNotFullyChecked(t *testing.T) {
	src, dst := itServers(t)
	itSetup(t, src, dst)
	itPSQL(t, src, itDB, "CREATE TABLE log (what text); INSERT INTO log SELECT 'l' || g FROM generate_series(1, 5000) g")
	defer func() { compareLimit = 0 }()
	compareLimit = 200 << 10
	out, part, _ := itSteps(t, []string{src + "/" + itDB, "1", "1", dst, "", "2", itDB, "cutover " + itDB}, nil)
	for _, s := range []string{"only the first and last 10000 of", "public.log only counted", "Not everything could be checked"} {
		if !strings.Contains(out, s) {
			t.Errorf("output lacks %q", s)
		}
	}
	if part.Run.Result != "moved-not-fully-checked" || part.Run.Verdict != "NOT CHECKED" {
		t.Errorf("run %+v", part.Run)
	}
	itPSQL(t, src, "postgres", "ALTER DATABASE "+itDB+" RESET default_transaction_read_only")
}

// A change to the source's tables while it copies stops the copy, which
// would otherwise wait for ever.
func TestServerCopyStopsWhenTablesChange(t *testing.T) {
	src, dst := itServers(t)
	itSetup(t, src, dst)
	defer func(d time.Duration) { driftEvery = d }(driftEvery)
	driftEvery = 100 * time.Millisecond
	out, part, report := itSteps(t, []string{src + "/" + itDB, "1", "1", dst, "", "2", itDB}, func(i int) {
		if i == 6 {
			go func() {
				for n := 0; n < 200; n++ {
					o, _ := exec.Command("psql", "-X", "-w", "-At", "-d", src+"/"+itDB, "-c", "SELECT count(*) FROM pg_replication_slots").Output()
					if strings.TrimSpace(string(o)) != "0" {
						_ = exec.Command("psql", "-X", "-w", "-d", src+"/"+itDB, "-c", "ALTER TABLE orders ADD COLUMN late int DEFAULT 1").Run()
						return
					}
					time.Sleep(20 * time.Millisecond)
				}
			}()
		}
	})
	if !strings.Contains(out, "the source's tables changed during the copy: public.orders.late added") || part.Run.Result != "failed" || !strings.Contains(report, "public.orders.late added") {
		t.Errorf("run %+v\n%s", part.Run, report)
	}
	itWritable(t, src)
	itLeftovers(t, src, dst)
}
