package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/komolos-io/komolos-agent/internal/dbcheck"
	"github.com/komolos-io/komolos-agent/internal/inventory"
	"github.com/komolos-io/komolos-agent/internal/migrate/k8s"
	"github.com/komolos-io/komolos-agent/internal/sessions"
	"github.com/komolos-io/komolos-agent/internal/ui"
	"github.com/komolos-io/komolos-agent/internal/workspace"
)

const secret = "s3cr3t-Pa55"

const pgOut = "version\t16.4\ndatabase\tshop\nsize_bytes\t1500000000\nwal_level\tlogical\nmax_replication_slots\t10\nmax_wal_senders\t10\ncan_replicate\ttrue\nuser_tables\t42\ntables_without_pk\t0\ndatabases\tpostgres,shop,analytics\n"

// fakes stands in for everything the flow reaches outside itself.
type fakes struct {
	lagosRuns  int
	lagosReady bool
	lagosSrc   lagosSource
	migrated   [][]string
	collected  [][]string
	answer     error
	files      map[string]bool
	stages     []string
	yaml       string
	runs       []dbcheck.Command
	dbReply    map[string]string // client name: output
	// dbReplyBy, when set, answers by the whole command (to tell the
	// source from the destination).
	dbReplyBy func(c dbcheck.Command) (string, bool)
	listening func(address string) bool
	found     []hostDatabase // what the server inventory finds
	invPaths  []string
	// apps, when set, answers what runs on a cluster.
	apps func() ([]k8s.App, int, error)
}

func (f *fakes) st() stages {
	st := stages{
		migrate: func(_ context.Context, args []string, in io.Reader) error {
			if _, ok := in.(*bufio.Reader); !ok {
				panic("migration must read from the shared reader")
			}
			f.migrated = append(f.migrated, args)
			return f.answer
		},
		collect: func(_ context.Context, args []string) error {
			f.collected = append(f.collected, args)
			return nil
		},
		databases: func(p string) []hostDatabase {
			f.invPaths = append(f.invPaths, p)
			return f.found
		},
		lagos: func(_ context.Context, t term, dir string, src lagosSource) (bool, error) {
			f.lagosRuns++
			f.lagosSrc = src
			t.Text("AWS Lagos looked at for " + dir)
			return f.lagosReady, nil
		},
		exists: func(p string) bool { return f.files[p] },
		dial: func(_ context.Context, address string) (net.Conn, error) {
			if f.listening == nil || !f.listening(address) {
				return nil, errors.New("dial tcp " + address + ": connect: connection refused")
			}
			a, b := net.Pipe()
			go func() {
				defer b.Close()
				req := make([]byte, 8)
				if _, err := io.ReadFull(b, req); err == nil && binary.BigEndian.Uint32(req[4:]) == 80877103 {
					b.Write([]byte{'N'})
				}
			}()
			return a, nil
		},
		db: dbcheck.Env{
			LookPath: func(n string) (string, error) { return "/usr/bin/" + n, nil },
			Now:      func() time.Time { return time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC) },
			Run: func(_ context.Context, c dbcheck.Command) (string, error) {
				f.runs = append(f.runs, c)
				if f.dbReplyBy != nil {
					if out, ok := f.dbReplyBy(c); ok {
						return out, nil
					}
				}
				if out, ok := f.dbReply[c.Name]; ok {
					return out, nil
				}
				return "", errors.New("FATAL: password authentication failed (" + secret + ")")
			},
		},
		save: func(_ string, p *workspace.Part) error {
			f.stages = append(f.stages, p.Stage)
			s := workspace.New("test", time.Now())
			s.Parts = append(s.Parts, *p)
			var b bytes.Buffer
			if err := workspace.Write(&b, s); err != nil {
				return err
			}
			f.yaml = b.String()
			return nil
		},
	}
	if f.apps != nil {
		st.apps = func(context.Context, string, string) ([]k8s.App, int, error) { return f.apps() }
	}
	return st
}

func kube(name string, st sessions.Status) sessions.Session {
	return sessions.Session{Provider: sessions.Kubernetes, Name: name, Status: st, Detail: "server " + name + ".example:6443"}
}

