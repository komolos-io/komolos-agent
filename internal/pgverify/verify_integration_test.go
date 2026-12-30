//go:build pgintegration

package pgverify

// Compares two real databases. Start two PostgreSQL servers reachable with
// psql as a superuser without a prompt, then:
//
//	KOMOLOS_PG_SOURCE=postgresql://postgres@127.0.0.1:55432 \
//	KOMOLOS_PG_DEST=postgresql://postgres@127.0.0.1:55433 \
//	go test -tags pgintegration ./internal/pgverify

import (
	"context"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"

	"github.com/komolos-io/komolos-agent/internal/dbcheck"
)

const itDB = "komolos_verify_it"

func servers(t *testing.T) (src, dst string) {
	src, dst = os.Getenv("KOMOLOS_PG_SOURCE"), os.Getenv("KOMOLOS_PG_DEST")
	if src == "" || dst == "" {
		t.Skip("KOMOLOS_PG_SOURCE and KOMOLOS_PG_DEST not set")
	}
	return strings.TrimRight(src, "/"), strings.TrimRight(dst, "/")
}

func psql(t *testing.T, server, db, sql string) string {
	t.Helper()
	out, err := exec.Command("psql", "-X", "-w", "-q", "-At", "-v", "ON_ERROR_STOP=1", "-d", server+"/"+db, "-c", sql).CombinedOutput()
	if err != nil {
		t.Fatalf("psql %.200s: %v: %s", sql, err, out)
	}
	return strings.TrimSpace(string(out))
}

// everything uses one of each thing a move has to bring, with the
// definitions PostgreSQL is known to write differently after a reload.
const everything = `
CREATE TYPE mood AS ENUM ('sad', 'ok', 'happy');
CREATE DOMAIN email AS text CHECK (VALUE ~ '@');
CREATE TYPE pair AS (a int, b text);
CREATE TYPE span AS RANGE (subtype = numeric);
CREATE SCHEMA billing; CREATE SCHEMA "Odd Name";
CREATE EXTENSION IF NOT EXISTS pgcrypto;
CREATE TABLE customers (id serial PRIMARY KEY, name varchar(80) NOT NULL, status varchar(20) DEFAULT 'new' CHECK (status IN ('new', 'old', 'gone')),
 mail email, feels mood DEFAULT 'ok', extra jsonb, dropped int, joined timestamptz DEFAULT now(), score float8, k pair, s span, komolos int);
ALTER TABLE customers DROP COLUMN dropped;
CREATE TABLE orders (id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY, customer_id int REFERENCES customers(id) ON DELETE CASCADE, total numeric(12,2),
 vat numeric GENERATED ALWAYS AS (total * 0.075) STORED, note text COLLATE "C", CONSTRAINT positive CHECK (total >= 0 AND (note IS NULL OR length(note) < 1000)));
CREATE TABLE events (at timestamptz NOT NULL, what text, PRIMARY KEY (at, what)) PARTITION BY RANGE (at);
CREATE TABLE events_25 PARTITION OF events FOR VALUES FROM ('2025-01-01') TO ('2026-01-01');
CREATE TABLE events_26 PARTITION OF events FOR VALUES FROM ('2026-01-01') TO ('2027-01-01');
CREATE TABLE base (id int PRIMARY KEY, x text); CREATE TABLE kid (y text, PRIMARY KEY (id)) INHERITS (base);
CREATE TABLE "Odd Name"."My Table" ("Key" uuid PRIMARY KEY DEFAULT gen_random_uuid(), "select" text, t text);
CREATE TABLE billing.log (what text); ALTER TABLE billing.log REPLICA IDENTITY FULL;
CREATE UNLOGGED TABLE cache (k text PRIMARY KEY, v text);
CREATE INDEX orders_note ON orders (lower(note)) WHERE note IN ('a', 'b') AND total > 10;
CREATE UNIQUE INDEX customers_mail ON customers (mail) INCLUDE (name);
CREATE INDEX customers_status ON customers (status) WHERE status IN ('new', 'old');
CREATE VIEW recent AS SELECT c.id, c.name, sum(o.total) AS total FROM customers c JOIN orders o ON o.customer_id = c.id WHERE c.status IN ('new', 'old') GROUP BY c.id, c.name;
CREATE MATERIALIZED VIEW top AS SELECT customer_id, sum(total) FROM orders GROUP BY 1;
CREATE FUNCTION stamp() RETURNS trigger LANGUAGE plpgsql SET search_path = public AS $$ BEGIN NEW.note := coalesce(NEW.note, 'none'); RETURN NEW; END $$;
CREATE FUNCTION add(a int, b int DEFAULT 1) RETURNS int LANGUAGE sql IMMUTABLE AS 'SELECT a + b';
CREATE PROCEDURE tidy() LANGUAGE sql AS 'DELETE FROM cache';
CREATE AGGREGATE total_of (int) (sfunc = int4pl, stype = int, initcond = '0');
CREATE TRIGGER orders_stamp BEFORE INSERT ON orders FOR EACH ROW WHEN (NEW.total > 0) EXECUTE FUNCTION stamp();
CREATE RULE no_delete AS ON DELETE TO base DO INSTEAD NOTHING;
CREATE SEQUENCE billing.invoice_no START 100 INCREMENT 5 MAXVALUE 100000 CYCLE;
CREATE STATISTICS customers_stats (dependencies) ON name, status FROM customers;
CREATE TEXT SEARCH CONFIGURATION plain (COPY = simple);
INSERT INTO customers (name, status, extra, score, k, s) SELECT 'c' || g, 'new', '{"b": 1, "a": [1, 2]}', g / 7.0, ROW(g, 'x'::text)::pair, numrange(g, g + 1)::text::span FROM generate_series(1, 5000) g;
INSERT INTO orders (customer_id, total, note) SELECT 1 + g % 5000, g / 3.0, 'n' || g FROM generate_series(1, 20000) g;
INSERT INTO events SELECT '2025-06-01'::timestamptz + g * interval '1 hour', 'e' || g FROM generate_series(1, 8000) g;
INSERT INTO base VALUES (1, 'a'); INSERT INTO kid VALUES (2, 'b', 'c');
INSERT INTO "Odd Name"."My Table" ("select", t) SELECT 's' || g, E'line\nbreak\t' || g FROM generate_series(1, 100) g;
INSERT INTO billing.log SELECT 'same' FROM generate_series(1, 3); INSERT INTO cache VALUES ('a', 'b');
SELECT nextval('billing.invoice_no');
REFRESH MATERIALIZED VIEW top;`

