package estate

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/komolos-io/komolos-agent/internal/inventory"
	sshhost "github.com/komolos-io/komolos-agent/internal/providers/ssh"
)

// Servers: the hosts named in ~/.ssh/config are listed, and read over SSH
// when asked, through the read-only komolos-discover wrapper on the server
// (docs/servers.md). Opening SSH sessions to every host by itself would
// surprise a security team, so this one waits for a key.

type sshHost struct{ alias, hostname, user string }

// sshConfigHosts lists the Host entries without patterns.
func sshConfigHosts(e Env) []sshHost {
	b, err := os.ReadFile(filepath.Join(e.Home, ".ssh", "config"))
	if err != nil {
		return nil
	}
	var out []sshHost
	var cur []int
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		f := strings.Fields(strings.TrimSpace(sc.Text()))
		if len(f) < 2 || strings.HasPrefix(f[0], "#") {
			continue
		}
		k := strings.ToLower(f[0])
		switch k {
		case "host":
			cur = nil
			for _, a := range f[1:] {
				if strings.ContainsAny(a, "*?!") {
					continue
				}
				cur = append(cur, len(out))
				out = append(out, sshHost{alias: a})
			}
		case "match":
			cur = nil
		case "hostname", "user":
			for _, i := range cur {
				if k == "hostname" {
					out[i].hostname = f[1]
				} else {
					out[i].user = f[1]
				}
			}
		}
	}
	return out
}

func listServers(e Env, es *Estate) {
	for _, h := range sshConfigHosts(e) {
		d := h.hostname
		if h.user != "" && d != "" {
			d = h.user + "@" + d
		}
		es.setSource(Source{ID: "ssh:" + h.alias, Kind: Server, Name: h.alias, Detail: d, State: NotScanned,
			Note: "enter reads it over SSH, read-only"})
	}
}

// ScanServer reads one server listed from the SSH config.
func (e Env) ScanServer(ctx context.Context, es *Estate, id string) {
	src, ok := es.source(id)
	if !ok || src.Kind != Server {
		return
	}
	src.State, src.Note = Scanning, ""
	es.setSource(src)
	start := time.Now()
	cfg := sshhost.Config{HostTimeout: 90 * time.Second}
	t := sshhost.Target{Host: src.Name}
	src.Ran = []string{"ssh " + strings.Join(cfg.Command(t), " ")}
	hosts, gaps := collect(ctx, cfg, t)
	src.Took = time.Since(start)
	if len(hosts) == 0 {
		src.State, src.Note = Failed, "not read"
		for _, g := range gaps {
			src.Note = "not read: " + sshGap(g.Code)
			break
		}
		es.setSource(src)
		return
	}
	h := hosts[0]
	var dbs []Database
	for _, d := range h.Databases {
		dbs = append(dbs, serverDatabase(src.Name, h, d))
	}
	src.State, src.Found = Read, len(dbs)
	if len(gaps) > 0 {
		src.State, src.Note = Partial, fmt.Sprintf("%d parts could not be read; the inventory file lists them", len(gaps))
	}
	es.found(id, dbs)
	es.setSource(src)
}

// collect is ssh's collector; tests replace it.
var collect = func(ctx context.Context, cfg sshhost.Config, t sshhost.Target) ([]inventory.Host, []inventory.Gap) {
	return sshhost.Collect(ctx, cfg, []sshhost.Target{t}, io.Discard)
}

func sshGap(code string) string {
	switch code {
	case "auth_failed":
		return "the server refused the SSH key"
	case "host_key_unverified":
		return "the server's host key is not known here; connect once with ssh to accept it"
	case "connection_refused", "connect_timeout", "unreachable":
		return "the server did not answer on SSH from here"
	case "dns_failed":
		return "the name did not resolve"
	}
	return "SSH failed (" + code + "); komolos-discover must be installed on the server (docs/servers.md)"
}

func serverDatabase(alias string, h inventory.Host, d inventory.Database) Database {
	w := "service/" + d.Engine
	kind := "service"
	if d.Runtime == "container" {
		w, kind = "container/"+d.Container, "container"
	}
	db := Database{
		ID: "ssh:" + alias + "/" + w, Engine: d.Engine, Version: d.Version, Name: or(d.Container, d.Engine), Kind: kind,
		Status: d.Status, Healthy: d.Status == "running", Seen: time.Now(),
		Place: Place{Kind: Server, Login: alias, Host: h.Address, Workload: w},
		How:   d.Evidence,
	}
	if db.Name == d.Engine {
		db.Name = or(h.Hostname, alias)
	}
	if len(d.Ports) > 0 {
		db.Route = Route{Host: h.Address, Port: d.Ports[0]}
		db.Facts = append(db.Facts, Fact{"Port", joinInts(d.Ports), -1})
	}
	if h.OS.PrettyName != "" {
		db.Facts = append(db.Facts, Fact{"System", h.OS.PrettyName, -1})
	}
	if h.CPUs > 0 {
		db.Facts = append(db.Facts, Fact{"Server", fmt.Sprintf("%d CPUs, %s memory", h.CPUs, Bytes(h.MemoryBytes)), -1})
	}
	for _, m := range h.Mounts {
		for _, dm := range d.DataMounts {
			if m.MountPoint == dm && m.SizeBytes > 0 {
				db.SizeBytes, db.SizeKind = m.UsedBytes, "used"
				db.Facts = append(db.Facts, Fact{"Data disk", Bytes(m.UsedBytes) + " used of " + Bytes(m.SizeBytes) + " on " + m.MountPoint,
					float64(m.UsedBytes) / float64(m.SizeBytes)})
			}
		}
	}
	if d.Engine == "postgresql" {
		db.Login = Login{User: "postgres", Database: "postgres"}
	}
	return db
}
