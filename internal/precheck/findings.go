package precheck

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/komolos-io/komolos-agent/internal/ui"
)

// Level says what a finding means for the move.
type Level string

const (
	// Stop: the move would fail, hang, or break the app while it runs.
	Stop Level = "fix-first"
	// During: the move works if this is done while it copies.
	During Level = "during-the-copy"
	// Stays: the move works without it, and does not bring it.
	Stays Level = "bring-yourself"
	// Look: nothing to do before the move, but worth knowing.
	Look Level = "worth-knowing"
)

// Finding is one thing to act on.
type Finding struct {
	ID    string `json:"id"`
	Level Level  `json:"level"`
	Title string `json:"title"`
	What  string `json:"what"`
	// Fix is what to do; a line that starts with spaces is a command.
	Fix []string `json:"fix"`
	// Items is every name behind the finding; What shows the first few.
	Items []string `json:"items,omitempty"`
}

// Report is one early check. It holds no password, setting value or row.
type Report struct {
	Schema      string    `json:"schema"`
	Source      string    `json:"source"`
	Destination string    `json:"destination,omitempty"`
	CheckedFrom string    `json:"checked_from"`
	CheckedAt   time.Time `json:"checked_at"`
	Version     string    `json:"version"`
	Bytes       int64     `json:"size_bytes"`
	Tables      int64     `json:"tables"`
	Findings    []Finding `json:"findings"`
}

// Schema is the report's format version.
const Schema = "komolos.precheck/0.1"

// Count is how many findings have a level.
func (r *Report) Count(l Level) int {
	n := 0
	for _, f := range r.Findings {
		if f.Level == l {
			n++
		}
	}
	return n
}

func few(names []string) string {
	const show = 3
	if len(names) <= show+1 {
		return strings.Join(names, ", ")
	}
	return strings.Join(names[:show], ", ") + fmt.Sprintf(" and %d more", len(names)-show)
}

func count(n int64, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return strconv.FormatInt(n, 10) + " " + many
}

func minus(a []string, in Facts, kind string) []string {
	var out []string
	for _, x := range a {
		if !in.has(kind, x) {
			out = append(out, x)
		}
	}
	return out
}

