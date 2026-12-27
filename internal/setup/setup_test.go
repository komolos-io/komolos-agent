package setup

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/komolos-io/komolos-agent/internal/ui"
)

var conn = Conn{Host: "db1.shop.internal", Port: 5432, Database: "shop", User: "app", TLS: TLSFull, CA: "/etc/ca.crt"}

// The messages are libpq's own, copied from psql 16 against servers with
// each fault planted.
func TestReadFaults(t *testing.T) {
	const at = `connection to server at "db1.shop.internal" (10.20.0.5), port 5432 failed: `
	cases := []struct {
		name, msg, check, what, fix string
		side                        Side
	}{
		{"name", `could not translate host name "db1.shop.internal" to address: Temporary failure in name resolution`, CheckName, "cannot find db1.shop.internal", "DNS", SideDest},
		{"refused", at + "Connection refused\n\tIs the server running on that host and accepting TCP/IP connections?", CheckPort, "nothing is listening on port 5432", "listen_addresses", SideSource},
		{"dropped", at + "timeout expired", CheckPort, "drops the packets", "allow TCP 5432", SideNetwork},
		{"no route", at + "Network is unreachable\n\tIs the server running on that host and accepting TCP/IP connections?", CheckPort, "no route", "VPN", SideNetwork},
		{"no ssl", at + "server does not support SSL, but SSL was required", CheckTLS, "does not offer encryption", "ssl = on", SideSource},
		{"no ca file", at + `root certificate file "/etc/ca.crt" does not exist` + "\nEither provide the file, use the system's trusted roots with sslrootcert=system, or change sslmode to disable server certificate verification.", CheckTLS, "no CA certificate at /etc/ca.crt on db2", "Copy the CA", SideDest},
		{"wrong name", at + `server certificate for "db1.old" does not match host name "db1.shop.internal"`, CheckTLS, "is for db1.old, not db1.shop.internal", "Use db1.old", SideYou},
		{"wrong name of several", at + `server certificate for "db1.old" (and 2 other names) does not match host name "db1.shop.internal"`, CheckTLS, "is for db1.old", "Use db1.old", SideYou},
		{"bad ca", at + "SSL error: certificate verify failed", CheckTLS, "did not pass the check", "/etc/ca.crt", SideSource},
		{"not postgres", at + "received invalid response to SSL negotiation: H", CheckTLS, "not PostgreSQL", "Check the port", SideYou},
		{"cut", at + "server closed the connection unexpectedly\n\tThis probably means the server terminated abnormally\n\tbefore or while processing the request.", CheckTLS, "cut before the login", "load balancer", SideNetwork},
		{"hba", at + `FATAL:  no pg_hba.conf entry for host "10.8.0.2", user "app", database "shop", SSL encryption`, CheckLogin, "does not let app in from 10.8.0.2", "hostssl  shop  komolos_repl  10.8.0.2/32  scram-sha-256", SideSource},
		{"hba reject", at + `FATAL:  pg_hba.conf rejects connection for host "10.8.0.2", user "app", database "shop", SSL encryption`, CheckLogin, "reject line", "above the reject line", SideSource},
		{"password", at + `FATAL:  password authentication failed for user "app"`, CheckLogin, "user name or password", "Type the password again", SideYou},
		{"no password", at + "fe_sendauth: no password supplied", CheckLogin, "wants a password", "Fill in", SideYou},
		{"database", at + `FATAL:  database "shop" does not exist`, CheckLogin, "no database called shop", "case-sensitive", SideYou},
		{"full", at + "FATAL:  sorry, too many clients already", CheckLogin, "no free connections", "max_connections", SideSource},
		{"starting", at + "FATAL:  the database system is starting up", CheckLogin, "the database system is starting up", "finished starting", SideSource},
		{"pooler", at + "FATAL:  unsupported startup parameter: replication", CheckLogin, "connection pooler", "direct connection", SideYou},
		// Two addresses for one name: the one that got furthest counts.
		{"two addresses", `connection to server at "db1.shop.internal" (fd00::5), port 5432 failed: Connection refused` + "\n\tIs the server running on that host and accepting TCP/IP connections?\n" + at + `FATAL:  password authentication failed for user "app"`, CheckLogin, "user name or password", "", SideYou},
		{"unknown", "FATAL:  something new", CheckLogin, "something new", "server's own message", SideSource},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := read(conn, Facts{Client: "16.4", From: "10.8.0.2", Addresses: []string{"10.20.0.5"}}, "db2", c.msg)
			if f.check != c.check || !strings.Contains(f.what, c.what) || f.side != c.side || !strings.Contains(strings.Join(f.fix, "\n"), c.fix) {
				t.Errorf("got %+v", f)
			}
			if f.raw != c.msg {
				t.Errorf("the client's own text is not kept: %q", f.raw)
			}
		})
	}
}

