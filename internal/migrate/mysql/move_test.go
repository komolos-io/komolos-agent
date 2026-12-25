package mysql

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/komolos-io/komolos-agent/internal/dbcheck"
	sshhost "github.com/komolos-io/komolos-agent/internal/providers/ssh"
	"github.com/komolos-io/komolos-agent/internal/ui"
)

// fake answers a client by the first key found in the SQL it is sent.
type fake struct {
	answers map[string]string
	args    []string
	sent    []string
}

func (f *fake) exec(_ context.Context, name string, args, _ []string, in io.Reader, out io.Writer) error {
	b, _ := io.ReadAll(in)
	f.args = append(f.args, name+" "+strings.Join(args, " "))
	f.sent = append(f.sent, string(b))
	for k, v := range f.answers {
		if strings.Contains(string(b), k) {
			io.WriteString(out, v)
			return nil
		}
	}
	return nil
}

func vars(kv ...string) string {
	base := map[string]string{"version": "8.0.36", "log_bin": "ON", "binlog_format": "ROW", "binlog_row_image": "FULL", "gtid_mode": "ON",
		"lower_case_table_names": "0", "read_only": "OFF", "ssl_cert": "server-cert.pem", "binlog_expire_logs_seconds": "2592000", "max_allowed_packet": "67108864"}
	for i := 0; i < len(kv); i += 2 {
		base[kv[i]] = kv[i+1]
	}
	var b strings.Builder
	for k, v := range base {
		b.WriteString(k + "\t" + v + "\n")
	}
	return b.String()
}

func newMove(t *testing.T, src, dst map[string]string) (*Move, *fake, *fake) {
	t.Helper()
	sf, df := &fake{answers: src}, &fake{answers: dst}
	st, _ := dbcheck.Parse("mysql://admin:s3cret-src@10.0.0.1/shop")
	dt, _ := dbcheck.Parse("mysql://admin:s3cret-dst@10.0.0.2")
	host := &fake{answers: map[string]string{"command -v": "mysqldump mysql\nmysqldump  Ver 8.0.36 for Linux\n2\n"}}
	return &Move{Source: &Server{Target: st, Client: "mysql", Exec: sf.exec}, Dest: &Server{Target: dt, Client: "mysql", Exec: df.exec},
		Host: Host{Exec: host.exec}, Database: "shop", SourceHost: "10.0.0.1", SourcePort: 3306, UI: ui.Plain(io.Discard)}, sf, df
}

func cleanSource(kv ...string) map[string]string {
	return map[string]string{"SHOW GLOBAL VARIABLES": vars(append([]string{"server_id", "1"}, kv...)...),
		"FROM information_schema.schemata WHERE schema_name = 'shop'": "1\n", "table_type = 'BASE TABLE' AND table_schema = 'shop' ORDER BY table_name": "orders\n"}
}

func cleanDest(kv ...string) map[string]string {
	return map[string]string{"SHOW GLOBAL VARIABLES": vars(append([]string{"server_id", "2"}, kv...)...), "information_schema.routines": "0\n"}
}