// fixture is everything, without what a server older than ver lacks.
func fixture(ver string) string {
	s := everything
	n, _ := strconv.Atoi(ver)
	if n < 120000 {
		s = strings.Replace(s, "GENERATED ALWAYS AS (total * 0.075) STORED", "DEFAULT 1", 1)
	}
	if n < 110000 {
		s = strings.NewReplacer("EXECUTE FUNCTION", "EXECUTE PROCEDURE", "CREATE PROCEDURE tidy() LANGUAGE sql", "CREATE FUNCTION tidy() RETURNS void LANGUAGE sql",
			", PRIMARY KEY (at, what)) PARTITION", ") PARTITION", " INCLUDE (name)", "").Replace(s)
	}
	return s
}

// pair makes the source, and the destination the way a move does: the
// structure with pg_dump, then every row and the sequence values.
func pair(t *testing.T) (src, dst string) {
	src, dst = servers(t)
	for _, s := range []string{src, dst} {
		psql(t, s, "postgres", "DROP DATABASE IF EXISTS "+itDB)
		psql(t, s, "postgres", "CREATE DATABASE "+itDB)
	}
	t.Cleanup(func() {
		for _, s := range []string{src, dst} {
			_ = exec.Command("psql", "-X", "-w", "-d", s+"/postgres", "-c", "DROP DATABASE IF EXISTS "+itDB).Run()
		}
	})
	psql(t, src, itDB, fixture(psql(t, src, itDB, "SHOW server_version_num")))
	sh := "pg_dump -w --schema-only --no-owner --no-privileges -d '" + src + "/" + itDB + "' | psql -X -w -q -v ON_ERROR_STOP=1 -d '" + dst + "/" + itDB + "' >/dev/null && " +
		"pg_dump -w --data-only --disable-triggers -T cache -d '" + src + "/" + itDB + "' | psql -X -w -q -v ON_ERROR_STOP=1 -d '" + dst + "/" + itDB + "' >/dev/null"
	if out, err := exec.Command("bash", "-o", "pipefail", "-c", sh).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	return src, dst
}