func TestHBALineNamesTheAddressAfterNAT(t *testing.T) {
	c := conn
	c.Database, c.User = "My Shop", "replication"
	f := read(c, Facts{From: "10.8.0.2"}, "db2", `FATAL:  no pg_hba.conf entry for host "102.89.1.7", user "replication", database "My Shop", SSL encryption`)
	if !strings.Contains(f.what, "10.8.0.2 after NAT") {
		t.Error(f.what)
	}
	if want := `hostssl  "My Shop"  "replication"  102.89.1.7/32  scram-sha-256`; !strings.Contains(f.fix[1], want) {
		t.Errorf("got %q, want %q", f.fix[1], want)
	}
	c.TLS = TLSOff
	f = read(c, Facts{}, "db2", `FATAL:  no pg_hba.conf entry for host "fd00::7", user "app", database "My Shop", no encryption`)
	if !strings.Contains(f.fix[1], "hostnossl") || !strings.Contains(f.fix[1], "fd00::7/128") {
		t.Error(f.fix)
	}
}

func TestCertFault(t *testing.T) {
	c, ok := parseCertificate("reason=certificate has expired\nissuer=C = NG, O = Shop, CN = Shop CA\nnotAfter=Jun  1 00:00:00 2025 GMT\n")
	if !ok || c.Issuer != "Shop CA" {
		t.Fatalf("%+v %v", c, ok)
	}
	if f := certFault(conn, "db2", c); !strings.Contains(f.what, "expired on 1 June 2025") || f.side != SideSource {
		t.Errorf("%+v", f)
	}
	c.Until = time.Now().Add(time.Hour)
	if f := certFault(conn, "db2", c); !strings.Contains(f.what, "signed by Shop CA") || f.side != SideYou {
		t.Errorf("%+v", f)
	}
	if _, ok := parseCertificate(""); ok {
		t.Error("nothing read must not count as a certificate")
	}
}

func TestValidate(t *testing.T) {
	if f, err := conn.Validate(); err != nil {
		t.Fatal(f, err)
	}
	cases := map[string]func(*Conn){
		"address":     func(c *Conn) { c.Host = "db1 -oProxyCommand=x" },
		"port":        func(c *Conn) { c.Port = 70000 },
		"database":    func(c *Conn) { c.Database = "a\nb" },
		"user":        func(c *Conn) { c.User = "" },
		"password":    func(c *Conn) { c.SetPassword("a\nb") },
		"certificate": func(c *Conn) { c.CA = "" },
		"encryption":  func(c *Conn) { c.TLS = "prefer" },
	}
	for want, change := range cases {
		c := conn
		change(&c)
		if f, err := c.Validate(); err == nil || f != want {
			t.Errorf("%s: got %q, %v", want, f, err)
		}
	}
	for _, h := range []string{"-x", "/var/run/postgresql", "a;b", "$(id)", "a,b"} {
		c := conn
		c.Host = h
		if _, err := c.Validate(); err == nil {
			t.Errorf("%q must be refused", h)
		}
	}
}

