package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/komolos-io/komolos-agent/internal/dbcheck"
	"github.com/komolos-io/komolos-agent/internal/setup"
	"github.com/komolos-io/komolos-agent/internal/ui"
)

// checkingDB is a destination whose database accepts the source only under
// the name on its certificate and with the right CA file.
type checkingDB struct {
	pgConn
	db    string
	tried int
}

func (d *checkingDB) ExecSecret(_ context.Context, stmt, _ string) error {
	d.tried++
	const at = `ERROR:  could not connect to the publisher: connection to server at "x" (192.0.2.1), port 5432 failed: `
	switch {
	case !strings.Contains(stmt, "/right.crt"):
		return errors.New(at + `root certificate file "/wrong.crt" does not exist`)
	case !strings.Contains(stmt, "db1.shop"):
		return errors.New(at + `server certificate for "db1.shop" does not match host name "192.0.2.1"`)
	}
	return errors.New(at + `FATAL:  password authentication failed for user "komolos_repl"`)
}

func checkSourceTest(t *testing.T, answers string) (host string, opts map[string]string, ok bool, d *checkingDB, out string) {
	t.Helper()
	d = &checkingDB{}
	old := newPGConn
	newPGConn = func(_ dbcheck.Target, db string, _ bool) pgConn { d.db = db; return d }
	defer func() { newPGConn = old }()
	var b bytes.Buffer
	f := &flow{ctx: context.Background(), t: newLineTerm(ui.Plain(&b), strings.NewReader(answers))}
	src := dbcheck.Side{Target: dbcheck.Target{Host: "192.0.2.1", Port: 5432, Database: "shop"}}
	dst := dbcheck.Side{Target: dbcheck.Target{Host: "db2", Port: 5432, Database: "shop"}}
	host, _, opts, ok = f.checkSource(src, dst, true, "192.0.2.1", 5432, setup.Link{Mode: setup.TLSFull, CA: "/wrong.crt"})
	return host, opts, ok, d, b.String()
}

func TestCheckSourceGoesOnOnlyWhenItPasses(t *testing.T) {
	host, opts, ok, d, out := checkSourceTest(t, "\n2\n/right.crt\n3\ndb1.shop\n")
	if !ok || host != "db1.shop" || opts["sslmode"] != "verify-full" || opts["sslrootcert"] != "'/right.crt'" || d.tried != 3 {
		t.Fatalf("%s %v %v %d\n%s", host, opts, ok, d.tried, out)
	}
	if d.db != "postgres" {
		t.Error("the new database does not exist yet; the check must use another")
	}
	for _, want := range []string{"no CA certificate at /wrong.crt", "is for db1.shop, not 192.0.2.1", "certificate and name are checked"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in\n%s", want, out)
		}
	}
}

func TestCheckSourceStops(t *testing.T) {
	for _, a := range []string{"\n4\n", "", "\n", "\n2\n", "\n9\n", "\n2\n/right.crt\n3\n\n4\n"} {
		if _, opts, ok, _, out := checkSourceTest(t, a); ok || opts != nil {
			t.Errorf("%q must not pass\n%s", a, out)
		}
	}
}
