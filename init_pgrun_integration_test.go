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
	"os"
	"os/exec"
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
		itPSQL(t, s, "postgres", "DROP DATABASE IF EXISTS "+itDB+" WITH (FORCE)")
	}
	itPSQL(t, src, "postgres", "CREATE DATABASE "+itDB)
	itPSQL(t, src, itDB, `CREATE TABLE customers (id serial PRIMARY KEY, name text NOT NULL);
CREATE TABLE orders (id bigserial PRIMARY KEY, customer_id int REFERENCES customers(id), total numeric(12,2), note text);
CREATE SCHEMA billing;
CREATE TABLE billing.invoices (id uuid PRIMARY KEY DEFAULT gen_random_uuid(), order_id bigint, amount numeric);
INSERT INTO customers(name) SELECT 'c'||g FROM generate_series(1,2000) g;
INSERT INTO orders(customer_id,total,note) SELECT 1+(g%2000), g*1.5, repeat('x',200) FROM generate_series(1,200000) g;
INSERT INTO billing.invoices(order_id,amount) SELECT g, g FROM generate_series(1,10000) g`)
	t.Cleanup(func() {
		for _, s := range []string{src, dst} {
			_, _ = exec.Command("psql", "-X", "-w", "-d", s+"/postgres", "-c", "DROP DATABASE IF EXISTS "+itDB+" WITH (FORCE)").CombinedOutput()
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

	out, part := itRun(t, src, dst, src+"/"+itDB+"\n1\n1\n"+dst+"\n\n"+itDB+"\nyes\n")
	close(stop)
	wg.Wait()
	t.Logf("writer: %d writes, %d refused", ok.Load(), failed.Load())

	if !strings.Contains(out, "rows match") || part.Stage != workspace.StageCutover || part.Run == nil || part.Run.Result != "moved" || part.Run.Verified != "match" {
		t.Fatalf("not moved: stage %s run %+v", part.Stage, part.Run)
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
	out, part := itRun(t, src, dst, src+"/"+itDB+"\n1\n1\n"+dst+"\n\n"+itDB+"\nyes\n")
	if !strings.Contains(out, "injected failure") || !strings.Contains(out, "takes writes again") || part.Run.Result != "failed" {
		t.Fatalf("run %+v", part.Run)
	}
	if ro := itPSQL(t, src, itDB, "SHOW default_transaction_read_only"); ro != "off" {
		t.Errorf("source still read-only: %s", ro)
	}
	itPSQL(t, src, itDB, "INSERT INTO customers(name) VALUES ('after')")
	itLeftovers(t, src, dst)
}

// Declining the cutover leaves the source as it was.
func TestServerCopyDeclined(t *testing.T) {
	src, dst := itServers(t)
	itSetup(t, src, dst)
	out, part := itRun(t, src, dst, src+"/"+itDB+"\n1\n1\n"+dst+"\n\n"+itDB+"\nno\n")
	if !strings.Contains(out, "Not cut over") || part.Run.Result != "stopped" {
		t.Fatalf("run %+v", part.Run)
	}
	if ro := itPSQL(t, src, itDB, "SHOW default_transaction_read_only"); ro != "off" {
		t.Errorf("source read-only: %s", ro)
	}
	itLeftovers(t, src, dst)
}
