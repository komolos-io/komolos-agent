package main

import (
	"bufio"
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

// source is a PostgreSQL server as a destination sees it: it lets in one
// password, and its certificate names one host.
type source struct {
	asked    int
	password string
}

func (*source) Name() string { return "db2" }
func (*source) Here() bool   { return false }
func (*source) Null() string { return "/dev/null" }
func (*source) Open(context.Context, string, int) (bool, bool) {
	return false, false
}
func (*source) Certificate(context.Context, string, string) (setup.Certificate, bool) {
	return setup.Certificate{}, false
}
func (*source) Facts(context.Context, string, string) (setup.Facts, error) {
	return setup.Facts{Client: "16.4", From: "10.8.0.2", DBReads: "yes"}, nil
}
func (s *source) PSQL(_ context.Context, conn, password, sql string) (string, error) {
	s.asked++
	const at = `connection to server at "db1" (10.20.0.5), port 5432 failed: `
	switch {
	case strings.Contains(conn, "host='10.20.0.5'"):
		return "", setup.ClientError{Msg: at + `server certificate for "db1.shop.internal" does not match host name "10.20.0.5"`}
	case strings.Contains(conn, "komolos_repl"), password != s.password:
		return "", setup.ClientError{Msg: at + `FATAL:  password authentication failed for user "x"`}
	case strings.Contains(sql, "server_version_num"):
		return "160004\t16.4\t10.8.0.2\t10.20.0.5\tTLSv1.3 X\tf\tlogical\t10\t0\t10\t0\tt\t\t1000000", nil
	}
	return "Time: 2.0 ms", nil
}

func connectTest(t *testing.T, answers string, passwords ...string) (*connectFlow, *source, *bytes.Buffer) {
	t.Helper()
	var out bytes.Buffer
	lt := newLineTerm(ui.Plain(&out), strings.NewReader(answers))
	s := &source{password: "S3CRET"}
	e := setup.SystemEnv()
	e.Getenv = func(k string) string { return map[string]string{"PGUSER": "admin"}[k] }
	e.ReadFile = func(string) ([]byte, error) { return nil, os.ErrNotExist }
	c := &connectFlow{ctx: context.Background(), t: lt, env: e, closed: lt.Closed, dir: t.TempDir(),
		newPlace: func(*connectFlow) (setup.Place, error) { return s, nil },
		secret: func(string, string) string {
			if len(passwords) == 0 {
				return ""
			}
			p := passwords[0]
			passwords = passwords[1:]
			return p
		}}
	return c, s, &out
}

func TestConnectFixesOneValueAtATime(t *testing.T) {
	answers := strings.Join([]string{
		"10.20.0.5", "", "shop", "", // address, port, database, user (found)
		"1", "root@db2", // destination over SSH
		"1", "/etc/ca.crt", // encryption
		"2",                           // no speed test
		"2", "1", "db1.shop.internal", // wrong name: change the address
		"2", "5", // wrong password: change it
	}, "\n") + "\n"
	c, _, out := connectTest(t, answers, "wrong", "S3CRET")
	if err := c.run(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	s := out.String()
	for _, want := range []string{"[admin, $PGUSER]", "is for db1.shop.internal, not 10.20.0.5", "Type the password again",
		"set, in memory only", "Every check passed from db2", "--db-endpoint db1.shop.internal:5432",
		"--db-encryption verify-full --db-ca FILE",
		"postgresql://admin@db1.shop.internal:5432/shop?sslmode=verify-full&sslrootcert=/etc/ca.crt"} {
		if !strings.Contains(s, want) {
			t.Errorf("missing %q in\n%s", want, s)
		}
	}
	b, err := os.ReadFile(filepath.Join(c.dir, "komolos-connection-db1.shop.internal-shop.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"passed": true`) {
		t.Error("the report should say it passed")
	}
	for _, text := range []string{s, string(b)} {
		if strings.Contains(text, "S3CRET") || strings.Contains(text, "wrong\n") {
			t.Error("a password was shown or saved")
		}
	}
}

func TestConnectDoesNotPassWhenStopped(t *testing.T) {
	c, _, out := connectTest(t, "10.20.0.5\n\nshop\n\n1\nroot@db2\n1\n/etc/ca.crt\n2\n3\n", "S3CRET")
	if err := c.run(); !errors.Is(err, errIssues) {
		t.Fatalf("got %v", err)
	}
	if strings.Contains(out.String(), "Ready") || strings.Contains(out.String(), "--db-endpoint") {
		t.Error("a connection that failed must not be offered for the move")
	}
}

func TestConnectEndsWhenAnswersRunOut(t *testing.T) {
	full := "10.20.0.5\n\nshop\n\n1\nroot@db2\n1\n/etc/ca.crt\n2\n2\n1\n"
	for i := range full {
		c, _, _ := connectTest(t, full[:i])
		if err := c.run(); err == nil {
			t.Fatalf("answers %q should not pass", full[:i])
		}
	}
}

func TestConnectOnceNeedsEverythingGiven(t *testing.T) {
	c, s, _ := connectTest(t, "")
	if err := c.setAddress("postgresql://app:S3CRET@db1.shop.internal/shop"); err != nil {
		t.Fatal(err)
	}
	if err := c.once(); err == nil || s.asked != 0 {
		t.Error("encryption is not guessed")
	}
	c.conn.TLS = setup.TLSRequire
	if err := c.once(); err != nil {
		t.Fatal(err)
	}
	if err := c.setAddress("mysql://db1/shop"); err == nil {
		t.Error("only PostgreSQL is set up here")
	}
}

func TestWrap(t *testing.T) {
	for _, l := range wrap(strings.Repeat("word ", 60), 74) {
		if len(l) > 74 {
			t.Error(l)
		}
	}
	long := "    hostssl  " + strings.Repeat("x", 90)
	if got := wrap(long, 74); len(got) != 1 || got[0] != long {
		t.Error("a line to copy stays whole")
	}
}

func TestAskSecretOffATerminal(t *testing.T) {
	var out bytes.Buffer
	got := askSecret(context.Background(), ui.Plain(&out), bufio.NewReader(strings.NewReader(" pw with spaces \r\n")), "Password", "hidden")
	if ui.Interactive(os.Stdin) {
		t.Skip("standard input is a terminal")
	}
	if got != " pw with spaces " || strings.Contains(out.String(), "spaces") {
		t.Errorf("%q", got)
	}
}