func reader(t *testing.T, server string) Server {
	t.Helper()
	tg, err := dbcheck.Parse(server + "/" + itDB)
	if err != nil {
		t.Fatal(err)
	}
	return Server{Target: tg}
}

func take(t *testing.T, server string) *Inventory {
	t.Helper()
	inv, err := Take(context.Background(), reader(t, server))
	if err != nil {
		t.Fatal(err)
	}
	return inv
}

func find(cs []Check, name string) Check {
	for _, c := range cs {
		if c.Name == name {
			return c
		}
	}
	return Check{}
}

// The same database on both sides passes everything, whatever PostgreSQL
// rewrote on the way.
func TestSameStructure(t *testing.T) {
	src, dst := pair(t)
	a, b := take(t, src), take(t, dst)
	cs := Structure(a, b)
	for _, c := range cs {
		t.Logf("%-12s %-14s %s", c.Status, c.Name, c.Detail)
		if c.Status != Pass && !(c.Name == "Extensions" && c.Status == Warning && a.Major != b.Major) { // a newer server brings newer extensions
			t.Errorf("%s: %s %v", c.Name, c.Detail, c.Items)
		}
	}
	for _, k := range kinds {
		if k.kind != "policy" && a.Count(k.kind) == 0 {
			t.Errorf("nothing read for %s", k.many)
		}
	}
	if a.Fingerprint() != take(t, src).Fingerprint() {
		t.Error("the same structure gave two fingerprints")
	}
}

// Every one of these changes is found: on the source, against the way it was
// when the copy began, and between the two sides.
func TestStructureChangesAreFound(t *testing.T) {
	src, dst := pair(t)
	start, dest := take(t, src), take(t, dst)
	for _, x := range []struct{ do, undo, check, name string }{
		{"CREATE TABLE late (id int PRIMARY KEY)", "DROP TABLE late", "Tables", "public.late"},
		{"ALTER TABLE orders ADD COLUMN late int", "", "Columns", "public.orders.late"},
		{"ALTER TABLE customers ALTER COLUMN extra TYPE json USING extra::json", "", "Columns", "public.customers.extra"},
		{"ALTER TABLE customers ALTER COLUMN status SET DEFAULT 'old'", "", "Columns", "public.customers.status"},
		{"ALTER TABLE customers ALTER COLUMN name DROP NOT NULL", "", "Columns", "public.customers.name"},
		{"ALTER TABLE orders DROP CONSTRAINT positive", "", "Constraints", "public.orders positive"},
		{"ALTER TABLE orders DROP CONSTRAINT orders_customer_id_fkey, ADD CONSTRAINT orders_customer_id_fkey FOREIGN KEY (customer_id) REFERENCES customers(id)", "", "Constraints", "public.orders orders_customer_id_fkey"},
		{"ALTER DOMAIN email ADD CONSTRAINT short CHECK (length(VALUE) < 90)", "", "Constraints", "public.email short"},
		{"CREATE INDEX late ON orders (total)", "", "Indexes", "public.late"},
		{"DROP INDEX customers_status; CREATE INDEX customers_status ON customers (status) WHERE status IN ('new', 'gone')", "", "Indexes", "public.customers_status"},
		{"CREATE OR REPLACE VIEW recent AS SELECT c.id, c.name, max(o.total) AS total FROM customers c JOIN orders o ON o.customer_id = c.id GROUP BY c.id, c.name", "", "Views", "public.recent"},
		{"CREATE OR REPLACE FUNCTION add(a int, b int DEFAULT 1) RETURNS int LANGUAGE sql IMMUTABLE AS 'SELECT a + b + 0'", "", "Routines", "public.add(a integer, b integer)"},
		{"ALTER TABLE orders DISABLE TRIGGER orders_stamp", "", "Triggers", "public.orders orders_stamp"},
		{"ALTER SEQUENCE billing.invoice_no INCREMENT 7", "", "Sequences", "billing.invoice_no"},
		{"ALTER SEQUENCE customers_id_seq OWNED BY NONE", "", "Sequences", "public.customers_id_seq"},
		{"ALTER TYPE mood ADD VALUE 'great'", "", "Types", "public.mood"},
		{"CREATE EXTENSION citext", "", "Extensions", "citext"},
		{"ALTER TABLE billing.log REPLICA IDENTITY DEFAULT", "", "Tables", "billing.log"},
	} {
		before := take(t, src)
		psql(t, src, itDB, x.do)
		now := take(t, src)
		if d := Drift(before, now); len(d) == 0 || before.Fingerprint() == now.Fingerprint() {
			t.Errorf("%s: not seen on the source", x.do)
		}
		c := find(Structure(now, dest), x.check)
		if c.Status == Pass || !strings.Contains("\n"+strings.Join(c.Items, "\n")+"\n", "\n"+x.name+"\n") {
			t.Errorf("%s: %s %q, items %v", x.do, c.Status, c.Detail, c.Items)
		}
		cs := Ready(Before{Start: start, Now: now, Dest: dest, Database: itDB})
		if v := Verdict(cs); v != Fail {
			t.Errorf("%s: cutover would go ahead (%s)", x.do, v)
		}
		if c := find(cs, "Source unchanged"); c.Status != Fail {
			t.Errorf("%s: the source's change is only %s", x.do, c.Status)
		}
		if x.undo != "" {
			psql(t, src, itDB, x.undo)
		}
	}
}

