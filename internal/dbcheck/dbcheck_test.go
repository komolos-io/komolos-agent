package dbcheck

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

const secret = "SENTINEL-PW-9f86d081884c7d65"

func TestParse(t *testing.T) {
	cases := []struct {
		in, want string
		pw       bool
	}{
		{"postgresql://app:" + secret + "@db1.example:6543/shop?sslmode=require", "postgresql://app@db1.example:6543/shop", true},
		{"postgres://db1/shop", "postgresql://db1:5432/shop", false},
		{"mysql://root:" + secret + "@10.0.0.5/app", "mysql://root@10.0.0.5:3306/app", true},
		{"host=db1 port=5433 dbname=app user=app password=" + secret + " sslmode=require", "postgresql://app@db1:5433/app", true},
		{"db1.example:3306/app", "mysql://db1.example:3306/app", false},
		{"app@[::1]:5432", "postgresql://app@[::1]:5432", false},
		{"db1.example", "db1.example", false},
	}
	for _, c := range cases {
		tg, err := Parse(c.in)
		if err != nil {
			t.Errorf("Parse(%q): %v", c.in, err)
			continue
		}
		if tg.String() != c.want || tg.HasPassword() != c.pw {
			t.Errorf("Parse(%q) = %q (password %v), want %q", c.in, tg.String(), tg.HasPassword(), c.want)
		}
		b, _ := json.Marshal(tg)
		if strings.Contains(string(b)+tg.String(), secret) {
			t.Errorf("password leaked from %q: %s", c.in, b)
		}
	}
	tg, _ := Parse("postgresql://db1/x?sslmode=require&sslpassword=" + secret + "&api_key=" + secret)
	if tg.Params["sslmode"] != "require" || len(tg.Params) != 1 {
		t.Errorf("params %v", tg.Params)
	}
	for _, bad := range []string{"", "ftp://x", "postgresql://db1:abc/x", "host=", "postgresql://u:" + secret + "@%zz"} {
		_, err := Parse(bad)
		if err == nil {
			t.Errorf("Parse(%q) should fail", bad)
		} else if strings.Contains(err.Error(), secret) {
			t.Errorf("error repeats the password: %v", err)
		}
	}
	if !(Target{Host: "localhost"}).Loopback() || !(Target{Host: "127.0.0.2"}).Loopback() || (Target{Host: "db1"}).Loopback() {
		t.Error("Loopback")
	}
}

// server answers one connection the way a database engine would.
func server(t *testing.T, handle func(c net.Conn)) Dial {
	return func(ctx context.Context, address string) (net.Conn, error) {
		a, b := net.Pipe()
		go func() { defer b.Close(); handle(b) }()
		return a, nil
	}
}

func postgresServer(reply byte) func(net.Conn) {
	return func(c net.Conn) {
		req := make([]byte, 8)
		if _, err := io.ReadFull(c, req); err != nil || binary.BigEndian.Uint32(req[4:]) != 80877103 {
			return
		}
		c.Write([]byte{reply})
	}
}

func mysqlServer(version string) func(net.Conn) {
	return func(c net.Conn) {
		body := append([]byte{10}, append([]byte(version), 0, 1, 2, 3)...)
		head := []byte{byte(len(body)), byte(len(body) >> 8), 0, 0}
		c.Write(append(head, body...))
		io.Copy(io.Discard, c)
	}
}

func TestIdentify(t *testing.T) {
	ctx := context.Background()
	tg, _ := Parse("db1:5432")
	p := Identify(ctx, server(t, postgresServer('S')), &tg)
	if !p.Reachable || p.Engine != PostgreSQL || p.TLS != "offered" {
		t.Errorf("postgres: %+v", p)
	}
	tg, _ = Parse("db1:3306")
	p = Identify(ctx, server(t, mysqlServer("8.0.36")), &tg)
	if p.Engine != MySQL || p.Version != "8.0.36" {
		t.Errorf("mysql: %+v", p)
	}
	tg, _ = Parse("db1:3306")
	p = Identify(ctx, server(t, mysqlServer("5.5.5-10.11.6-MariaDB")), &tg)
	if p.Engine != MariaDB || p.Version != "10.11.6-MariaDB" || tg.Engine != MariaDB {
		t.Errorf("mariadb: %+v %v", p, tg.Engine)
	}
	// No port: the defaults are tried in order; PostgreSQL's is closed.
	tg, _ = Parse("db1")
	dial := func(ctx context.Context, address string) (net.Conn, error) {
		if strings.HasSuffix(address, ":5432") {
			return nil, errors.New("dial tcp: connect: connection refused")
		}
		return server(t, mysqlServer("8.4.0"))(ctx, address)
	}
	p = Identify(ctx, dial, &tg)
	if tg.Engine != MySQL || tg.Port != 3306 || p.Version != "8.4.0" {
		t.Errorf("default ports: %+v %+v", p, tg)
	}
	// Nothing listens.
	tg, _ = Parse("db1:5432")
	p = Identify(ctx, func(context.Context, string) (net.Conn, error) {
		return nil, errors.New("dial tcp 10.0.0.9:5432: i/o timeout")
	}, &tg)
	if p.Reachable || p.Error != "i/o timeout" {
		t.Errorf("unreachable: %+v", p)
	}
}

