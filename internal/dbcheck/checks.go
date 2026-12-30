package dbcheck

import (
	"fmt"
	"strconv"
	"strings"
)

// Status of a check.
type Status string

const (
	Pass    Status = "pass"
	Warn    Status = "warn"
	Fail    Status = "fail"
	Unknown Status = "unknown"
	// Note is worth knowing and needs nothing done.
	Note Status = "note"
)

// Check is one read-only finding with the fix where there is one. A fix
// marked SourceChange is something the engineer does on the source; komolos
// only shows it.
type Check struct {
	Name         string `json:"name"`
	Status       Status `json:"status"`
	Detail       string `json:"detail"`
	Fix          string `json:"fix,omitempty"`
	SourceChange bool   `json:"source_change,omitempty"`
	// NotCopied marks something the move works without, and does not bring.
	NotCopied bool `json:"not_copied,omitempty"`
}

// Side is one end of a move as read: the target, what answered without
// signing in, and the catalog.
type Side struct {
	Target  Target  `json:"target"`
	Probe   Probe   `json:"probe"`
	Catalog Catalog `json:"catalog"`
}

func (s Side) fact(k string) string { return s.Catalog.Facts[k] }

// Version is the catalog's version, or the greeting's.
func (s Side) Version() string {
	if v := s.fact(FactVersion); v != "" {
		return v
	}
	return s.Probe.Version
}

func major(v string) int {
	v = strings.TrimLeft(v, "v")
	end := strings.IndexFunc(v, func(r rune) bool { return r < '0' || r > '9' })
	if end == 0 {
		return 0
	}
	if end > 0 {
		v = v[:end]
	}
	n, _ := strconv.Atoi(v)
	return n
}

// SourceChecks are the checks on the source of a database move.
func SourceChecks(s Side) []Check {
	var out []Check
	out = append(out, reachCheck("Source answers", s))
	if !s.Probe.Reachable {
		return out
	}
	if !s.Catalog.Read {
		out = append(out, Check{Name: "Catalog", Status: Unknown, Detail: s.Catalog.Error,
			Fix: catalogFix(s.Target)})
		return out
	}
	switch s.Target.Engine {
	case PostgreSQL:
		out = append(out, postgresSource(s)...)
	case MySQL, MariaDB:
		out = append(out, mysqlSource(s)...)
	}
	if n := s.fact(FactTablesWithoutPK); n != "" && n != "0" {
		out = append(out, Check{Name: "Primary keys", Status: Warn,
			Detail: n + " tables have no primary key, so updates and deletes on them cannot be matched during sync",
			Fix:    "add a primary key to each (or, on PostgreSQL, set REPLICA IDENTITY FULL)", SourceChange: true})
	} else if n == "0" {
		out = append(out, Check{Name: "Primary keys", Status: Pass, Detail: "every table has one"})
	}
	return out
}

func catalogFix(t Target) string {
	cmd, ok := CatalogCommand(t)
	if !ok {
		return ""
	}
	return "install " + cmd.Name + ", or give a user and database the client can sign in with (its own password file works)"
}

func reachCheck(name string, s Side) Check {
	if !s.Probe.Reachable {
		return Check{Name: name, Status: Fail, Detail: s.Target.Address() + ": " + s.Probe.Error,
			Fix: "check the address, the firewall and that this machine is allowed to connect"}
	}
	d := s.Target.Engine.Name()
	if v := s.Version(); v != "" {
		d += " " + v
	}
	if s.Probe.How != "" {
		d += ", " + s.Probe.How
	}
	return Check{Name: name, Status: Pass, Detail: d}
}

func postgresSource(s Side) []Check {
	var out []Check
	if wl := s.fact(FactWALLevel); wl == "logical" {
		out = append(out, Check{Name: "Change streaming", Status: Pass, Detail: "wal_level is logical"})
	} else {
		out = append(out, Check{Name: "Change streaming", Status: Fail,
			Detail: "wal_level is " + wl + "; streaming changes needs logical",
			Fix:    "set wal_level = logical in postgresql.conf and restart PostgreSQL", SourceChange: true})
	}
	slots, _ := strconv.Atoi(s.fact(FactReplSlots))
	senders, _ := strconv.Atoi(s.fact(FactWALSenders))
	if slots > 0 && senders > 0 {
		out = append(out, Check{Name: "Replication slots", Status: Pass,
			Detail: fmt.Sprintf("%d slots, %d senders", slots, senders)})
	} else {
		out = append(out, Check{Name: "Replication slots", Status: Fail,
			Detail: fmt.Sprintf("max_replication_slots %d, max_wal_senders %d", slots, senders),
			Fix:    "set both to at least 1 more than in use, then restart", SourceChange: true})
	}
	who := or(s.Target.User, "the user you connected as")
	switch {
	case s.fact(FactSuperuser) == "true":
		out = append(out, Check{Name: "Source user", Status: Pass,
			Detail: who + " is a superuser: it can publish every table and create the copy's own replication role, which is removed at the end"})
	case s.fact(FactSuperuser) == "false":
		// Publishing every table and creating a replication role both need
		// a superuser on PostgreSQL.
		out = append(out, Check{Name: "Source user", Status: Fail,
			Detail: who + " is not a superuser; starting the copy publishes every table and creates a replication role, which needs one",
			Fix:    "connect to the source as a superuser (postgres, for example) for the move"})
	case s.fact(FactCanReplicate) == "true":
		out = append(out, Check{Name: "Source user", Status: Pass, Detail: who + " can replicate"})
	}
	return out
}