func report() *sessions.Report {
	return &sessions.Report{Sessions: []sessions.Session{
		{Provider: sessions.AWS, Name: "prod", Status: sessions.Active},
		kube("eks-prod", sessions.Unverified), kube("lagos", sessions.Unverified), kube("old", sessions.Expired),
	}}
}

func run(t *testing.T, f *fakes, c *sessions.Choice, input string) (string, error) {
	t.Helper()
	if c.Report == nil {
		c.Report = report()
	}
	var out bytes.Buffer
	in := bufio.NewReader(strings.NewReader(input))
	fl := &flow{stages: f.st(), ctx: context.Background(), t: newLineTerm(ui.Plain(&out), in),
		in: in, dir: "move", kubeconfig: "k.yaml",
		report: c.Report, part: workspace.NewPart(time.Now())}
	err := fl.next(c)
	return out.String(), err
}

func kubeChoice() *sessions.Choice {
	r := report()
	return &sessions.Choice{Kind: "session", Session: r.Sessions[1], Report: r}
}

func TestInitKubernetesHandsOverToMigrate(t *testing.T) {
	f := &fakes{}
	out, err := run(t, f, kubeChoice(), "shop\n1\n")
	if err != nil {
		t.Fatal(err)
	}
	want := "--from eks-prod --to lagos -n shop --kubeconfig k.yaml"
	if len(f.migrated) != 1 || strings.Join(f.migrated[0], " ") != want {
		t.Fatalf("migrate args %v, want %q\n%s", f.migrated, want, out)
	}
	// The source and the AWS account are not offered as destinations.
	if strings.Contains(out, "eks-prod.example") || strings.Contains(out, " prod ") || !strings.Contains(out, "old") {
		t.Errorf("destinations:\n%s", out)
	}
	if strings.Join(f.stages, ",") != "choose-source,scope,destination,plan" {
		t.Errorf("saves %v", f.stages)
	}
	for _, s := range []string{`context: "lagos"`, `namespace: "shop"`, `kind: "kubernetes"`} {
		if !strings.Contains(f.yaml, s) {
			t.Errorf("komolos.yaml lacks %s:\n%s", s, f.yaml)
		}
	}
}

// Nobody has to know a namespace: the apps are read and listed.
func TestInitListsTheApps(t *testing.T) {
	two := func() ([]k8s.App, int, error) {
		return []k8s.App{{Name: "shop", Programs: 4, Databases: []string{"postgresql"}, Storage: 20 << 30}, {Name: "blog", Programs: 1, Scheduled: 1}}, 3, nil
	}
	f := &fakes{apps: two}
	out, err := run(t, f, kubeChoice(), "2\n1\n")
	if err != nil {
		t.Fatal(err)
	}
	if len(f.migrated) != 1 || !strings.Contains(strings.Join(f.migrated[0], " "), "-n blog") {
		t.Errorf("%v\n%s", f.migrated, out)
	}
	for _, want := range []string{"2 apps found on eks-prod", "4 programs · PostgreSQL · 21.5 GB of disk", "1 program · 1 scheduled job", "Which app do you want to move?"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in\n%s", want, out)
		}
	}
	if strings.Contains(out, "Namespace to move?") {
		t.Error("a name was asked for although the apps are known")
	}

	// A name that is not there is refused, not passed on.
	f = &fakes{apps: two}
	if out, _ = run(t, f, kubeChoice(), "shp\nSHOP\n1\n"); !strings.Contains(out, "There is no app called shp") || len(f.migrated) != 1 || !strings.Contains(strings.Join(f.migrated[0], " "), "-n shop") {
		t.Errorf("%v\n%s", f.migrated, out)
	}

	// A login that may not list the cluster is asked for the name instead.
	f = &fakes{apps: func() ([]k8s.App, int, error) { return nil, 0, errors.New("forbidden") }}
	if out, _ = run(t, f, kubeChoice(), "shop\n1\n"); !strings.Contains(out, "this login can't list them") || len(f.migrated) != 1 {
		t.Errorf("%v\n%s", f.migrated, out)
	}

	// An empty cluster and no answer both stop, with nothing moved.
	for _, f := range []*fakes{{apps: func() ([]k8s.App, int, error) { return nil, 2, nil }}, {apps: two}} {
		if out, _ = run(t, f, kubeChoice(), ""); !strings.Contains(out, "No app chosen") || len(f.migrated) != 0 {
			t.Errorf("%v\n%s", f.migrated, out)
		}
	}
}

