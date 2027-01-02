package estate

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/komolos-io/komolos-agent/internal/pgwire"
)

// Live numbers: once the customer gives a way in, a read-only session
// reads the database's own statistics every two seconds: transactions,
// connections, cache, rows read and written, replication, and what a live
// move would need. It never writes, and the session itself is read-only.

// Form is what the connection pop-up sends.
type Form struct {
	Host     string
	Port     int
	Database string
	User     string
	// Password is typed, or empty when UseSecret or the machine's saved
	// login gives it. It is used to sign in and not kept after.
	Password string
	// UseSecret reads the password from where the platform keeps it.
	UseSecret bool
	// UseSaved uses the login this machine keeps (pgpass, PGPASSWORD).
	UseSaved bool
	SSLMode  string
	// Forward opens kubectl port-forward first, because the address is
	// only reachable inside the cluster.
	Forward bool
}

// Check is one thing a live move needs, as the database says it.
type Check struct {
	Name  string
	State string // pass, warn, fail, unknown
	Value string
	Fix   string
}

// Table is one of the largest tables.
type Table struct {
	Name  string
	Bytes int64
	Rows  int64
}

// Replica is a server streaming from this one.
type Replica struct {
	Addr, State string
	LagBytes    int64
}

// Snapshot is what the database said at one moment.
type Snapshot struct {
	Version     string
	Uptime      time.Duration
	InRecovery  bool
	User        string
	Database    string
	Databases   []Table // name and size
	Conns       struct{ Total, Active, Idle, IdleTx, Waiting, Max int }
	TPS         float64
	CacheHit    float64 // percent; -1 until known
	Tables      int
	NoKey       int
	Largest     []Table
	WALLevel    string
	Slots       int
	MaxSlots    int
	Senders     int
	MaxSenders  int
	Replicas    []Replica
	Extensions  []string
	Superuser   bool
	Replication bool
	ReadAt      time.Time
	// Unread names what could not be read, usually for want of a right.
	Unread []string
	Ready  []Check
}

// LiveView is a copy of a connection's state.
type LiveView struct {
	State   string // connecting, live, failed, closed
	Error   string
	Steps   []string
	Since   time.Time
	Snap    Snapshot
	Series  []Series
	Samples int
	TLS     bool
}

// Live is one connection.
type Live struct {
	mu      sync.Mutex
	state   string
	err     string
	steps   []string
	since   time.Time
	snap    Snapshot
	series  []Series
	samples int
	tls     bool
	cancel  context.CancelFunc
	prev    counters
	prevAt  time.Time
}

type counters struct{ commits, hit, read, rowsRead, rowsWritten float64 }

func (l *Live) view() LiveView {
	l.mu.Lock()
	defer l.mu.Unlock()
	v := LiveView{State: l.state, Error: l.err, Steps: append([]string(nil), l.steps...), Since: l.since, Snap: l.snap,
		Samples: l.samples, TLS: l.tls}
	for _, s := range l.series {
		s.Points = append([]float64(nil), s.Points...)
		v.Series = append(v.Series, s)
	}
	return v
}

func (l *Live) step(es *Estate, s string) {
	l.mu.Lock()
	l.steps = append(l.steps, s)
	l.mu.Unlock()
	es.Changed()
}

func (l *Live) fail(es *Estate, err error) {
	l.mu.Lock()
	l.state, l.err = "failed", err.Error()
	l.mu.Unlock()
	es.Changed()
}

// Disconnect closes a database's connection, if it has one.
func (es *Estate) Disconnect(id string) {
	es.mu.Lock()
	l := es.live[id]
	delete(es.live, id)
	es.mu.Unlock()
	if l != nil && l.cancel != nil {
		l.cancel()
	}
	es.Changed()
}

