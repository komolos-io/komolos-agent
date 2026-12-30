// Package pgverify checks a PostgreSQL move independently of the copy that
// made it. It reads both databases itself, compares what is in them, and
// says for each thing whether it passed, needs a look, failed or was not
// checked. A move may only be called done when nothing failed and nothing
// that matters was left unchecked.
//
// It has three parts:
//
//   - Inventory: every table, column, rule, index, view, routine, trigger,
//     sequence, extension and type in a database, with its definition, and
//     one fingerprint over all of it. Taken on the source before the copy,
//     again while it copies and again before cutover, so a change to the
//     source's structure cannot slip through.
//   - Compare: the source's inventory against the destination's.
//   - Rows: every row of every table, hashed on both sides, while the
//     source takes no writes and before the destination is opened.
//
// Everything here only reads.
package pgverify

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sort"
	"strings"

	"github.com/komolos-io/komolos-agent/internal/dbcheck"
)

// Reader runs a read-only psql script against one database and hands each
// line of its answer to line.
type Reader interface {
	Read(ctx context.Context, script string, line func(string)) error
}

// Server reads a database over the network with this machine's psql, the way
// the copy connects: the password through the environment, never on a command
// line and never in an error.
type Server struct {
	Target   dbcheck.Target
	Database string
	// Bin finds psql (default exec.LookPath). Tests replace it.
	Bin func(string) (string, error)
}

// Read runs script in a session that cannot write.
func (s Server) Read(ctx context.Context, script string, line func(string)) error {
	look := s.Bin
	if look == nil {
		look = exec.LookPath
	}
	path, err := look("psql")
	if err != nil {
		return errors.New("psql is not installed on this machine; install the PostgreSQL client tools")
	}
	uri, env := s.Target.ClientConn(s.Database)
	cmd := exec.CommandContext(ctx, path, "-X", "-q", "-w", "-At", "-v", "ON_ERROR_STOP=1", "-d", uri)
	cmd.Env = append(append(os.Environ(), env...), "PGOPTIONS=-c default_transaction_read_only=on")
	cmd.Stdin = strings.NewReader(session + script)
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return err
	}
	r := bufio.NewReaderSize(out, 1<<16)
	for {
		l, err := r.ReadString('\n')
		if l = strings.TrimRight(l, "\r\n"); l != "" {
			line(l)
		}
		if err != nil {
			if err != io.EOF {
				_ = cmd.Process.Kill()
			}
			break
		}
	}
	if err := cmd.Wait(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		msg, _, _ := strings.Cut(strings.TrimSpace(stderr.String()), "\n")
		if msg == "" {
			msg = err.Error()
		}
		if sec := s.Target.Secret(); sec != "" {
			msg = strings.ReplaceAll(msg, sec, "•••")
		}
		return errors.New(msg)
	}
	return nil
}

// session fixes everything that changes how a value or a definition is
// written, so the same content reads the same on two servers. With only
// pg_catalog on the search path, every other name comes out in full.
const session = `SET default_transaction_read_only = on; SET lock_timeout = '5s'; SET statement_timeout = 0;
SET search_path = pg_catalog; SET client_encoding = 'UTF8'; SET timezone = 'UTC'; SET datestyle = 'ISO, MDY';
SET intervalstyle = 'postgres'; SET extra_float_digits = 3; SET bytea_output = 'hex'; SET lc_monetary = 'C'; SET xmlbinary = 'base64';
SET quote_all_identifiers = off;
`

// Object is one thing in a database: its kind, its full name and how it is
// defined.
type Object struct {
	Kind string `json:"k"`
	Name string `json:"n"`
	Def  string `json:"d"`
}

// Inventory is everything in one database that a move has to bring.
type Inventory struct {
	Major   int
	Objects []Object
	// Rest is what is read beside the structure: roles in use, rows the copy
	// does not carry, and what each table offers for the row check.
	Rest map[string][]Object
}

