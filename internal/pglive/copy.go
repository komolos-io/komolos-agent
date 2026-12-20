// Package pglive copies a running PostgreSQL database to another one with
// PostgreSQL's own logical replication, then cuts over with a short,
// measured pause. The same copy runs wherever the two databases are: inside
// Kubernetes (through kubectl exec) or on servers and VMs (through psql over
// the network). Only how each side is reached, and how writes are paused,
// differ; that is the caller's part.
//
//  1. The schema is copied (pg_dump --schema-only into psql). No rows.
//  2. The source publishes every table and the destination subscribes:
//     existing rows are copied while the application keeps writing, and
//     every change made during the copy is streamed after it. Rows go from
//     the source to the destination directly; the destination connects to
//     the source.
//  3. At cutover writes are paused on the source (the caller's step), the
//     last changes drain, sequences are moved, the subscription is dropped
//     and the destination is opened for writes (the caller's step). The
//     pause is measured.
//  4. Row counts are compared table by table: the source is paused, and the
//     destination is read in a snapshot taken before it takes writes.
//
// On the source the copy makes a replication role that can read the tables
// and nothing else, a publication and (through the subscription) a
// replication slot; all are removed when the copy ends. The role's password
// is made for the run, reaches the source only as a SCRAM verifier and the
// destination only on stdin, and is never printed or saved.
package pglive

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/komolos-io/komolos-agent/internal/ui"
)

// Conn runs psql and pg_dump against one side of the copy.
type Conn interface {
	// Query runs one statement and returns its rows: unaligned, tuples
	// only, tab between fields. On the source it runs read-only.
	Query(ctx context.Context, sql string) (string, error)
	// Exec runs one statement that changes the database. On the source, Copy
	// sends only statements StatementAllowed accepts.
	Exec(ctx context.Context, stmt string) error
	// ExecSecret runs a statement holding secret on stdin, so it is on no
	// command line, and takes secret out of any error.
	ExecSecret(ctx context.Context, stmt, secret string) error
	// Session runs one psql session reading SQL from in and writing rows
	// (unaligned, tuples only) to out, until in is closed.
	Session(ctx context.Context, in io.Reader, out io.Writer) error
	// DumpSchema writes the database's schema, no rows, owners or
	// privileges, as SQL.
	DumpSchema(ctx context.Context, w io.Writer) error
	// LoadSchema runs the SQL read from r.
	LoadSchema(ctx context.Context, r io.Reader) error
}

// Out is where the copy shows its steps: the plain terminal, the
// full-screen interface or a test.
type Out interface {
	Start(label, status string) ui.Progress
	Row(mark ui.Mark, label, value string)
}

// ToUI shows the copy's steps on u.
func ToUI(u *ui.UI) Out { return uiOut{u} }

type uiOut struct{ u *ui.UI }

func (o uiOut) Start(label, status string) ui.Progress { return o.u.Start(label, status) }
func (o uiOut) Row(mark ui.Mark, label, value string)  { o.u.Row(mark, label, value) }

// Result is what a copy did, for the report.
type Result struct {
	WalLevel      string       `json:"source_wal_level,omitempty"`
	Endpoint      string       `json:"replication_endpoint,omitempty"`
	SourceBytes   int64        `json:"source_bytes"`
	CopySeconds   float64      `json:"initial_copy_seconds"`
	ChangesDuring int64        `json:"changes_during_copy"`
	PauseSeconds  float64      `json:"writes_paused_seconds"`
	Sequences     int          `json:"sequences_moved"`
	Tables        []TableCheck `json:"tables"`
	Verified      string       `json:"verified"` // "match", "mismatch", "not-checked"
	CutoverDone   bool         `json:"cutover"`
}

// TableCheck compares one table's row count after cutover.
type TableCheck struct {
	Table      string `json:"table"`
	SourceRows int64  `json:"source_rows"`
	DestRows   int64  `json:"dest_rows"`
}

// Copy is one live copy of one database.
type Copy struct {
	Source, Dest Conn
	// Name is the source as the engineer knows it, for messages:
	// "StatefulSet/postgres" or "db1.internal:5432/shop".
	Name string
	// Database is the database name on both sides.
	Database string
	// Endpoint gives the address the destination connects to for the
	// source. It runs once, when replication starts; it may create
	// something on the source (a NodePort Service) that the caller removes.
	Endpoint func(ctx context.Context) (host string, port int, err error)
	// ConnOptions are added to the subscription's connection string, such
	// as sslmode=require.
	ConnOptions map[string]string
	// Lease names this run on the source's publication while it runs
	// ("3f9a1c2b by timi@laptop pid 4242 since ..."), so a second run against
	// the same database stops instead of replacing this one. Empty writes
	// none. See SafeLease for what it may hold.
	Lease string
	Poll  time.Duration
	Out   Out
	Result

	password string
	tables   []string
}