// Connect opens a read-only session to a database and keeps its numbers
// coming until ctx ends or Disconnect is called.
func (e Env) Connect(ctx context.Context, es *Estate, id string, f Form) {
	d, ok := es.Database(id)
	ctx, cancel := context.WithCancel(ctx)
	l := &Live{state: "connecting", since: time.Now(), cancel: cancel, snap: Snapshot{CacheHit: -1}}
	es.mu.Lock()
	if old := es.live[id]; old != nil && old.cancel != nil {
		old.cancel()
	}
	es.live[id] = l
	es.mu.Unlock()
	es.Changed()
	if !ok {
		l.fail(es, errors.New("the database is no longer in the list"))
		return
	}
	if d.Engine != "postgresql" {
		l.fail(es, fmt.Errorf("live numbers are read from PostgreSQL only in this version; %s shows what its platform reports", EngineName(d.Engine)))
		return
	}
	go func() {
		defer cancel()
		err := e.session(ctx, es, l, d, f)
		if ctx.Err() != nil {
			l.mu.Lock()
			if l.state != "failed" {
				l.state = "closed"
			}
			l.mu.Unlock()
			es.Changed()
			return
		}
		if err != nil {
			l.fail(es, err)
		}
	}()
}

func (e Env) session(ctx context.Context, es *Estate, l *Live, d Database, f Form) error {
	password := f.Password
	switch {
	case f.UseSecret:
		ref := es.secretOf(d.ID)
		p, err := ReadSecret(ctx, e, ref)
		if err != nil {
			return err
		}
		password = p
		l.step(es, "password read from "+d.Login.PasswordIn+"; not kept")
	case f.UseSaved:
		s, ok := SavedLogin(e, d.Route.Host, d.Route.Port, f.User, f.Database)
		if !ok || !s.HasPassword() {
			return errors.New("no saved login for this database on this machine")
		}
		password = s.password
		l.step(es, "password from "+s.From)
	}
	host, port := f.Host, f.Port
	if f.Forward {
		if e.Forward == nil {
			return errors.New("kubectl port-forward is not available here")
		}
		args := []string{"--context", d.Route.ForwardContext, "-n", d.Route.ForwardNS, "port-forward", d.Route.Forward,
			":" + strconv.Itoa(f.Port), "--address", "127.0.0.1"}
		if e.Kubeconfig != "" {
			args = append([]string{"--kubeconfig", e.Kubeconfig}, args...)
		}
		addr, stop, err := e.Forward(ctx, args)
		if err != nil {
			return fmt.Errorf("port-forward did not open: %w", err)
		}
		defer stop()
		h, p, _ := net.SplitHostPort(addr)
		host = h
		port, _ = strconv.Atoi(p)
		l.step(es, "kubectl port-forward "+d.Route.Forward+" → "+addr)
	}
	cfg := pgwire.Config{Host: host, Port: port, User: f.User, Database: f.Database, Password: password, SSLMode: f.SSLMode}
	if e.Dial != nil {
		cfg.Dial = e.Dial
	}
	c, err := pgwire.Connect(ctx, cfg)
	password, cfg.Password = "", ""
	if err != nil {
		return signInError(err, f)
	}
	defer c.Close()
	l.mu.Lock()
	l.state, l.tls = "live", c.TLS()
	l.mu.Unlock()
	tls := "not encrypted"
	if c.TLS() {
		tls = "TLS"
	}
	l.step(es, "signed in as "+f.User+" to "+f.Database+", read-only, "+tls)

	slow := time.Time{}
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	for {
		full := time.Since(slow) > 30*time.Second
		if err := l.sample(ctx, c, full); err != nil {
			return err
		}
		if full {
			slow = time.Now()
		}
		es.Changed()
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		}
	}
}

// signInError says what a failed sign-in means, without the password.
func signInError(err error, f Form) error {
	var pe *pgwire.Error
	if errors.As(err, &pe) {
		switch pe.Code {
		case "28P01":
			return fmt.Errorf("the password for %s was refused", f.User)
		case "28000":
			return fmt.Errorf("the server does not let %s in from here: %s", f.User, pe.Message)
		case "3D000":
			return fmt.Errorf("there is no database %q", f.Database)
		case "53300":
			return errors.New("the server has no connection free")
		}
		return errors.New(pe.Message)
	}
	msg := err.Error()
	for _, k := range []string{"connection refused", "no such host", "i/o timeout", "network is unreachable", "no route to host"} {
		if strings.Contains(msg, k) {
			return fmt.Errorf("%s:%d did not answer from this machine (%s)", f.Host, f.Port, k)
		}
	}
	return err
}