// A change made on both sides on purpose does not hold the cutover back.
func TestSameChangeOnBothSides(t *testing.T) {
	src, dst := pair(t)
	start := take(t, src)
	for _, s := range []string{src, dst} {
		psql(t, s, itDB, "CREATE INDEX late ON orders (total) WHERE note IN ('a', 'b')")
	}
	b := Before{Start: start, Now: take(t, src), Dest: take(t, dst)}
	c := find(Ready(b), "Source unchanged")
	if c.Status != Warning || !strings.Contains(c.Detail, "public.late added") {
		t.Errorf("%+v", c)
	}
	if v := Verdict(Structure(b.Now, b.Dest)); v != Pass && (v != Warning || b.Now.Major == b.Dest.Major) {
		t.Errorf("structure: %s", v)
	}
}

func compareRows(t *testing.T, src, dst string, limit int64) ([]TableRows, []Check) {
	t.Helper()
	p := PlanRows(take(t, src), take(t, dst), limit)
	n := 0
	ts, cs, err := Rows(context.Background(), reader(t, src), reader(t, dst), p, func(done, total int) { n = done })
	if err != nil {
		t.Fatal(err)
	}
	if n != len(p.Tables) {
		t.Errorf("progress stopped at %d of %d", n, len(p.Tables))
	}
	return ts, cs
}