func TestInitKubernetesDeclined(t *testing.T) {
	f := &fakes{answer: errReported{errNotApplied}}
	out, err := run(t, f, kubeChoice(), "shop\nlagos\n")
	if err != nil {
		t.Fatalf("declining the plan is not an error: %v", err)
	}
	if !strings.Contains(out, "Nothing was written") || !strings.Contains(f.yaml, "Not applied. To apply later: komolos-agent --migrate k8s --from eks-prod --to lagos -n shop") {
		t.Errorf("output:\n%s\n%s", out, f.yaml)
	}
}

func TestInitKubernetesStopsWithoutAnswers(t *testing.T) {
	for _, input := range []string{"", "shop\n9\n", "shop\n\n"} {
		f := &fakes{}
		out, err := run(t, f, kubeChoice(), input)
		if err != nil || len(f.migrated) != 0 || !strings.Contains(out, "Saved in "+filepath.FromSlash("move/komolos.yaml")) {
			t.Errorf("input %q: migrated %v, err %v\n%s", input, f.migrated, err, out)
		}
	}
	// Only one context: nowhere to move to, and nothing saved.
	c := kubeChoice()
	c.Report.Sessions = c.Report.Sessions[:2]
	f := &fakes{}
	out, _ := run(t, f, c, "shop\n1\n")
	if len(f.migrated)+len(f.stages) != 0 || !strings.Contains(out, "only Kubernetes context") {
		t.Errorf("single context: %v %v\n%s", f.migrated, f.stages, out)
	}
}

func TestInitCloudAccountIsNotPickable(t *testing.T) {
	f := &fakes{}
	c := &sessions.Choice{Kind: "session", Session: sessions.Session{Provider: sessions.Azure, Name: "Contoso"}}
	out, err := run(t, f, c, "")
	if err != nil || len(f.stages) != 0 || !strings.Contains(out, "Azure accounts can't be picked in this version yet. Nothing was saved.") {
		t.Errorf("err %v saves %v\n%s", err, f.stages, out)
	}
}

