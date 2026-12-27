//go:build pgintegration

package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/komolos-io/komolos-agent/internal/setup"
	"github.com/komolos-io/komolos-agent/internal/ui"
)

// The early check against a real database holding things a live move trips
// on or leaves behind. Needs what TestServerCopy needs.
func TestPrecheckRealDatabase(t *testing.T) {
	src, dst := itServers(t)
	itSetup(t, src, dst)
	itPSQL(t, src, "postgres", "DROP ROLE IF EXISTS komolos_it_app; CREATE ROLE komolos_it_app LOGIN")
	t.Cleanup(func() {
		itPSQL(t, src, "postgres", "DROP DATABASE IF EXISTS "+itDB+" WITH (FORCE)")
		itPSQL(t, src, "postgres", "DROP ROLE IF EXISTS komolos_it_app")
	})
	itPSQL(t, src, itDB, `CREATE TABLE log (what text); INSERT INTO log VALUES ('a'); UPDATE log SET what = 'b';
CREATE UNLOGGED TABLE cache (k int PRIMARY KEY); CREATE MATERIALIZED VIEW sums AS SELECT count(*) FROM orders;
GRANT SELECT ON orders TO komolos_it_app; SELECT lo_from_bytea(0, 'x');
ALTER TABLE customers ENABLE ROW LEVEL SECURITY; ALTER DATABASE `+itDB+` SET app.secret = 'do-not-show-me'`)
	state := "SELECT md5(string_agg(x, '')) FROM (SELECT oid::text || relname || coalesce(relacl::text, '') x FROM pg_class UNION ALL SELECT rolname FROM pg_roles UNION ALL SELECT slot_name FROM pg_replication_slots ORDER BY 1) q"
	before := itPSQL(t, src, itDB, state)

	var out bytes.Buffer
	lt := newLineTerm(ui.Plain(&out), strings.NewReader(""))
	c := &connectFlow{ctx: context.Background(), t: lt, env: setup.SystemEnv(), closed: lt.Closed, dir: t.TempDir(), reading: true}
	if err := c.setAddress(src + "/" + itDB + "?sslmode=disable"); err != nil {
		t.Fatal(err)
	}
	p := &precheckFlow{ctx: c.ctx, t: lt, src: c, dir: c.dir}
	p.dst = p.side()
	if err := p.dst.setAddress(dst + "/?sslmode=disable"); err != nil {
		t.Fatal(err)
	}
	if err := p.once(); err == nil {
		t.Errorf("a database with row security is not ready\n%s", out.String())
	}
	b, _ := os.ReadFile(filepath.Join(c.dir, "komolos-precheck-127.0.0.1-"+itDB+".md"))
	for _, want := range []string{"public.log: your app's updates", "public.customers: the copy cannot see every row", "komolos_it_app", "1 file stored", "public.sums: arrive empty", "public.cache: arrive empty", "app.secret"} {
		if !strings.Contains(string(b), want) {
			t.Errorf("missing %q in\n%s", want, b)
		}
	}
	if strings.Contains(string(b)+out.String(), "do-not-show-me") {
		t.Error("a setting's value was shown")
	}
	if after := itPSQL(t, src, itDB, state); after != before {
		t.Error("the check changed something on the source")
	}
}