// Step is the caller's part of a cutover: pausing writes on the source, or
// opening the destination for them. Run returns what to show when done.
type Step struct {
	Label, Status string
	Run           func(ctx context.Context, p ui.Progress) (string, error)
}

// ErrNoSession is returned by Check when the first query cannot run: the
// side cannot be reached or signed in to.
var ErrNoSession = errors.New("cannot run a query")

// WalLevelError is Check's answer when the source cannot stream changes.
type WalLevelError struct{ Name, Level string }

func (e WalLevelError) Error() string {
	return fmt.Sprintf("%s runs with wal_level=%s; live copy needs wal_level=logical. Set wal_level = logical and restart the database once, then run again", e.Name, e.Level)
}

// RLSError is Check's answer when tables have row-level security, which the
// read-only replication role cannot see past.
type RLSError struct {
	Name   string
	Tables []string
}

func (e RLSError) Error() string {
	return fmt.Sprintf("%s: row-level security is on for %s, so the replication role (which reads only) cannot copy every row. Move these tables with a database tool, or turn row-level security off for the move",
		e.Name, strings.Join(e.Tables, ", "))
}

// LeaseError is Check's answer when another run's copy holds the source's
// publication: replacing it would break that copy.
type LeaseError struct{ Name, Holder string }

func (e LeaseError) Error() string {
	return fmt.Sprintf("another komolos run is copying %s: run %s. Stop it there first. If that run is gone, remove what it left: on the source DROP PUBLICATION %s; DROP OWNED BY %s; DROP ROLE %s; and on its destination DROP SUBSCRIPTION %s;",
		e.Name, e.Holder, PubName, ReplRole, ReplRole, SubName)
}

// Check reads what the copy needs from the source, read-only. Warnings are
// things the copy works around or the engineer should know.
func (c *Copy) Check(ctx context.Context) (warns []string, err error) {
	wl, err := c.Source.Query(ctx, SQLWalLevel)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrNoSession, err)
	}
	c.WalLevel = wl
	if wl != "logical" {
		return nil, WalLevelError{c.Name, wl}
	}
	size, err := c.Source.Query(ctx, SQLUserBytes)
	if err != nil {
		return nil, err
	}
	c.SourceBytes, _ = strconv.ParseInt(size, 10, 64)
	if rls, err := c.Source.Query(ctx, sqlRLSTables); err == nil && rls != "" {
		return nil, RLSError{c.Name, SplitLines(rls)}
	}
	if c.Lease != "" && !SafeLease(c.Lease) {
		return nil, errors.New("run lease holds characters the copy does not write: " + strconv.Quote(c.Lease))
	}
	if lease, err := c.Source.Query(ctx, sqlLease); err == nil {
		if holder, ok := strings.CutPrefix(lease, "pub:komolos run "); ok && holder != c.Lease {
			return nil, LeaseError{c.Name, holder}
		} else if strings.HasPrefix(lease, "pub:") {
			warns = append(warns, "a publication "+PubName+" left by an earlier copy is on the source; it is replaced when the copy starts")
		}
	}
	if nopk, err := c.Source.Query(ctx, sqlNoPK); err == nil && nopk != "" {
		warns = append(warns, "tables without a primary key replicate inserts only; updates and deletes to them fail during the copy: "+strings.Join(SplitLines(nopk), ", "))
	}
	return warns, nil
}

func (c *Copy) sourceChange(ctx context.Context, stmt string) error {
	if !StatementAllowed(stmt) {
		return errors.New("refused: statement on the source database is not one the copy makes")
	}
	return c.Source.Exec(ctx, stmt)
}

func (c *Copy) poll() time.Duration {
	if c.Poll == 0 {
		return 2 * time.Second
	}
	return c.Poll
}

