package dbcheck

import (
	"bytes"
	"context"
	"errors"
	"net/url"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Command is one run of an engine's own client. Env holds the password
// variable when there is one, so Env is never printed.
type Command struct {
	Name string
	Args []string
	Env  []string
}

// String is the command line as it may be shown: arguments only, never Env.
func (c Command) String() string { return c.Name + " " + strings.Join(c.Args, " ") }

// Env is how catalog reads reach the machine. Tests replace it.
type Env struct {
	LookPath func(string) (string, error)
	Run      func(ctx context.Context, c Command) (stdout string, err error)
	Now      func() time.Time
}

// SystemEnv runs the real clients, with stdin closed and a 30-second limit.
func SystemEnv() Env {
	return Env{
		LookPath: exec.LookPath,
		Now:      time.Now,
		Run: func(ctx context.Context, c Command) (string, error) {
			ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, c.Name, c.Args...)
			cmd.Env = append(os.Environ(), c.Env...)
			var out, errb bytes.Buffer
			cmd.Stdout, cmd.Stderr = &out, &errb
			if err := cmd.Run(); err != nil {
				if s := strings.TrimSpace(errb.String()); s != "" {
					return "", errors.New(s)
				}
				return "", err
			}
			return out.String(), nil
		},
	}
}

// Catalog is what the engine's catalog said, read-only.
type Catalog struct {
	Read      bool              `json:"read"`
	Client    string            `json:"client,omitempty"` // the command that read it, no secrets
	Facts     map[string]string `json:"facts,omitempty"`
	Databases []string          `json:"databases,omitempty"`
	Error     string            `json:"error,omitempty"`
	ReadAt    time.Time         `json:"read_at"`
}

// Fact keys.
const (
	FactVersion         = "version"
	FactDatabase        = "database"
	FactSizeBytes       = "size_bytes"
	FactUserTables      = "user_tables"
	FactTablesWithoutPK = "tables_without_pk"
	FactWALLevel        = "wal_level"
	FactReplSlots       = "max_replication_slots"
	FactWALSenders      = "max_wal_senders"
	FactCanReplicate    = "can_replicate"
	FactSuperuser       = "is_superuser"
	// FactCanSubscribe: the user can create a subscription and tables in
	// this database (a superuser, or pg_create_subscription with CREATE).
	FactCanSubscribe = "can_subscribe"
	FactCanCreateDB  = "can_create_db"
	FactLogBin       = "log_bin"
	FactBinlogFormat = "binlog_format"
	FactGTIDMode     = "gtid_mode"
	FactServerID     = "server_id"
)

const postgresSQL = `select 'version', current_setting('server_version')
union all select 'database', current_database()
union all select 'size_bytes', pg_database_size(current_database())::text
union all select 'wal_level', current_setting('wal_level')
union all select 'max_replication_slots', current_setting('max_replication_slots')
union all select 'max_wal_senders', current_setting('max_wal_senders')
union all select 'can_replicate', (select (rolreplication or rolsuper)::text from pg_roles where rolname = current_user)
union all select 'is_superuser', (select rolsuper::text from pg_roles where rolname = current_user)
union all select 'can_create_db', (select (rolcreatedb or rolsuper)::text from pg_roles where rolname = current_user)
union all select 'can_subscribe', ((select rolsuper from pg_roles where rolname = current_user)
  or (coalesce((select pg_has_role(current_user, oid, 'MEMBER') from pg_roles where rolname = 'pg_create_subscription'), false)
      and has_database_privilege(current_database(), 'CREATE')))::text
union all select 'user_tables', (select count(*)::text from pg_tables where schemaname not in ('pg_catalog', 'information_schema'))
union all select 'tables_without_pk', (select count(*)::text from pg_class c join pg_namespace n on n.oid = c.relnamespace
  where c.relkind in ('r', 'p') and not c.relispartition and n.nspname not in ('pg_catalog', 'information_schema') and n.nspname not like 'pg_toast%'
  and not exists (select 1 from pg_constraint k where k.conrelid = c.oid and k.contype = 'p'))
union all select 'databases', (select string_agg(datname, ',' order by datname) from pg_database where not datistemplate and datallowconn)`

