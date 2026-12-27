package precheck

import (
	"strings"
	"testing"
	"time"
)

// clean is a source with nothing to say about it.
func clean() Facts {
	return Facts{
		"server":   {{Name: "16.4", More: "160004", N: 5e9}},
		"database": {{Name: "shop", More: "UTF8 en_US.UTF-8"}},
		"wal":      {{Name: "logical"}},
		"slots":    {{Name: "10", More: "max_replication_slots", N: 9}, {Name: "10", More: "max_wal_senders", N: 9}},
		"user":     {{Name: "postgres", More: "super"}},
		"tables":   {{Name: "tables", N: 42}},
	}
}

func dest() Facts {
	return Facts{
		"server":    {{Name: "17.2", More: "170002"}},
		"subscribe": {{Name: "postgres"}},
		"available": {{Name: "pg_trgm"}},
		"role":      {{Name: "postgres"}, {Name: "app"}},
		"database":  {{Name: "template1", More: "UTF8 en_US.UTF-8"}},
	}
}

func TestCleanDatabaseIsReady(t *testing.T) {
	for _, d := range []Facts{nil, dest()} {
		if f := Findings(clean(), d, 0); len(f) != 0 {
			t.Errorf("%+v", f)
		}
	}
	if v := (&Report{}).Verdict(); v != "Ready to move." {
		t.Error(v)
	}
}

func TestFindings(t *testing.T) {
	cases := []struct {
		name   string
		change func(src, dst Facts)
		tables int64
		id     string
		level  Level
		what   string
		alone  bool // no destination given
	}{
		{"old", func(s, _ Facts) { s["server"][0] = Item{Name: "9.6.24", More: "90624"} }, 0, "version", Stop, "9.6.24", true},
		{"standby", func(s, _ Facts) { s["standby"] = []Item{{Name: "standby"}} }, 0, "standby", Stop, "only reads", true},
		{"wal_level", func(s, _ Facts) { s["wal"][0].Name = "replica" }, 0, "change-log", Stop, "replica", true},
		{"slots", func(s, _ Facts) { s["slots"][0].N = 0 }, 0, "slots", Stop, "max_replication_slots", true},
		{"login", func(s, _ Facts) { s["user"][0] = Item{Name: "app"} }, 0, "rights", Stop, "app is not a superuser", true},
		{"managed", func(s, _ Facts) { s["user"][0].More = ""; s["managed"] = []Item{{Name: "rds_superuser"}} }, 0, "managed", Look, "trial move", true},
		{"no key, written", func(s, _ Facts) { s["nokey"] = []Item{{Name: "public.log", N: 3}} }, 0, "no-key", Stop, "public.log", true},
		{"no key, never written", func(s, _ Facts) { s["nokey"] = []Item{{Name: "public.log"}} }, 0, "no-key", Look, "public.log", true},
		{"row security", func(s, _ Facts) { s["rls"] = []Item{{Name: "public.a"}} }, 0, "row-security", Stop, "public.a", true},
		{"cron here", func(s, _ Facts) {
			s["rls"] = []Item{{Name: "cron.job", More: "pg_cron"}}
			s["cron"] = []Item{{Name: "shop"}}
		}, 0, "jobs", Stop, "pg_cron", true},
		{"cron elsewhere", func(s, _ Facts) { s["cron"] = []Item{{Name: "postgres"}} }, 0, "jobs", Stays, "postgres database", true},
		{"extension unknown", func(s, _ Facts) { s["extension"] = []Item{{Name: "postgis"}} }, 0, "extensions", Look, "postgis", true},
		{"extension missing", func(s, _ Facts) { s["extension"] = []Item{{Name: "postgis"}, {Name: "pg_trgm"}} }, 0, "extensions", Stop, "postgis: not installed", false},
		{"extension rows", func(s, _ Facts) { s["exttable"] = []Item{{Name: "public.spatial_ref_sys", More: "postgis", N: 8500}} }, 0, "extension-rows", During, "spatial_ref_sys", true},
		{"tablespace", func(s, _ Facts) { s["tablespace"] = []Item{{Name: "fast"}} }, 0, "tablespace", Stop, "fast", false},
		{"needed login", func(s, _ Facts) { s["needrole"] = []Item{{Name: "app"}, {Name: "tenant"}} }, 0, "needed-logins", Stop, "tenant:", false},
		{"open", func(s, _ Facts) { s["open"] = []Item{{Name: "123", More: "app", N: 600}} }, 0, "open-work", Stop, "10m 0s", true},
		{"logins", func(s, _ Facts) { s["role"] = []Item{{Name: "app"}, {Name: "reporting"}} }, 0, "logins", Stays, "reporting", false},
		{"owners", func(s, _ Facts) { s["owner"] = []Item{{Name: "app", N: 4}} }, 0, "permissions", Stays, "owned by", true},
		{"large objects", func(s, _ Facts) { s["lob"] = []Item{{N: 12}} }, 0, "large-objects", Stays, "12 files", true},
		{"matviews", func(s, _ Facts) { s["matview"] = []Item{{Name: "public.m"}} }, 0, "matviews", Stays, "public.m", true},
		{"unlogged", func(s, _ Facts) { s["unlogged"] = []Item{{Name: "public.u"}} }, 0, "unlogged", Stays, "public.u", true},
		{"settings", func(s, _ Facts) { s["setting"] = []Item{{Name: "statement_timeout", More: "app"}} }, 0, "settings", Stays, "statement_timeout (app)", true},
		{"readers", func(s, _ Facts) { s["reader"] = []Item{{Name: "debezium"}} }, 0, "readers", Look, "debezium", true},
		{"triggers", func(s, _ Facts) { s["trigger"] = []Item{{Name: "t", More: "public.a"}} }, 0, "triggers", During, "t on public.a", true},
		{"room", func(s, _ Facts) { s["walnow"] = []Item{{N: 2e9}} }, 0, "room", Look, "2.0 GB", true},
		{"older destination", func(_, d Facts) { d["server"][0] = Item{Name: "15.1", More: "150001"} }, 0, "destination-version", Stop, "15.1", false},
		{"destination login", func(_, d Facts) { delete(d, "subscribe") }, 0, "destination-rights", Stop, "live copy", false},
		{"not empty", func(_, _ Facts) {}, 3, "destination-tables", Stop, "3 tables", false},
		{"encoding", func(_, d Facts) { d["database"][0].More = "SQL_ASCII C" }, 0, "encoding", Stop, "SQL_ASCII", false},
		{"sort order", func(_, d Facts) { d["database"][0].More = "UTF8 C" }, 0, "sort-order", Look, "sorts by", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s, d := clean(), dest()
			c.change(s, d)
			if c.alone {
				d = nil
			}
			f := Findings(s, d, c.tables)
			if len(f) != 1 {
				t.Fatalf("want one finding, got %+v", f)
			}
			if f[0].ID != c.id || f[0].Level != c.level || !strings.Contains(f[0].What, c.what) || len(f[0].Fix) == 0 {
				t.Errorf("%+v", f[0])
			}
			if len([]rune(f[0].Title)) > 18 {
				t.Errorf("title %q does not fit its column", f[0].Title)
			}
		})
	}
}