// Sync copies the schema, starts replication and waits until the
// destination has every row and keeps up with new writes. On error the
// caller runs DropSubscription and Cleanup.
func (c *Copy) Sync(ctx context.Context) error {
	if err := c.copySchema(ctx); err != nil {
		return err
	}
	if err := c.startReplication(ctx); err != nil {
		return err
	}
	if err := c.waitCopied(ctx); err != nil {
		return err
	}
	return c.catchUp(ctx)
}

func (c *Copy) copySchema(ctx context.Context) error {
	l := c.Out.Start("Schema", "copying")
	pr, pw := io.Pipe()
	srcErr := make(chan error, 1)
	go func() {
		err := c.Source.DumpSchema(ctx, pw)
		pw.CloseWithError(err)
		srcErr <- err
	}()
	dstErr := c.Dest.LoadSchema(ctx, pr)
	pr.CloseWithError(io.ErrClosedPipe)
	if err := <-srcErr; err != nil {
		l.Done(ui.Fail, "could not read the schema")
		return fmt.Errorf("pg_dump on source: %w", err)
	}
	if dstErr != nil {
		l.Done(ui.Fail, "could not create the schema")
		return fmt.Errorf("schema on destination: %w", dstErr)
	}
	tables, err := c.Source.Query(ctx, SQLTableList)
	if err != nil {
		l.Done(ui.Fail, firstLine(err.Error()))
		return err
	}
	c.tables = SplitLines(tables)
	l.Done(ui.OK, plural(len(c.tables), "table"))
	return nil
}

// UnreachableError means the destination could not connect to the source.
// Carrying the copy between two databases that cannot reach each other
// needs a node agent, which is not in this build.
type UnreachableError struct {
	Endpoint string
	Reason   string
	HBA      bool // the source refused the replication role in pg_hba.conf
}

func (e UnreachableError) Error() string {
	if e.HBA {
		return fmt.Sprintf("the source at %s turned the destination away (pg_hba.conf has no line for role %s from the destination's address). Add one, for example: host <database> %s <destination address>/32 scram-sha-256, reload PostgreSQL, then run again",
			e.Endpoint, ReplRole, ReplRole)
	}
	return fmt.Sprintf("the destination cannot reach the source at %s (%s). Open that path (firewall, listen_addresses) or give an address the destination can reach. Carrying the copy between databases that cannot reach each other needs a node agent, which is not in this build",
		e.Endpoint, e.Reason)
}

// classifyConnect turns CREATE SUBSCRIPTION's error into an
// UnreachableError when it is about the connection.
func classifyConnect(endpoint string, err error) error {
	s := err.Error()
	if strings.Contains(s, "pg_hba.conf") {
		return UnreachableError{Endpoint: endpoint, HBA: true}
	}
	for _, k := range []string{"Connection refused", "timeout expired", "No route to host", "Network is unreachable",
		"could not translate host name", "could not connect", "Connection timed out", "Name or service not known"} {
		if strings.Contains(s, k) {
			return UnreachableError{Endpoint: endpoint, Reason: strings.ToLower(k)}
		}
	}
	return err
}

func (c *Copy) startReplication(ctx context.Context) error {
	l := c.Out.Start("Replication", "opening a path from destination to source")
	host, port, err := c.Endpoint(ctx)
	if err != nil {
		l.Done(ui.Fail, firstLine(err.Error()))
		return err
	}
	c.Result.Endpoint = fmt.Sprintf("%s:%d", host, port)
	// A role or publication left by an interrupted run is replaced.
	for _, stmt := range []string{SQLDropPublication, SQLDropRole} {
		if err := c.sourceChange(ctx, stmt); err != nil {
			l.Done(ui.Fail, firstLine(err.Error()))
			return err
		}
	}
	c.password = NewPassword()
	verifier, err := SCRAMVerifier(c.password)
	if err != nil {
		l.Done(ui.Fail, "could not make the replication password")
		return err
	}
	for _, stmt := range []string{CreateRoleSQL(verifier), SQLGrantRead} {
		if err := c.sourceChange(ctx, stmt); err != nil {
			l.Done(ui.Fail, "could not create the replication role")
			return fmt.Errorf("replication role on source: %w", err)
		}
	}
	if err := c.sourceChange(ctx, SQLCreatePublication); err != nil {
		l.Done(ui.Fail, firstLine(err.Error()))
		return fmt.Errorf("create publication on source: %w", err)
	}
	if c.Lease != "" {
		if err := c.sourceChange(ctx, LeaseSQL(c.Lease)); err != nil {
			l.Done(ui.Fail, firstLine(err.Error()))
			return fmt.Errorf("mark the publication with this run: %w", err)
		}
	}
	conn := fmt.Sprintf("host=%s port=%d user=%s password=%s dbname=%s connect_timeout=10", host, port, ReplRole, c.password, c.Database)
	for _, k := range sortedKeys(c.ConnOptions) {
		conn += " " + k + "=" + c.ConnOptions[k]
	}
	err = c.Dest.ExecSecret(ctx, "CREATE SUBSCRIPTION "+SubName+" CONNECTION "+Quote(conn)+" PUBLICATION "+PubName+" WITH (copy_data = true, streaming = on)", c.password)
	if err != nil {
		err = classifyConnect(c.Result.Endpoint, err)
		var ue UnreachableError
		if errors.As(err, &ue) {
			l.Done(ui.Fail, "destination could not connect to "+c.Result.Endpoint)
			return err
		}
		l.Done(ui.Fail, "could not subscribe on the destination")
		return fmt.Errorf("create subscription (destination must reach %s): %w", c.Result.Endpoint, err)
	}
	l.Done(ui.OK, "streaming from "+c.Result.Endpoint)
	return nil
}