// Kinds of objects compared, in the order they are shown.
var kinds = []struct{ kind, one, many string }{
	{"schema", "schema", "schemas"},
	{"table", "table", "tables"},
	{"column", "column", "columns"},
	{"rule", "constraint", "constraints"},
	{"index", "index", "indexes"},
	{"view", "view", "views"},
	{"routine", "routine", "routines"},
	{"trigger", "trigger", "triggers"},
	{"sequence", "sequence", "sequences"},
	{"extension", "extension", "extensions"},
	{"type", "type", "types"},
	{"policy", "access rule", "access rules"},
	{"other", "other object", "other objects"},
}

func isStructure(kind string) bool {
	for _, k := range kinds {
		if k.kind == kind {
			return true
		}
	}
	return false
}

func row(kind, q string) string {
	return "SELECT json_build_object('k', '" + kind + "', 'n', n, 'd', d) FROM (" + q + ") q(n, d);\n"
}

const (
	user    = `s.nspname NOT IN ('pg_catalog', 'information_schema') AND s.nspname NOT LIKE 'pg\_toast%' AND s.nspname NOT LIKE 'pg\_temp%'`
	relName = `quote_ident(s.nspname) || '.' || quote_ident(c.relname)`
	rels    = ` FROM pg_class c JOIN pg_namespace s ON s.oid = c.relnamespace WHERE ` + user
)

// notExt leaves out what an extension brings: the destination gets it from
// the extension, whose own version is compared.
func notExt(class, oid string) string {
	return ` AND NOT EXISTS (SELECT 1 FROM pg_depend x WHERE x.classid = '` + class + `'::regclass AND x.objid = ` + oid + ` AND x.deptype = 'e')`
}

