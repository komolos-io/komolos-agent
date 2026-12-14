package dbdetect

import (
	"reflect"
	"strings"
	"testing"

	"github.com/komolos-io/komolos-agent/internal/inventory"
)

func TestMatchImage(t *testing.T) {
	cases := map[string]string{
		"postgres:16-alpine":            PostgreSQL,
		"docker.io/library/postgres:16": PostgreSQL,
		"postgis/postgis:16-3.4":        PostgreSQL,
		"timescale/timescaledb-ha:pg16": PostgreSQL,
		"bitnami/postgresql@sha256:abc": PostgreSQL,
		"supabase/postgres:15.1.0.147":  PostgreSQL,
		"mysql:8.4":                     MySQL,
		"percona/percona-server:8.0":    MySQL,
		"mariadb:11.4":                  MariaDB,
		"container-registry.oracle.com/database/enterprise:19.3.0.0": Oracle,
		"gvenzl/oracle-free:23-slim":                                 Oracle,
		"mcr.microsoft.com/mssql/server:2022-latest":                 SQLServer,
		"mongo:7":                    MongoDB,
		"localhost:5000/postgres:16": PostgreSQL, // registry port is not a tag
		// Not databases: exporters, poolers, clients and lookalikes.
		"prometheuscommunity/postgres-exporter": "",
		"bitnami/pgbouncer:1.22":                "",
		"nginx:1.27-alpine":                     "",
		"mysql-client:8":                        "",
		"oraclelinux:9":                         "",
	}
	for ref, want := range cases {
		if got := MatchImage(ref); got != want {
			t.Errorf("MatchImage(%q) = %q, want %q", ref, got, want)
		}
	}
	if v := imageVersion("localhost:5000/postgres:16"); v != "16" {
		t.Errorf("imageVersion = %q", v)
	}
	if v := imageVersion("mysql:latest"); v != "" {
		t.Errorf("latest should give no version, got %q", v)
	}
}

func TestHostPorts(t *testing.T) {
	got := hostPorts("0.0.0.0:5432->5432/tcp, :::5432->5432/tcp, 9187/tcp")
	if !reflect.DeepEqual(got, []int{5432}) {
		t.Errorf("hostPorts = %v", got)
	}
}

func proc(names ...string) []inventory.ProcessSummary {
	var out []inventory.ProcessSummary
	for _, n := range names {
		out = append(out, inventory.ProcessSummary{Name: n, User: "x", Count: 1})
	}
	return out
}

func find(dbs []inventory.Database, engine, runtime string) *inventory.Database {
	for i := range dbs {
		if dbs[i].Engine == engine && dbs[i].Runtime == runtime {
			return &dbs[i]
		}
	}
	return nil
}

// A Debian server running PostgreSQL 16, scanned as root (listener owners visible).
func TestDebianPostgres(t *testing.T) {
	h := &inventory.Host{
		Packages: []inventory.Package{
			{Name: "postgresql-16", Version: "16.4-1.pgdg22.04+1"},
			{Name: "postgresql-client-16", Version: "16.4-1.pgdg22.04+1"},
			{Name: "postgresql-common", Version: "262"},
			{Name: "libpq5", Version: "16.4"},
		},
		Services:  []string{"postgresql@16-main.service", "ssh.service"},
		Processes: proc("postgres", "sshd"),
		Listeners: []inventory.Listener{{Protocol: "tcp", Address: "0.0.0.0", Port: 5432, Process: "postgres"}},
		Mounts:    []inventory.Mount{{MountPoint: "/"}, {MountPoint: "/var/lib/postgresql", UsedBytes: 80 << 30}},
	}
	dbs := Host(h)
	if len(dbs) != 1 {
		t.Fatalf("want one database, got %+v", dbs)
	}
	d := dbs[0]
	if d.Engine != PostgreSQL || d.Status != Running || d.Runtime != "host" || d.Version != "16.4-1.pgdg22.04+1" {
		t.Errorf("database: %+v", d)
	}
	if !reflect.DeepEqual(d.Ports, []int{5432}) || !reflect.DeepEqual(d.DataMounts, []string{"/var/lib/postgresql"}) {
		t.Errorf("ports/mounts: %+v", d)
	}
	for _, e := range d.Evidence {
		if strings.Contains(e, "client") || strings.Contains(e, "common") {
			t.Errorf("client/common packages are not server evidence: %v", d.Evidence)
		}
	}
}

// MariaDB before 10.5 runs as "mysqld" and Debian adds mysql.service: still MariaDB.
func TestMariaDBUsingMySQLNames(t *testing.T) {
	h := &inventory.Host{
		Packages:  []inventory.Package{{Name: "mariadb-server", Version: "1:10.3.39-0+deb10u2"}},
		Services:  []string{"mysql.service"},
		Processes: proc("mysqld"),
		// Scanned without root: the owner of 3306 is unknown.
		Listeners: []inventory.Listener{{Protocol: "tcp", Address: "127.0.0.1", Port: 3306}},
	}
	dbs := Host(h)
	if len(dbs) != 1 || dbs[0].Engine != MariaDB || dbs[0].Status != Running {
		t.Fatalf("want one running mariadb, got %+v", dbs)
	}
	if !reflect.DeepEqual(dbs[0].Ports, []int{3306}) {
		t.Errorf("unowned default port should be attached: %+v", dbs[0])
	}
}