// waitCopied waits for the first copy of every table, with the application
// still writing.
func (c *Copy) waitCopied(ctx context.Context) error {
	l := c.Out.Start("Copying rows", "starting")
	start := time.Now()
	changes0, _ := c.Source.Query(ctx, SQLChanges)
	base, _ := strconv.ParseInt(changes0, 10, 64)
	lastChanges, lastAt := base, time.Now()
	rate := 0.0
	for {
		select {
		case <-ctx.Done():
			l.Done(ui.Fail, "interrupted")
			return ctx.Err()
		case <-time.After(c.poll()):
		}
		states, err := c.Dest.Query(ctx, sqlSubStates)
		if err != nil {
			continue
		}
		ready, total := 0, 0
		for _, line := range SplitLines(states) {
			st, n, _ := strings.Cut(line, "\t")
			k, _ := strconv.Atoi(n)
			total += k
			if st == "r" || st == "s" {
				ready += k
			}
		}
		srcBytes, _ := c.Source.Query(ctx, SQLUserBytes)
		dstBytes, _ := c.Dest.Query(ctx, SQLUserBytes)
		sb, _ := strconv.ParseInt(srcBytes, 10, 64)
		dbb, _ := strconv.ParseInt(dstBytes, 10, 64)
		if sb > 0 {
			c.SourceBytes = sb
		}
		ch, _ := c.Source.Query(ctx, SQLChanges)
		cn, _ := strconv.ParseInt(ch, 10, 64)
		if dt := time.Since(lastAt).Seconds(); dt > 0 && cn >= lastChanges {
			rate = float64(cn-lastChanges) / dt
		}
		lastChanges, lastAt = cn, time.Now()
		c.ChangesDuring = cn - base
		shown := dbb
		if shown > sb && sb > 0 {
			shown = sb
		}
		writing := ""
		if rate > 0.5 {
			writing = fmt.Sprintf("  ·  source still writing %s changes/s", HumanInt(int64(rate+0.5)))
		}
		l.Set(fmt.Sprintf("%s of %s  ·  %d of %d tables done%s", ui.Bytes(shown), ui.Bytes(sb), ready, total, writing))
		// An empty database has nothing to copy: done at once.
		if (total > 0 && ready == total) || (total == 0 && len(c.tables) == 0) {
			break
		}
	}
	c.CopySeconds = time.Since(start).Seconds()
	l.Done(ui.OK, fmt.Sprintf("%s in %s  ·  %s changes made during the copy", ui.Bytes(c.SourceBytes), ui.Duration(time.Since(start)), HumanInt(c.ChangesDuring)))
	return nil
}

func (c *Copy) catchUp(ctx context.Context) error {
	l := c.Out.Start("Catching up", "applying changes made during the copy")
	for {
		lag, err := c.Source.Query(ctx, sqlLag)
		if err == nil {
			n, _ := strconv.ParseInt(lag, 10, 64)
			if n >= 0 && n < 1<<20 {
				l.Done(ui.OK, "in sync  ·  behind by "+ui.Bytes(n))
				return nil
			}
			if n >= 0 {
				l.Set("behind by " + ui.Bytes(n))
			}
		}
		select {
		case <-ctx.Done():
			l.Done(ui.Fail, "interrupted")
			return ctx.Err()
		case <-time.After(c.poll()):
		}
	}
}