// Findings reads what was found. dst is nil when there is no destination to
// compare with yet; destTables counts tables already in its database.
func Findings(src, dst Facts, destTables int64) []Finding {
	var out []Finding
	add := func(l Level, id, title, what string, items []string, fix ...string) {
		out = append(out, Finding{ID: id, Level: l, Title: title, What: what, Fix: fix, Items: items})
	}
	db := src.one("database").Name
	num, _ := strconv.Atoi(src.one("server").More)
	if num < 100000 {
		add(Stop, "version", "Too old", "PostgreSQL "+src.one("server").Name+" cannot be copied while it is in use.", nil,
			"Move it with a backup and a longer pause, or upgrade it to 10 or later first.")
		return out
	}

	serverFindings(src, add)

	if t := src["nokey"]; len(t) > 0 {
		var used, rest []string
		for _, i := range t {
			if i.N > 0 {
				used = append(used, i.Name)
			} else {
				rest = append(rest, i.Name)
			}
		}
		fix := []string{"Give each a primary key, or run this on the source for each:", "    ALTER TABLE " + t[0].Name + " REPLICA IDENTITY FULL;"}
		if len(used) > 0 {
			add(Stop, "no-key", "Tables with no key", few(used)+": your app's updates and deletes there fail once the copy starts.", append(used, rest...), fix...)
		} else {
			add(Look, "no-key", "Tables with no key", few(rest)+": updates and deletes there fail during the copy.", rest, fix...)
		}
	}
	rlsFindings(src, add)
	extensionFindings(src, dst, add)

	if t := src.names("tablespace"); len(t) > 0 {
		if dst != nil {
			t = minus(t, dst, "tablespace")
		}
		if len(t) > 0 {
			add(Stop, "tablespace", "Storage areas", few(t)+": tables are kept there, and the destination needs one by the same name.", t,
				"Make each one on the destination first:", "    CREATE TABLESPACE "+t[0]+" LOCATION '/path/on/the/destination';")
		}
	}
	if r := src.names("needrole"); len(r) > 0 {
		if dst != nil {
			r = minus(r, dst, "role")
		}
		if len(r) > 0 {
			add(Stop, "needed-logins", "Needed logins", few(r)+": access rules name these, so the move stops without them.", r,
				"Make them on the destination first:", "    CREATE ROLE "+r[0]+";")
		}
	}
	if o := src["open"]; len(o) > 0 {
		names := src.names("open")
		fix := []string{"Let it finish, or end it on the source:", "    SELECT pg_terminate_backend(" + o[0].Name + ");"}
		if o[0].More == "prepared" {
			fix = []string{"Finish it on the source:", "    ROLLBACK PREPARED " + literal(o[0].Name) + ";"}
		}
		add(Stop, "open-work", "Open transaction", count(int64(len(o)), "transaction has", "transactions have")+" been open for "+ui.Duration(time.Duration(o[0].N)*time.Second)+". The copy cannot start until it ends.", names, fix...)
	}
	if dst != nil {
		destFindings(src, dst, destTables, db, add)
	}

	loginFindings(src, dst, add)
	if n := src.one("lob").N; n > 0 {
		add(Stays, "large-objects", "Large objects", count(n, "file", "files")+" stored inside the database.", nil,
			"Right after the switch, before the app writes to the new one:", "    pg_dump -a -b -T '*.*' SOURCE | psql DESTINATION")
	}
	if m := src.names("matview"); len(m) > 0 {
		add(Stays, "matviews", "Materialized views", few(m)+": arrive empty.", m, "Fill each one after the switch:", "    REFRESH MATERIALIZED VIEW "+m[0]+";")
	}
	if u := src.names("unlogged"); len(u) > 0 {
		add(Stays, "unlogged", "Unlogged tables", few(u)+": arrive empty.", u,
			"Fine for caches. To keep the rows, run this on the source first:", "    ALTER TABLE "+u[0]+" SET LOGGED;")
	}
	if s := src["setting"]; len(s) > 0 {
		var names []string
		for _, i := range s {
			n := i.Name
			if i.More != "" {
				n += " (" + i.More + ")"
			}
			names = append(names, n)
		}
		add(Stays, "settings", "Settings", few(names), names, "Set them again on the destination. In psql, \\drds on the source lists them.")
	}
	if c := src.one("cron").Name; c != "" && c != db {
		add(Stays, "jobs", "Scheduled jobs", "pg_cron jobs, kept in the "+c+" database.", nil, "Schedule them again on the destination after the switch, so nothing runs twice.")
	}
	if n := src.one("agent").N; n > 0 {
		add(Stays, "jobs", "Scheduled jobs", count(n, "pgAgent job", "pgAgent jobs")+".", nil, "Turn them off on the source at the switch, then on at the destination, so nothing runs twice.")
	}
	if o := src.names("otherdb"); len(o) > 0 {
		add(Stays, "other-databases", "Other databases", few(o), o, "Each one is its own move.")
	}

	if r := src.names("reader"); len(r) > 0 {
		add(Look, "readers", "Other readers", few(r)+": get no more changes after the switch.", r, "Point them at the new database, or remove them.")
	}
	if t := src["trigger"]; len(t) > 0 {
		var names []string
		for _, i := range t {
			names = append(names, i.Name+" on "+i.More)
		}
		add(During, "triggers", "Double triggers", few(names)+": also run on the destination during the copy.", names,
			"If that is a problem, run this on the destination once the copy starts, and turn it back on after:", "    ALTER TABLE "+t[0].More+" DISABLE TRIGGER "+t[0].Name+";")
	}
	if f := src["foreign"]; len(f) > 0 {
		add(Look, "foreign", "Remote tables", few(src.names("foreign"))+": read from another server.", src.names("foreign"), "The destination has to reach that server too.")
	}
	roomFinding(src, add)

	rank := map[Level]int{Stop: 0, During: 1, Stays: 2, Look: 3}
	sort.SliceStable(out, func(i, j int) bool { return rank[out[i].Level] < rank[out[j].Level] })
	return out
}

type adder func(l Level, id, title, what string, items []string, fix ...string)

func serverFindings(src Facts, add adder) {
	if len(src["standby"]) > 0 {
		add(Stop, "standby", "A standby", "This server only reads. The move needs the main one.", nil, "Use the primary server's address.")
	}
	if w := src.one("wal").Name; w != "logical" {
		fix := []string{"On the source, then restart PostgreSQL once (it drops every connection, so plan it):", "    ALTER SYSTEM SET wal_level = logical;"}
		if src.has("managed", "rds_superuser") {
			fix = []string{"In the parameter group set rds.logical_replication = 1, then reboot once."}
		}
		add(Stop, "change-log", "Change log", "wal_level is "+w+". Copying a database in use needs logical.", nil, fix...)
	}
	for _, s := range src["slots"] {
		if s.N < 1 {
			add(Stop, "slots", "No free copy slot", "All "+s.Name+" of "+s.More+" are in use.", nil, "Raise it on the source and restart, or remove one nobody uses.")
		}
	}
	u := src.one("user")
	if u.More != "super" {
		if len(src["managed"]) > 0 {
			add(Look, "managed", "Managed service", "Not tried with Komolos yet. Do a trial move first.", nil, "Its admin login is not a full superuser, so the copy may be refused.")
		} else {
			add(Stop, "rights", "Login rights", u.Name+" is not a superuser, which starting the copy needs.", nil, "Sign in with one for the move, often postgres.")
		}
	}
}