type fakeEnv struct {
	installed map[string]bool
	reply     map[string]string
	runs      []Command
}

func (f *fakeEnv) env() Env {
	return Env{
		LookPath: func(n string) (string, error) {
			if f.installed[n] {
				return "/usr/bin/" + n, nil
			}
			return "", errors.New("not found")
		},
		Now: func() time.Time { return time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC) },
		Run: func(_ context.Context, c Command) (string, error) {
			f.runs = append(f.runs, c)
			out, ok := f.reply[c.Name]
			if !ok {
				return "", errors.New("FATAL: password authentication failed for user \"app\" (" + secret + ")")
			}
			return out, nil
		},
	}
}

const pgOut = "version\t16.4\ndatabase\tshop\nsize_bytes\t1500000000\nwal_level\treplica\nmax_replication_slots\t10\nmax_wal_senders\t10\ncan_replicate\tfalse\nis_superuser\tfalse\nuser_tables\t42\ntables_without_pk\t3\ndatabases\tpostgres,shop,analytics\n"

func TestReadCatalogPostgres(t *testing.T) {
	f := &fakeEnv{installed: map[string]bool{"psql": true}, reply: map[string]string{"psql": pgOut}}
	tg, _ := Parse("postgresql://app:" + secret + "@db1:5432/shop?sslmode=require")
	c := ReadCatalog(context.Background(), f.env(), tg)
	if !c.Read || c.Facts[FactVersion] != "16.4" || strings.Join(c.Databases, ",") != "analytics,postgres,shop" {
		t.Fatalf("catalog %+v", c)
	}
	run := f.runs[0]
	if strings.Contains(run.String(), secret) || strings.Contains(strings.Join(run.Args, " "), secret) {
		t.Error("password on the command line")
	}
	env := strings.Join(run.Env, " ")
	if !strings.Contains(env, "PGPASSWORD="+secret) || !strings.Contains(env, "default_transaction_read_only=on") {
		t.Errorf("env %q", env)
	}
	if !strings.Contains(run.String(), "sslmode=require") {
		t.Errorf("args %s", run)
	}
	// A failing client: the error is kept, the password scrubbed.
	f.reply = map[string]string{}
	c = ReadCatalog(context.Background(), f.env(), tg)
	if c.Read || strings.Contains(c.Error, secret) || !strings.Contains(c.Error, "password authentication failed") {
		t.Errorf("error %q", c.Error)
	}
	// No client installed.
	f.installed = nil
	if c = ReadCatalog(context.Background(), f.env(), tg); !strings.Contains(c.Error, "psql is not installed") {
		t.Errorf("missing client: %q", c.Error)
	}
	// Engines with no catalog read in this build.
	tg, _ = Parse("oracle://db1/ORCL")
	if c = ReadCatalog(context.Background(), f.env(), tg); !strings.Contains(c.Error, "no catalog for Oracle") {
		t.Errorf("oracle: %q", c.Error)
	}
}