const mysqlSQL = `set session transaction read only;
select 'version', version();
select 'database', coalesce(database(), '');
select 'size_bytes', coalesce(sum(data_length + index_length), 0) from information_schema.tables where table_schema not in ('mysql', 'sys', 'information_schema', 'performance_schema');
select 'user_tables', count(*) from information_schema.tables where table_type = 'BASE TABLE' and table_schema not in ('mysql', 'sys', 'information_schema', 'performance_schema');
select 'tables_without_pk', count(*) from information_schema.tables t where t.table_type = 'BASE TABLE' and t.table_schema not in ('mysql', 'sys', 'information_schema', 'performance_schema') and not exists (select 1 from information_schema.table_constraints c where c.table_schema = t.table_schema and c.table_name = t.table_name and c.constraint_type = 'PRIMARY KEY');
select 'databases', coalesce(group_concat(schema_name order by schema_name), '') from information_schema.schemata where schema_name not in ('mysql', 'sys', 'information_schema', 'performance_schema');
show global variables where Variable_name in ('log_bin', 'binlog_format', 'gtid_mode', 'server_id');`

// CatalogCommand is the read-only client run for t, or false when this build
// reads no catalog for its engine.
func CatalogCommand(t Target) (Command, bool) {
	switch t.Engine {
	case PostgreSQL:
		u := url.URL{Scheme: "postgresql", Host: t.Address(), Path: "/" + t.Database}
		if t.User != "" {
			u.User = url.User(t.User)
		}
		q := url.Values{}
		for k, v := range t.Params {
			q.Set(k, v)
		}
		q.Set("connect_timeout", "10")
		q.Set("application_name", "komolos-agent")
		u.RawQuery = q.Encode()
		env := []string{"PGOPTIONS=-c default_transaction_read_only=on"}
		if t.password != "" {
			env = append(env, "PGPASSWORD="+t.password)
		}
		return Command{Name: "psql", Env: env,
			Args: []string{"-X", "-w", "-A", "-t", "-F", "\t", "-v", "ON_ERROR_STOP=1", "-d", u.String(), "-c", postgresSQL}}, true
	case MySQL, MariaDB:
		args := []string{"--batch", "--skip-column-names", "--connect-timeout=10", "-h", t.Host, "-P", strconv.Itoa(t.Port)}
		if t.User != "" {
			args = append(args, "-u", t.User)
		}
		if t.Database != "" {
			args = append(args, "-D", t.Database)
		}
		args = append(args, "-e", mysqlSQL)
		var env []string
		if t.password != "" {
			env = append(env, "MYSQL_PWD="+t.password)
		}
		name := "mysql"
		if t.Engine == MariaDB {
			name = "mariadb"
		}
		return Command{Name: name, Args: args, Env: env}, true
	}
	return Command{}, false
}

// ReadCatalog runs the engine's client once and parses its answer.
func ReadCatalog(ctx context.Context, e Env, t Target) Catalog {
	c := Catalog{ReadAt: e.Now().UTC()}
	cmd, ok := CatalogCommand(t)
	if !ok {
		c.Error = "this build reads no catalog for " + t.Engine.Name()
		return c
	}
	if _, err := e.LookPath(cmd.Name); err != nil {
		if cmd.Name == "mariadb" {
			cmd.Name = "mysql"
		}
		if _, err := e.LookPath(cmd.Name); err != nil {
			c.Error = cmd.Name + " is not installed, so only what the server says without signing in is known"
			return c
		}
	}
	c.Client = cmd.Name + " (read-only session)"
	out, err := e.Run(ctx, cmd)
	if err != nil {
		c.Error = firstLine(scrub(err.Error(), t))
		return c
	}
	c.Facts = map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		k, v, ok := strings.Cut(strings.TrimRight(line, "\r"), "\t")
		if !ok {
			continue
		}
		k = strings.ToLower(strings.TrimSpace(k))
		v = strings.TrimSpace(v)
		if k == "databases" {
			for _, d := range strings.Split(v, ",") {
				if d = strings.TrimSpace(d); d != "" {
					c.Databases = append(c.Databases, d)
				}
			}
			sort.Strings(c.Databases)
			continue
		}
		c.Facts[k] = v
	}
	c.Read = c.Facts[FactVersion] != ""
	if !c.Read {
		c.Error = "the client answered, but not with the expected facts"
	}
	return c
}

// scrub removes the password from a client's error text, should a client
// ever repeat it.
func scrub(s string, t Target) string {
	if t.password != "" {
		s = strings.ReplaceAll(s, t.password, "…")
	}
	return s
}
