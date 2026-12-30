package pgverify

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Status is the outcome of one check. Not checked is never the same as
// passed, and is always said.
type Status string

const (
	Pass       Status = "PASS"
	Warning    Status = "WARNING"
	Fail       Status = "FAIL"
	NotChecked Status = "NOT CHECKED"
)

// Check is one thing that was verified.
type Check struct {
	Name   string `json:"name"`
	Status Status `json:"status"`
	// Detail is one short line; Items is every name behind it.
	Detail string   `json:"detail"`
	Items  []string `json:"items,omitempty"`
	// Fix is a command, or one line saying what to do.
	Fix string `json:"fix,omitempty"`
	// Optional: the move can be called done while this one is not checked.
	Optional bool `json:"optional,omitempty"`
	// Follows: it failed only because of a table another check names, such
	// as the columns of a missing table. Screens leave it out.
	Follows bool `json:"follows,omitempty"`
}

// Verdict is the outcome of all of them together: failed when one failed,
// not checked when one that matters was not, otherwise the worst that is
// left. No checks at all is not checked.
func Verdict(cs []Check) Status {
	v := Pass
	if len(cs) == 0 {
		return NotChecked
	}
	rank := map[Status]int{Pass: 0, Warning: 1, NotChecked: 2, Fail: 3}
	for _, c := range cs {
		s := c.Status
		if _, known := rank[s]; !known {
			s = NotChecked
		}
		if s == NotChecked && c.Optional {
			s = Warning
		}
		if rank[s] > rank[v] {
			v = s
		}
	}
	return v
}

// Few names the first few and says how many more there are.
func Few(names []string) string {
	const show = 3
	if len(names) <= show+1 {
		return strings.Join(names, ", ")
	}
	return strings.Join(names[:show], ", ") + fmt.Sprintf(" and %d more", len(names)-show)
}

// Change is one difference between two readings of the same database.
type Change struct {
	Kind, Name, What string
	def              string
}

func (c Change) String() string { return c.Name + " " + c.What }

// Drift is what changed in one database's structure between two readings of
// it. The same server wrote both, so any difference is a real one.
func Drift(before, now *Inventory) []Change {
	var out []Change
	a, b := index(before), index(now)
	for _, o := range before.Objects {
		if d, ok := b[key(o)]; !ok {
			out = append(out, Change{o.Kind, o.Name, "removed", o.Def})
		} else if d != o.Def {
			out = append(out, Change{o.Kind, o.Name, "changed", o.Def})
		}
	}
	for _, o := range now.Objects {
		if _, ok := a[key(o)]; !ok {
			out = append(out, Change{o.Kind, o.Name, "added", o.Def})
		}
	}
	return tidy(out)
}

// partOf reports whether an object belongs to one of tables: its columns,
// rules, triggers, indexes and own sequences.
func partOf(o Object, tables []string) bool {
	return slices.ContainsFunc(tables, func(t string) bool {
		return o.Kind == "column" && strings.HasPrefix(o.Name, t+".") || strings.HasPrefix(o.Name, t+" ") ||
			o.Kind == "index" && (strings.Contains(o.Def, " ON "+t+" ") || strings.Contains(o.Def, " ON ONLY "+t+" ")) ||
			o.Kind == "sequence" && strings.Contains(o.Def, "owned by "+t+".")
	})
}

// tidy leaves out what follows from another line: the columns, rules and so
// on of a table that was itself added or removed.
func tidy(cs []Change) []Change {
	var whole []string
	for _, c := range cs {
		if c.Kind == "table" && c.What != "changed" {
			whole = append(whole, c.Name)
		}
	}
	var out []Change
	for _, c := range cs {
		if !partOf(Object{c.Kind, c.Name, c.def}, whole) {
			out = append(out, c)
		}
	}
	return out
}

// BreaksCopy reports whether a change to the source stops rows from being
// carried over: tables, columns and the types they use.
func BreaksCopy(cs []Change) []Change {
	var out []Change
	for _, c := range cs {
		if c.Kind == "table" || c.Kind == "column" || c.Kind == "type" {
			out = append(out, c)
		}
	}
	return out
}

func key(o Object) string { return o.Kind + "\x00" + o.Name }

func index(inv *Inventory) map[string]string {
	m := make(map[string]string, len(inv.Objects))
	for _, o := range inv.Objects {
		m[key(o)] = o.Def
	}
	return m
}

var (
	cast      = regexp.MustCompile(`::("[^"]+"|[a-z_][a-z0-9_.]*)( varying| precision| with time zone| without time zone)?(\([0-9, ]+\))?(\[\])*`)
	spaces    = regexp.MustCompile(`[\s()]+`)
	qualifier = regexp.MustCompile(`\b[A-Za-z_][A-Za-z0-9_]*\.`)
)