// Oracle is usually installed with runInstaller, not a package: processes decide.
func TestOracleWithoutPackage(t *testing.T) {
	h := &inventory.Host{
		Processes: proc("ora_pmon_PROD", "ora_smon_PROD", "tnslsnr"),
		Listeners: []inventory.Listener{{Protocol: "tcp", Address: "0.0.0.0", Port: 1521}},
		Mounts:    []inventory.Mount{{MountPoint: "/u01"}, {MountPoint: "/u02/oradata"}},
		Packages:  []inventory.Package{{Name: "oracle-database-preinstall-19c", Version: "1.0"}},
	}
	dbs := Host(h)
	if len(dbs) != 1 {
		t.Fatalf("want one database, got %+v", dbs)
	}
	d := dbs[0]
	if d.Engine != Oracle || d.Status != Running || len(d.DataMounts) != 2 {
		t.Errorf("oracle: %+v", d)
	}
	for _, e := range d.Evidence {
		if strings.Contains(e, "preinstall") {
			t.Errorf("preinstall only prepares a host, it is not a database: %v", d.Evidence)
		}
	}
}

// Postgres in Docker: the host sees the container's postgres processes, which
// must not be reported a second time as a host install.
func TestPostgresInContainer(t *testing.T) {
	h := &inventory.Host{
		Processes:  proc("postgres", "dockerd", "docker-proxy"),
		Listeners:  []inventory.Listener{{Protocol: "tcp", Address: "0.0.0.0", Port: 5432}},
		Containers: []inventory.Container{{ID: "abc", Image: "postgres:16-alpine", Name: "db", Ports: "0.0.0.0:5432->5432/tcp"}},
	}
	dbs := Host(h)
	if len(dbs) != 1 {
		t.Fatalf("want only the container, got %+v", dbs)
	}
	d := dbs[0]
	if d.Runtime != "container" || d.Container != "db" || d.Version != "16-alpine" || !reflect.DeepEqual(d.Ports, []int{5432}) {
		t.Errorf("container database: %+v", d)
	}
}

// A port with an unknown owner is reported as port_only, never as a guess.
func TestPortOnly(t *testing.T) {
	h := &inventory.Host{
		Listeners: []inventory.Listener{
			{Protocol: "tcp", Address: "0.0.0.0", Port: 3306},
			{Protocol: "tcp", Address: "0.0.0.0", Port: 5432, Process: "haproxy"}, // owner known, not a database
			{Protocol: "udp", Address: "0.0.0.0", Port: 1521},
		},
	}
	dbs := Host(h)
	if len(dbs) != 1 || dbs[0].Status != PortOnly || dbs[0].Engine != MySQL || dbs[0].Ports[0] != 3306 {
		t.Fatalf("want one port_only 3306, got %+v", dbs)
	}
}

func TestInstalledNotRunning(t *testing.T) {
	h := &inventory.Host{Packages: []inventory.Package{{Name: "mysql-server-8.0", Version: "8.0.39"}}}
	dbs := Host(h)
	if len(dbs) != 1 || dbs[0].Engine != MySQL || dbs[0].Status != Installed {
		t.Fatalf("want installed mysql, got %+v", dbs)
	}
}

func TestNothingFound(t *testing.T) {
	h := &inventory.Host{
		Packages:  []inventory.Package{{Name: "nginx", Version: "1.24"}, {Name: "postgresql-client-16", Version: "16"}},
		Processes: proc("nginx", "sshd"),
		Listeners: []inventory.Listener{{Protocol: "tcp", Address: "0.0.0.0", Port: 443}},
	}
	dbs := Host(h)
	if dbs == nil || len(dbs) != 0 {
		t.Fatalf("want an empty, non-nil list, got %#v", dbs)
	}
}

// Two engines on one host, one in a container and one installed.
func TestMixedHost(t *testing.T) {
	h := &inventory.Host{
		Packages:   []inventory.Package{{Name: "postgresql-server", Version: "15.8-1.el9"}},
		Services:   []string{"postgresql.service"},
		Processes:  proc("postgres", "mongod"),
		Containers: []inventory.Container{{ID: "1", Image: "mongo:7", Name: "events", Ports: "127.0.0.1:27017->27017/tcp"}},
	}
	dbs := Host(h)
	if len(dbs) != 2 || find(dbs, MongoDB, "container") == nil || find(dbs, PostgreSQL, "host") == nil {
		t.Fatalf("want mongodb container and postgres host, got %+v", dbs)
	}
}

func TestRDSEngine(t *testing.T) {
	cases := map[string]string{
		"postgres": PostgreSQL, "aurora-postgresql": PostgreSQL, "mysql": MySQL, "aurora-mysql": MySQL,
		"mariadb": MariaDB, "oracle-ee": Oracle, "oracle-se2-cdb": Oracle, "custom-oracle-ee": Oracle,
		"sqlserver-se": SQLServer, "db2-se": "db2", "neptune": "neptune",
	}
	for in, want := range cases {
		if got := RDSEngine(in); got != want {
			t.Errorf("RDSEngine(%q) = %q, want %q", in, got, want)
		}
	}
}
