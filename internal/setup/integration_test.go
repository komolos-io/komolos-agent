//go:build pgintegration

package setup

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/komolos-io/komolos-agent/internal/dbcheck"
)

// Against a real server (KOMOLOS_PG_SOURCE, with its password in
// PGPASSFILE), from this machine: a healthy connection passes every check,
// each planted mistake stops at its own check, and nothing is left behind.
func TestRealServer(t *testing.T) {
	dsn := os.Getenv("KOMOLOS_PG_SOURCE")
	if dsn == "" {
		t.Skip("set KOMOLOS_PG_SOURCE")
	}
	a, err := dbcheck.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	c := Conn{Host: a.Host, Port: a.Port, Database: "postgres", User: a.User, TLS: TLSOff}
	pw, where := SystemEnv().Password(c)
	if where == "" {
		t.Fatal("no password found")
	}
	c.SetPassword(pw)
	left := func() string {
		out, err := Local{}.PSQL(context.Background(), c.connString("16"), pw, "SELECT (SELECT count(*) FROM pg_replication_slots), (SELECT count(*) FROM pg_publication), (SELECT count(*) FROM pg_roles), (SELECT count(*) FROM pg_class);\n")
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	before := left()
	if r := run(t, c, Local{}); !r.Passed {
		t.Fatalf("%+v", r.Checks)
	}
	faults := map[string]func(*Conn){
		CheckPort:  func(c *Conn) { c.Port = 1 },
		CheckTLS:   func(c *Conn) { c.TLS = TLSRequire },
		CheckLogin: func(c *Conn) { c.SetPassword("not it") },
	}
	if on, err := (Local{}).PSQL(context.Background(), c.connString("16"), pw, "SHOW ssl;\n"); err != nil {
		t.Fatal(err)
	} else if on == "on" {
		// This server offers encryption, so the fault is a CA file that is
		// not there.
		faults[CheckTLS] = func(c *Conn) { c.TLS, c.CA = TLSCA, "/nowhere/ca.crt" }
	}
	for want, change := range faults {
		bad := c
		change(&bad)
		r := run(t, bad, Local{})
		if f, _ := r.Failed(); f.ID != want {
			t.Errorf("want %s, got %+v", want, f)
		}
	}
	bad := c
	bad.Database = "no_such"
	if f, _ := run(t, bad, Local{}).Failed(); !strings.Contains(f.Value, "no_such") {
		t.Errorf("%+v", f)
	}
	if after := left(); after != before {
		t.Errorf("something was left on the server: %q, then %q", before, after)
	}
}