// loose is a definition without the parts PostgreSQL writes differently when
// it reads its own output back: repeated casts, brackets and spacing. Between
// two major versions it also leaves out which table a column is named after,
// which newer versions drop when there is only one.
func loose(def string, versions bool) string {
	def = cast.ReplaceAllString(def, "")
	if versions {
		def = qualifier.ReplaceAllString(def, "")
	}
	return strings.TrimSuffix(spaces.ReplaceAllString(def, ""), ";")
}

// same reports whether two definitions of one object, each written by its own
// server, mean the same.
func same(kind, a, b string, versions bool) bool {
	if a == b {
		return true
	}
	switch kind {
	case "sequence", "type", "extension":
		if !versions {
			return false
		}
	}
	return loose(a, versions) == loose(b, versions)
}

// Structure compares the two databases, one check for each kind of object.
func Structure(src, dst *Inventory) []Check {
	have := index(dst)
	want := index(src)
	versions := src.Major != dst.Major
	var gone []string // tables the destination lacks
	for _, o := range src.Objects {
		if _, ok := have[key(o)]; !ok && o.Kind == "table" {
			gone = append(gone, o.Name)
		}
	}
	var out []Check
	for _, k := range kinds {
		n := src.Count(k.kind)
		var missing, differ, extra []string
		own := 0 // missing for a reason of its own
		for _, o := range src.Objects {
			if o.Kind != k.kind {
				continue
			}
			d, ok := have[key(o)]
			switch {
			case !ok:
				missing = append(missing, o.Name)
				if !partOf(o, gone) {
					own++
				}
			case !same(k.kind, o.Def, d, versions):
				differ = append(differ, o.Name)
			}
		}
		for _, o := range dst.Objects {
			if _, ok := want[key(o)]; !ok && o.Kind == k.kind && !(k.kind == "schema" && o.Name == "public") {
				extra = append(extra, o.Name)
			}
		}
		if n == 0 && len(extra) == 0 {
			continue
		}
		c := Check{Name: title(k.many), Status: Pass, Detail: amount(n, k.one, k.many) + " on both sides"}
		var parts []string
		if len(missing) > 0 {
			c.Status = Fail
			parts = append(parts, "missing: "+Few(missing))
		}
		if len(differ) > 0 {
			c.Status = Fail
			// Another version of an extension, or a view that two major versions
			// of PostgreSQL write in their own way, is worth a look, not a stop.
			if len(missing) == 0 && (k.kind == "extension" || versions && k.kind == "view") {
				c.Status = Warning
			}
			parts = append(parts, "different: "+Few(differ))
		}
		if len(extra) > 0 {
			if c.Status == Pass {
				c.Status = Warning
			}
			parts = append(parts, "only on the destination: "+Few(extra))
		}
		if len(parts) > 0 {
			c.Detail = strings.Join(parts, " · ")
			c.Items = slices.Concat(missing, differ, extra)
			c.Follows = own == 0 && len(missing) > 0 && len(differ)+len(extra) == 0
		}
		out = append(out, c)
	}
	return out
}

// Before is what is known when the cutover question is about to be asked.
type Before struct {
	// Start and Now are the source when the copy began and as it is now.
	Start, Now *Inventory
	// Loaded and Dest are the destination when its structure was made, nil
	// when that was not read, and as it is now.
	Loaded, Dest *Inventory
	// Database names the database, for commands.
	Database string
}

// Ready checks everything that can be checked while the source still takes
// writes. Anything failed or unknown here holds the cutover back.
func Ready(b Before) []Check {
	var out []Check
	if b.Start == nil || b.Now == nil || b.Dest == nil {
		return []Check{{Name: "Structure", Status: NotChecked, Detail: "one side could not be read"}}
	}
	structure := Structure(b.Now, b.Dest)

	c := Check{Name: "Source unchanged", Status: Pass, Detail: "same structure as when the copy began"}
	if ch := Drift(b.Start, b.Now); len(ch) > 0 {
		// The same change made on both sides on purpose is allowed, and said.
		c.Status, c.Detail, c.Items = Warning, "changed since the copy began: "+Few(texts(ch)), texts(ch)
		now, dest := index(b.Now), index(b.Dest)
		for _, x := range ch {
			k := key(Object{Kind: x.Kind, Name: x.Name})
			d, here := now[k]
			e, there := dest[k]
			if here != there || !same(x.Kind, d, e, b.Now.Major != b.Dest.Major) {
				c.Status, c.Fix = Fail, "Make the same change on the destination, or stop and start again."
				break
			}
		}
	}
	out = append(out, c)
	if b.Loaded != nil {
		if ch := Drift(b.Loaded, b.Dest); len(ch) > 0 {
			out = append(out, Check{Name: "Destination unchanged", Status: Warning, Detail: "changed by someone since the copy began: " + Few(texts(ch)), Items: texts(ch)})
		}
	}
	out = append(out, structure...)
	return append(out, append(carried(b), left(b)...)...)
}

