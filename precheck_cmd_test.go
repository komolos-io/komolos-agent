package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/komolos-io/komolos-agent/internal/setup"
	"github.com/komolos-io/komolos-agent/internal/ui"
)

// readable is a source and a destination behind one place: port 5433 is the
// destination.
type readable struct {
	source
	nokey bool
}

func (r *readable) PSQL(_ context.Context, conn, password, sql string) (string, error) {
	if password != "S3CRET" {
		return "", setup.ClientError{Msg: `connection to server at "db1" (10.20.0.5), port 5432 failed: FATAL:  password authentication failed for user "x"`}
	}
	switch {
	case strings.Contains(sql, "inet_client_addr"):
		return "160004\t16.4\t10.8.0.2\t10.20.0.5\t\tf\tlogical\t10\t0\t10\t0\tt\t\t1000000", nil
	case strings.Contains(conn, "port='5433'"):
		return `{"k":"server","n":"16.4","m":"160004"}` + "\n" + `{"k":"subscribe","n":"postgres"}` + "\n" + `{"k":"database","n":"template1","m":"UTF8 C"}`, nil
	}
	out := `{"k":"server","n":"16.4","m":"160004","c":5000000}
{"k":"database","n":"shop","m":"UTF8 C"}
{"k":"wal","n":"logical"}
{"k":"user","n":"postgres","m":"super"}
{"k":"tables","n":"tables","c":2}
{"k":"role","n":"app","m":"login"}`
	if r.nokey {
		out += "\n" + `{"k":"nokey","n":"public.log","c":4}`
	}
	return out, nil
}

func precheckTest(t *testing.T, answers string, r *readable, passwords ...string) (*precheckFlow, *bytes.Buffer) {
	t.Helper()
	c, _, out := connectTest(t, answers, passwords...)
	c.reading = true
	c.newPlace = func(*connectFlow) (setup.Place, error) { return r, nil }
	return &precheckFlow{ctx: context.Background(), t: c.t, src: c, dir: t.TempDir()}, out
}

func TestPrecheckComparesAndSaves(t *testing.T) {
	// The first password is wrong: change it, keep the rest.
	p, out := precheckTest(t, "db1\n\nshop\n\n4\n1\ndb2:5433\npostgres\n4\n2\n5\n", &readable{}, "wrong", "S3CRET", "S3CRET")
	if err := p.run(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	b, err := os.ReadFile(filepath.Join(p.dir, "komolos-precheck-db1-shop.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Type the password again", "Logins", "Ready to move. 1 thing won't move by itself."} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("missing %q in\n%s", want, out)
		}
	}
	// The screen stays short: what to do about a login is in the report.
	if strings.Contains(out.String(), "pg_dumpall") || !strings.Contains(string(b), "pg_dumpall") || !strings.Contains(string(b), "Compared with db2:5433") {
		t.Error("the fix belongs in the report")
	}
	if strings.Contains(out.String()+string(b), "S3CRET") {
		t.Error("the password was shown or saved")
	}
	if strings.Contains(out.String(), "Speed test") {
		t.Error("the early check has no speed test")
	}
}

func TestPrecheckIsNotReadyWithABlocker(t *testing.T) {
	p, out := precheckTest(t, "db1\n\nshop\n\n4\n2\n2\n", &readable{nokey: true}, "S3CRET")
	if err := p.run(); !errors.Is(err, errIssues) {
		t.Fatalf("got %v\n%s", err, out)
	}
	if !strings.Contains(out.String(), "REPLICA IDENTITY FULL") || !strings.Contains(out.String(), "Not ready yet") {
		t.Error(out)
	}
}

func TestPrecheckEndsWhenAnswersRunOut(t *testing.T) {
	full := "db1\n\nshop\n\n4\n1\ndb2:5433\npostgres\n4\n2\n5\n1\n"
	for i := range full {
		p, _ := precheckTest(t, full[:i], &readable{nokey: true}, "wrong", "S3CRET", "S3CRET")
		if err := p.run(); err == nil {
			t.Fatalf("answers %q should not pass", full[:i])
		}
	}
}

func TestPrecheckJSON(t *testing.T) {
	c, _, _ := connectTest(t, "")
	c.t = newLineTerm(ui.Plain(&bytes.Buffer{}), strings.NewReader(""))
	c.newPlace = func(*connectFlow) (setup.Place, error) { return &readable{}, nil }
	p := &precheckFlow{ctx: context.Background(), t: c.t, src: c, out: filepath.Join(t.TempDir(), "r.json")}
	if err := c.setAddress("postgresql://postgres:S3CRET@db1/shop"); err != nil {
		t.Fatal(err)
	}
	if err := p.once(); err == nil {
		t.Error("encryption is not guessed")
	}
	c.conn.TLS = setup.TLSOff
	if err := p.once(); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(p.out); !strings.Contains(string(b), `"level": "bring-yourself"`) || strings.Contains(string(b), "S3CRET") {
		t.Error(string(b))
	}
}
