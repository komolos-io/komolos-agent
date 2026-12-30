package pgverify

import (
	"strings"
	"testing"
)

func inv(major int, objects ...Object) *Inventory {
	return &Inventory{Major: major, Objects: objects, Rest: map[string][]Object{}}
}

// PostgreSQL writes some definitions differently after they were dumped and
// loaded once. That is the same rule; another value or column is not.
func TestLoose(t *testing.T) {
	a := `CHECK (((status)::text = ANY ((ARRAY['new'::character varying, 'old'::character varying])::text[])))`
	b := `CHECK (((status)::text = ANY (ARRAY[('new'::character varying)::text, ('old'::character varying)::text])))`
	if loose(a, false) != loose(b, false) {
		t.Errorf("%s\n%s", loose(a, false), loose(b, false))
	}
	if loose(a, false) == loose(strings.Replace(b, "old", "gone", 1), false) {
		t.Error("another value reads as the same rule")
	}
	v15 := " SELECT customers.id,\n    customers.name\n   FROM public.customers;"
	v16 := " SELECT id,\n    name\n   FROM public.customers;"
	if loose(v15, true) != loose(v16, true) {
		t.Errorf("%s\n%s", loose(v15, true), loose(v16, true))
	}
	if loose(v15, false) == loose(v16, false) {
		t.Error("between two servers of one version, that is a difference")
	}
}

func TestStructureStatuses(t *testing.T) {
	src := inv(16, Object{"table", "public.a", "table"}, Object{"extension", "citext", "1.5"}, Object{"view", "public.v", "SELECT 1"})
	for _, x := range []struct {
		dst          *Inventory
		check        string
		status       Status
		verdict      Status
		detail, says string
	}{
		{dst: inv(16, src.Objects...), check: "Tables", status: Pass, verdict: Pass, says: "1 table on both sides"},
		{dst: inv(16, src.Objects[1:]...), check: "Tables", status: Fail, verdict: Fail, says: "missing: public.a"},
		{dst: inv(17, src.Objects[0], Object{"extension", "citext", "1.6"}, src.Objects[2]), check: "Extensions", status: Warning, verdict: Warning, says: "different: citext"},
		{dst: inv(16, src.Objects[0], src.Objects[2]), check: "Extensions", status: Fail, verdict: Fail, says: "missing: citext"},
		{dst: inv(17, src.Objects[0], src.Objects[1], Object{"view", "public.v", "SELECT 2"}), check: "Views", status: Warning, verdict: Warning, says: "different: public.v"},
		{dst: inv(16, src.Objects[0], src.Objects[1], Object{"view", "public.v", "SELECT 2"}), check: "Views", status: Fail, verdict: Fail, says: "different: public.v"},
		{dst: inv(16, append([]Object{{"table", "public.b", "table"}, {"schema", "public", ""}}, src.Objects...)...), check: "Tables", status: Warning, verdict: Warning, says: "only on the destination: public.b"},
	} {
		cs := Structure(src, x.dst)
		found := false
		for _, c := range cs {
			if c.Name == x.check {
				found = true
				if c.Status != x.status || !strings.Contains(c.Detail, x.says) {
					t.Errorf("%s: %s %q, want %s %q", x.check, c.Status, c.Detail, x.status, x.says)
				}
			}
		}
		if v := Verdict(cs); !found || v != x.verdict {
			t.Errorf("%s %q: verdict %s, want %s", x.check, x.says, v, x.verdict)
		}
	}
}

// Unknown never counts as passed.
func TestVerdict(t *testing.T) {
	pass, warn, fail := Check{Status: Pass}, Check{Status: Warning}, Check{Status: Fail}
	not, opt := Check{Status: NotChecked}, Check{Status: NotChecked, Optional: true}
	for _, x := range []struct {
		cs   []Check
		want Status
	}{
		{nil, NotChecked}, {[]Check{pass}, Pass}, {[]Check{pass, warn}, Warning}, {[]Check{warn, not}, NotChecked},
		{[]Check{pass, opt}, Warning}, {[]Check{not, fail, pass}, Fail}, {[]Check{pass, {}}, NotChecked}, {[]Check{pass, {Status: "ok"}}, NotChecked},
	} {
		if got := Verdict(x.cs); got != x.want {
			t.Errorf("%v: %s, want %s", x.cs, got, x.want)
		}
	}
	if cs := Ready(Before{}); Verdict(cs) != NotChecked {
		t.Errorf("two sides nobody read: %+v", cs)
	}
}

func TestPlanRows(t *testing.T) {
	src := inv(16)
	src.Rest["rows"] = []Object{
		{"rows", "public.big", `{"bytes": 900, "key": "id"}`},
		{"rows", "public.small", `{"bytes": 10, "key": null}`},
		{"rows", "public.log", `{"bytes": 800, "key": null}`},
		{"rows", "public.cache", `{"bytes": 5, "unlogged": true}`},
		{"rows", "public.place", `{"bytes": 20, "float": true, "key": "id"}`},
	}
	p := PlanRows(src, inv(17), 100)
	if e, s, c := p.By(Every), p.By(Sampled), p.By(Counted); strings.Join(e, " ") != "public.small public.place" || strings.Join(s, " ") != "public.big" || strings.Join(c, " ") != "public.log" || p.Bytes != 30 {
		t.Errorf("every %v, sampled %v, counted %v, %d bytes", e, s, c, p.Bytes)
	}
	src.Major = 11
	if c := PlanRows(src, inv(16), 0).By(Counted); strings.Join(c, " ") != "public.place" {
		t.Errorf("from 11, counted %v", c)
	}
	src.Rest["rows"] = []Object{{"rows", "public.place", `{"bytes": 20, "float": true, "key": "id", "cols": "id, float8send(lat::float8)"}`}}
	if p := PlanRows(src, inv(16), 0); len(p.By(Every)) != 1 || !strings.Contains(p.Tables[0].sql(), "ROW(id, float8send(lat::float8))::text") {
		t.Errorf("from 11, decimals not read in binary: %+v", p.Tables)
	}
}

// A side that stops part way is not a pass.
func TestJudgeUnread(t *testing.T) {
	p := RowPlan{Tables: []PlannedTable{{Name: "public.a", How: Every}, {Name: "public.b", How: Every}}}
	_, cs, _ := judge(p, map[string]string{"rows public.a": "1 5", "rows public.b": "1 5"}, map[string]string{"rows public.a": "1 5"})
	if Verdict(cs) != NotChecked {
		t.Errorf("%+v", cs)
	}
}

func TestDriftTidies(t *testing.T) {
	a := inv(16, Object{"table", "public.a", "table"})
	b := inv(16, append(a.Objects, Object{"table", `public."My T"`, "table"}, Object{"column", `public."My T".id`, "1 integer"}, Object{"rule", `public."My T" pk`, "PRIMARY KEY (id)"}, Object{"column", "public.a.x", "2 text"})...)
	if d := texts(Drift(a, b)); strings.Join(d, "; ") != `public."My T" added; public.a.x added` {
		t.Errorf("%q", d)
	}
	if n := len(BreaksCopy(Drift(b, a))); n != 2 {
		t.Errorf("%d changes break the copy, want 2", n)
	}
	if a.Fingerprint() == b.Fingerprint() {
		t.Error("two structures, one fingerprint")
	}
}
