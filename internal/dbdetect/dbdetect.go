// Package dbdetect recognises database engines from evidence komolos-agent
// already collects: process names, installed packages, running services,
// listening ports, mount points and container images. It never connects to a
// database and needs no credentials, so the customer does not have to say
// which engine they run.
//
// Every finding lists the evidence it rests on. A finding backed only by a
// default port is reported as "port_only", never promoted to a guess.
package dbdetect

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/komolos-io/komolos-agent/internal/inventory"
)

// Engine names used in the inventory.
const (
	PostgreSQL = "postgresql"
	MySQL      = "mysql"
	MariaDB    = "mariadb"
	Oracle     = "oracle"
	SQLServer  = "sqlserver"
	MongoDB    = "mongodb"
)

// Status values, strongest first.
const (
	Running   = "running"   // a process, running service or container was seen
	Installed = "installed" // a server package is installed but nothing runs
	PortOnly  = "port_only" // only the engine's default port listens; owner unknown
)

type signature struct {
	engine          string
	port            int
	processes       []string // exact comm names (ps truncates comm to 15 characters)
	processPrefixes []string
	packages        *regexp.Regexp // server packages only, never clients or libraries
	services        *regexp.Regexp
	imageNames      []string // last path element of the image repository
	imageContains   []string // substrings of the full repository path
	dataDirs        []string // mount points dedicated to the engine's data
}

var signatures = []signature{
	{
		engine:     PostgreSQL,
		port:       5432,
		processes:  []string{"postgres", "postmaster"},
		packages:   regexp.MustCompile(`^(postgresql(-\d+(\.\d+)?)?|postgresql\d*-server)$`),
		services:   regexp.MustCompile(`^postgresql([@-][\w.-]+)?\.service$`),
		imageNames: []string{"postgres", "postgresql", "postgresql-repmgr", "postgis", "timescaledb", "timescaledb-ha"},
		dataDirs:   []string{"/var/lib/postgresql", "/var/lib/pgsql"},
	},
	{
		engine:     MySQL,
		port:       3306,
		processes:  []string{"mysqld"},
		packages:   regexp.MustCompile(`^(mysql-server(-[\d.]+)?|mysql-community-server|percona-server-server(-[\d.]+)?)$`),
		services:   regexp.MustCompile(`^mysqld?\.service$`),
		imageNames: []string{"mysql", "mysql-server", "percona", "percona-server"},
		dataDirs:   []string{"/var/lib/mysql"},
	},
	{
		engine:     MariaDB,
		port:       3306,
		processes:  []string{"mariadbd"},
		packages:   regexp.MustCompile(`^(mariadb-server(-[\d.]+)?|MariaDB-server)$`),
		services:   regexp.MustCompile(`^mariadb(@[\w.-]+)?\.service$`),
		imageNames: []string{"mariadb"},
		dataDirs:   []string{"/var/lib/mysql"},
	},
	{
		engine:          Oracle,
		port:            1521,
		processes:       []string{"tnslsnr"},
		processPrefixes: []string{"ora_pmon_"},
		packages:        regexp.MustCompile(`^oracle-database-(ee|se2|xe|free)[\w.-]*$`),
		services:        regexp.MustCompile(`^(oracle-(xe|free)[\w.-]*|dbora)\.service$`),
		imageNames:      []string{"oracle-xe", "oracle-free", "oracle-database"},
		imageContains:   []string{"oracle.com/database/"},
		dataDirs:        []string{"/u01", "/u02", "/u03", "/opt/oracle", "/oradata"},
	},
	{
		engine:        SQLServer,
		port:          1433,
		processes:     []string{"sqlservr"},
		packages:      regexp.MustCompile(`^mssql-server$`),
		services:      regexp.MustCompile(`^mssql-server\.service$`),
		imageNames:    []string{"mssql-server"},
		imageContains: []string{"mssql/server"},
		dataDirs:      []string{"/var/opt/mssql"},
	},
	{
		engine:     MongoDB,
		port:       27017,
		processes:  []string{"mongod"},
		packages:   regexp.MustCompile(`^(mongodb-org-server|mongodb-server|mongodb-enterprise-server)$`),
		services:   regexp.MustCompile(`^mongod\.service$`),
		imageNames: []string{"mongo", "mongodb", "mongodb-community-server", "mongodb-enterprise-server"},
		dataDirs:   []string{"/var/lib/mongodb", "/var/lib/mongo"},
	},
}

func sig(engine string) *signature {
	for i := range signatures {
		if signatures[i].engine == engine {
			return &signatures[i]
		}
	}
	return nil
}