func TestInitServersEverythingToVMs(t *testing.T) {
	hosts := filepath.Join(t.TempDir(), "hosts.txt")
	if err := os.WriteFile(hosts, []byte("web1\nroot@db1:2222\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	f := &fakes{files: map[string]bool{hosts: true}}
	out, err := run(t, f, &sessions.Choice{Kind: "server"}, hosts+"\n1\n1\nvm1 vm2\n")
	if err != nil {
		t.Fatal(err)
	}
	if len(f.collected) != 1 || strings.Join(f.collected[0], " ") != "--targets "+hosts+" -o "+filepath.FromSlash("move/inventory-ssh.json") {
		t.Errorf("collect args %v", f.collected)
	}
	if strings.Join(f.stages, ",") != "choose-source,scope,destination,plan" {
		t.Errorf("saves %v", f.stages)
	}
	for _, s := range []string{`- "web1"`, `- "root@db1:2222"`, `kind: "estate"`, `kind: "vm"`, `host: "vm1 vm2"`, "node agent", "does not move them yet"} {
		if !strings.Contains(f.yaml, s) {
			t.Errorf("komolos.yaml lacks %s:\n%s", s, f.yaml)
		}
	}
	if !strings.Contains(out, "Nothing was changed on any server") {
		t.Errorf("output:\n%s", out)
	}
}

func TestInitServersOneHostToNamespace(t *testing.T) {
	f := &fakes{}
	_, err := run(t, f, &sessions.Choice{Kind: "server"}, "web1 root@db1:2222\n2\n2\n2\n1\napps\n")
	if err != nil {
		t.Fatal(err)
	}
	if len(f.collected) != 1 || strings.Join(f.collected[0], " ") != "--host root@db1:2222 -o "+filepath.FromSlash("move/inventory-ssh.json") {
		t.Errorf("collect args %v", f.collected)
	}
	if !strings.Contains(f.yaml, `kind: "host"`) || !strings.Contains(f.yaml, `context: "eks-prod"`) || !strings.Contains(f.yaml, `namespace: "apps"`) {
		t.Errorf("komolos.yaml:\n%s", f.yaml)
	}
	// A database address typed as a server is refused and never echoed.
	f = &fakes{}
	out, _ := run(t, f, &sessions.Choice{Kind: "server"}, "postgresql://app:"+secret+"@db1/shop\n")
	if len(f.stages) != 0 || strings.Contains(out, secret) || !strings.Contains(out, "pick A database") {
		t.Errorf("database typed as a server: %v\n%s", f.stages, out)
	}
	out, _ = run(t, f, &sessions.Choice{Kind: "server"}, "web1 db1:notaport\n")
	if len(f.stages) != 0 || !strings.Contains(out, "not hosts") {
		t.Errorf("bad host: %v\n%s", f.stages, out)
	}
	// No servers: nothing runs, nothing is saved.
	f = &fakes{}
	if out, _ := run(t, f, &sessions.Choice{Kind: "server"}, "\n"); len(f.collected)+len(f.stages) != 0 || !strings.Contains(out, "Nothing was saved") {
		t.Errorf("no servers: %v\n%s", f.collected, out)
	}
}

func pgListening(address string) bool { return strings.HasSuffix(address, ":5432") }

func TestInitDatabaseToDatabase(t *testing.T) {
	f := &fakes{listening: pgListening, dbReply: map[string]string{"psql": pgOut}}
	src := "postgresql://app:" + secret + "@db1:5432/shop?sslmode=require"
	dst := "postgresql://app:" + secret + "@db2.onshore:5432/shop"
	out, err := run(t, f, &sessions.Choice{Kind: "database"}, src+"\n1\n1\n"+dst+"\n")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(f.stages, ",") != "choose-source,scope,destination,checks" {
		t.Errorf("saves %v\n%s", f.stages, out)
	}
	for _, s := range []string{"PostgreSQL 16.4", "Nothing was changed on either database", "42 tables already exist", "Check again"} {
		if !strings.Contains(out, s) {
			t.Errorf("output lacks %q:\n%s", s, out)
		}
	}
	for _, s := range []string{`database: "postgresql://app@db1:5432/shop"`, `database: "postgresql://app@db2.onshore:5432/shop"`, `kind: "database"`, "checks:", "plan:", "CREATE SUBSCRIPTION"} {
		if !strings.Contains(f.yaml, s) {
			t.Errorf("komolos.yaml lacks %s:\n%s", s, f.yaml)
		}
	}
	// The password reaches the client only through its environment.
	if strings.Contains(out, secret) || strings.Contains(f.yaml, secret) {
		t.Fatal("password printed or saved")
	}
	for _, r := range f.runs {
		if strings.Contains(strings.Join(r.Args, " "), secret) {
			t.Fatal("password on a command line")
		}
	}
	if len(f.runs) != 2 {
		t.Errorf("catalog reads %d, want 2", len(f.runs))
	}
}

// After a fix, the checks run again and nothing is typed twice.
func TestInitDatabaseChecksAgain(t *testing.T) {
	tables := "42"
	f := &fakes{listening: pgListening, dbReplyBy: func(c dbcheck.Command) (string, bool) {
		out, _ := emptyDest(c)
		if strings.Contains(strings.Join(c.Args, " "), "db2") {
			out = strings.Replace(strings.Replace(out, "user_tables\t0", "user_tables\t"+tables, 1), "databases\tpostgres", "databases\tpostgres,shop", 1)
			tables = "0" // emptied by the time it is read again
		}
		return out, true
	}}
	out, err := run(t, f, &sessions.Choice{Kind: "database"}, "postgresql://postgres@db1:5432/shop\n1\n1\npostgresql://postgres@db2:5432/shop\n1\n\nno\n")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(out, "Where is the d") != 2 || strings.Count(out, "42 tables already exist") != 1 || !strings.Contains(out, "Not started. Nothing was changed.") || !strings.Contains(f.yaml, "Ready to run") {
		t.Errorf("output:\n%s", out)
	}
}

// A database found on the start screen comes with its address: it is used,
// not asked for again.
func TestInitDatabaseFoundIsNotAskedFor(t *testing.T) {
	f := &fakes{listening: pgListening, dbReply: map[string]string{"psql": pgOut}}
	out, err := run(t, f, &sessions.Choice{Kind: "database", Address: "postgresql://app@db1:5432/shop"}, "1\n1\npostgresql://app@db2:5432/shop\n")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "Where is the database?") || !strings.Contains(out, "PostgreSQL 16.4") || !strings.Contains(f.yaml, `database: "postgresql://app@db1:5432/shop"`) {
		t.Errorf("output:\n%s\nkomolos.yaml:\n%s", out, f.yaml)
	}
}

func TestInitDatabaseWholeServerToNamespace(t *testing.T) {
	f := &fakes{listening: pgListening, dbReply: map[string]string{"psql": pgOut}}
	out, err := run(t, f, &sessions.Choice{Kind: "database"}, "db1\n2\n2\n2\nshop-db\n")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "does not set up the destination database") || strings.Contains(out, "CREATE SUBSCRIPTION") {
		t.Errorf("output:\n%s", out)
	}
	if !strings.Contains(f.yaml, `kind: "server"`) || !strings.Contains(f.yaml, `- "analytics"`) || !strings.Contains(f.yaml, "Start a new PostgreSQL 16.4 in namespace shop-db on lagos") || !strings.Contains(f.yaml, "every database on the server") {
		t.Errorf("komolos.yaml:\n%s", f.yaml)
	}
}