func TestConnString(t *testing.T) {
	c := conn
	c.User, c.Database = `we'ird\user`, "My Shop"
	c.SetPassword("S3CRET")
	s := c.connString("16.4")
	for _, want := range []string{`user='we\'ird\\user'`, `dbname='My Shop'`, "sslmode='verify-full'", "sslrootcert='/etc/ca.crt'", "gssencmode='disable'"} {
		if !strings.Contains(s, want) {
			t.Errorf("%s is missing %s", s, want)
		}
	}
	if strings.Contains(s, "S3CRET") {
		t.Error("the password must not be in the connection string")
	}
	if strings.Contains(c.connString("11.2"), "gssencmode") {
		t.Error("psql 11 does not know gssencmode")
	}
	b, _ := json.Marshal(c)
	if strings.Contains(string(b), "S3CRET") {
		t.Error("the password must not reach JSON")
	}
}

func TestPasswordFile(t *testing.T) {
	mode := os.FileMode(0o600)
	e := Env{Getenv: func(string) string { return "" }, Home: "/home/a", Mode: func(string) (os.FileMode, error) { return mode, nil },
		ReadFile: func(string) ([]byte, error) {
			return []byte("# c\nother:*:*:app:no\ndb1.shop.internal:5432:*:app:p\\:a\\\\ss\n*:*:*:*:last\n"), nil
		}}
	if p, where := e.Password(conn); p != `p:a\ss` || where != ".pgpass" {
		t.Errorf("%q from %q", p, where)
	}
	c := conn
	c.User = "z"
	if p, _ := e.Password(c); p != "last" {
		t.Error("the wildcard line should match")
	}
	mode = 0o644
	if p, _ := e.Password(conn); p != "" {
		t.Error("a password file others can read is ignored, as psql does")
	}
	e.Getenv = func(k string) string { return map[string]string{"PGPASSWORD": "env", "PGHOST": "/tmp"}[k] }
	if p, where := e.Password(conn); p != "env" || where != "$PGPASSWORD" {
		t.Error("the environment comes first")
	}
	if e.Found().Host != "" {
		t.Error("a local socket is no address for another machine")
	}
}

func TestTimings(t *testing.T) {
	got := timings("Time: 0.123 ms\nx\nTime: 1234.500 ms (00:01.235)\r\n")
	if len(got) != 2 || got[0] != 0.123 || got[1] != 1234.5 {
		t.Error(got)
	}
}

type quiet struct{ checks []Check }

func (q *quiet) Start(string, string) func() { return func() {} }
func (q *quiet) Result(c Check)              { q.checks = append(q.checks, c) }

// fake answers psql by what it is asked.
type fake struct {
	facts  Facts
	answer func(conn, password, sql string) (string, error)
	open   bool
	mu     sync.Mutex // the speed check asks on several connections at once
	sql    []string
}

func (*fake) Name() string { return "db2" }
func (*fake) Here() bool   { return false }
func (*fake) Null() string { return "/dev/null" }
func (f *fake) Facts(context.Context, string, string) (Facts, error) {
	return f.facts, nil
}
func (f *fake) Open(context.Context, string, int) (bool, bool) { return f.open, true }
func (f *fake) Certificate(context.Context, string, string) (Certificate, bool) {
	return Certificate{}, false
}
func (f *fake) PSQL(_ context.Context, conn, password, sql string) (string, error) {
	f.mu.Lock()
	f.sql = append(f.sql, sql)
	f.mu.Unlock()
	return f.answer(conn, password, sql)
}

func row(change map[int]string) string {
	f := []string{"160004", "16.4", "10.8.0.2", "10.20.0.5", "TLSv1.3 X", "f", "logical", "10", "0", "10", "0", "t", "", "1000000"}
	for i, v := range change {
		f[i] = v
	}
	return strings.Join(f, "\t")
}

func healthy(change map[int]string) func(string, string, string) (string, error) {
	return func(conn, _, sql string) (string, error) {
		switch {
		case strings.Contains(sql, "server_version_num"):
			return row(change), nil
		case strings.Contains(conn, "komolos_repl"):
			return "", ClientError{`FATAL:  password authentication failed for user "komolos_repl"`}
		}
		return "Time: 2.0 ms\nTime: 3.0 ms", nil
	}
}

func run(t *testing.T, c Conn, p Place) *Report {
	t.Helper()
	q := &quiet{}
	r, err := (&Test{Conn: c, Place: p, Speed: true, Watch: q}).Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(q.checks) != len(r.Checks) {
		t.Error("every check is shown and saved")
	}
	return r
}