func TestChecksPostgres(t *testing.T) {
	f := &fakeEnv{installed: map[string]bool{"psql": true}, reply: map[string]string{"psql": pgOut}}
	src := Side{Target: Target{Engine: PostgreSQL, Host: "db1", Port: 5432, Database: "shop", User: "app"},
		Probe: Probe{Reachable: true, Engine: PostgreSQL, How: "answered a PostgreSQL SSL request"}}
	src.Catalog = ReadCatalog(context.Background(), f.env(), src.Target)
	got := map[string]Check{}
	for _, c := range SourceChecks(src) {
		got[c.Name] = c
	}
	if got["Change streaming"].Status != Fail || !got["Change streaming"].SourceChange ||
		got["Replication slots"].Status != Pass || got["Source user"].Status != Fail ||
		got["Primary keys"].Status != Warn || !strings.Contains(got["Source answers"].Detail, "PostgreSQL 16.4") {
		t.Errorf("source checks %+v", got)
	}

	f.reply["psql"] = "version\t15.2\nuser_tables\t0\n"
	dst := Side{Target: Target{Engine: PostgreSQL, Host: "lagos-db", Port: 5432, Database: "shop"}, Probe: Probe{Reachable: true, Engine: PostgreSQL}}
	dst.Catalog = ReadCatalog(context.Background(), f.env(), dst.Target)
	got = map[string]Check{}
	for _, c := range DestinationChecks(src, dst) {
		got[c.Name] = c
	}
	if got["Version"].Status != Fail || got["Destination empty"].Status != Pass || got["Path to source"].Status != Unknown {
		t.Errorf("destination checks %+v", got)
	}

	f.reply["psql"] = "version\t16.1\nuser_tables\t0\ncan_subscribe\tfalse\n"
	dst.Catalog = ReadCatalog(context.Background(), f.env(), dst.Target)
	got = map[string]Check{}
	for _, c := range DestinationChecks(src, dst) {
		got[c.Name] = c
	}
	if got["Destination user"].Status != Fail || got["Version"].Status != Pass {
		t.Errorf("destination user %+v", got)
	}

	src.Target.Host = "localhost"
	dst.Target.Host = "127.0.0.1"
	if PathCheckTo(src, dst).Status != Pass {
		t.Error("both on this machine: the destination reaches the source")
	}
	if PathCheck(src).Status != Fail {
		t.Error("a localhost source cannot be reached from the destination")
	}
	if cs := DestinationChecks(src, Side{Target: src.Target, Probe: Probe{Reachable: true}}); cs[1].Name != "Same database" {
		t.Errorf("same database: %+v", cs)
	}
	dst.Target.Engine = MySQL
	if cs := DestinationChecks(Side{Target: Target{Engine: PostgreSQL, Host: "a", Port: 1}}, dst); cs[1].Name != "Engine" || cs[1].Status != Fail {
		t.Errorf("engine mismatch: %+v", cs)
	}
}

func TestChecksMySQLAndPlans(t *testing.T) {
	src := Side{Target: Target{Engine: MySQL, Host: "db1", Port: 3306, Database: "app"}, Probe: Probe{Reachable: true},
		Catalog: Catalog{Read: true, Facts: map[string]string{"version": "8.0.36", "log_bin": "ON", "binlog_format": "MIXED", "gtid_mode": "OFF", "server_id": "1", "tables_without_pk": "0"}}}
	got := map[string]Status{}
	for _, c := range SourceChecks(src) {
		got[c.Name] = c.Status
	}
	if got["Binary log"] != Pass || got["Binlog format"] != Fail || got["GTID"] != Warn || got["Primary keys"] != Pass {
		t.Errorf("mysql checks %v", got)
	}
	unreach := SourceChecks(Side{Target: Target{Host: "x", Port: 1}, Probe: Probe{Error: "connection refused"}})
	if len(unreach) != 1 || unreach[0].Status != Fail {
		t.Errorf("unreachable %+v", unreach)
	}
	dst := Side{Target: Target{Engine: PostgreSQL, Host: "lagos-db", Port: 5432, Database: "shop"}}
	pg := DatabasePlan(Side{Target: Target{Engine: PostgreSQL, Database: "shop"}}, dst, false)
	text := ""
	for _, s := range pg {
		text += s.Where + ": " + s.Text + "\n"
	}
	if !strings.Contains(text, "destination: Subscribe to the source") || !strings.Contains(text, "straight from the source") || !strings.Contains(text, "database shop") {
		t.Errorf("plan:\n%s", text)
	}
	if !strings.Contains(NotBuilt(MySQL), "does not run them yet") {
		t.Error("NotBuilt")
	}
	if p, w, fl, u := Counts([]Check{{Status: Pass}, {Status: Warn}, {Status: Fail}, {Status: Unknown}}); p+w+fl+u != 4 || fl != 1 {
		t.Error("Counts")
	}
}