func TestInitDatabaseOnAServer(t *testing.T) {
	f := &fakes{listening: pgListening, dbReply: map[string]string{"psql": pgOut}}
	out, err := run(t, f, &sessions.Choice{Kind: "server"}, "admin@web1\n3\n\n1\n3\n3\nvm9\n")
	if err != nil {
		t.Fatal(err)
	}
	// The read-only inventory runs on that server to find its databases;
	// it found none here, so the address is asked with the host filled in.
	if len(f.collected) != 1 || strings.Join(f.collected[0], " ") != "--host admin@web1 -o "+filepath.FromSlash("move/inventory-ssh.json") {
		t.Errorf("collect args %v", f.collected)
	}
	if !strings.Contains(out, "No database found on web1") {
		t.Errorf("output:\n%s", out)
	}
	for _, s := range []string{`kind: "database"`, `- "admin@web1"`, `inventory: "inventory-ssh.json"`, `database: "postgresql://web1:5432/shop"`, `kind: "vm"`, `host: "vm9"`} {
		if !strings.Contains(f.yaml, s) {
			t.Errorf("komolos.yaml lacks %s:\n%s\n%s", s, f.yaml, out)
		}
	}
}

func TestInitDatabaseUnreachable(t *testing.T) {
	f := &fakes{}
	out, err := run(t, f, &sessions.Choice{Kind: "database"}, "db1:5432\n")
	if err != nil || len(f.stages) != 0 || !strings.Contains(out, "connection refused") || !strings.Contains(out, "Nothing was saved") {
		t.Errorf("err %v saves %v\n%s", err, f.stages, out)
	}
	if out, _ := run(t, f, &sessions.Choice{Kind: "database"}, "postgresql://[bad\n"); !strings.Contains(out, "Nothing was saved") {
		t.Errorf("bad address:\n%s", out)
	}
}

func found() []hostDatabase {
	return []hostDatabase{
		{Host: "web1", DB: inventory.Database{Engine: "postgresql", Status: "running", Runtime: "host", Version: "14.11", Ports: []int{5433}, Evidence: []string{"process postgres", "package postgresql-14"}}},
		{Host: "web1", DB: inventory.Database{Engine: "oracle", Status: "running", Runtime: "host", Ports: []int{1521}, Evidence: []string{"process ora_pmon_ORCL"}}},
		{Host: "web1", DB: inventory.Database{Engine: "mysql", Status: "running", Runtime: "container", Container: "orders", Version: "8.4", Ports: []int{3306}, Evidence: []string{"container image mysql:8.4"}}},
	}
}

