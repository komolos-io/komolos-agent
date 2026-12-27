// Package precheck looks through a PostgreSQL database before a live move and
// says what would stop the move, what would be left behind and what is worth
// knowing, each with what to do about it.
//
// It only reads: one session, set read-only, over catalogs and settings. It
// reads no table's rows. Names are kept; values that can hold a secret (a
// setting's value, a job's command, a foreign server's login) are never
// selected.
package precheck

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// Item is one named thing found: a table, a login, an extension. N is a
// count or size that goes with it.
type Item struct {
	Kind string `json:"k"`
	Name string `json:"n"`
	More string `json:"m,omitempty"`
	N    int64  `json:"c,omitempty"`
}

// Facts are the rows a side answered with, by kind.
type Facts map[string][]Item

func (f Facts) one(kind string) Item {
	if len(f[kind]) == 0 {
		return Item{}
	}
	return f[kind][0]
}

func (f Facts) names(kind string) []string {
	var out []string
	for _, i := range f[kind] {
		out = append(out, i.Name)
	}
	return out
}

func (f Facts) has(kind, name string) bool {
	for _, i := range f[kind] {
		if i.Name == name {
			return true
		}
	}
	return false
}

// Parse reads the rows SourceSQL and DestSQL print: one JSON object a line.
func Parse(out string) (Facts, error) {
	f := Facts{}
	for _, l := range strings.Split(out, "\n") {
		l = strings.TrimSpace(l)
		if !strings.HasPrefix(l, "{") {
			continue
		}
		var i Item
		if err := json.Unmarshal([]byte(l), &i); err != nil {
			return nil, fmt.Errorf("the server's answer could not be read: %w", err)
		}
		f[i.Kind] = append(f[i.Kind], i)
	}
	if len(f) == 0 {
		return nil, errors.New("the server gave no answer")
	}
	return f, nil
}

// row makes a query print Items. Its select list is name, more, count.
func row(kind, q string) string {
	return "SELECT json_build_object('k', '" + kind + "', 'n', n, 'm', m, 'c', c) FROM (" + q + ") q(n, m, c);\n"
}

const (
	readOnly = `SET SESSION CHARACTERISTICS AS TRANSACTION READ ONLY;
SET statement_timeout = '30s'; SET lock_timeout = '2s'; SET search_path = pg_catalog;
`
	inUserSchema = `s.nspname NOT IN ('pg_catalog', 'information_schema') AND s.nspname NOT LIKE 'pg\_toast%' AND s.nspname NOT LIKE 'pg\_temp%'`
	rel          = `FROM pg_class c JOIN pg_namespace s ON s.oid = c.relnamespace WHERE ` + inUserSchema
	relName      = `quote_ident(s.nspname) || '.' || quote_ident(c.relname)`
	// ofExtension: the table belongs to an extension, which makes it on the
	// destination.
	ofExtension = `EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_class'::regclass AND d.objid = c.oid AND d.deptype = 'e')`
	extOf       = `(SELECT e.extname FROM pg_depend d JOIN pg_extension e ON e.oid = d.refobjid WHERE d.classid = 'pg_class'::regclass AND d.objid = c.oid AND d.deptype = 'e' LIMIT 1)`
	// systemRole: made by PostgreSQL or a managed service, or by komolos.
	systemRole = `(r.rolname LIKE 'pg\_%' OR r.rolname IN ('postgres', 'komolos_repl') OR r.rolname ~ '^(rds|cloudsql|azure|alloydb)')`
)