// carried checks that every table on the source is one the destination is
// receiving.
func carried(b Before) []Check {
	receives := b.Dest.rest("receives")
	var not, slow []string
	for _, t := range b.Now.tables() {
		if t.Unlogged {
			continue
		}
		switch receives[t.Name] {
		case "r", "s":
		case "":
			not = append(not, t.Name)
		default:
			slow = append(slow, t.Name)
		}
	}
	switch {
	case len(not) > 0:
		return []Check{{Name: "Every table copied", Status: Fail, Detail: "not being copied: " + Few(not), Items: not,
			Fix: "Made after the copy began. Stop and start again."}}
	case len(slow) > 0:
		return []Check{{Name: "Every table copied", Status: Fail, Detail: "still copying: " + Few(slow), Items: slow, Fix: "Wait, then check again."}}
	}
	return []Check{{Name: "Every table copied", Status: Pass, Detail: amount(len(receives), "table", "tables") + " received"}}
}

// left checks what this kind of copy does not bring by itself.
func left(b Before) []Check {
	var out []Check
	if n, _ := strconv.Atoi(b.Now.rest("files")["files"]); n > 0 {
		c := Check{Name: "Stored files", Status: Pass, Detail: amount(n, "file", "files") + " on both sides"}
		if m, _ := strconv.Atoi(b.Dest.rest("files")["files"]); m != n {
			c.Status = Fail
			c.Detail = fmt.Sprintf("%s in the source, %d in the destination", amount(n, "file", "files"), m)
			c.Fix = "Copy them: pg_dump -a -b -T '*.*' SOURCE | psql DESTINATION"
		}
		out = append(out, c)
	}
	filled := b.Dest.rest("saved")
	var empty []string
	for _, o := range b.Now.Rest["saved"] {
		if o.Def == "true" && filled[o.Name] != "true" {
			empty = append(empty, o.Name)
		}
	}
	if len(empty) > 0 {
		out = append(out, Check{Name: "Saved views", Status: Warning, Detail: "empty on the destination: " + Few(empty), Items: empty,
			Fix: "REFRESH MATERIALIZED VIEW " + empty[0] + ";"})
	}
	var un []string
	for _, t := range b.Now.tables() {
		if t.Unlogged && t.Bytes > 0 {
			un = append(un, t.Name)
		}
	}
	if len(un) > 0 {
		out = append(out, Check{Name: "Unlogged tables", Status: Warning, Detail: "arrive empty: " + Few(un), Items: un})
	}
	return append(out, logins(b)...)
}

// logins checks that whoever uses the source can use the destination.
// Passwords and grants are not copied.
func logins(b Before) []Check {
	exists, may, did := b.Dest.rest("login"), b.Dest.rest("may"), b.Now.rest("may")
	var gone, shut []string
	for _, o := range b.Now.Rest["uses"] {
		_, here := exists[o.Name]
		_, can := may[o.Name]
		_, could := did[o.Name]
		switch {
		case !here:
			gone = append(gone, o.Name)
		case could && !can:
			shut = append(shut, o.Name)
		}
	}
	if len(gone)+len(shut) == 0 {
		return nil
	}
	c := Check{Name: "Logins", Status: Warning, Items: append(slices.Clone(gone), shut...)}
	var parts []string
	if len(gone) > 0 {
		parts = append(parts, "not on the destination: "+Few(gone))
		c.Fix = "CREATE ROLE " + ident(gone[0]) + " LOGIN; and give it the same access"
	}
	if len(shut) > 0 {
		parts = append(parts, "no access there yet: "+Few(shut))
		if c.Fix == "" {
			c.Fix = "GRANT it the same access as on the source"
		}
	}
	c.Detail = strings.Join(parts, " · ")
	return []Check{c}
}

func texts(cs []Change) []string {
	out := make([]string, len(cs))
	for i, c := range cs {
		out[i] = c.String()
	}
	return out
}

var plainIdent = regexp.MustCompile(`^[a-z_][a-z0-9_]*$`)

// Holds is the checks that hold a cutover back: failed, or not checked where
// it matters.
func Holds(cs []Check) []Check {
	var out []Check
	for _, c := range cs {
		if c.Status == Fail || c.Status == NotChecked && !c.Optional {
			out = append(out, c)
		}
	}
	return out
}

func ident(s string) string {
	if plainIdent.MatchString(s) {
		return s
	}
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

func amount(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return strconv.Itoa(n) + " " + many
}

func title(s string) string { return strings.ToUpper(s[:1]) + s[1:] }