func TestRows(t *testing.T) {
	src, dst := pair(t)
	ts, cs := compareRows(t, src, dst, 0)
	for _, c := range cs {
		t.Logf("%-12s %-16s %s", c.Status, c.Name, c.Detail)
	}
	if v := Verdict(cs); v != Pass {
		t.Fatalf("the same rows gave %s: %+v", v, cs)
	}
	if len(ts) != 8 {
		t.Errorf("%d tables compared, want 8: %+v", len(ts), ts)
	}
	for _, x := range []struct{ do, undo, check, says string }{
		{"UPDATE customers SET score = score + 1e-12 WHERE id = 17", "UPDATE customers SET score = 17 / 7.0 WHERE id = 17", "Rows", "public.customers (same number of rows, different content)"},
		{"UPDATE orders SET note = 'x' WHERE id = 17", "UPDATE orders SET note = 'n17' WHERE id = 17", "Rows", "public.orders (same number of rows, different content)"},
		{"DELETE FROM kid", "INSERT INTO kid VALUES (2, 'b', 'c')", "Rows", "public.kid (1 and 0 rows)"},
		{"DELETE FROM billing.log WHERE ctid = (SELECT max(ctid) FROM billing.log)", "INSERT INTO billing.log VALUES ('same')", "Rows", "billing.log (3 and 2 rows)"},
		{"SELECT setval('customers_id_seq', 4999)", "SELECT setval('customers_id_seq', 5000)", "Sequence values", "public.customers_id_seq"},
	} {
		psql(t, dst, itDB, x.do)
		_, cs := compareRows(t, src, dst, 0)
		if c := find(cs, x.check); c.Status != Fail || !strings.Contains(c.Detail, x.says) {
			t.Errorf("%s: %+v", x.do, c)
		}
		psql(t, dst, itDB, x.undo)
	}
	if _, cs := compareRows(t, src, dst, 0); Verdict(cs) != Pass {
		t.Errorf("not the same again: %+v", cs)
	}

	// Too large to read whole: sampled by key, or only counted, and said.
	_, cs = compareRows(t, src, dst, 1)
	if v := Verdict(cs); v != NotChecked {
		t.Errorf("nothing was read whole, verdict %s: %+v", v, cs)
	}
	psql(t, dst, itDB, "UPDATE orders SET note = 'x' WHERE id = 19999")
	if _, cs = compareRows(t, src, dst, 1); find(cs, "Rows").Status != Fail {
		t.Errorf("the sample missed a new row: %+v", cs)
	}
}

// What the copy leaves behind is said before the cutover.
func TestLeftBehind(t *testing.T) {
	src, dst := pair(t)
	t.Cleanup(func() {
		_ = exec.Command("psql", "-X", "-w", "-d", src+"/postgres", "-c", "DROP DATABASE IF EXISTS "+itDB).Run()
		_ = exec.Command("psql", "-X", "-w", "-d", src+"/postgres", "-c", "DROP ROLE IF EXISTS verify_app").Run()
	})
	psql(t, src, itDB, "CREATE ROLE verify_app LOGIN; GRANT SELECT ON customers TO verify_app; SELECT lo_from_bytea(0, 'hello')")
	psql(t, dst, itDB, "DROP MATERIALIZED VIEW top; CREATE MATERIALIZED VIEW top AS SELECT customer_id, sum(total) FROM orders GROUP BY 1 WITH NO DATA")
	a, b := take(t, src), take(t, dst)
	cs := Ready(Before{Start: a, Now: a, Loaded: b, Dest: b, Database: itDB})
	for name, want := range map[string]Status{"Stored files": Fail, "Saved views": Warning, "Unlogged tables": Warning, "Logins": Warning, "Every table copied": Fail, "Source unchanged": Pass} {
		c := find(cs, name)
		t.Logf("%-12s %-18s %s | %s", c.Status, name, c.Detail, c.Fix)
		if c.Status != want {
			t.Errorf("%s is %q, want %q", name, c.Status, want)
		}
	}
	// The command it gives for the files works.
	cmd := strings.NewReplacer("SOURCE", "'"+src+"/"+itDB+"'", "DESTINATION", "-X -w -q '"+dst+"/"+itDB+"'").Replace(strings.TrimPrefix(find(cs, "Stored files").Fix, "Copy them: "))
	if out, err := exec.Command("bash", "-o", "pipefail", "-c", cmd).CombinedOutput(); err != nil {
		t.Fatalf("%s: %v: %s", cmd, err, out)
	}
	b = take(t, dst)
	if c := find(Ready(Before{Start: a, Now: a, Dest: b}), "Stored files"); c.Status != Pass {
		t.Errorf("after copying them: %+v", c)
	}
	if _, cs := compareRows(t, src, dst, 0); find(cs, "Stored files").Status != Pass {
		t.Errorf("content: %+v", cs)
	}
	psql(t, dst, itDB, "SELECT lowrite(lo_open(oid, 131072), 'jello') FROM pg_largeobject_metadata")
	if _, cs := compareRows(t, src, dst, 0); find(cs, "Stored files").Status != Fail {
		t.Errorf("a changed file passed: %+v", cs)
	}
}