// SourceSQL reads the source. It ends with a short wait, to see how fast
// changes are being written.
func SourceSQL() string {
	return readOnly +
		`SELECT current_setting('server_version_num')::int < 100000 AS old, current_setting('server_version_num')::int >= 140000 AS v14, pg_is_in_recovery() AS standby,
 to_regclass('pgagent.pga_job') IS NOT NULL AS agent, clock_timestamp() AS t0 \gset
` +
		row("server", `SELECT split_part(current_setting('server_version'), ' ', 1), current_setting('server_version_num'), pg_database_size(current_database())`) +
		row("database", `SELECT datname, pg_encoding_to_char(encoding) || ' ' || datcollate, 0 FROM pg_database WHERE datname = current_database()`) +
		`\if :old
\quit
\endif
` +
		row("standby", `SELECT 'standby', '', 0 WHERE pg_is_in_recovery()`) +
		row("wal", `SELECT current_setting('wal_level'), '', 0`) +
		row("slots", `SELECT current_setting('max_replication_slots'), 'max_replication_slots', current_setting('max_replication_slots')::int - (SELECT count(*) FROM pg_replication_slots)
 UNION ALL SELECT current_setting('max_wal_senders'), 'max_wal_senders', current_setting('max_wal_senders')::int - (SELECT count(*) FROM pg_stat_replication)`) +
		row("user", `SELECT r.rolname, CASE WHEN r.rolsuper THEN 'super' ELSE '' END, 0 FROM pg_roles r WHERE r.rolname = current_user`) +
		row("managed", `SELECT rolname, '', 0 FROM pg_roles WHERE rolname IN ('rds_superuser', 'cloudsqlsuperuser', 'azure_pg_admin', 'alloydbsuperuser')`) +
		row("tables", `SELECT 'tables', '', count(*) `+rel+` AND c.relkind = 'r' AND NOT `+ofExtension) +
		// Without a key, PostgreSQL refuses updates and deletes on the source
		// as soon as the table is published. 'used' counts those seen so far.
		row("nokey", `SELECT `+relName+`, '', coalesce((SELECT n_tup_upd + n_tup_del FROM pg_stat_all_tables t WHERE t.relid = c.oid), 0) `+rel+` AND c.relkind = 'r' AND c.relpersistence = 'p' AND NOT c.relrowsecurity
 AND (c.relreplident = 'n' OR c.relreplident = 'd' AND NOT EXISTS (SELECT 1 FROM pg_index i WHERE i.indrelid = c.oid AND i.indisprimary)) ORDER BY 3 DESC, 1`) +
		row("rls", `SELECT `+relName+`, coalesce(`+extOf+`, ''), 0 `+rel+` AND c.relkind IN ('r', 'p') AND c.relrowsecurity ORDER BY 1`) +
		row("exttable", `SELECT `+relName+`, `+extOf+`, greatest(c.reltuples, 0)::bigint `+rel+` AND c.relkind = 'r' AND NOT c.relrowsecurity AND pg_relation_size(c.oid) > 0
 AND EXISTS (SELECT 1 FROM pg_index i WHERE i.indrelid = c.oid AND i.indisunique) AND `+ofExtension+` ORDER BY 1`) +
		row("unlogged", `SELECT `+relName+`, '', 0 `+rel+` AND c.relkind = 'r' AND c.relpersistence = 'u' ORDER BY 1`) +
		row("matview", `SELECT `+relName+`, '', 0 `+rel+` AND c.relkind = 'm' ORDER BY 1`) +
		row("foreign", `SELECT `+relName+`, quote_ident(v.srvname), 0 FROM pg_foreign_table f JOIN pg_class c ON c.oid = f.ftrelid JOIN pg_namespace s ON s.oid = c.relnamespace JOIN pg_foreign_server v ON v.oid = f.ftserver ORDER BY 1`) +
		row("trigger", `SELECT quote_ident(t.tgname), `+relName+`, 0 FROM pg_trigger t JOIN pg_class c ON c.oid = t.tgrelid JOIN pg_namespace s ON s.oid = c.relnamespace
 WHERE NOT t.tgisinternal AND t.tgenabled IN ('A', 'R') AND `+inUserSchema+` ORDER BY 2, 1`) +
		row("lob", `SELECT 'large objects', '', count(*) FROM pg_largeobject_metadata`) +
		row("extension", `SELECT extname, extversion, 0 FROM pg_extension WHERE extname <> 'plpgsql' ORDER BY 1`) +
		row("role", `SELECT r.rolname, CASE WHEN r.rolcanlogin THEN 'login' ELSE 'group' END, 0 FROM pg_roles r WHERE NOT `+systemRole+` ORDER BY 1`) +
		// Roles the schema names: creating it fails where they do not exist.
		row("needrole", `SELECT DISTINCT r.rolname, '', 0 FROM (SELECT unnest(polroles) AS o FROM pg_policy UNION SELECT umuser FROM pg_user_mappings) x JOIN pg_roles r ON r.oid = x.o WHERE r.rolname <> 'postgres' ORDER BY 1`) +
		row("grants", `SELECT 'grants', '', count(*) FROM (SELECT c.oid `+rel+` AND NOT `+ofExtension+` AND EXISTS (SELECT 1 FROM aclexplode(c.relacl) a WHERE a.grantee <> c.relowner)
 UNION ALL SELECT s.oid FROM pg_namespace s WHERE s.nspname <> 'public' AND `+inUserSchema+` AND EXISTS (SELECT 1 FROM aclexplode(s.nspacl) a WHERE a.grantee <> s.nspowner)) x`) +
		row("owner", `SELECT r.rolname, '', count(*) FROM pg_class c JOIN pg_namespace s ON s.oid = c.relnamespace JOIN pg_roles r ON r.oid = c.relowner
 WHERE `+inUserSchema+` AND c.relkind IN ('r', 'p', 'v', 'm', 'S', 'f') AND r.rolname <> current_user AND NOT `+ofExtension+` GROUP BY 1 ORDER BY 1`) +
		// Only the setting's name: its value can be a secret.
		row("setting", `SELECT DISTINCT split_part(v, '=', 1), coalesce(r.rolname, ''), 0 FROM pg_db_role_setting g CROSS JOIN unnest(g.setconfig) v LEFT JOIN pg_roles r ON r.oid = g.setrole
 WHERE split_part(v, '=', 1) <> 'default_transaction_read_only' AND g.setdatabase IN (0, (SELECT oid FROM pg_database WHERE datname = current_database())) ORDER BY 1`) +
		row("tablespace", `SELECT DISTINCT t.spcname, '', 0 FROM pg_class c JOIN pg_tablespace t ON t.oid = c.reltablespace JOIN pg_namespace s ON s.oid = c.relnamespace WHERE `+inUserSchema+` ORDER BY 1`) +
		row("otherdb", `SELECT datname, '', 0 FROM pg_database WHERE datname <> current_database() AND NOT datistemplate AND datallowconn AND datname NOT IN ('postgres', 'rdsadmin', 'cloudsqladmin', 'azure_maintenance') ORDER BY 1`) +
		row("reader", `SELECT slot_name, 'slot', 0 FROM pg_replication_slots WHERE slot_name <> 'komolos_sub' AND (database = current_database() OR database IS NULL)
 UNION ALL SELECT pubname, 'publication', 0 FROM pg_publication WHERE pubname <> 'komolos_pub'`) +
		// Only a transaction that has written holds up the start of a copy.
		row("open", `SELECT pid::text, coalesce(usename, '?'), extract(epoch FROM now() - xact_start)::bigint FROM pg_stat_activity WHERE backend_xid IS NOT NULL AND pid <> pg_backend_pid() AND xact_start < now() - interval '1 minute'
 UNION ALL SELECT gid, 'prepared', extract(epoch FROM now() - prepared)::bigint FROM pg_prepared_xacts ORDER BY 3 DESC`) +
		row("cron", `SELECT current_setting('cron.database_name', true), '', 0 WHERE current_setting('cron.database_name', true) IS NOT NULL`) +
		row("keep", `SELECT current_setting('max_slot_wal_keep_size', true), '', 0 WHERE current_setting('max_slot_wal_keep_size', true) NOT IN ('-1', '')`) +
		row("dir", `SELECT CASE WHEN (SELECT rolsuper FROM pg_roles WHERE rolname = current_user) THEN current_setting('data_directory') ELSE '' END, '', 0`) +
		`\if :agent
` + row("agent", `SELECT 'pgagent', '', count(*) FROM pgagent.pga_job`) + `\endif
\if :v14
` + row("walusual", `SELECT 'usual', '', (wal_bytes / greatest(extract(epoch FROM now() - stats_reset), 1) * 3600)::bigint FROM pg_stat_wal WHERE now() - stats_reset > interval '1 day'`) + `\endif
\if :standby
\quit
\endif
SELECT pg_current_wal_lsn() AS l0, clock_timestamp() AS t1 \gset
SELECT pg_sleep(4) \g /dev/null
` + row("walnow", `SELECT 'now', '', (pg_wal_lsn_diff(pg_current_wal_lsn(), :'l0') / extract(epoch FROM clock_timestamp() - :'t1'::timestamptz) * 3600)::bigint`)
}

