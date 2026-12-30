package pgverify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
)

// table is one table as the row check sees it.
type table struct {
	Name     string `json:"-"`
	Bytes    int64  `json:"bytes"`
	Unlogged bool   `json:"unlogged"`
	Key      string `json:"key"`
	Float    bool   `json:"float"`
	Cols     string `json:"cols"`
}

func (inv *Inventory) tables() []table {
	var out []table
	for _, o := range inv.Rest["rows"] {
		t := table{Name: o.Name}
		if json.Unmarshal([]byte(o.Def), &t) == nil {
			out = append(out, t)
		}
	}
	return out
}

// How is how one table's rows are compared.
type How string

const (
	Every   How = "every row"
	Sampled How = "first and last rows"
	Counted How = "number of rows"
)

// CountedTables names the check for tables whose rows were only counted. It
// is known, and shown, before the cutover, so it does not stop one; the move
// is then never called fully checked.
const CountedTables = "Counted tables"

// SampleRows is how many rows are read from each end of a table that is too
// large to read whole while writes are paused.
const SampleRows = 10000

// Limit is how much is read whole while writes are paused, smallest tables
// first. What is over it is sampled by key.
const Limit = int64(4) << 30

// RowPlan is how the rows of one database will be compared, decided and
// shown before the cutover.
type RowPlan struct {
	Tables []PlannedTable
	// Bytes is how much is read whole, on each side.
	Bytes int64
}

// PlannedTable is one table and how it is compared. Why says why it is not
// every row.
type PlannedTable struct {
	Name, Key string
	How       How
	Why       string
	// Cols, when set, is read instead of the whole row.
	Cols string
}

// PlanRows decides how each table is compared. limit is how many bytes to
// read whole; 0 is Limit.
func PlanRows(src, dst *Inventory, limit int64) RowPlan {
	if limit == 0 {
		limit = Limit
	}
	// Before 12, PostgreSQL wrote floating-point numbers another way, so
	// their text cannot be compared with a newer server's; their bytes can.
	floats := (src.Major < 12) == (dst.Major < 12)
	ts := src.tables()
	slices.SortFunc(ts, func(a, b table) int {
		if a.Bytes != b.Bytes {
			if a.Bytes < b.Bytes {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Name, b.Name)
	})
	var p RowPlan
	for _, t := range ts {
		if t.Unlogged {
			continue
		}
		pt := PlannedTable{Name: t.Name, How: Every}
		if t.Float && !floats {
			pt.Cols = t.Cols
		}
		switch {
		case t.Float && !floats && t.Cols == "":
			pt.How, pt.Why = Counted, "its decimals read differently on the two versions"
		case p.Bytes+t.Bytes <= limit:
			p.Bytes += t.Bytes
		case t.Key != "":
			pt.How, pt.Key, pt.Why = Sampled, t.Key, "too large to read whole while writes are paused"
		default:
			pt.How, pt.Why = Counted, "too large to read whole, and has no key to sample by"
		}
		p.Tables = append(p.Tables, pt)
	}
	return p
}

// By is how many tables are compared a given way, and which.
func (p RowPlan) By(h How) []string {
	var out []string
	for _, t := range p.Tables {
		if t.How == h {
			out = append(out, t.Name)
		}
	}
	return out
}

// Unlogged names the tables that hold rows the copy does not carry.
func (inv *Inventory) Unlogged() []string {
	var out []string
	for _, t := range inv.tables() {
		if t.Unlogged {
			out = append(out, t.Name)
		}
	}
	return out
}

// Empty names the saved views that hold rows on the source and none on dst.
func Empty(src, dst *Inventory) []string {
	filled := dst.rest("saved")
	var out []string
	for _, o := range src.Rest["saved"] {
		if f, ok := filled[o.Name]; o.Def == "true" && ok && f != "true" {
			out = append(out, o.Name)
		}
	}
	slices.Sort(out)
	return out
}

// digest adds up a 64-bit piece of every row's MD5, so rows can come in any
// order and a row that is there twice counts twice.
const digest = `count(*) || ' ' || coalesce(sum(('x' || substr(md5(r), 1, 16))::bit(64)::bigint), 0)`

func (t PlannedTable) sql() string {
	what := "komolos_row"
	if t.Cols != "" {
		what = "ROW(" + t.Cols + ")"
	}
	whole := "SELECT " + what + "::text AS r FROM ONLY " + t.Name + " komolos_row"
	var from string
	switch t.How {
	case Every:
		from = "(" + whole + ") x"
	case Sampled:
		var desc []string
		for _, k := range strings.Split(t.Key, ",") {
			desc = append(desc, k+" DESC")
		}
		from = fmt.Sprintf("((%s ORDER BY %s LIMIT %d) UNION ALL (%s ORDER BY %s LIMIT %d)) x", whole, t.Key, SampleRows, whole, strings.Join(desc, ", "), SampleRows)
	default:
		return "SELECT json_build_object('k', 'rows', 'n', " + literal(t.Name) + ", 'd', count(*)::text) FROM ONLY " + t.Name + ";\n"
	}
	return "SELECT json_build_object('k', 'rows', 'n', " + literal(t.Name) + ", 'd', " + digest + ") FROM " + from + ";\n"
}

// rowsSQL reads each table, then every sequence and stored file.
func rowsSQL(p RowPlan) string {
	var b strings.Builder
	b.WriteString("BEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY;\n")
	for _, t := range p.Tables {
		b.WriteString(t.sql())
	}
	b.WriteString(row("sequence", `SELECT quote_ident(schemaname) || '.' || quote_ident(sequencename), coalesce(last_value::text, 'unused') FROM pg_sequences`))
	// Only a superuser may read stored files.
	b.WriteString("SELECT has_table_privilege('pg_largeobject', 'SELECT') AS lo \\gset\n\\if :lo\n")
	b.WriteString(row("file", `SELECT 'files', count(*) || ' ' || coalesce(sum(('x' || substr(md5(loid || ' ' || pageno || ' ' || encode(data, 'hex')), 1, 16))::bit(64)::bigint), 0) FROM pg_largeobject`))
	b.WriteString("\\endif\n")
	b.WriteString("COMMIT;\n")
	return b.String()
}

// TableRows is what was found in one table.
type TableRows struct {
	Table string `json:"table"`
	How   How    `json:"compared"`
	// Source and Dest are the rows read on each side.
	Source string `json:"source_rows"`
	Dest   string `json:"destination_rows"`
	Same   bool   `json:"same"`
}

// Rows compares the content of both databases as planned. The source must
// take no writes, and nobody may use the destination yet: that is what makes
// a difference a real one. progress is told how many tables are done.
func Rows(ctx context.Context, src, dst Reader, p RowPlan, progress func(done, total int)) ([]TableRows, []Check, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	script := rowsSQL(p)
	var mu sync.Mutex
	done := [2]int{}
	read := func(side int, r Reader) (map[string]string, error) {
		m := map[string]string{}
		var bad error
		err := r.Read(ctx, script, func(l string) {
			var o Object
			if err := json.Unmarshal([]byte(l), &o); err != nil {
				bad = fmt.Errorf("the server's answer could not be read: %w", err)
				return
			}
			m[o.Kind+" "+o.Name] = o.Def
			if o.Kind == "rows" && progress != nil {
				mu.Lock()
				done[side]++
				progress(min(done[0], done[1]), len(p.Tables))
				mu.Unlock()
			}
		})
		if err = errors.Join(err, bad); err != nil {
			cancel()
		}
		return m, err
	}
	var a, b map[string]string
	var errA, errB error
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); b, errB = read(1, dst) }()
	a, errA = read(0, src)
	wg.Wait()
	if errA != nil || errB != nil {
		err, side := errA, "source"
		if errA == nil || errors.Is(errA, context.Canceled) && errB != nil {
			err, side = errB, "destination"
		}
		return nil, []Check{{Name: "Rows", Status: NotChecked, Detail: "the " + side + " could not be read: " + err.Error()}}, err
	}
	return judge(p, a, b)
}