func mysqlSource(s Side) []Check {
	var out []Check
	if strings.EqualFold(s.fact(FactLogBin), "ON") {
		out = append(out, Check{Name: "Binary log", Status: Pass, Detail: "log_bin is ON"})
	} else {
		out = append(out, Check{Name: "Binary log", Status: Fail, Detail: "log_bin is " + or(s.fact(FactLogBin), "unknown"),
			Fix: "turn on the binary log (log_bin) and restart", SourceChange: true})
	}
	if f := s.fact(FactBinlogFormat); strings.EqualFold(f, "ROW") {
		out = append(out, Check{Name: "Binlog format", Status: Pass, Detail: "ROW"})
	} else {
		out = append(out, Check{Name: "Binlog format", Status: Fail, Detail: "binlog_format is " + or(f, "unknown"),
			Fix: "SET PERSIST binlog_format = 'ROW'", SourceChange: true})
	}
	if s.Target.Engine == MySQL {
		if g := s.fact(FactGTIDMode); strings.EqualFold(g, "ON") {
			out = append(out, Check{Name: "GTID", Status: Pass, Detail: "gtid_mode is ON"})
		} else {
			out = append(out, Check{Name: "GTID", Status: Warn, Detail: "gtid_mode is " + or(g, "unknown"),
				Fix: "turn on GTIDs (enforce_gtid_consistency, then gtid_mode in steps) for a clean switch-over", SourceChange: true})
		}
	}
	if id := s.fact(FactServerID); id == "0" {
		out = append(out, Check{Name: "Server ID", Status: Fail, Detail: "server_id is 0", Fix: "give the server a non-zero server_id", SourceChange: true})
	}
	return out
}

func or(s, d string) string {
	if s == "" {
		return d
	}
	return s
}

// DestinationChecks are the checks on a destination database for a move
// from src.
func DestinationChecks(src, dst Side) []Check {
	out := []Check{reachCheck("Destination answers", dst)}
	if src.Target.Address() == dst.Target.Address() && src.Target.Database == dst.Target.Database {
		out = append(out, Check{Name: "Same database", Status: Fail, Detail: "the source and the destination are the same database"})
		return out
	}
	if !dst.Probe.Reachable {
		return out
	}
	se, de := src.Target.Engine, dst.Target.Engine
	if se != de && !(se == MySQL && de == MariaDB) && !(se == MariaDB && de == MySQL) {
		out = append(out, Check{Name: "Engine", Status: Fail,
			Detail: "the source is " + se.Name() + " and the destination is " + de.Name()})
	} else if sv, dv := major(src.Version()), major(dst.Version()); sv > 0 && dv > 0 {
		switch {
		case dv < sv:
			out = append(out, Check{Name: "Version", Status: Fail,
				Detail: fmt.Sprintf("the destination runs %d, older than the source's %d", dv, sv)})
		case dv > sv:
			out = append(out, Check{Name: "Version", Status: Pass,
				Detail: fmt.Sprintf("%d to %d, an upgrade; test the app against %d", sv, dv, dv)})
		default:
			out = append(out, Check{Name: "Version", Status: Pass, Detail: fmt.Sprintf("both run %d", sv)})
		}
	}
	if dst.Catalog.Read {
		if n := dst.fact(FactUserTables); n != "0" && n != "" {
			out = append(out, Check{Name: "Destination empty", Status: Fail,
				Detail: n + " tables already exist on the destination",
				Fix:    "point at an empty database, or remove those tables yourself"})
		} else {
			out = append(out, Check{Name: "Destination empty", Status: Pass, Detail: "no tables yet"})
		}
	} else {
		out = append(out, Check{Name: "Destination catalog", Status: Unknown, Detail: dst.Catalog.Error, Fix: catalogFix(dst.Target)})
	}
	if src.Target.Engine == PostgreSQL && dst.Catalog.Read {
		switch dst.fact(FactCanSubscribe) {
		case "true":
			out = append(out, Check{Name: "Destination user", Status: Pass,
				Detail: or(dst.Target.User, "the user you connected as") + " can create the schema and the subscription"})
		case "false":
			out = append(out, Check{Name: "Destination user", Status: Fail,
				Detail: or(dst.Target.User, "the user you connected as") + " cannot create a subscription here",
				Fix:    "connect as a superuser, or grant the user pg_create_subscription and CREATE on the database"})
		}
	}
	out = append(out, PathCheckTo(src, dst))
	return out
}

// PathCheckTo is PathCheck for a destination that is known: a source on this
// machine's loopback address is fine when the destination is on this
// machine too.
func PathCheckTo(src, dst Side) Check {
	if src.Target.Loopback() && dst.Target.Loopback() {
		return Check{Name: "Path to source", Status: Pass,
			Detail: "both databases are on this machine, so the destination reaches the source at " + src.Target.Address()}
	}
	return PathCheck(src)
}

// PathCheck is the one check that cannot be made from this machine: the
// destination reaching the source.
func PathCheck(src Side) Check {
	if src.Target.Loopback() {
		return Check{Name: "Path to source", Status: Fail,
			Detail: "the source is addressed as " + src.Target.Host + ", which only this machine can reach",
			Fix:    "give the source's network address"}
	}
	return Check{Name: "Path to source", Status: Unknown,
		Detail: "checked from the destination when the copy starts; data goes from the source to the destination, never through this machine"}
}

// Counts tallies checks by status.
func Counts(cs []Check) (pass, warn, fail, unknown int) {
	for _, c := range cs {
		switch c.Status {
		case Pass:
			pass++
		case Warn:
			warn++
		case Fail:
			fail++
		case Note:
		default:
			unknown++
		}
	}
	return
}

// Major is the major version in a version string: 16 for "16.4".
func Major(v string) int { return major(v) }