func rlsFindings(src Facts, add adder) {
	var own, cron []string
	for _, i := range src["rls"] {
		if i.More == "pg_cron" {
			cron = append(cron, i.Name)
		} else {
			own = append(own, i.Name)
		}
	}
	if len(own) > 0 {
		add(Stop, "row-security", "Row security", few(own)+": the copy cannot see every row, so the move stops.", own,
			"Move this database with a backup and a pause. Do not just turn the rules off: while they are off, every login sees every row.")
	}
	if len(cron) > 0 {
		add(Stop, "jobs", "Scheduled jobs", "pg_cron keeps its jobs in this database, and the move stops at its tables.", cron,
			"Write the jobs down (SELECT * FROM cron.job), then at a quiet time on the source:", "    DROP EXTENSION pg_cron;", "They stop until you schedule them again on the destination.")
	}
}

func extensionFindings(src, dst Facts, add adder) {
	exts := src.names("extension")
	var needed []string
	for _, e := range exts {
		if e != "pg_cron" { // its own finding
			needed = append(needed, e)
		}
	}
	if len(needed) > 0 {
		if dst == nil {
			add(Look, "extensions", "Extensions", few(needed)+": the destination needs these too.", needed, "Install them there before the move. Run this check again with the destination to be sure.")
		} else if m := minus(needed, dst, "available"); len(m) > 0 {
			add(Stop, "extensions", "Extensions", few(m)+": not installed on the destination server, so the move stops.", m, "Install the packages there first (for example postgresql-16-postgis-3 on Debian and Ubuntu).")
		}
	}
	if t := src.names("exttable"); len(t) > 0 {
		add(During, "extension-rows", "Extension rows", few(t)+": the destination makes the same rows, and the copy hangs on them.", t,
			"Run this on the destination once the copy starts. It then goes on by itself:", "    DELETE FROM "+t[0]+";")
	}
}

func destFindings(src, dst Facts, destTables int64, db string, add adder) {
	sn, _ := strconv.Atoi(src.one("server").More)
	dn, _ := strconv.Atoi(dst.one("server").More)
	if dn/10000 < sn/10000 {
		add(Stop, "destination-version", "Older destination", fmt.Sprintf("The source runs %s and the destination %s.", src.one("server").Name, dst.one("server").Name), nil, "Use the same version or a newer one on the destination.")
	}
	if len(dst["standby"]) > 0 {
		add(Stop, "destination-standby", "Destination", "It only reads.", nil, "Use the primary server's address.")
	}
	if len(dst["subscribe"]) == 0 {
		add(Stop, "destination-rights", "Destination login", "It may not receive a live copy.", nil, "Sign in there with a superuser.")
	}
	if destTables > 0 {
		add(Stop, "destination-tables", "Not empty", db+" already has "+count(destTables, "table", "tables")+" there.", nil, "Move into an empty database.")
	}
	want := src.one("database").More
	have := ""
	for _, d := range dst["database"] {
		if d.Name == db || have == "" {
			have = d.More
		}
	}
	we, wc, _ := strings.Cut(want, " ")
	he, hc, _ := strings.Cut(have, " ")
	switch {
	case have == "" || want == have:
	case we != he:
		add(Stop, "encoding", "Text encoding", "The source stores text as "+we+", the destination as "+he+". Some text would not fit.", nil,
			"Make the empty database there yourself:", "    CREATE DATABASE "+quoteIdent(db)+" ENCODING "+literal(we)+" TEMPLATE template0;")
	default:
		add(Look, "sort-order", "Sort order", "Text sorts by "+wc+" here and "+hc+" there.", nil, "Fine for most apps. To match, make the empty database there with LC_COLLATE "+literal(wc)+".")
	}
}

func quoteIdent(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }

func loginFindings(src, dst Facts, add adder) {
	r := src.names("role")
	if dst != nil {
		r = minus(r, dst, "role")
	}
	if len(r) > 0 {
		add(Stays, "logins", "Logins", few(r), r,
			"Save them, take out the lines for postgres, and run the file on the destination:", "    pg_dumpall --roles-only SOURCE > roles.sql", "It holds scrambled passwords, so keep it private and delete it after.")
	}
	g := src.one("grants").N
	o := src.names("owner")
	if g > 0 || len(o) > 0 {
		what := "Everything arrives owned by the login you move with."
		if g > 0 {
			what = "Access given on " + count(g, "item", "items") + ", and ownership."
		}
		add(Stays, "permissions", "Permissions", what, o, "Everything arrives owned by the login you move with. Give access back after the switch: pg_dump --schema-only on the source lists them, as GRANT and OWNER TO lines.")
	}
}

func roomFinding(src Facts, add adder) {
	rate := max(src.one("walnow").N, src.one("walusual").N)
	keep := src.one("keep").Name
	switch {
	case keep != "":
		add(Look, "room", "Room on the source", "Keeps "+keep+" of changes at most. If the link stalls longer, the copy starts over.", nil, "Raise max_slot_wal_keep_size for the move if you have the disk.")
	case rate >= 1<<20:
		where := "its disk"
		if d := src.one("dir").Name; d != "" {
			where = d
		}
		add(Look, "room", "Room on the source", "Writes about "+ui.Bytes(rate)+" of changes an hour, kept while the link is down.", nil, "Check there is a day's worth free: "+ui.Bytes(rate*24)+" on "+where+".")
	}
}