func judge(p RowPlan, a, b map[string]string) ([]TableRows, []Check, error) {
	var tables []TableRows
	var bad, unread []string
	for _, t := range p.Tables {
		x, okA := a["rows "+t.Name]
		y, okB := b["rows "+t.Name]
		n, _, _ := strings.Cut(x, " ")
		m, _, _ := strings.Cut(y, " ")
		r := TableRows{Table: t.Name, How: t.How, Source: n, Dest: m, Same: okA && okB && x == y}
		tables = append(tables, r)
		switch {
		case !okA || !okB:
			unread = append(unread, t.Name)
		case r.Same:
		case n != m:
			bad = append(bad, fmt.Sprintf("%s (%s and %s rows)", t.Name, n, m))
		default:
			bad = append(bad, t.Name+" (same number of rows, different content)")
		}
	}
	var out []Check
	c := Check{Name: "Rows", Status: Pass, Detail: "every row of " + amount(len(p.By(Every)), "table", "tables") + " is the same"}
	switch {
	case len(bad) > 0:
		c.Status, c.Detail, c.Items = Fail, "different: "+Few(bad), bad
	case len(unread) > 0:
		c.Status, c.Detail, c.Items = NotChecked, "not read: "+Few(unread), unread
	case len(p.Tables) == 0:
		c.Detail = "no tables"
	case len(p.By(Every)) == 0:
		c.Detail = "no table was read whole"
	}
	out = append(out, c)
	if s := p.By(Sampled); len(s) > 0 && len(bad) == 0 {
		out = append(out, Check{Name: "Large tables", Status: Warning, Items: s,
			Detail: fmt.Sprintf("only the first and last %d rows compared: %s", SampleRows, Few(s))})
	}
	if s := p.By(Counted); len(s) > 0 && len(bad) == 0 {
		out = append(out, Check{Name: CountedTables, Status: NotChecked, Items: s, Detail: "rows counted, content not compared: " + Few(s)})
	}

	var seq []string
	n := 0
	for k, v := range a {
		name, ok := strings.CutPrefix(k, "sequence ")
		if !ok {
			continue
		}
		n++
		if w, ok := b[k]; !ok || w != v {
			seq = append(seq, name)
		}
	}
	slices.Sort(seq)
	if n > 0 {
		c := Check{Name: "Sequence values", Status: Pass, Detail: amount(n, "sequence continues", "sequences continue") + " where the source stopped"}
		if len(seq) > 0 {
			c.Status, c.Detail, c.Items = Fail, "different: "+Few(seq), seq
		}
		out = append(out, c)
	}
	if f := a["file files"]; f != "" && !strings.HasPrefix(f, "0 ") {
		c := Check{Name: "Stored files", Status: Pass, Detail: "the same on both sides"}
		if g, ok := b["file files"]; !ok {
			c.Status, c.Detail = NotChecked, "this login may not read them on the destination"
		} else if g != f {
			c.Status, c.Detail = Fail, "different on the destination"
		}
		out = append(out, c)
	}
	return tables, out, nil
}

func literal(s string) string {
	q := strings.ReplaceAll(s, "'", "''")
	if strings.Contains(s, `\`) {
		return "E'" + strings.ReplaceAll(q, `\`, `\\`) + "'"
	}
	return "'" + q + "'"
}