// DestSQL reads the destination server, to compare. database is the one
// being moved.
func DestSQL(database string) string {
	return readOnly +
		row("server", `SELECT split_part(current_setting('server_version'), ' ', 1), current_setting('server_version_num'), 0`) +
		row("standby", `SELECT 'standby', '', 0 WHERE pg_is_in_recovery()`) +
		row("subscribe", `SELECT r.rolname, '', 0 FROM pg_roles r WHERE r.rolname = current_user AND (r.rolsuper OR coalesce((SELECT pg_has_role(current_user, oid, 'MEMBER') FROM pg_roles WHERE rolname = 'pg_create_subscription'), false))`) +
		row("available", `SELECT name, default_version, 0 FROM pg_available_extensions`) +
		row("role", `SELECT rolname, '', 0 FROM pg_roles`) +
		row("tablespace", `SELECT spcname, '', 0 FROM pg_tablespace`) +
		row("database", `SELECT datname, pg_encoding_to_char(encoding) || ' ' || datcollate, 0 FROM pg_database WHERE datname IN ('template1', `+literal(database)+`)`)
}

// DestTablesSQL counts the tables already in the destination database.
func DestTablesSQL() string {
	return readOnly + row("tables", `SELECT 'tables', '', count(*) `+rel+` AND c.relkind IN ('r', 'p') AND NOT `+ofExtension)
}

func literal(s string) string {
	q := strings.ReplaceAll(s, "'", "''")
	if strings.Contains(s, `\`) {
		return "E'" + strings.ReplaceAll(q, `\`, `\\`) + "'"
	}
	return "'" + q + "'"
}