// splitImage returns the repository and tag of an image reference, dropping
// any digest: "docker.io/library/postgres:16-alpine" gives
// ("docker.io/library/postgres", "16-alpine").
func splitImage(ref string) (repo, tag string) {
	ref, _, _ = strings.Cut(strings.TrimSpace(ref), "@")
	slash := strings.LastIndex(ref, "/")
	if colon := strings.LastIndex(ref, ":"); colon > slash {
		return ref[:colon], ref[colon+1:]
	}
	return ref, ""
}

// MatchImage reports the database engine a container image runs, or "" when
// it is not a known database image. Exporters, clients and proxies (for
// example postgres-exporter or pgbouncer) do not match: names must be exact.
func MatchImage(ref string) string {
	repo, _ := splitImage(ref)
	repo = strings.ToLower(repo)
	name := repo[strings.LastIndex(repo, "/")+1:]
	for _, s := range signatures {
		for _, n := range s.imageNames {
			if name == n {
				return s.engine
			}
		}
		for _, c := range s.imageContains {
			if strings.Contains(repo, c) {
				return s.engine
			}
		}
	}
	return ""
}

// imageVersion is the tag, unless it says nothing about the version.
func imageVersion(ref string) string {
	_, tag := splitImage(ref)
	if tag == "latest" {
		return ""
	}
	return tag
}