func TestInitDatabaseFoundOnAServer(t *testing.T) {
	// Postgres listens on 5433 here, the port the inventory saw.
	f := &fakes{found: found(), dbReply: map[string]string{"psql": pgOut},
		listening: func(a string) bool { return strings.HasSuffix(a, ":5433") }}
	// One database, on web1: pick the first found (PostgreSQL), Enter for its address.
	out, err := run(t, f, &sessions.Choice{Kind: "server"}, "admin@web1\n3\n1\n\n1\n3\n3\nvm9\n")
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"Databases found", "PostgreSQL 14.11", "port 5433", "container orders", "Oracle  ·  on the host, port 1521  ·  not moved by this version", "Enter for web1:5433"} {
		if !strings.Contains(out, s) {
			t.Errorf("output lacks %q:\n%s", s, out)
		}
	}
	if !strings.Contains(f.yaml, `database: "postgresql://web1:5433/shop"`) {
		t.Errorf("komolos.yaml:\n%s\n%s", f.yaml, out)
	}
	// Oracle is shown, never offered: the options are PostgreSQL, MySQL and Another address.
	if strings.Count(out, "Another address") != 1 || strings.Contains(out, "3  Oracle") {
		t.Errorf("options:\n%s", out)
	}
}

func TestInitServersListDatabasesAsChecks(t *testing.T) {
	f := &fakes{found: found()}
	out, err := run(t, f, &sessions.Choice{Kind: "server"}, "web1\n1\n1\nvm1\n")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(f.invPaths, ",") != filepath.FromSlash("move/inventory-ssh.json") {
		t.Errorf("inventory read from %v", f.invPaths)
	}
	if strings.Join(f.stages, ",") != "choose-source,scope,destination,checks,plan" {
		t.Errorf("saves %v", f.stages)
	}
	for _, s := range []string{"Databases found", "PostgreSQL 14.11  ·  on the host, port 5433", "MySQL 8.4", "Oracle  ·  on the host, port 1521  ·  not moved by this version"} {
		if !strings.Contains(out, s) {
			t.Errorf("output lacks %q:\n%s", s, out)
		}
	}
	// What each one rests on, and what to do about it, is in the file.
	for _, s := range []string{"checks:", `status: "warn"`, `status: "unknown"`, "process postgres", "pick One database on this server", "MySQL and MariaDB moves", "Oracle is not moved by this version"} {
		if !strings.Contains(f.yaml, s) {
			t.Errorf("komolos.yaml lacks %s:\n%s", s, f.yaml)
		}
	}
}

// emptyDest answers for an empty destination server db2 with no database
// named shop yet, and the source's catalog otherwise.
func emptyDest(c dbcheck.Command) (string, bool) {
	if strings.Contains(strings.Join(c.Args, " "), "db2") {
		return "version\t16.6\nuser_tables\t0\ncan_subscribe\ttrue\ncan_create_db\ttrue\ndatabases\tpostgres\n", true
	}
	return strings.Replace(pgOut, "can_replicate\ttrue", "can_replicate\ttrue\nis_superuser\ttrue", 1), true
}

// A runnable plan lists every change before anything is changed, and
// anything but the source database's name stops it there.
func TestInitDatabaseRunAsksFirst(t *testing.T) {
	f := &fakes{listening: pgListening, dbReplyBy: emptyDest}
	opened := 0
	defer func(old func(dbcheck.Target, string, bool) pgConn) { newPGConn = old }(newPGConn)
	newPGConn = func(dbcheck.Target, string, bool) pgConn { opened++; return nil }
	out, err := run(t, f, &sessions.Choice{Kind: "database"}, "postgresql://postgres@db1:5432/shop\n1\n1\npostgresql://postgres@db2:5432\n\n2\nShop\n")
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{
		"gets shop, its tables, then every row straight from the source",
		"a temporary login and a change stream, removed at the end",
		"shop on the source becomes read-only",
		"Every statement, with its undo, is in",
		"Type shop to start",
		"Not started. Nothing was changed.",
	} {
		if !strings.Contains(out, s) {
			t.Errorf("output lacks %q:\n%s", s, out)
		}
	}
	// The file has every statement and its undo before anything runs.
	for _, s := range []string{
		"shop does not exist on the destination yet",
		"Create database shop on db2:5432",
		"DROP ROLE komolos_repl",
		"DROP PUBLICATION komolos_pub",
		"RESET default_transaction_read_only",
		"you type cutover and the database name",
	} {
		if !strings.Contains(f.yaml, s) {
			t.Errorf("komolos.yaml lacks %q:\n%s", s, f.yaml)
		}
	}
	if opened != 0 {
		t.Error("a connection was opened before the name was typed")
	}
	if strings.Join(f.stages, ",") != "choose-source,scope,destination,checks,plan" {
		t.Errorf("saves %v", f.stages)
	}
	if !strings.Contains(f.yaml, `database: "postgresql://postgres@db2:5432/shop"`) || !strings.Contains(f.yaml, "Ready to run") {
		t.Errorf("destination database not settled:\n%s", f.yaml)
	}
}

