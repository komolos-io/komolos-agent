package main

import (
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/komolos-io/komolos-agent/internal/dbcheck"
	"github.com/komolos-io/komolos-agent/internal/inventory"
	"github.com/komolos-io/komolos-agent/internal/ui"
)

// Databases found on servers.
//
// The server inventory recognises database engines from what it already
// reads over SSH (processes, packages, services, listening ports, container
// images), without signing in to any database. The guided flow uses that to
// name the databases on a server, with the evidence for each, and to offer
// them as the source of a database move. Readiness (replication settings,
// tables without a primary key) is then read by the database step itself.

// hostDatabase is one database the inventory found, on one server.
type hostDatabase struct {
	Host string // the server's address, without login or SSH port
	DB   inventory.Database
}

// movable reports whether the database step can read and plan this engine.
// v0.4 moves PostgreSQL with live sync; MySQL and MariaDB are read and
// planned, and their live sync comes after v0.4. Other engines are listed
// only.
func (d hostDatabase) movable() bool {
	switch dbcheck.Engine(d.DB.Engine) {
	case dbcheck.PostgreSQL, dbcheck.MySQL, dbcheck.MariaDB:
		return true
	}
	return false
}

// name is "PostgreSQL 14.11" or "PostgreSQL".
func (d hostDatabase) name() string {
	n := dbcheck.Engine(d.DB.Engine).Name()
	if n == "unknown engine" {
		n = d.DB.Engine
	}
	if d.DB.Status == "port_only" && d.DB.Engine == string(dbcheck.MySQL) {
		n = "MySQL or MariaDB"
	}
	if d.DB.Version != "" {
		n += " " + d.DB.Version
	}
	return n
}

// where is "on the host, port 5432" or "container orders, port 3306".
func (d hostDatabase) where() string {
	w := "on the host"
	if d.DB.Runtime == "container" {
		w = "container " + d.DB.Container
	}
	if len(d.DB.Ports) > 0 {
		ps := make([]string, len(d.DB.Ports))
		for i, p := range d.DB.Ports {
			ps[i] = strconv.Itoa(p)
		}
		w += ", port " + strings.Join(ps, ", ")
	}
	switch d.DB.Status {
	case "installed":
		w += ", installed but not running"
	case "port_only":
		w += ", owner of the port not visible to the discovery account"
	}
	return w
}

// evidence is what the finding rests on, as the inventory recorded it.
func (d hostDatabase) evidence() string {
	return "found by " + strings.Join(d.DB.Evidence, ", ")
}

// address is where the database step should look: the host and the
// database's port, when the inventory saw one.
func (d hostDatabase) address() string {
	if len(d.DB.Ports) > 0 {
		return d.Host + ":" + strconv.Itoa(d.DB.Ports[0])
	}
	return d.Host
}

// serverDatabases reads the databases in the inventory file. A file that
// is missing or cannot be read gives none, and the flow goes on without.
func serverDatabases(path string) []hostDatabase {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	inv, err := inventory.Decode(b)
	if err != nil {
		return nil
	}
	var out []hostDatabase
	for _, h := range inv.Hosts {
		for _, d := range h.Databases {
			out = append(out, hostDatabase{Host: h.Address, DB: d})
		}
	}
	return out
}

// found is the databases in the inventory file, through the stage.
func (f *flow) found(path string) []hostDatabase {
	if f.databases == nil {
		return nil
	}
	return f.databases(path)
}

// showDatabases lists the databases found, one row each, with evidence.
func (f *flow) showDatabases(dbs []hostDatabase) {
	if len(dbs) == 0 {
		return
	}
	f.t.Section("Databases found")
	for _, d := range dbs {
		f.t.Row(ui.Item, d.Host, d.name()+"  ·  "+d.where())
		f.t.Line("", d.evidence())
	}
}

// databaseChecks turns the databases found on servers into checks: what
// this version moves, what it does not, and what could not be confirmed.
// Nothing is signed in to; readiness is read when one is picked as a
// database source.
func databaseChecks(dbs []hostDatabase) []dbcheck.Check {
	var out []dbcheck.Check
	for _, d := range dbs {
		c := dbcheck.Check{Name: d.name(), Detail: d.Host + ", " + d.where() + "; " + d.evidence()}
		switch {
		case d.DB.Status == "port_only":
			c.Status = dbcheck.Unknown
			c.Fix = "Confirm what listens there, or give the discovery account the sudoers line in the README so it can see the owner."
		case dbcheck.Engine(d.DB.Engine) == dbcheck.PostgreSQL:
			c.Status = dbcheck.Unknown
			c.Fix = "Copied with live replication, straight from source to destination. To check its replication readiness now, pick One database on this server."
		case dbcheck.Engine(d.DB.Engine) == dbcheck.MySQL || dbcheck.Engine(d.DB.Engine) == dbcheck.MariaDB:
			c.Status = dbcheck.Warn
			c.Fix = dbcheck.NotBuilt(dbcheck.Engine(d.DB.Engine))
		default:
			c.Status = dbcheck.Warn
			c.Fix = d.name() + " is not moved by this version; it stays on the source. Move it with its own tools."
		}
		out = append(out, c)
	}
	return out
}

// pickServerDatabase offers the databases found on host. It returns the
// address to prefill in the database step: the one picked, or the host when
// nothing usable was found or "Another address" was chosen.
func (f *flow) pickServerDatabase(host string, dbs []hostDatabase) string {
	var movable, other []hostDatabase
	for _, d := range dbs {
		if d.Host != host {
			continue
		}
		if d.movable() {
			movable = append(movable, d)
		} else {
			other = append(other, d)
		}
	}
	if len(movable)+len(other) == 0 {
		f.t.Text("No database found on " + host + " from its processes, packages, services, ports and containers. Give its address next.")
		return host
	}
	f.showDatabases(append(append([]hostDatabase{}, movable...), other...))
	if len(other) > 0 {
		var names []string
		for _, d := range other {
			names = append(names, d.name())
		}
		f.t.Text(strings.Join(names, ", ") + ": not moved by this version, so not offered.")
	}
	if len(movable) == 0 {
		return host
	}
	opts := make([]ui.Option, 0, len(movable)+1)
	for _, d := range movable {
		opts = append(opts, opt(d.name(), d.where()))
	}
	opts = append(opts, opt("Another address", "type it next"))
	hint := fmt.Sprintf("1 to %d", len(opts))
	k := f.pick("Which database?", hint, opts...)
	if k >= 1 && k <= len(movable) {
		return movable[k-1].address()
	}
	return host
}

// postgresFound reports whether any of dbs is a PostgreSQL server.
func postgresFound(dbs []hostDatabase) bool {
	for _, d := range dbs {
		if dbcheck.Engine(d.DB.Engine) == dbcheck.PostgreSQL && d.DB.Status != "port_only" {
			return true
		}
	}
	return false
}