func TestRunPassesAndOnlyReads(t *testing.T) {
	c := conn
	c.SetPassword("S3CRET")
	f := &fake{facts: Facts{Client: "16.4", From: "10.8.0.2", DBReads: "yes"}, answer: healthy(nil)}
	r := run(t, c, f)
	if !r.Passed || r.Warnings() != 0 {
		t.Fatalf("%+v", r)
	}
	for _, s := range f.sql {
		for _, l := range strings.Split(strings.TrimSpace(s), "\n") {
			l = strings.TrimSpace(l)
			ok := false
			for _, p := range []string{"SELECT ", "COPY (SELECT repeat(", "\\timing", "\\o /dev/null", "IDENTIFY_SYSTEM"} {
				ok = ok || strings.HasPrefix(l, p)
			}
			// The settings query spans lines; its later ones are columns.
			if !ok && !strings.Contains(s, "server_version_num") {
				t.Errorf("sent to the source: %q", l)
			}
		}
	}
	b, _ := json.Marshal(r)
	if strings.Contains(string(b), "S3CRET") {
		t.Error("the report holds the password")
	}
}

func TestRunStopsAtTheFirstFailure(t *testing.T) {
	up := func(m string) func(string, string, string) (string, error) {
		return func(conn, _, _ string) (string, error) {
			if strings.Contains(conn, "sslmode='disable'") && strings.Contains(m, "small") {
				return "", ClientError{"FATAL:  no pg_hba.conf entry for host"}
			}
			return "", ClientError{"connection to server at \"x\" (10.20.0.5), port 5432 failed: timeout expired"}
		}
	}
	repl := func(msg string) func(string, string, string) (string, error) {
		h := healthy(nil)
		return func(conn, p, sql string) (string, error) {
			if strings.Contains(conn, "komolos_repl") {
				return "", ClientError{msg}
			}
			return h(conn, p, sql)
		}
	}
	ok := Facts{Client: "16.4", DBReads: "yes"}
	cases := []struct {
		name, check, what string
		place             *fake
	}{
		{"no psql", CheckMachine, "psql is not installed", &fake{}},
		{"dropped", CheckPort, "drops the packets", &fake{facts: ok, answer: up("")}},
		{"dead proxy", CheckPort, "nothing answers behind it", &fake{facts: ok, answer: up(""), open: true}},
		{"big packets lost", CheckTLS, "handshake never finishes", &fake{facts: ok, answer: up("small"), open: true}},
		{"certificate the database cannot read", CheckTLS, "the database cannot read", &fake{facts: Facts{Client: "16.4", DBReads: "no"}, answer: healthy(nil)}},
		{"old server", CheckServer, "too old", &fake{facts: ok, answer: healthy(map[int]string{0: "90624", 1: "9.6.24"})}},
		{"standby", CheckServer, "standby", &fake{facts: ok, answer: healthy(map[int]string{5: "t"})}},
		{"wal_level", CheckServer, "wal_level is replica", &fake{facts: ok, answer: healthy(map[int]string{6: "replica"})}},
		{"slots", CheckServer, "slots are in use", &fake{facts: ok, answer: healthy(map[int]string{8: "10"})}},
		{"copy login shut out", CheckCopy, "does not let komolos_repl in", &fake{facts: ok, answer: repl(`FATAL:  no pg_hba.conf entry for host "10.8.0.2", user "komolos_repl", database "shop", SSL encryption`)}},
		{"pooler", CheckCopy, "pooler", &fake{facts: ok, answer: repl("FATAL:  unsupported startup parameter: replication")}},
		{"not a superuser", CheckRights, "not a superuser", &fake{facts: ok, answer: healthy(map[int]string{11: "f"})}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := run(t, conn, c.place)
			f, failed := r.Failed()
			if r.Passed || !failed || f.ID != c.check || !strings.Contains(f.Value, c.what) || len(f.Fix) == 0 {
				t.Fatalf("%+v", r.Checks)
			}
			if r.Checks[len(r.Checks)-1].ID != c.check {
				t.Error("checks ran after the failure")
			}
		})
	}
}