func failing(t *testing.T, src, dst map[string]string) string {
	t.Helper()
	m, _, _ := newMove(t, src, dst)
	cs, err := m.Check(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, c := range cs {
		if c.Status == dbcheck.Fail {
			out = append(out, c.Name)
		}
	}
	return strings.Join(out, ",")
}

func with(m map[string]string, k, v string) map[string]string { m[k] = v; return m }

func TestChecks(t *testing.T) {
	for _, c := range []struct {
		name     string
		src, dst map[string]string
		want     string
	}{
		{"clean", cleanSource(), cleanDest(), ""},
		{"no binary log", cleanSource("log_bin", "OFF"), cleanDest(), "Binary log"},
		{"statement format", cleanSource("binlog_format", "STATEMENT"), cleanDest(), "Binary log format"},
		{"minimal row image", cleanSource("binlog_row_image", "MINIMAL"), cleanDest(), "Row image"},
		{"same server id", cleanSource(), cleanDest("server_id", "1"), "Server IDs"},
		{"gtid differs", cleanSource(), cleanDest("gtid_mode", "OFF"), "GTID mode"},
		{"older destination", cleanSource("version", "8.4.3"), cleanDest(), "Version"},
		{"other engine", cleanSource(), cleanDest("version", "10.11.14-MariaDB"), "Engine"},
		{"no tls", cleanSource("ssl_cert", ""), cleanDest(), "Encryption"},
		{"read-only destination", cleanSource(), cleanDest("read_only", "ON"), "Writable"},
		{"myisam", with(cleanSource(), "engine <> 'InnoDB'", "old\n"), cleanDest(), "Storage engine"},
		{"other databases", with(cleanSource(), "schema_name <> 'shop'", "crm\n"), cleanDest(), "Other databases"},
		{"admin application", with(cleanSource(), "user_privileges", "root\n"), cleanDest(), "App account"},
		{"destination in use", cleanSource(), with(cleanDest(), "information_schema.routines", "3\n"), "Destination empty"},
		{"already a replica", cleanSource(), with(cleanDest(), "SHOW REPLICA STATUS", "Source_Host: 10.9.9.9\n"), "Not a replica"},
	} {
		if got := failing(t, c.src, c.dst); got != c.want {
			t.Errorf("%s: failed checks %q, want %q", c.name, got, c.want)
		}
	}
}

func TestCheckWritesNothing(t *testing.T) {
	m, s, d := newMove(t, cleanSource(), cleanDest())
	if _, err := m.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, q := range append(s.sent, d.sent...) {
		if !strings.HasPrefix(q, "SET SESSION TRANSACTION READ ONLY;") && !strings.HasPrefix(q, "SET SESSION information_schema") {
			t.Errorf("not in a read-only session: %q", q)
		}
	}
	for _, a := range append(s.args, d.args...) {
		if strings.Contains(a, "s3cret") {
			t.Errorf("password on a command line: %s", a)
		}
	}
}

func TestStatementsPerVersion(t *testing.T) {
	v := func(x string) *Server { return &Server{Vars: map[string]string{"version": x}} }
	for _, c := range []struct {
		s          *Server
		tls        bool
		has, hasNo string
	}{
		{v("8.4.3"), true, "CHANGE REPLICATION SOURCE TO SOURCE_HOST='h'", "MASTER"},
		{v("8.0.36"), false, "GET_SOURCE_PUBLIC_KEY=1", "MASTER"},
		{v("5.7.44-log"), true, "MASTER_SSL=1", "SOURCE_"},
		{v("10.11.14-MariaDB"), true, "MASTER_USE_GTID=no", "SOURCE_"},
	} {
		got := c.s.changeSource("h", 3306, "u", "p", c.tls)
		if !strings.Contains(got, c.has) || strings.Contains(got, c.hasNo) {
			t.Errorf("%s: %s", c.s.Vars["version"], got)
		}
	}
	if got := v("8.0.36").filter("shop_ng"); got != `CHANGE REPLICATION FILTER REPLICATE_WILD_DO_TABLE = ('shop\\_ng.%')` {
		t.Error(got)
	}
	if got := v("10.6.1-MariaDB").filter(""); got != "SET GLOBAL replicate_wild_do_table = ''" {
		t.Error(got)
	}
}

func TestPosition(t *testing.T) {
	p := func(f string, n int64) Position { return Position{f, n} }
	if !p("b.000010", 4).Reached(p("b.000009", 900)) || p("b.000009", 900).Reached(p("b.000010", 4)) ||
		!p("b.1000000", 1).Reached(p("b.999999", 5)) || !p("b.000009", 5).Reached(p("b.000009", 5)) || (Position{}).Reached(p("b.000001", 4)) {
		t.Error("order of positions")
	}
}

func TestParseReplicaOldAndNewWords(t *testing.T) {
	a := parseReplica("*** 1. row ***\n  Master_Host: x\n Slave_IO_Running: Yes\n Slave_SQL_Running: No\nRelay_Master_Log_File: b.000002\nExec_Master_Log_Pos: 77\nSeconds_Behind_Master: NULL\nLast_SQL_Error: Duplicate entry\n")
	b := parseReplica("  Source_Host: x\n Replica_IO_Running: Yes\n Replica_SQL_Running: No\nRelay_Source_Log_File: b.000002\nExec_Source_Log_Pos: 77\nSeconds_Behind_Source: NULL\nLast_SQL_Error: Duplicate entry\n")
	if a != b || !a.Configured || !a.IO || a.SQL || a.Applied != (Position{"b.000002", 77}) || a.Error == "" {
		t.Errorf("%+v %+v", a, b)
	}
}

func TestSecretsStayOffCommandLinesAndOutOfErrors(t *testing.T) {
	var args []string
	h := Host{SSH: &sshhost.Target{Host: "onshore", User: "ops", Port: 22}, SSHBin: "ssh",
		Exec: func(_ context.Context, n string, a, _ []string, _ io.Reader, _ io.Writer) error {
			args = append([]string{n}, a...)
			return errors.New("ERROR near 'hunter2'")
		}}
	_, err := h.script(context.Background(), withFiles(optionFile("h", 1, "u", "hunter2"), "", "true\n"), "hunter2")
	if err == nil || strings.Contains(err.Error(), "hunter2") || strings.Contains(strings.Join(args, " "), "hunter2") {
		t.Errorf("%v %v", err, args)
	}
}

func TestSchemaFingerprintIgnoresIntegerWidth(t *testing.T) {
	fp := func(col string) string {
		f := &fake{answers: map[string]string{"information_schema.columns": col}}
		m := &Move{Database: "shop"}
		s, err := m.fingerprint(context.Background(), &Server{Exec: f.exec})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	if fp("t\t1\tid\tint(11)\tNO\n") != fp("t\t1\tid\tint\tNO\n") || fp("t\t1\tid\tint\tNO\n") == fp("t\t1\tid\tvarchar(11)\tNO\n") {
		t.Error("fingerprint")
	}
}

func TestReplicationPasswordFitsMySQL(t *testing.T) {
	if n := len(newPassword()); n > 32 {
		t.Errorf("%d characters; MySQL refuses more than 32", n)
	}
}