func TestSplitEndpoint(t *testing.T) {
	for in, want := range map[string]string{"db1": "db1:5432", "db1:6543": "db1:6543", "[::1]:7000": "::1:7000", "10.0.0.5": "10.0.0.5:5432"} {
		h, p, err := splitEndpoint(in, 5432)
		if err != nil || h+":"+strconv.Itoa(p) != want {
			t.Errorf("%s: %s %d %v", in, h, p, err)
		}
	}
	for _, bad := range []string{"", "db1:x", "user@db1", "host=db1", "db1:70000"} {
		if _, _, err := splitEndpoint(bad, 5432); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

// Only a PostgreSQL pair with one database and no blocking check runs.
func TestRunnable(t *testing.T) {
	pg := dbcheck.Side{Target: dbcheck.Target{Engine: dbcheck.PostgreSQL}, Catalog: dbcheck.Catalog{Read: true}}
	my := dbcheck.Side{Target: dbcheck.Target{Engine: dbcheck.MySQL}, Catalog: dbcheck.Catalog{Read: true}}
	unread := pg
	unread.Catalog.Read = false
	fail := []dbcheck.Check{{Status: dbcheck.Fail}}
	for name, c := range map[string]struct {
		src, dst dbcheck.Side
		whole    bool
		checks   []dbcheck.Check
		want     string
	}{
		"mysql":   {my, my, false, nil, "does not run them yet"},
		"whole":   {pg, pg, true, nil, "one database at a time"},
		"unread":  {pg, unread, false, nil, "sign in to both databases"},
		"failing": {pg, pg, false, fail, "Fix what is marked"},
		"ok":      {pg, pg, false, nil, ""},
	} {
		ok, why := runnable(c.src, c.dst, c.whole, c.checks)
		if ok != (c.want == "") || !strings.Contains(why, c.want) {
			t.Errorf("%s: %v %q", name, ok, why)
		}
	}
}

// Picking AWS Lagos checks the account before a server is asked for, and
// stops there when it is not ready.
func TestInitToAWSLagos(t *testing.T) {
	src := "postgresql://app@db1:5432/shop"
	for _, ready := range []bool{true, false} {
		f := &fakes{listening: pgListening, dbReply: map[string]string{"psql": pgOut}, lagosReady: ready}
		out, err := run(t, f, &sessions.Choice{Kind: "database"}, src+"\n1\n4\nlagos1\n")
		if err != nil {
			t.Fatal(err)
		}
		if f.lagosRuns != 1 || strings.Contains(f.yaml, `host: "lagos1"`) != ready || strings.Contains(out, "then start again") == ready {
			t.Errorf("database, ready %v: runs %d\n%s\n%s", ready, f.lagosRuns, f.yaml, out)
		}
		if f.lagosSrc != (lagosSource{Host: "db1", Port: 5432, Size: 1_500_000_000}) {
			t.Errorf("the check was told %+v of the source", f.lagosSrc)
		}
		f = &fakes{lagosReady: ready}
		out, err = run(t, f, &sessions.Choice{Kind: "server"}, "web1\n1\n3\nlagos1 lagos2\n")
		if err != nil {
			t.Fatal(err)
		}
		if f.lagosRuns != 1 || strings.Contains(f.yaml, `host: "lagos1 lagos2"`) != ready {
			t.Errorf("servers, ready %v: runs %d\n%s\n%s", ready, f.lagosRuns, f.yaml, out)
		}
	}
	// The other destinations never touch AWS.
	f := &fakes{listening: pgListening, dbReply: map[string]string{"psql": pgOut}}
	if _, err := run(t, f, &sessions.Choice{Kind: "database"}, src+"\n1\n3\nvm9\n"); err != nil || f.lagosRuns != 0 {
		t.Errorf("err %v, runs %d", err, f.lagosRuns)
	}
}
