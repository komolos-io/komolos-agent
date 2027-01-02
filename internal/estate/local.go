package estate

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/komolos-io/komolos-agent/internal/dbcheck"
)

// This machine: what answers on the databases' usual ports on 127.0.0.1,
// and the containers Docker runs here. Nothing is signed in to.

var localPorts = []int{5432, 5433, 3306, 3307, 1433, 1521, 27017}

type dockerRow struct {
	ID, Image, Names, Ports, Status, RunningFor string
}

// hostPorts reads the host side of docker ps port mappings:
// "0.0.0.0:5432->5432/tcp, :::5432->5432/tcp" gives [5432].
func hostPorts(ports string) []int {
	var out []int
	seen := map[int]bool{}
	for _, part := range strings.Split(ports, ",") {
		left, _, ok := strings.Cut(strings.TrimSpace(part), "->")
		if !ok {
			continue
		}
		p, err := strconv.Atoi(left[strings.LastIndex(left, ":")+1:])
		if err == nil && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	sort.Ints(out)
	return out
}

func scanLocal(ctx context.Context, e Env, es *Estate) {
	const id = "local"
	src := Source{ID: id, Kind: Machine, Name: "this machine", State: Scanning}
	if h, err := os.Hostname(); err == nil {
		src.Detail = h
	}
	es.setSource(src)
	start := time.Now()
	var dbs []Database
	taken := map[int]bool{}

	if _, err := e.LookPath("docker"); err == nil {
		b, line, err := e.run(ctx, id, "docker", "ps", "--format", "{{json .}}")
		src.Ran = append(src.Ran, line)
		if err != nil {
			src.Note = "docker did not answer: " + firstLine(err.Error())
		}
		sc := bufio.NewScanner(bytes.NewReader(b))
		for sc.Scan() {
			var r dockerRow
			if json.Unmarshal(sc.Bytes(), &r) != nil {
				continue
			}
			engine := engineOfImage(r.Image)
			if engine == "" {
				continue
			}
			ports := hostPorts(r.Ports)
			d := Database{
				ID: "local/container/" + r.Names, Engine: engine, Version: imageVersion(r.Image), Name: r.Names, Kind: "container",
				Status: strings.ToLower(r.Status), Healthy: strings.HasPrefix(r.Status, "Up"), Seen: time.Now(),
				Place: Place{Kind: Machine, Login: "docker", Host: "127.0.0.1", Workload: "container/" + r.Names},
				How:   []string{"image " + shortImage(r.Image) + " in docker ps"},
				Facts: []Fact{{"Image", shortImage(r.Image), -1}, {"Container", r.ID, -1}, {"Up", r.RunningFor, -1}},
			}
			if len(ports) > 0 {
				d.Route = Route{Host: "127.0.0.1", Port: ports[0]}
				for _, p := range ports {
					taken[p] = true
				}
				d.Facts = append(d.Facts, Fact{"Ports", r.Ports, -1})
			} else {
				d.Facts = append(d.Facts, Fact{"Ports", "none published to this machine", -1})
			}
			if engine == "postgresql" {
				d.Login = Login{User: "postgres", Database: "postgres"}
			}
			dbs = append(dbs, d)
		}
	}

	dial := e.Probe
	if dial == nil {
		dial = func(ctx context.Context, a string) (net.Conn, error) {
			d := net.Dialer{Timeout: 700 * time.Millisecond}
			return d.DialContext(ctx, "tcp", a)
		}
	}
	type hit struct {
		port int
		p    dbcheck.Probe
		t    dbcheck.Target
	}
	hits := make(chan hit, len(localPorts))
	for _, p := range localPorts {
		go func(port int) {
			if taken[port] {
				hits <- hit{port: port}
				return
			}
			t := dbcheck.Target{Host: "127.0.0.1", Port: port}
			pr := dbcheck.Identify(ctx, dbcheck.Dial(dial), &t)
			hits <- hit{port, pr, t}
		}(p)
	}
	src.Ran = append(src.Ran, fmt.Sprintf("a TCP connection to 127.0.0.1 on ports %s, no sign-in", joinInts(localPorts)))
	for range localPorts {
		h := <-hits
		if !h.p.Reachable {
			continue
		}
		engine := string(h.t.Engine)
		if engine == "" {
			engine = map[int]string{1433: "sqlserver", 1521: "oracle", 27017: "mongodb"}[h.port]
		}
		how := h.p.How
		if how == "" {
			how = "port open"
		}
		d := Database{
			ID: fmt.Sprintf("local/port/%d", h.port), Engine: engine, Version: h.p.Version, Name: fmt.Sprintf("localhost:%d", h.port),
			Kind: "listening port", Status: "listening", Healthy: true, Seen: time.Now(),
			Place: Place{Kind: Machine, Login: "this machine", Host: "127.0.0.1", Workload: fmt.Sprintf("port/%d", h.port)},
			How:   []string{how + " on 127.0.0.1:" + strconv.Itoa(h.port)},
			Route: Route{Host: "127.0.0.1", Port: h.port},
		}
		if h.p.TLS != "" {
			d.Facts = append(d.Facts, Fact{"TLS", h.p.TLS, -1})
			d.Login.TLS = "TLS " + h.p.TLS
		}
		if engine == "postgresql" {
			d.Login.User, d.Login.Database = "postgres", "postgres"
		}
		dbs = append(dbs, d)
	}
	docker := "no docker"
	if len(src.Ran) > 1 {
		docker = "docker read"
	}
	src.Detail = strings.Join(nonEmpty(src.Detail, fmt.Sprintf("%d ports tried", len(localPorts)), docker), " · ")
	src.State, src.Found, src.Took = Read, len(dbs), time.Since(start)
	es.found(id, dbs)
	es.setSource(src)
}

func joinInts(ns []int) string {
	s := make([]string, len(ns))
	for i, n := range ns {
		s[i] = strconv.Itoa(n)
	}
	return strings.Join(s, ", ")
}

// pgpassFile is where libpq looks for saved passwords.
func pgpassFile(e Env) string {
	if p := e.Getenv("PGPASSFILE"); p != "" {
		return p
	}
	if e.GOOS == "windows" {
		if a := e.Getenv("APPDATA"); a != "" {
			return filepath.Join(a, "postgresql", "pgpass.conf")
		}
	}
	return filepath.Join(e.Home, ".pgpass")
}

// Saved is a login the machine already keeps for a database: in the pgpass
// file, or PGUSER and PGPASSWORD. The password goes only into a connection.
type Saved struct {
	User, Database string
	From           string
	password       string
}

// HasPassword reports whether a password was found.
func (s Saved) HasPassword() bool { return s.password != "" }

// SavedLogin looks for a login this machine keeps for host and port, as
// psql would find it.
func SavedLogin(e Env, host string, port int, user, db string) (Saved, bool) {
	if b, err := os.ReadFile(pgpassFile(e)); err == nil {
		sc := bufio.NewScanner(bytes.NewReader(b))
		for sc.Scan() {
			line := sc.Text()
			if strings.HasPrefix(strings.TrimSpace(line), "#") {
				continue
			}
			f := splitPgpass(line)
			if len(f) != 5 {
				continue
			}
			match := func(pat, v string) bool { return pat == "*" || pat == v || v == "" }
			if match(f[0], host) && match(f[1], strconv.Itoa(port)) && match(f[2], db) && match(f[3], user) {
				s := Saved{User: user, Database: db, From: "the pgpass file", password: f[4]}
				if s.User == "" && f[3] != "*" {
					s.User = f[3]
				}
				if s.Database == "" && f[2] != "*" {
					s.Database = f[2]
				}
				return s, true
			}
		}
	}
	if p := e.Getenv("PGPASSWORD"); p != "" {
		return Saved{User: or(user, e.Getenv("PGUSER")), Database: db, From: "PGPASSWORD", password: p}, true
	}
	return Saved{}, false
}

// splitPgpass splits a pgpass line on unescaped colons.
func splitPgpass(s string) []string {
	var out []string
	var cur strings.Builder
	for i := 0; i < len(s); i++ {
		switch {
		case s[i] == '\\' && i+1 < len(s):
			i++
			cur.WriteByte(s[i])
		case s[i] == ':':
			out = append(out, cur.String())
			cur.Reset()
		default:
			cur.WriteByte(s[i])
		}
	}
	return append(out, cur.String())
}