func atoi(s string) int     { n, _ := strconv.Atoi(strings.TrimSpace(s)); return n }
func atof(s string) float64 { f, _ := strconv.ParseFloat(strings.TrimSpace(s), 64); return f }
func atoi64(s string) int64 { n, _ := strconv.ParseInt(strings.TrimSpace(s), 10, 64); return n }

const (
	qServer = `select current_setting('server_version'), extract(epoch from now() - pg_postmaster_start_time())::bigint,
  pg_is_in_recovery(), current_user, current_database(), current_setting('max_connections'),
  current_setting('wal_level'), current_setting('max_replication_slots'), current_setting('max_wal_senders')`
	qConns = `select count(*), count(*) filter (where state = 'active'), count(*) filter (where state = 'idle'),
  count(*) filter (where state like 'idle in transaction%'), count(*) filter (where wait_event_type = 'Lock')
  from pg_stat_activity where backend_type = 'client backend'`
	qCounters = `select coalesce(sum(xact_commit + xact_rollback), 0), coalesce(sum(blks_hit), 0), coalesce(sum(blks_read), 0),
  coalesce(sum(tup_returned + tup_fetched), 0), coalesce(sum(tup_inserted + tup_updated + tup_deleted), 0) from pg_stat_database`
	qRepl     = `select (select count(*) from pg_replication_slots), (select count(*) from pg_stat_replication)`
	qReplicas = `select coalesce(client_addr::text, application_name), coalesce(state, ''),
  coalesce(pg_wal_lsn_diff(pg_current_wal_lsn(), replay_lsn), 0)::bigint from pg_stat_replication`
	qDatabases = `select datname, case when has_database_privilege(datname, 'CONNECT') then pg_database_size(datname) end
  from pg_database where not datistemplate and datallowconn order by 2 desc nulls last`
	qTables = `select (select count(*) from pg_tables where schemaname not in ('pg_catalog', 'information_schema')),
  (select count(*) from pg_class c join pg_namespace n on n.oid = c.relnamespace
    where c.relkind in ('r', 'p') and not c.relispartition and n.nspname not in ('pg_catalog', 'information_schema')
    and n.nspname not like 'pg_toast%' and not exists (select 1 from pg_constraint k where k.conrelid = c.oid and k.contype = 'p'))`
	qLargest = `select schemaname || '.' || relname, pg_total_relation_size(relid), n_live_tup
  from pg_stat_user_tables order by 2 desc limit 5`
	qExtensions = `select extname || ' ' || extversion from pg_extension order by 1`
	qRole       = `select r.rolsuper, r.rolreplication, exists (select 1 from pg_roles x
  where x.rolname in ('rds_replication', 'rds_superuser', 'azure_pg_admin', 'cloudsqlsuperuser')
  and pg_has_role(current_user, x.oid, 'member')) from pg_roles r where r.rolname = current_user`
)