// Lag is how far the destination is behind the source, in bytes of WAL;
// -1 when there is no replication.
func (c *Copy) Lag(ctx context.Context) (int64, error) {
	out, err := c.Source.Query(ctx, sqlLag)
	if err != nil {
		return -1, err
	}
	return strconv.ParseInt(out, 10, 64)
}

// Cutover pauses writes with pause, drains, moves sequences, stops
// replication, opens a snapshot on the destination, runs open (which lets
// the destination take writes), measures the pause and compares row counts.
// When pause or anything before open fails, the error says so and the
// caller undoes the pause.
func (c *Copy) Cutover(ctx context.Context, pause, open Step) error {
	if c.tables == nil {
		tables, err := c.Source.Query(ctx, SQLTableList)
		if err != nil {
			return err
		}
		c.tables = SplitLines(tables)
	}

	// 1. Pause writes: the caller's step.
	l := c.Out.Start(pause.Label, pause.Status)
	pauseStart := time.Now()
	done, err := pause.Run(ctx, l)
	if err != nil {
		l.Done(ui.Fail, firstLine(err.Error()))
		return err
	}
	l.Done(ui.OK, done)

	// 2. Drain: wait until the destination has confirmed every change.
	l = c.Out.Start("Drain", "applying the last changes")
	lsn, err := c.Source.Query(ctx, sqlCurrentLSN)
	if err != nil {
		l.Done(ui.Fail, firstLine(err.Error()))
		return err
	}
	deadline := time.Now().Add(2 * time.Minute)
	for {
		ok, err := c.Source.Query(ctx, fmt.Sprintf(sqlSlotFlushed, lsn))
		if err == nil && ok == "t" {
			break
		}
		if time.Now().After(deadline) {
			l.Done(ui.Fail, "destination did not catch up within 2 minutes")
			return errors.New("drain timed out")
		}
		select {
		case <-ctx.Done():
			l.Done(ui.Fail, "interrupted")
			return ctx.Err()
		case <-time.After(300 * time.Millisecond):
		}
	}
	l.Done(ui.OK, "every change applied")

	// 3. Sequences, then stop replicating.
	l = c.Out.Start("Sequences", "moving")
	seqs, err := c.Source.Query(ctx, sqlSequences)
	if err != nil {
		l.Done(ui.Fail, firstLine(err.Error()))
		return err
	}
	var sets []string
	for _, line := range SplitLines(seqs) {
		name, val, _ := strings.Cut(line, "\t")
		if _, err := strconv.ParseInt(val, 10, 64); err != nil {
			continue
		}
		sets = append(sets, fmt.Sprintf("SELECT setval(%s, %s, true);", Quote(name), val))
	}
	if len(sets) > 0 {
		if err := c.Dest.Exec(ctx, strings.Join(sets, " ")); err != nil {
			l.Done(ui.Fail, firstLine(err.Error()))
			return err
		}
	}
	c.Sequences = len(sets)
	if err := c.Dest.Exec(ctx, "DROP SUBSCRIPTION IF EXISTS "+SubName); err != nil {
		l.Done(ui.Fail, firstLine(err.Error()))
		return err
	}
	l.Done(ui.OK, plural(len(sets), "sequence")+" moved  ·  replication stopped")

	// 4. Snapshot the destination before anything writes to it, then open
	// it. Counting happens after, so it does not add to the pause.
	snap, err := c.openSnapshot(ctx)
	if err != nil {
		return err
	}
	defer snap.close()

	l = c.Out.Start(open.Label, open.Status)
	done, err = open.Run(ctx, l)
	if err != nil {
		l.Done(ui.Fail, firstLine(err.Error()))
		return err
	}
	c.PauseSeconds = time.Since(pauseStart).Seconds()
	c.CutoverDone = true
	l.Done(ui.OK, done)
	c.Out.Row(ui.OK, "Writes paused", fmt.Sprintf("%.1f s", c.PauseSeconds))

	c.verify(ctx, snap)
	return nil
}