func TestFindingsInOrder(t *testing.T) {
	s := clean()
	s["reader"], s["lob"], s["rls"] = []Item{{Name: "x"}}, []Item{{N: 1}}, []Item{{Name: "public.a"}}
	s["trigger"] = []Item{{Name: "t", More: "public.a"}}
	var got []string
	for _, f := range Findings(s, nil, 0) {
		got = append(got, string(f.Level))
	}
	if strings.Join(got, " ") != "fix-first during-the-copy bring-yourself worth-knowing" {
		t.Error(got)
	}
}

// The check may only read, and never selects a value that can be a secret.
func TestSQLOnlyReads(t *testing.T) {
	for name, q := range map[string]string{"source": SourceSQL(), "destination": DestSQL("shop"), "tables": DestTablesSQL()} {
		if !strings.HasPrefix(q, "SET SESSION CHARACTERISTICS AS TRANSACTION READ ONLY;") {
			t.Errorf("%s: the session is not read-only", name)
		}
		for _, bad := range []string{"INSERT ", "UPDATE ", "DELETE ", "CREATE ", "ALTER ", "DROP ", "command", "umoptions", "srvoptions", "subconninfo", "rolpassword", "pg_authid", "query"} {
			if strings.Contains(q, bad) {
				t.Errorf("%s: holds %q", name, bad)
			}
		}
	}
	if q := DestSQL(`a'b\`); !strings.Contains(q, `E'a''b\\'`) {
		t.Error("the database name is not quoted")
	}
}

func TestMarkdown(t *testing.T) {
	r := &Report{Source: "db1:5432/shop", Version: "16.4", Tables: 42, Bytes: 5e9, CheckedFrom: "this machine", CheckedAt: time.Now(),
		Findings: []Finding{{Level: Stop, Title: "T", What: "W", Fix: []string{"Do:", "    ALTER X;", "then rest"}, Items: []string{"a", "b", "c", "d", "e"}}}}
	m := r.Markdown()
	for _, want := range []string{"Not ready yet: 1 thing", "```\nALTER X;\n```\n\nthen rest", "All 5:", "- `e`", "Not compared"} {
		if !strings.Contains(m, want) {
			t.Errorf("missing %q in\n%s", want, m)
		}
	}
	if strings.Count(m, "```")%2 != 0 {
		t.Error("a code block is left open")
	}
}

func TestParse(t *testing.T) {
	f, err := Parse("SET\n{\"k\":\"role\",\"n\":\"a\\tb\",\"m\":null,\"c\":0}\r\n")
	if err != nil || f.one("role").Name != "a\tb" {
		t.Errorf("%+v %v", f, err)
	}
	for _, bad := range []string{"", "ok", "{bad"} {
		if _, err := Parse(bad); err == nil {
			t.Errorf("%q should fail", bad)
		}
	}
}