func (s *signature) matchProcess(name string) bool {
	for _, p := range s.processes {
		if name == p {
			return true
		}
	}
	for _, p := range s.processPrefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

// hostPorts reads the host side of docker ps port mappings:
// "0.0.0.0:5432->5432/tcp, :::5432->5432/tcp" gives [5432]. Ports that are
// only exposed inside the container network ("5432/tcp") are not listed.
func hostPorts(ports string) []int {
	var out []int
	seen := map[int]bool{}
	for _, part := range strings.Split(ports, ",") {
		left, _, ok := strings.Cut(strings.TrimSpace(part), "->")
		if !ok {
			continue
		}
		i := strings.LastIndex(left, ":")
		p, err := strconv.Atoi(left[i+1:])
		if err == nil && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	sort.Ints(out)
	return out
}

func underAny(mountPoint string, dirs []string) bool {
	for _, d := range dirs {
		if mountPoint == d || strings.HasPrefix(mountPoint, d+"/") {
			return true
		}
	}
	return false
}

// hostEvidence is what one engine's signature matched on the host itself
// (outside containers).
type hostEvidence struct {
	packages  []string // "postgresql-16 16.4-1"
	services  []string
	processes []string
	ports     []int // ports whose owning process is the engine
	version   string
}

func (e *hostEvidence) empty() bool {
	return len(e.packages)+len(e.services)+len(e.processes)+len(e.ports) == 0
}

func collectHostEvidence(s *signature, h *inventory.Host) hostEvidence {
	var e hostEvidence
	for _, p := range h.Packages {
		if s.packages.MatchString(p.Name) {
			e.packages = append(e.packages, strings.TrimSpace(p.Name+" "+p.Version))
			if e.version == "" {
				e.version = p.Version
			}
		}
	}
	for _, svc := range h.Services {
		if s.services.MatchString(svc) {
			e.services = append(e.services, svc)
		}
	}
	for _, p := range h.Processes {
		if s.matchProcess(p.Name) {
			e.processes = append(e.processes, p.Name)
		}
	}
	seen := map[int]bool{}
	for _, l := range h.Listeners {
		if l.Process != "" && s.matchProcess(l.Process) && !seen[l.Port] {
			seen[l.Port] = true
			e.ports = append(e.ports, l.Port)
		}
	}
	sort.Ints(e.ports)
	return e
}

// unownedListener reports whether something listens on port and the
// collector could not see which process owns it.
func unownedListener(h *inventory.Host, port int) bool {
	for _, l := range h.Listeners {
		if l.Port == port && l.Process == "" && strings.HasPrefix(l.Protocol, "tcp") {
			return true
		}
	}
	return false
}

// Host returns the databases found on one inventoried server, sorted by
// engine. It always returns a non-nil slice.
func Host(h *inventory.Host) []inventory.Database {
	out := []inventory.Database{}

	// Containers first: each container running a database image is its own
	// database. Its processes also appear in the host's process list, so they
	// are attributed to the container rather than reported twice.
	inContainer := map[string]bool{}
	containerPorts := map[int]bool{}
	for _, c := range h.Containers {
		engine := MatchImage(c.Image)
		if engine == "" {
			continue
		}
		inContainer[engine] = true
		ports := hostPorts(c.Ports)
		for _, p := range ports {
			containerPorts[p] = true
		}
		out = append(out, inventory.Database{
			Engine: engine, Status: Running, Runtime: "container", Container: c.Name,
			Version: imageVersion(c.Image), Ports: ports,
			Evidence: []string{"container:" + c.Image},
		})
	}

	ev := map[string]hostEvidence{}
	for i := range signatures {
		ev[signatures[i].engine] = collectHostEvidence(&signatures[i], h)
	}
	// MariaDB still names its server binary mysqld before 10.5 and installs a
	// mysql.service alias, so MySQL-looking processes and services on a host
	// with a MariaDB server package belong to MariaDB.
	if m := ev[MariaDB]; len(m.packages) > 0 {
		if my := ev[MySQL]; len(my.packages) == 0 {
			m.processes = append(m.processes, my.processes...)
			m.services = append(m.services, my.services...)
			m.ports = mergePorts(m.ports, my.ports)
			ev[MariaDB], ev[MySQL] = m, hostEvidence{}
		}
	}

	for i := range signatures {
		s := &signatures[i]
		e := ev[s.engine]
		hasInstall := len(e.packages)+len(e.services) > 0
		// Processes alone, with a container of the same engine, are that
		// container's processes.
		if e.empty() || (!hasInstall && inContainer[s.engine]) {
			continue
		}
		d := inventory.Database{Engine: s.engine, Runtime: "host", Version: e.version, Ports: e.ports}
		switch {
		case len(e.services)+len(e.processes)+len(e.ports) > 0:
			d.Status = Running
		default:
			d.Status = Installed
		}
		for _, p := range e.packages {
			d.Evidence = append(d.Evidence, "package:"+p)
		}
		for _, svc := range e.services {
			d.Evidence = append(d.Evidence, "service:"+svc)
		}
		for _, p := range uniq(e.processes) {
			d.Evidence = append(d.Evidence, "process:"+p)
		}
		for _, p := range e.ports {
			d.Evidence = append(d.Evidence, fmt.Sprintf("listener:%d", p))
		}
		if len(d.Ports) == 0 && d.Status == Running && unownedListener(h, s.port) && !containerPorts[s.port] {
			d.Ports = []int{s.port}
			d.Evidence = append(d.Evidence, fmt.Sprintf("port:%d", s.port))
		}
		out = append(out, d)
	}

	// Default ports nobody claimed: something listens there, but the
	// discovery account (not root) cannot see who. Reported, not guessed.
	claimed := map[int]bool{}
	for _, d := range out {
		for _, p := range d.Ports {
			claimed[p] = true
		}
	}
	reportedPort := map[int]bool{}
	for i := range signatures {
		s := &signatures[i]
		if claimed[s.port] || reportedPort[s.port] || !unownedListener(h, s.port) {
			continue
		}
		reportedPort[s.port] = true
		engine := s.engine
		if s.port == 3306 {
			engine = MySQL // MySQL or MariaDB: the port cannot tell them apart
		}
		out = append(out, inventory.Database{
			Engine: engine, Status: PortOnly, Runtime: "host", Ports: []int{s.port},
			Evidence: []string{fmt.Sprintf("port:%d", s.port)},
		})
	}

	// Dedicated data mounts, for sizing.
	for i := range out {
		d := &out[i]
		if d.Runtime != "host" || d.Status == PortOnly {
			continue
		}
		for _, m := range h.Mounts {
			if underAny(m.MountPoint, sig(d.Engine).dataDirs) {
				d.DataMounts = append(d.DataMounts, m.MountPoint)
			}
		}
	}

	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Engine != out[j].Engine {
			return out[i].Engine < out[j].Engine
		}
		return out[i].Runtime < out[j].Runtime
	})
	return out
}

func mergePorts(a, b []int) []int {
	seen := map[int]bool{}
	var out []int
	for _, p := range append(append([]int{}, a...), b...) {
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	sort.Ints(out)
	return out
}

func uniq(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// RDSEngine maps an Amazon RDS engine name to the inventory's engine names:
// "aurora-postgresql" gives "postgresql", "oracle-ee" gives "oracle". Unknown
// engines are returned unchanged.
func RDSEngine(rds string) string {
	e := strings.ToLower(rds)
	switch {
	case e == "postgres" || e == "aurora-postgresql":
		return PostgreSQL
	case e == "mysql" || e == "aurora-mysql" || e == "aurora":
		return MySQL
	case e == "mariadb":
		return MariaDB
	case strings.HasPrefix(e, "oracle-") || strings.HasPrefix(e, "custom-oracle"):
		return Oracle
	case strings.HasPrefix(e, "sqlserver-") || strings.HasPrefix(e, "custom-sqlserver"):
		return SQLServer
	case strings.HasPrefix(e, "db2-"):
		return "db2"
	}
	return e
}