// one runs a query and returns its first result's rows, or records that it
// could not be read.
func one(ctx context.Context, c *pgwire.Conn, s *Snapshot, what, q string) ([][]string, error) {
	qctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	res, err := c.Query(qctx, q)
	var pe *pgwire.Error
	if errors.As(err, &pe) {
		s.Unread = append(s.Unread, what+": "+pe.Message)
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if len(res) == 0 {
		return nil, nil
	}
	return res[0].Rows, nil
}

func (l *Live) sample(ctx context.Context, c *pgwire.Conn, full bool) error {
	l.mu.Lock()
	s := l.snap
	l.mu.Unlock()
	s.Unread = nil
	rows, err := one(ctx, c, &s, "server", qServer)
	if err != nil {
		return err
	}
	if len(rows) == 1 && len(rows[0]) == 9 {
		r := rows[0]
		s.Version, s.Uptime, s.InRecovery = r[0], time.Duration(atoi64(r[1]))*time.Second, r[2] == "t"
		s.User, s.Database, s.Conns.Max = r[3], r[4], atoi(r[5])
		s.WALLevel, s.MaxSlots, s.MaxSenders = r[6], atoi(r[7]), atoi(r[8])
	}
	if rows, err = one(ctx, c, &s, "connections", qConns); err != nil {
		return err
	} else if len(rows) == 1 && len(rows[0]) == 5 {
		r := rows[0]
		s.Conns.Total, s.Conns.Active, s.Conns.Idle, s.Conns.IdleTx, s.Conns.Waiting = atoi(r[0]), atoi(r[1]), atoi(r[2]), atoi(r[3]), atoi(r[4])
	}
	now := time.Now()
	var cur counters
	if rows, err = one(ctx, c, &s, "activity", qCounters); err != nil {
		return err
	} else if len(rows) == 1 && len(rows[0]) == 5 {
		r := rows[0]
		cur = counters{atof(r[0]), atof(r[1]), atof(r[2]), atof(r[3]), atof(r[4])}
	}
	if rows, err = one(ctx, c, &s, "replication", qRepl); err != nil {
		return err
	} else if len(rows) == 1 && len(rows[0]) == 2 {
		s.Slots, s.Senders = atoi(rows[0][0]), atoi(rows[0][1])
	}
	s.Replicas = nil
	if !s.InRecovery && s.Senders > 0 {
		if rows, err = one(ctx, c, &s, "replicas", qReplicas); err != nil {
			return err
		}
		for _, r := range rows {
			if len(r) == 3 {
				s.Replicas = append(s.Replicas, Replica{r[0], r[1], atoi64(r[2])})
			}
		}
	}
	if full {
		if rows, err = one(ctx, c, &s, "database sizes", qDatabases); err != nil {
			return err
		}
		s.Databases = nil
		for _, r := range rows {
			if len(r) == 2 {
				s.Databases = append(s.Databases, Table{Name: r[0], Bytes: atoi64(r[1])})
			}
		}
		if rows, err = one(ctx, c, &s, "tables", qTables); err != nil {
			return err
		} else if len(rows) == 1 && len(rows[0]) == 2 {
			s.Tables, s.NoKey = atoi(rows[0][0]), atoi(rows[0][1])
		}
		if rows, err = one(ctx, c, &s, "largest tables", qLargest); err != nil {
			return err
		}
		s.Largest = nil
		for _, r := range rows {
			if len(r) == 3 {
				s.Largest = append(s.Largest, Table{r[0], atoi64(r[1]), atoi64(r[2])})
			}
		}
		if rows, err = one(ctx, c, &s, "extensions", qExtensions); err != nil {
			return err
		}
		s.Extensions = nil
		for _, r := range rows {
			s.Extensions = append(s.Extensions, r[0])
		}
		if rows, err = one(ctx, c, &s, "role", qRole); err != nil {
			return err
		} else if len(rows) == 1 && len(rows[0]) == 3 {
			s.Superuser = rows[0][0] == "t"
			s.Replication = rows[0][1] == "t" || rows[0][2] == "t"
		}
	}
	s.ReadAt = now
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.prevAt.IsZero() {
		dt := now.Sub(l.prevAt).Seconds()
		p := l.prev
		if dt > 0 && cur.commits >= p.commits {
			s.TPS = (cur.commits - p.commits) / dt
			l.series = appendPoint(l.series, Series{Name: "transactions", Unit: "/s", Step: 2 * time.Second, From: "pg_stat_database"}, s.TPS)
			l.series = appendPoint(l.series, Series{Name: "rows read", Unit: "/s", Step: 2 * time.Second, From: "pg_stat_database"}, (cur.rowsRead-p.rowsRead)/dt)
			l.series = appendPoint(l.series, Series{Name: "rows written", Unit: "/s", Step: 2 * time.Second, From: "pg_stat_database"}, (cur.rowsWritten-p.rowsWritten)/dt)
		}
		if h, r := cur.hit-p.hit, cur.read-p.read; h+r > 0 {
			s.CacheHit = 100 * h / (h + r)
		}
	} else if cur.hit+cur.read > 0 {
		s.CacheHit = 100 * cur.hit / (cur.hit + cur.read)
	}
	l.series = appendPoint(l.series, Series{Name: "connections", Step: 2 * time.Second, Max: float64(s.Conns.Max), From: "pg_stat_activity"}, float64(s.Conns.Total))
	l.prev, l.prevAt = cur, now
	s.Ready = readiness(s)
	l.snap = s
	l.samples++
	return nil
}

// readiness is what a live copy by logical replication needs, as this
// database says it. It matches the checks the move itself runs.
func readiness(s Snapshot) []Check {
	var out []Check
	if s.InRecovery {
		out = append(out, Check{"Primary", "fail", "this is a standby", "Connect to the primary: a copy starts there."})
	}
	switch s.WALLevel {
	case "logical":
		out = append(out, Check{"wal_level", "pass", "logical", ""})
	case "":
		out = append(out, Check{"wal_level", "unknown", "not read", ""})
	default:
		out = append(out, Check{"wal_level", "fail", s.WALLevel, "Set wal_level = logical and restart the server (on RDS: rds.logical_replication = 1 in the parameter group)."})
	}
	if s.MaxSlots > 0 {
		st := "pass"
		if s.Slots >= s.MaxSlots {
			st = "fail"
		}
		out = append(out, Check{"Replication slots", st, fmt.Sprintf("%d of %d in use", s.Slots, s.MaxSlots), "Raise max_replication_slots by one."})
	}
	if s.MaxSenders > 0 {
		st := "pass"
		if s.Senders >= s.MaxSenders {
			st = "fail"
		}
		out = append(out, Check{"WAL senders", st, fmt.Sprintf("%d of %d in use", s.Senders, s.MaxSenders), "Raise max_wal_senders by one."})
	}
	switch {
	case s.Superuser || s.Replication:
		out = append(out, Check{"Replication right", "pass", "this login may replicate", ""})
	default:
		out = append(out, Check{"Replication right", "warn", "this login may not replicate", "The copy uses a login with REPLICATION (on RDS: rds_replication)."})
	}
	if s.Tables > 0 || s.NoKey > 0 {
		if s.NoKey > 0 {
			out = append(out, Check{"Primary keys", "warn", fmt.Sprintf("%d of %d tables have none", s.NoKey, s.Tables),
				"Updates and deletes on those tables are not copied live until they have a key."})
		} else {
			out = append(out, Check{"Primary keys", "pass", fmt.Sprintf("all %d tables", s.Tables), ""})
		}
	}
	return out
}

// Forwarder is the real kubectl port-forward: it waits for kubectl to say
// where it listens.
func Forwarder(ctx context.Context, args []string) (string, func(), error) {
	ctx, cancel := context.WithCancel(ctx)
	cmd := exec.CommandContext(ctx, "kubectl", args...)
	out, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return "", nil, err
	}
	errb := &limited{b: &strings.Builder{}}
	cmd.Stderr = errb
	if err := cmd.Start(); err != nil {
		cancel()
		return "", nil, err
	}
	stop := func() { cancel(); cmd.Wait() }
	found := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(out)
		for sc.Scan() {
			if m := forwardRe.FindStringSubmatch(sc.Text()); m != nil {
				select {
				case found <- m[1]:
				default:
				}
			}
		}
		io.Copy(io.Discard, out)
	}()
	select {
	case a := <-found:
		return a, stop, nil
	case <-time.After(20 * time.Second):
		stop()
		return "", nil, errors.New("kubectl did not say where it listens: " + firstLine(errb.String()))
	case <-ctx.Done():
		stop()
		return "", nil, ctx.Err()
	}
}

var forwardRe = regexp.MustCompile(`Forwarding from (127\.0\.0\.1:\d+)`)

type limited struct {
	mu sync.Mutex
	b  *strings.Builder
}

func (l *limited) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.b.Len() < 4096 {
		l.b.Write(p)
	}
	return len(p), nil
}

func (l *limited) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}