// verify counts rows: the source is paused, the destination is read in the
// snapshot.
func (c *Copy) verify(ctx context.Context, snap *snapshot) {
	l := c.Out.Start("Verify", "counting rows on both sides")
	var mu sync.Mutex
	var wg sync.WaitGroup
	srcCounts := map[string]int64{}
	var srcErr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		for _, t := range c.tables {
			out, err := c.Source.Query(ctx, "SELECT count(*) FROM "+t)
			mu.Lock()
			if err != nil && srcErr == nil {
				srcErr = err
			}
			n, _ := strconv.ParseInt(out, 10, 64)
			srcCounts[t] = n
			mu.Unlock()
		}
	}()
	dstCounts := map[string]int64{}
	var dstErr error
	for i, t := range c.tables {
		l.Set(fmt.Sprintf("%d of %d tables", i+1, len(c.tables)))
		n, err := snap.count(t)
		if err != nil {
			dstErr = err
			break
		}
		dstCounts[t] = n
	}
	wg.Wait()
	if srcErr != nil || dstErr != nil {
		c.Verified = "not-checked"
		l.Done(ui.Warn, "could not count rows")
		return
	}
	c.Verified = "match"
	var rows int64
	for _, t := range c.tables {
		c.Tables = append(c.Tables, TableCheck{Table: t, SourceRows: srcCounts[t], DestRows: dstCounts[t]})
		rows += srcCounts[t]
		if srcCounts[t] != dstCounts[t] {
			c.Verified = "mismatch"
		}
	}
	if c.Verified == "match" {
		l.Done(ui.OK, fmt.Sprintf("%s  ·  %s rows match", plural(len(c.tables), "table"), HumanInt(rows)))
		return
	}
	var bad []string
	for _, t := range c.Tables {
		if t.SourceRows != t.DestRows {
			bad = append(bad, fmt.Sprintf("%s %d vs %d", t.Table, t.SourceRows, t.DestRows))
		}
	}
	l.Done(ui.Fail, "row counts differ: "+strings.Join(bad, ", "))
}

// DropSubscription stops replication on the destination, if it started.
// The rows already copied stay.
func (c *Copy) DropSubscription() {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	_ = c.Dest.Exec(ctx, "DROP SUBSCRIPTION IF EXISTS "+SubName)
}

// Cleanup removes the publication and the replication role from the source.
// It returns an error when the role could not be dropped, so the caller can
// tell the engineer to drop it.
func (c *Copy) Cleanup() error {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	_ = c.sourceChange(ctx, SQLDropPublication)
	if err := c.sourceChange(ctx, SQLDropRole); err != nil {
		return fmt.Errorf("role %s was not dropped (%s). Drop it yourself: DROP OWNED BY %s; DROP ROLE %s;", ReplRole, firstLine(err.Error()), ReplRole, ReplRole)
	}
	return nil
}

/* ---------- destination snapshot ---------- */

// snapshot is one psql session on the destination holding a REPEATABLE READ
// transaction opened before the destination takes writes.
type snapshot struct {
	in     io.WriteCloser
	out    *bufio.Reader
	done   chan error
	cancel context.CancelFunc
}

func (c *Copy) openSnapshot(ctx context.Context) (*snapshot, error) {
	ctx, cancel := context.WithCancel(ctx)
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	s := &snapshot{in: inW, out: bufio.NewReader(outR), done: make(chan error, 1), cancel: cancel}
	go func() {
		err := c.Dest.Session(ctx, inR, outW)
		outW.CloseWithError(err)
		s.done <- err
	}()
	if _, err := io.WriteString(inW, "BEGIN ISOLATION LEVEL REPEATABLE READ;\nSELECT 'komolos-snapshot';\n"); err != nil {
		cancel()
		return nil, err
	}
	for {
		line, err := s.out.ReadString('\n')
		if err != nil {
			cancel()
			return nil, fmt.Errorf("open snapshot on destination: %w", err)
		}
		if strings.TrimSpace(line) == "komolos-snapshot" {
			return s, nil
		}
	}
}

func (s *snapshot) count(table string) (int64, error) {
	if _, err := io.WriteString(s.in, "SELECT 'n=' || count(*) FROM "+table+";\n"); err != nil {
		return 0, err
	}
	for {
		line, err := s.out.ReadString('\n')
		if err != nil {
			return 0, err
		}
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "n=") {
			return strconv.ParseInt(line[2:], 10, 64)
		}
	}
}

func (s *snapshot) close() {
	_, _ = io.WriteString(s.in, "COMMIT;\n\\q\n")
	_ = s.in.Close()
	select {
	case <-s.done:
	case <-time.After(5 * time.Second):
		s.cancel()
	}
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	return s
}

func plural(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return strconv.Itoa(n) + " " + noun + "s"
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