// inventorySQL reads the structure. Columns that newer versions of
// PostgreSQL added to its catalogs are read through to_jsonb, so one script
// serves every version from 10.
var inventorySQL = `BEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY;
SELECT json_build_object('k', 'server', 'n', current_setting('server_version_num'), 'd', '');
` +
	row("schema", `SELECT quote_ident(s.nspname), '' FROM pg_namespace s WHERE `+user+notExt("pg_namespace", "s.oid")) +
	row("table", `SELECT `+relName+`, concat_ws(' ',
 CASE c.relkind WHEN 'p' THEN 'partitioned' WHEN 'f' THEN 'remote' ELSE 'table' END, CASE c.relpersistence WHEN 'u' THEN 'unlogged' END,
 CASE WHEN c.relkind = 'p' THEN pg_get_partkeydef(c.oid) END, pg_get_expr(c.relpartbound, c.oid),
 (SELECT 'under ' || string_agg(i.inhparent::regclass::text, ', ' ORDER BY i.inhseqno) FROM pg_inherits i WHERE i.inhrelid = c.oid),
 'identity ' || c.relreplident::text, CASE WHEN c.relrowsecurity THEN 'rls' END, CASE WHEN c.relforcerowsecurity THEN 'forced' END, array_to_string(c.reloptions, ','))`+
		rels+` AND c.relkind IN ('r', 'p', 'f')`+notExt("pg_class", "c.oid")) +
	row("column", `SELECT `+relName+` || '.' || quote_ident(a.attname), concat_ws(' ',
 row_number() OVER (PARTITION BY c.oid ORDER BY a.attnum), format_type(a.atttypid, a.atttypmod), CASE WHEN a.attnotnull THEN 'not null' END,
 'identity ' || nullif(a.attidentity::text, ''), 'generated ' || nullif(to_jsonb(a)->>'attgenerated', ''),
 (SELECT 'default ' || pg_get_expr(f.adbin, f.adrelid) FROM pg_attrdef f WHERE f.adrelid = c.oid AND f.adnum = a.attnum),
 (SELECT 'collate ' || quote_ident(o.collname) FROM pg_collation o JOIN pg_type t ON t.oid = a.atttypid WHERE o.oid = a.attcollation AND o.oid <> t.typcollation))
 FROM pg_attribute a JOIN pg_class c ON c.oid = a.attrelid JOIN pg_namespace s ON s.oid = c.relnamespace
 WHERE `+user+` AND c.relkind IN ('r', 'p', 'f') AND a.attnum > 0 AND NOT a.attisdropped`+notExt("pg_class", "c.oid")) +
	// Constraints PostgreSQL made itself on partitions follow their parent's.
	row("rule", `SELECT coalesce(`+relName+`, t.typnamespace::regnamespace::text || '.' || quote_ident(t.typname)) || ' ' || quote_ident(k.conname), pg_get_constraintdef(k.oid)
 FROM pg_constraint k LEFT JOIN pg_class c ON c.oid = k.conrelid AND k.conrelid <> 0 LEFT JOIN pg_type t ON t.oid = k.contypid AND k.contypid <> 0
 JOIN pg_namespace s ON s.oid = coalesce(c.relnamespace, t.typnamespace)
 WHERE `+user+` AND k.contype IN ('c', 'f', 'p', 'u', 'x') AND coalesce(to_jsonb(k)->>'conparentid', '0') = '0'`+
		notExt("pg_class", "coalesce(c.oid, 0)")+notExt("pg_type", "coalesce(t.oid, 0)")) +
	row("index", `SELECT quote_ident(s.nspname) || '.' || quote_ident(c.relname), pg_get_indexdef(c.oid) FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid
 JOIN pg_namespace s ON s.oid = c.relnamespace WHERE `+user+` AND (i.indisvalid OR c.relkind = 'I') AND i.indisready`+notExt("pg_class", "i.indrelid")) +
	row("view", `SELECT `+relName+`, CASE c.relkind WHEN 'm' THEN 'saved ' ELSE '' END || pg_get_viewdef(c.oid) || ' ' || coalesce(array_to_string(c.reloptions, ','), '')`+
		rels+` AND c.relkind IN ('v', 'm')`+notExt("pg_class", "c.oid")) +
	row("routine", `SELECT quote_ident(s.nspname) || '.' || quote_ident(p.proname) || '(' || pg_get_function_identity_arguments(p.oid) || ')',
 concat_ws(' ', coalesce(to_jsonb(p)->>'prokind', CASE WHEN to_jsonb(p)->>'proisagg' = 'true' THEN 'a' WHEN to_jsonb(p)->>'proiswindow' = 'true' THEN 'w' ELSE 'f' END), l.lanname, pg_get_function_result(p.oid), pg_get_function_arguments(p.oid), p.provolatile, p.proisstrict, p.prosecdef, p.proparallel,
 p.proleakproof, array_to_string(p.proconfig, ','), p.procost, p.prorows, md5(p.prosrc || coalesce(p.probin::text, '')),
 (SELECT concat_ws(' ', g.aggtransfn, g.aggfinalfn, g.aggcombinefn, g.aggtranstype::regtype, g.agginitval) FROM pg_aggregate g WHERE g.aggfnoid = p.oid))
 FROM pg_proc p JOIN pg_namespace s ON s.oid = p.pronamespace JOIN pg_language l ON l.oid = p.prolang WHERE `+user+notExt("pg_proc", "p.oid")+`
 AND NOT EXISTS (SELECT 1 FROM pg_depend y WHERE y.classid = 'pg_proc'::regclass AND y.objid = p.oid AND y.deptype = 'i')`) +
	row("trigger", `SELECT `+relName+` || ' ' || quote_ident(t.tgname), t.tgenabled::text || ' ' || replace(pg_get_triggerdef(t.oid), ' EXECUTE PROCEDURE ', ' EXECUTE FUNCTION ') FROM pg_trigger t JOIN pg_class c ON c.oid = t.tgrelid
 JOIN pg_namespace s ON s.oid = c.relnamespace WHERE `+user+` AND NOT t.tgisinternal AND coalesce(to_jsonb(t)->>'tgparentid', '0') = '0'`+notExt("pg_trigger", "t.oid")) +
	row("trigger", `SELECT 'event trigger ' || quote_ident(e.evtname), concat_ws(' ', e.evtenabled, e.evtevent, e.evtfoid::regproc, array_to_string(e.evttags, ',')) FROM pg_event_trigger e WHERE true`+notExt("pg_event_trigger", "e.oid")) +
	row("trigger", `SELECT `+relName+` || ' ' || quote_ident(r.rulename), r.ev_enabled::text || ' ' || pg_get_ruledef(r.oid) FROM pg_rewrite r JOIN pg_class c ON c.oid = r.ev_class
 JOIN pg_namespace s ON s.oid = c.relnamespace WHERE `+user+` AND r.rulename <> '_RETURN'`+notExt("pg_class", "c.oid")) +
	row("sequence", `SELECT `+relName+`, concat_ws(' ', format_type(q.seqtypid, NULL), q.seqstart, q.seqmin, q.seqmax, q.seqincrement, q.seqcache, q.seqcycle,
 (SELECT 'owned by ' || d.refobjid::regclass || '.' || quote_ident(a.attname) FROM pg_depend d JOIN pg_attribute a ON a.attrelid = d.refobjid AND a.attnum = d.refobjsubid
 WHERE d.classid = 'pg_class'::regclass AND d.objid = c.oid AND d.refclassid = 'pg_class'::regclass AND d.deptype IN ('a', 'i') LIMIT 1))
 FROM pg_sequence q JOIN pg_class c ON c.oid = q.seqrelid JOIN pg_namespace s ON s.oid = c.relnamespace WHERE `+user+notExt("pg_class", "c.oid")) +
	row("extension", `SELECT quote_ident(extname), extversion FROM pg_extension WHERE extname <> 'plpgsql'`) +
	row("type", `SELECT quote_ident(s.nspname) || '.' || quote_ident(t.typname), CASE t.typtype
 WHEN 'e' THEN 'choices ' || (SELECT string_agg(quote_literal(e.enumlabel), ',' ORDER BY e.enumsortorder) FROM pg_enum e WHERE e.enumtypid = t.oid)
 WHEN 'd' THEN concat_ws(' ', 'domain', format_type(t.typbasetype, t.typtypmod), CASE WHEN t.typnotnull THEN 'not null' END, t.typdefault)
 WHEN 'r' THEN 'range ' || (SELECT format_type(r.rngsubtype, NULL) FROM pg_range r WHERE r.rngtypid = t.oid)
 WHEN 'c' THEN 'parts ' || coalesce((SELECT string_agg(quote_ident(a.attname) || ' ' || format_type(a.atttypid, a.atttypmod), ',' ORDER BY a.attnum) FROM pg_attribute a WHERE a.attrelid = t.typrelid AND a.attnum > 0 AND NOT a.attisdropped), '')
 ELSE t.typtype::text END FROM pg_type t JOIN pg_namespace s ON s.oid = t.typnamespace LEFT JOIN pg_class c ON c.oid = t.typrelid
 WHERE `+user+` AND (t.typtype IN ('e', 'd', 'r', 'b') AND t.typelem = 0 OR t.typtype = 'c' AND c.relkind = 'c')`+notExt("pg_type", "t.oid")) +
	row("policy", `SELECT `+relName+` || ' ' || quote_ident(p.polname), concat_ws(' ', p.polcmd, p.polpermissive, (SELECT string_agg(coalesce(r.rolname, 'public'), ',' ORDER BY r.rolname) FROM unnest(p.polroles) o LEFT JOIN pg_roles r ON r.oid = o),
 pg_get_expr(p.polqual, p.polrelid), pg_get_expr(p.polwithcheck, p.polrelid)) FROM pg_policy p JOIN pg_class c ON c.oid = p.polrelid JOIN pg_namespace s ON s.oid = c.relnamespace WHERE `+user+notExt("pg_class", "c.oid")) +
	row("other", `SELECT 'collation ' || quote_ident(s.nspname) || '.' || quote_ident(o.collname), '' FROM pg_collation o JOIN pg_namespace s ON s.oid = o.collnamespace WHERE `+user+notExt("pg_collation", "o.oid")+`
 UNION ALL SELECT 'operator ' || o.oid::regoperator, o.oprcode::text FROM pg_operator o JOIN pg_namespace s ON s.oid = o.oprnamespace WHERE `+user+notExt("pg_operator", "o.oid")+`
 UNION ALL SELECT 'operator class ' || quote_ident(s.nspname) || '.' || quote_ident(o.opcname), format_type(o.opcintype, NULL) FROM pg_opclass o JOIN pg_namespace s ON s.oid = o.opcnamespace WHERE `+user+notExt("pg_opclass", "o.oid")+`
 UNION ALL SELECT 'text search ' || quote_ident(s.nspname) || '.' || quote_ident(o.cfgname), '' FROM pg_ts_config o JOIN pg_namespace s ON s.oid = o.cfgnamespace WHERE `+user+notExt("pg_ts_config", "o.oid")+`
 UNION ALL SELECT 'text dictionary ' || quote_ident(s.nspname) || '.' || quote_ident(o.dictname), '' FROM pg_ts_dict o JOIN pg_namespace s ON s.oid = o.dictnamespace WHERE `+user+notExt("pg_ts_dict", "o.oid")+`
 UNION ALL SELECT 'statistics ' || quote_ident(s.nspname) || '.' || quote_ident(o.stxname), pg_get_statisticsobjdef(o.oid) FROM pg_statistic_ext o JOIN pg_namespace s ON s.oid = o.stxnamespace WHERE `+user+`
 UNION ALL SELECT 'remote server ' || quote_ident(o.srvname), '' FROM pg_foreign_server o WHERE true`+notExt("pg_foreign_server", "o.oid")) +
	// Beside the structure.
	row("saved", `SELECT `+relName+`, c.relispopulated::text`+rels+` AND c.relkind = 'm'`) +
	row("files", `SELECT 'files', count(*)::text FROM pg_largeobject_metadata`) +
	row("login", `SELECT rolname, rolcanlogin::text FROM pg_roles`) +
	// Roles that may use something here, other than whoever is signed in.
	row("uses", `SELECT DISTINCT r.rolname, '' FROM (SELECT (aclexplode(c.relacl)).grantee AS o FROM pg_class c JOIN pg_namespace s ON s.oid = c.relnamespace WHERE `+user+`
 UNION SELECT c.relowner FROM pg_class c JOIN pg_namespace s ON s.oid = c.relnamespace WHERE `+user+`) x JOIN pg_roles r ON r.oid = x.o
 WHERE r.rolname NOT IN (current_user, 'postgres', 'komolos_repl') AND r.rolname NOT LIKE 'pg\_%' AND r.rolname !~ '^(rds|cloudsql|azure|alloydb)'`) +
	row("may", `SELECT DISTINCT r.rolname, '' FROM pg_class c JOIN pg_namespace s ON s.oid = c.relnamespace CROSS JOIN pg_roles r
 WHERE `+user+` AND c.relkind IN ('r', 'p', 'v') AND NOT r.rolsuper AND r.rolname NOT LIKE 'pg\_%' AND has_table_privilege(r.oid, c.oid, 'SELECT') AND has_schema_privilege(r.oid, s.oid, 'USAGE')`) +
	row("receives", `SELECT r.srrelid::regclass::text, r.srsubstate::text FROM pg_subscription_rel r JOIN pg_subscription b ON b.oid = r.srsubid WHERE b.subname = 'komolos_sub'`) +
	// What the row check can use on each table: its size, whether the copy
	// carries it, its key when the key sorts the same everywhere, whether it
	// holds floating-point numbers, and its columns with those numbers in
	// binary, which every version writes the same way.
	row("rows", `SELECT `+relName+`, json_build_object('bytes', pg_table_size(c.oid), 'unlogged', c.relpersistence = 'u',
 'key', (SELECT string_agg(quote_ident(a.attname), ',' ORDER BY o.i) FROM pg_index i CROSS JOIN LATERAL unnest(i.indkey::int2[]) WITH ORDINALITY o(n, i) JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum = o.n
 WHERE i.indrelid = c.oid AND i.indisprimary HAVING bool_and(a.atttypid IN ('int2'::regtype, 'int4'::regtype, 'int8'::regtype, 'uuid'::regtype, 'date'::regtype, 'timestamp'::regtype, 'timestamptz'::regtype))),
 'float', f.any, 'cols', CASE WHEN f.any AND NOT f.odd THEN f.cols END)::text FROM pg_class c JOIN pg_namespace s ON s.oid = c.relnamespace CROSS JOIN LATERAL (
 SELECT coalesce(bool_or(b.t IN ('float4'::regtype, 'float8'::regtype) OR b.odd), false) AS any, coalesce(bool_or(b.odd), false) AS odd,
  string_agg(CASE b.t WHEN 'float8'::regtype THEN 'float8send(' || b.n || '::float8)' WHEN 'float4'::regtype THEN 'float4send(' || b.n || '::float4)' ELSE b.n END, ', ' ORDER BY b.i) AS cols
 FROM (SELECT a.attnum AS i, quote_ident(a.attname) AS n, CASE t.typtype WHEN 'd' THEN t.typbasetype ELSE t.oid END AS t,
   CASE t.typtype WHEN 'd' THEN t.typbasetype ELSE t.oid END IN ('float4[]'::regtype, 'float8[]'::regtype, 'point'::regtype, 'line'::regtype, 'lseg'::regtype, 'box'::regtype, 'path'::regtype, 'polygon'::regtype, 'circle'::regtype) AS odd
  FROM pg_attribute a JOIN pg_type t ON t.oid = a.atttypid WHERE a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped) b) f
 WHERE `+user+` AND c.relkind = 'r'`) +
	"COMMIT;\n"