func TestManagedServiceIsOnlyAWarning(t *testing.T) {
	r := run(t, conn, &fake{facts: Facts{Client: "16.4", DBReads: "yes"}, answer: healthy(map[int]string{11: "f", 12: "rds_superuser"})})
	if !r.Passed || r.Warnings() != 1 {
		t.Errorf("%+v", r.Checks)
	}
}

// The remote scripts run here in a real shell, against a psql that records
// how it was called.
func TestRemoteScripts(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs sh")
	}
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("needs sh")
	}
	dir := t.TempDir()
	psql := "#!/bin/sh\n[ \"$1\" = --version ] && { echo 'psql (PostgreSQL) 16.4'; exit 0; }\nfor a; do echo \"arg=$a\"; done\nprintf 'pw=%s hostaddr=%s\\n' \"$PGPASSWORD\" \"$PGHOSTADDR\"\necho \"sql=$(cat)\"\n"
	if err := os.WriteFile(filepath.Join(dir, "psql"), []byte(psql), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("PGHOSTADDR", "1.2.3.4")
	var called []string
	p := remote{name: "db2", fix: func(string) []string { return nil }, argv: func(s string) []string {
		called = append(called, s)
		return []string{sh, "-c", s}
	}}
	ca := filepath.Join(dir, "ca.crt")
	if err := os.WriteFile(ca, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := p.Facts(context.Background(), "localhost", ca)
	if err != nil || f.Client != "16.4" || f.Hidden == "" {
		t.Errorf("%+v %v", f, err)
	}
	const pw = `p'w "x" $HOME \n`
	out, err := p.PSQL(context.Background(), `host='a b' user='$(id)'`, pw, "SELECT 1;\n")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"arg=host='a b' user='$(id)'", "pw=" + pw + " hostaddr=\n", "sql=SELECT 1;", "arg=-w"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in\n%s", want, out)
		}
	}
	for _, s := range called {
		if strings.Contains(s, "p'w") || strings.Contains(s, "a b") {
			t.Error("a value reached the command line")
		}
	}
}

func TestSSHAndPodCommands(t *testing.T) {
	p, err := NewSSH("root@db2:2222", "key", "jump1")
	if err != nil {
		t.Fatal(err)
	}
	a := strings.Join(p.(remote).argv("echo 'x'"), " ")
	for _, want := range []string{"BatchMode=yes", "StrictHostKeyChecking=yes", "ForwardAgent=no", "-J jump1", "-p 2222", "-l root", `-- db2 sh -c 'echo '\''x'\'''`} {
		if !strings.Contains(a, want) {
			t.Errorf("missing %q in %s", want, a)
		}
	}
	for _, bad := range []string{"-oProxyCommand=x", "a;b", ""} {
		if _, err := NewSSH(bad, "", ""); err == nil {
			t.Errorf("%q must be refused", bad)
		}
	}
	if _, err := NewSSH("db2", "", "-oProxyCommand=x"); err == nil {
		t.Error("a jump host that is an option must be refused")
	}
	p, err = NewPod("", "k.yaml", "onshore", "shop", "postgres-0", "")
	if err != nil {
		t.Fatal(err)
	}
	if a := strings.Join(p.(remote).argv("s"), " "); a != "kubectl --kubeconfig k.yaml --context onshore -n shop exec -i postgres-0 -- sh -c s" {
		t.Error(a)
	}
	if _, err := NewPod("", "", "onshore", "shop", "--all", ""); err == nil {
		t.Error("a pod that is an option must be refused")
	}
}

func TestPlaceErrorIsNotTheConnections(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs sh")
	}
	p := remote{name: "db2", argv: func(string) []string {
		return []string{"sh", "-c", "echo 'Permission denied (publickey).' >&2; exit 255"}
	},
		fix: func(e string) []string { return []string{e} }}
	r := run(t, conn, p)
	f, _ := r.Failed()
	if f.ID != CheckMachine || f.Mark != ui.Fail || !strings.Contains(f.Raw, "Permission denied") {
		t.Errorf("%+v", f)
	}
}