// Take reads one database's inventory.
func Take(ctx context.Context, r Reader) (*Inventory, error) {
	inv := &Inventory{Rest: map[string][]Object{}}
	var bad error
	err := r.Read(ctx, inventorySQL, func(l string) {
		var o Object
		if err := json.Unmarshal([]byte(l), &o); err != nil {
			bad = fmt.Errorf("the server's answer could not be read: %w", err)
			return
		}
		switch {
		case o.Kind == "server":
			_, _ = fmt.Sscan(o.Name, &inv.Major)
			inv.Major /= 10000
		case isStructure(o.Kind):
			inv.Objects = append(inv.Objects, o)
		default:
			inv.Rest[o.Kind] = append(inv.Rest[o.Kind], o)
		}
	})
	if err = errors.Join(err, bad); err != nil {
		return nil, err
	}
	if inv.Major == 0 {
		return nil, errors.New("the server gave no answer")
	}
	sort.Slice(inv.Objects, func(i, j int) bool {
		a, b := inv.Objects[i], inv.Objects[j]
		if a.Kind != b.Kind {
			return a.Kind < b.Kind
		}
		if a.Name != b.Name {
			return a.Name < b.Name
		}
		return a.Def < b.Def
	})
	return inv, nil
}

// Fingerprint is one short value for the whole structure: the same structure
// always gives the same value, and any change to it gives another.
func (inv *Inventory) Fingerprint() string {
	h := sha256.New()
	for _, o := range inv.Objects {
		fmt.Fprintf(h, "%s\x00%s\x00%s\n", o.Kind, o.Name, o.Def)
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// Count is how many objects of a kind there are.
func (inv *Inventory) Count(kind string) int {
	n := 0
	for _, o := range inv.Objects {
		if o.Kind == kind {
			n++
		}
	}
	return n
}

func (inv *Inventory) rest(kind string) map[string]string {
	m := map[string]string{}
	for _, o := range inv.Rest[kind] {
		m[o.Name] = o.Def
	}
	return m
}
