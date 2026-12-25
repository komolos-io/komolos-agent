// Package mysql moves one database from a MySQL or MariaDB server to another
// of the same engine while the application keeps writing.
//
// It wraps the engines' own tools and nothing else:
//
//  1. mysqldump (or mariadb-dump) runs on the destination server and reads one
//     consistent snapshot straight from the source, with the binary log
//     position of that snapshot,
//  2. the engine's own replication streams every change made since that
//     position,
//  3. at cutover the source is set read-only, the last changes drain, and the
//     destination is ready. Writes pause only for that window, and the pause
//     is measured,
//  4. rows are counted table by table: the source is quiet, and the
//     destination is read in a snapshot opened before it is handed over.
//
// The source is changed in two ways only, both listed before the engineer
// starts: a replication user, dropped at the end, and read-only mode at
// cutover, kept as the fallback with the command to undo it.
package mysql

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/komolos-io/komolos-agent/internal/dbcheck"
	"github.com/komolos-io/komolos-agent/internal/ui"
)

const replUser = "komolos_repl"

const systemSchemas = "('mysql','sys','information_schema','performance_schema')"

// Move is one database move.
type Move struct {
	Source, Dest *Server
	Host         Host // the destination server's shell
	Database     string
	// SourceHost and SourcePort are the source as the destination reaches it.
	SourceHost string
	SourcePort int
	// AllowPlaintext lets data cross the network unencrypted when the source
	// offers no TLS.
	AllowPlaintext bool
	// PauseWholeServer accepts that read-only mode at cutover also stops
	// writes to the source's other databases.
	PauseWholeServer bool
	Checksum         bool // also compare CHECKSUM TABLE for every table
	Poll             time.Duration
	UI               *ui.UI
	Now              func() time.Time

	tools     Tools
	password  string
	userMade  bool
	replSet   bool
	tableList []string
	Report    Report
}

// Report is what the run did, saved as report.json. It holds no secrets.
type Report struct {
	Engine        string          `json:"engine"`
	Database      string          `json:"database"`
	Source        string          `json:"source"`
	SourceVersion string          `json:"source_version"`
	Destination   string          `json:"destination"`
	DestVersion   string          `json:"destination_version"`
	CopiedFrom    string          `json:"copy_ran_on"`
	Encrypted     bool            `json:"encrypted"`
	StartedAt     time.Time       `json:"started_at"`
	FinishedAt    time.Time       `json:"finished_at"`
	SourceBytes   int64           `json:"source_bytes"`
	CopySeconds   float64         `json:"initial_copy_seconds"`
	PauseSeconds  float64         `json:"writes_paused_seconds"`
	CutoverAt     Position        `json:"cutover_position"`
	CutoverDone   bool            `json:"cutover"`
	Tables        []TableCheck    `json:"tables"`
	Events        int             `json:"events_moved"`
	Verified      string          `json:"verified"` // "match", "mismatch", "not-checked"
	Undo          string          `json:"undo,omitempty"`
	Checks        []dbcheck.Check `json:"checks"`
	Audit         []AuditEntry    `json:"source_changes_made"`
	Error         string          `json:"error,omitempty"`
}

// TableCheck compares one table after cutover.
type TableCheck struct {
	Table          string `json:"table"`
	SourceRows     int64  `json:"source_rows"`
	DestRows       int64  `json:"dest_rows"`
	SourceChecksum string `json:"source_checksum,omitempty"`
	DestChecksum   string `json:"dest_checksum,omitempty"`
}

// AuditEntry is one change made on the source.
type AuditEntry struct {
	At   time.Time `json:"at"`
	What string    `json:"what"`
	Undo string    `json:"undo"`
	OK   bool      `json:"ok"`
}

// SourceChange is one change the run will make on the source.
type SourceChange struct{ What, Why, Undo string }

// Changes lists every change to the source before anything runs.
func (m *Move) Changes() []SourceChange {
	return []SourceChange{
		{"User " + replUser + " (read " + m.Database + ", follow the binary log)",
			"the destination signs in as it; it cannot change your data. Its password is made for this run and never shown or saved",
			"dropped when the run ends"},
		{"A brief global read lock when the copy starts",
			"ties the snapshot to one place in the binary log; writes wait for it, usually well under a second. A long-running query makes the wait longer",
			"released by itself"},
		{"Read-only mode on the whole server at cutover",
			"pauses writes so the last changes drain; asked again before it happens",
			m.undoReadOnly()},
	}
}

func (m *Move) undoReadOnly() string {
	if m.Source.MariaDB() {
		return "SET GLOBAL read_only = OFF;"
	}
	return "SET GLOBAL super_read_only = OFF; SET GLOBAL read_only = OFF;"
}

/* ---------- checks ---------- */

// Check reads both servers and says what would stop the move. It writes
// nothing.
func (m *Move) Check(ctx context.Context) ([]dbcheck.Check, error) {
	if m.Now == nil {
		m.Now = time.Now
	}
	if m.Poll == 0 {
		m.Poll = 2 * time.Second
	}
	if strings.ContainsAny(m.Dest.Target.Password(), "\r\n") {
		return nil, errors.New("the destination password contains a line break, which client option files cannot hold")
	}
	for _, s := range []*Server{m.Source, m.Dest} {
		if err := s.Load(ctx); err != nil {
			return nil, fmt.Errorf("%s: %w", s.Target.Address(), err)
		}
	}
	var out []dbcheck.Check
	add := func(name string, ok bool, bad dbcheck.Status, good, detail, fix string, source bool) {
		if ok {
			out = append(out, dbcheck.Check{Name: name, Status: dbcheck.Pass, Detail: good})
			return
		}
		out = append(out, dbcheck.Check{Name: name, Status: bad, Detail: detail, Fix: fix, SourceChange: source})
	}
	s, d := m.Source, m.Dest
	db := quote(m.Database)

	sameFamily := s.MariaDB() == d.MariaDB()
	add("Engine", sameFamily, dbcheck.Fail, "both run "+s.engine(),
		"the source is "+s.engine()+" and the destination is "+d.engine(), "move to the same engine first; change engines as a separate step", false)
	add("Version", d.version()/100 >= s.version()/100, dbcheck.Fail, s.versionText()+" to "+d.versionText(),
		"the destination runs "+d.versionText()+", older than the source's "+s.versionText(), "upgrade the destination", false)
	if !sameFamily {
		return out, nil
	}
	add("Binary log", s.on("log_bin"), dbcheck.Fail, "on", "log_bin is off", "set log_bin and restart the source", true)
	add("Binary log format", strings.EqualFold(s.Vars["binlog_format"], "ROW"), dbcheck.Fail, "ROW",
		"binlog_format is "+s.Vars["binlog_format"], "set binlog_format = ROW and reconnect the application", true)
	if v := s.Vars["binlog_row_image"]; v != "" {
		add("Row image", strings.EqualFold(v, "FULL"), dbcheck.Fail, "FULL", "binlog_row_image is "+v, "set binlog_row_image = FULL", true)
	}
	add("Server IDs", s.Vars["server_id"] != d.Vars["server_id"] && s.Vars["server_id"] != "0" && d.Vars["server_id"] != "0", dbcheck.Fail, "different",
		"both servers must have their own non-zero server_id ("+s.Vars["server_id"]+" and "+d.Vars["server_id"]+")", "set another server_id on the destination", false)
	if g := s.Vars["gtid_mode"]; g != "" {
		add("GTID mode", strings.EqualFold(g, d.Vars["gtid_mode"]), dbcheck.Fail, g+" on both",
			"gtid_mode is "+g+" on the source and "+d.Vars["gtid_mode"]+" on the destination", "set gtid_mode = "+g+" on the destination", false)
	}
	add("Table name case", s.Vars["lower_case_table_names"] == d.Vars["lower_case_table_names"], dbcheck.Fail, "same on both",
		"lower_case_table_names is "+s.Vars["lower_case_table_names"]+" and "+d.Vars["lower_case_table_names"], "install the destination with the source's setting; it cannot be changed later", false)
	add("Writable", !d.on("read_only"), dbcheck.Fail, "the destination takes writes", "the destination is read-only", "SET GLOBAL read_only = OFF on the destination", false)
	add("Encryption", s.tls(), map[bool]dbcheck.Status{true: dbcheck.Warn, false: dbcheck.Fail}[m.AllowPlaintext], "the source offers TLS, so the copy and the stream use it",
		"the source offers no TLS, so data would cross the network unencrypted", "turn on TLS on the source, or pass --allow-plaintext on a private link", true)
	if ret, ok := retention(s.Vars); ok {
		add("Log retention", ret == 0 || ret >= 24*time.Hour, dbcheck.Warn, retentionText(ret),
			"kept for "+days(ret)+"; if the copy takes longer, the stream cannot start", "raise it for the move (binlog_expire_logs_seconds)", true)
	}

	n, err := s.Query(ctx, "SELECT COUNT(*) FROM information_schema.schemata WHERE schema_name = "+db)
	if err != nil {
		return nil, err
	}
	if atoi(n) == 0 {
		return nil, fmt.Errorf("the source has no database named %s", m.Database)
	}
	if m.tableList, err = m.tables(ctx, s); err != nil {
		return nil, err
	}
	add("Tables", len(m.tableList) > 0, dbcheck.Fail, strconv.Itoa(len(m.tableList)), "no tables to move", "", false)

	named := func(q string) (string, error) {
		o, err := s.Query(ctx, q)
		return strings.Join(lines(o), ", "), err
	}
	eng, err := named("SELECT table_name FROM information_schema.tables WHERE table_type = 'BASE TABLE' AND table_schema = " + db + " AND engine <> 'InnoDB' ORDER BY 1")
	if err != nil {
		return nil, err
	}
	add("Storage engine", eng == "", dbcheck.Fail, "InnoDB for every table",
		"not InnoDB, so a live copy could be inconsistent: "+eng, "ALTER TABLE … ENGINE=InnoDB for each", true)
	pk, err := named("SELECT t.table_name FROM information_schema.tables t WHERE t.table_type = 'BASE TABLE' AND t.table_schema = " + db +
		" AND NOT EXISTS (SELECT 1 FROM information_schema.table_constraints c WHERE c.table_schema = t.table_schema AND c.table_name = t.table_name AND c.constraint_type = 'PRIMARY KEY') ORDER BY 1")
	if err != nil {
		return nil, err
	}
	add("Primary keys", pk == "", dbcheck.Warn, "every table has one",
		"none on: "+pk+". Changes still stream, but each update or delete there scans the whole table", "add a primary key to large tables", true)
	others, err := named("SELECT schema_name FROM information_schema.schemata WHERE schema_name NOT IN " + systemSchemas + " AND schema_name <> " + db + " ORDER BY 1")
	if err != nil {
		return nil, err
	}
	add("Other databases", others == "", map[bool]dbcheck.Status{true: dbcheck.Warn, false: dbcheck.Fail}[m.PauseWholeServer], "none on the source server",
		"cutover makes the whole source server read-only, which also stops writes to: "+others, "pass --pause-whole-server if that is acceptable", false)
	// Read-only mode does not stop accounts with admin rights, so an
	// application using one could write after the cutover.
	admins, err := named("SELECT DISTINCT p.user FROM information_schema.processlist p JOIN information_schema.user_privileges g ON g.grantee LIKE CONCAT('\\'', p.user, '\\'@%') WHERE p.db = " + db +
		" AND p.id <> CONNECTION_ID() AND g.privilege_type IN ('SUPER', 'CONNECTION_ADMIN', 'CONNECTION ADMIN', 'READ_ONLY ADMIN', 'READ ONLY ADMIN') ORDER BY 1")
	if err != nil {
		return nil, err
	}
	add("App account", admins == "", dbcheck.Fail, "no connected account can write past read-only mode",
		"connected to "+m.Database+" with admin rights, so read-only mode would not stop its writes: "+admins, "give the application an ordinary account, or close that session", true)
	def, err := named("SELECT DISTINCT definer FROM (SELECT definer FROM information_schema.routines WHERE routine_schema = " + db +
		" UNION SELECT definer FROM information_schema.views WHERE table_schema = " + db +
		" UNION SELECT definer FROM information_schema.triggers WHERE trigger_schema = " + db +
		" UNION SELECT definer FROM information_schema.events WHERE event_schema = " + db + ") x ORDER BY 1")
	if err != nil {
		return nil, err
	}
	add("User accounts", def == "", dbcheck.Warn, "none referenced by views, routines or triggers",
		"accounts and grants are not copied; views, routines, triggers or events run as "+def, "create these accounts, and the application's, on the destination", false)

	// Tables, not the database itself: an empty one is fine.
	n, err = d.Query(ctx, "SELECT (SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = "+db+") + (SELECT COUNT(*) FROM information_schema.routines WHERE routine_schema = "+db+")")
	if err != nil {
		return nil, err
	}
	add("Destination empty", atoi(n) == 0, dbcheck.Fail, "no "+m.Database+" there yet",
		m.Database+" already holds objects on the destination", "remove them yourself, or point at another server", false)
	r, err := d.Replica(ctx)
	if err != nil {
		return nil, err
	}
	add("Not a replica", !r.Configured, dbcheck.Fail, "the destination follows no other server", "the destination already replicates from another server", "use a server that is not a replica", false)
	if d.MariaDB() {
		f := d.Vars["replicate_wild_do_table"]
		add("Replication filter", f == "", dbcheck.Fail, "none set", "the destination has replicate_wild_do_table = "+f, "clear it", false)
	}
	if sp, dp := atoi(s.Vars["max_allowed_packet"]), atoi(d.Vars["max_allowed_packet"]); dp < sp {
		add("Packet size", false, dbcheck.Warn, "", "max_allowed_packet is smaller on the destination, so a very large row could fail", "SET GLOBAL max_allowed_packet = "+strconv.FormatInt(sp, 10)+" on the destination", false)
	}
	m.tools, err = m.Host.tools(ctx, d.MariaDB())
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	add("Copy tools", err == nil, dbcheck.Fail, m.tools.Dump+" on "+m.Host.String(), msg, "", false)

	sz, err := s.Query(ctx, m.sizeSQL())
	if err != nil {
		return nil, err
	}
	m.Report.SourceBytes = atoi(sz)
	m.Report.Engine, m.Report.Database = s.engine(), m.Database
	m.Report.Source, m.Report.SourceVersion = s.Target.Address(), s.versionText()
	m.Report.Destination, m.Report.DestVersion = d.Target.Address(), d.versionText()
	m.Report.CopiedFrom, m.Report.Encrypted = m.Host.String(), s.tls()
	m.Report.Checks, m.Report.Verified = out, "not-checked"
	return out, nil
}

func retention(v map[string]string) (time.Duration, bool) {
	if x := v["binlog_expire_logs_seconds"]; x != "" && x != "0" {
		return time.Duration(atoi(x)) * time.Second, true
	}
	if x := v["expire_logs_days"]; x != "" {
		f, _ := strconv.ParseFloat(x, 64)
		return time.Duration(f * 24 * float64(time.Hour)), true
	}
	return 0, v["binlog_expire_logs_seconds"] != ""
}

func days(d time.Duration) string {
	if d >= 48*time.Hour {
		return fmt.Sprintf("%d days", int(d.Hours()/24))
	}
	return ui.Duration(d)
}

func retentionText(d time.Duration) string {
	if d == 0 {
		return "kept until removed by hand"
	}
	return "kept for " + days(d)
}

func (m *Move) sizeSQL() string {
	pre := ""
	if !m.Source.MariaDB() && m.Source.version() >= 80000 {
		pre = "SET SESSION information_schema_stats_expiry = 0;\n"
	}
	return pre + "SELECT COALESCE(SUM(data_length + index_length), 0) FROM information_schema.tables WHERE table_schema = " + quote(m.Database)
}

func (m *Move) tables(ctx context.Context, s *Server) ([]string, error) {
	out, err := s.Query(ctx, "SELECT table_name FROM information_schema.tables WHERE table_type = 'BASE TABLE' AND table_schema = "+quote(m.Database)+" ORDER BY table_name")
	return lines(out), err
}

var intWidth = regexp.MustCompile(`\b((?:tiny|small|medium|big)?int)\(\d+\)`)

// fingerprint is the shape of the database's tables: columns and indexes.
func (m *Move) fingerprint(ctx context.Context, s *Server) (string, error) {
	db := quote(m.Database)
	out, err := s.Query(ctx, "SELECT table_name, ordinal_position, column_name, column_type, is_nullable FROM information_schema.columns WHERE table_schema = "+db+" ORDER BY table_name, ordinal_position;\n"+
		"SELECT table_name, index_name, seq_in_index, column_name, non_unique FROM information_schema.statistics WHERE table_schema = "+db+" ORDER BY table_name, index_name, seq_in_index")
	if err != nil {
		return "", err
	}
	// Integer display widths went away in MySQL 8 and change nothing.
	h := sha256.Sum256([]byte(intWidth.ReplaceAllString(out, "$1")))
	return hex.EncodeToString(h[:8]), nil
}

/* ---------- source changes ---------- */

// change runs one change on the source and records it. sql is never recorded:
// it can hold the replication password.
func (m *Move) change(ctx context.Context, what, undo, sql string) error {
	_, err := m.Source.run(ctx, sql)
	m.Report.Audit = append(m.Report.Audit, AuditEntry{At: m.Now().UTC(), What: what, Undo: undo, OK: err == nil})
	if err != nil && m.password != "" {
		err = errors.New(strings.ReplaceAll(err.Error(), m.password, "•••"))
	}
	return err
}

// noLog keeps a session's statements out of the source's binary log.
const noLog = "SET SESSION sql_log_bin = 0"

func (m *Move) createUserSQL() string {
	u := quote(replUser) + "@'%'"
	req := ""
	if m.Source.tls() {
		req = " REQUIRE SSL"
	}
	g := []string{
		noLog, // the source's own replicas never see this user
		"DROP USER IF EXISTS " + u,
		"CREATE USER " + u + " IDENTIFIED BY " + quote(m.password) + req,
		"GRANT RELOAD, REPLICATION SLAVE, REPLICATION CLIENT ON *.* TO " + u,
		"GRANT SELECT, SHOW VIEW, TRIGGER, EVENT ON " + ident(likeEscape(m.Database)) + ".* TO " + u,
	}
	// Reading the text of stored routines needs one more read-only grant.
	if m.Source.MariaDB() || m.Source.version() < 80020 {
		if m.Source.MariaDB() || m.Source.version() < 80000 {
			g = append(g, "GRANT SELECT ON mysql.proc TO "+u)
		}
	} else {
		g = append(g, "GRANT SHOW_ROUTINE ON *.* TO "+u)
	}
	return strings.Join(g, ";\n") + ";"
}

func (m *Move) dropUser(ctx context.Context) error {
	if !m.userMade {
		return nil
	}
	err := m.change(ctx, "Dropped user "+replUser, "", noLog+";\nDROP USER IF EXISTS "+quote(replUser)+"@'%';")
	if err == nil {
		m.userMade = false
	}
	return err
}

func (m *Move) stopReplication(ctx context.Context) error {
	if !m.replSet {
		return nil
	}
	_, err := m.Dest.run(ctx, m.Dest.stopReplica()+";\n"+m.Dest.resetReplica()+";\n"+m.Dest.filter("")+";")
	if err == nil {
		m.replSet = false
	}
	return err
}

// Cleanup removes what an unfinished run left: replication on the
// destination and the user on the source. It is safe to call always.
func (m *Move) Cleanup() {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := m.stopReplication(ctx); err != nil {
		m.UI.Row(ui.Warn, "Destination", "replication was not removed ("+firstLine(err.Error())+"). Run on it: "+m.Dest.stopReplica()+"; "+m.Dest.resetReplica()+";")
	}
	if err := m.dropUser(ctx); err != nil {
		m.UI.Row(ui.Warn, "Source", "user "+replUser+" was not dropped ("+firstLine(err.Error())+"). Run on it: DROP USER "+replUser+";")
	}
}

/* ---------- copy and sync ---------- */

func (m *Move) sourceFile() string {
	var extra []string
	switch {
	case m.Source.tls() && m.tools.MariaDB:
		extra = []string{"ssl", "skip-ssl-verify-server-cert"}
	case m.Source.tls():
		extra = []string{"ssl-mode=REQUIRED"}
	case !m.tools.MariaDB:
		extra = []string{"ssl-mode=DISABLED"}
		if m.Dest.version() >= 80000 {
			extra = append(extra, "loose-get-server-public-key")
		}
	default:
		extra = []string{"skip-ssl"}
	}
	return optionFile(m.SourceHost, m.SourcePort, replUser, m.password, extra...)
}

func (m *Move) destFile() string {
	t := m.Dest.Target
	return optionFile(t.Host, t.Port, t.User, t.Password())
}

func (m *Move) onHost(ctx context.Context, body string) (string, error) {
	return m.Host.script(ctx, withFiles(m.sourceFile(), m.destFile(), body), m.password, m.Dest.Target.Password())
}

// pipe is a shell line that loads a dump into the destination and fails if
// either side fails: plain sh has no pipefail.
func (m *Move) pipe(dumpArgs string) string {
	return "{ " + m.tools.Dump + " --defaults-file=\"$d/src.cnf\" " + dumpArgs + "; echo $? > \"$d/rc\"; } | " +
		m.tools.Client + " --defaults-file=\"$d/dst.cnf\" --max-allowed-packet=1G\n" +
		"test \"$(cat \"$d/rc\")\" = 0\n"
}

func (m *Move) dumpArgs() string {
	a := []string{"--single-transaction", "--quick", "--skip-lock-tables", "--routines", "--triggers", "--skip-events",
		"--hex-blob", "--no-tablespaces", "--default-character-set=utf8mb4", "--max-allowed-packet=1G"}
	if m.tools.SourceData {
		a = append(a, "--source-data=1")
	} else {
		a = append(a, "--master-data=1")
	}
	if !m.tools.MariaDB {
		a = append(a, "--set-gtid-purged=OFF")
		if m.Dest.version() >= 80000 {
			a = append(a, "--column-statistics=0")
		}
	}
	return strings.Join(append(a, "--databases", shq(m.Database)), " ")
}

func newPassword() string {
	b := make([]byte, 14) // 112 bits; MySQL takes at most 32 characters here
	rand.Read(b)
	return "K1-" + hex.EncodeToString(b) // mixed classes, for password policies
}

// Sync copies the database and streams changes until the destination keeps up.
func (m *Move) Sync(ctx context.Context) error {
	u := m.UI
	m.Report.StartedAt = m.Now().UTC()
	l := u.Start("Replication user", "creating")
	m.password = newPassword()
	m.userMade = true // even a half-done create is cleaned up
	if err := m.change(ctx, "Created user "+replUser, "DROP USER "+replUser, m.createUserSQL()); err != nil {
		l.Done(ui.Fail, firstLine(err.Error()))
		return fmt.Errorf("replication user on the source: %w", err)
	}
	l.Done(ui.OK, "read-only on "+m.Database)

	l = u.Start("Path", "from the destination to the source")
	if _, err := m.onHost(ctx, m.tools.Client+" --defaults-file=\"$d/src.cnf\" --connect-timeout=10 -N -e 'SELECT 1' >/dev/null\n"); err != nil {
		l.Done(ui.Fail, firstLine(err.Error()))
		return fmt.Errorf("the destination cannot sign in to the source at %s:%d: %w", m.SourceHost, m.SourcePort, err)
	}
	how := "encrypted"
	if !m.Source.tls() {
		how = "not encrypted"
	}
	l.Done(ui.OK, fmt.Sprintf("direct to %s:%d, %s", m.SourceHost, m.SourcePort, how))

	// The connection goes in first: setting a new host clears the log
	// position, and the dump sets the position from its own snapshot.
	m.replSet = true
	if _, err := m.Dest.run(ctx, m.Dest.changeSource(m.SourceHost, m.SourcePort, replUser, m.password, m.Source.tls())+";\n"+m.Dest.filter(m.Database)+";"); err != nil {
		return fmt.Errorf("replication on the destination: %s", strings.ReplaceAll(err.Error(), m.password, "•••"))
	}

	l = u.Start("Copying rows", "starting")
	start := time.Now()
	done := make(chan error, 1)
	go func() { _, err := m.onHost(ctx, m.pipe(m.dumpArgs())); done <- err }()
	for running := true; running; {
		select {
		case err := <-done:
			if err != nil {
				l.Done(ui.Fail, firstLine(err.Error()))
				return fmt.Errorf("copy: %w", err)
			}
			running = false
		case <-time.After(m.Poll):
			// The destination answers the same size query on its own terms.
			if out, err := m.Dest.Query(ctx, (&Move{Source: m.Dest, Database: m.Database}).sizeSQL()); err == nil {
				l.Set(ui.Bytes(atoi(out)) + " of about " + ui.Bytes(m.Report.SourceBytes) + "  ·  the source keeps serving")
			}
		}
	}
	m.Report.CopySeconds = time.Since(start).Seconds()
	l.Done(ui.OK, ui.Bytes(m.Report.SourceBytes)+" in "+ui.Duration(time.Since(start)))

	if _, err := m.Dest.run(ctx, m.Dest.startReplica()+";"); err != nil {
		return fmt.Errorf("start replication: %w", err)
	}
	l = u.Start("Catching up", "applying changes made during the copy")
	now, err := m.Source.Position(ctx)
	if err != nil {
		l.Done(ui.Fail, firstLine(err.Error()))
		return err
	}
	if err := m.waitFor(ctx, now, 0, func(r Replica) {
		l.Set("behind by " + r.SecondsBehind + " s")
	}); err != nil {
		l.Done(ui.Fail, firstLine(err.Error()))
		return err
	}
	l.Done(ui.OK, "in sync")
	return nil
}

// waitFor waits until the destination has applied everything up to p. A zero
// limit waits as long as replication is healthy.
func (m *Move) waitFor(ctx context.Context, p Position, limit time.Duration, show func(Replica)) error {
	start, bad := time.Now(), 0
	poll := m.Poll
	if limit > 0 {
		poll = 100 * time.Millisecond
	}
	for {
		r, err := m.Dest.Replica(ctx)
		if err == nil {
			if r.Applied.Reached(p) && r.SQL {
				return nil
			}
			if r.Error != "" || !r.SQL {
				// Give a dropped link time to reconnect by itself.
				if bad++; !r.SQL && bad > 5 || bad > 60 {
					return fmt.Errorf("replication stopped: %s", firstLine(r.Error))
				}
			} else {
				bad = 0
			}
			if show != nil {
				show(r)
			}
		}
		if limit > 0 && time.Since(start) > limit {
			return fmt.Errorf("the destination did not catch up within %s", ui.Duration(limit))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(poll):
		}
	}
}

// Healthy is checked right before cutover: replication runs, is close, and
// the two schemas still match.
func (m *Move) Healthy(ctx context.Context) error {
	now, err := m.Source.Position(ctx)
	if err != nil {
		return err
	}
	if err := m.waitFor(ctx, now, 30*time.Second, nil); err != nil {
		return err
	}
	a, err := m.fingerprint(ctx, m.Source)
	if err != nil {
		return err
	}
	b, err := m.fingerprint(ctx, m.Dest)
	if err != nil {
		return err
	}
	if a != b {
		return errors.New("the tables on the two servers no longer have the same columns and indexes; do not change the schema during a move. Nothing was cut over")
	}
	m.tableList, err = m.tables(ctx, m.Source)
	return err
}

/* ---------- cutover ---------- */

// Cutover pauses writes on the source, drains, and hands over the
// destination. If it fails before the handover, the source takes writes again.
func (m *Move) Cutover(ctx context.Context) (err error) {
	u := m.UI
	if err := m.Healthy(ctx); err != nil {
		return err
	}
	wasRO := m.Source.on("read_only")
	wasSuper := m.Source.on("super_read_only")
	events, err := m.Source.Query(ctx, "SELECT COUNT(*) FROM information_schema.events WHERE event_schema = "+quote(m.Database))
	if err != nil {
		return err
	}

	l := u.Start("Pause writes", "setting the source read-only")
	paused := time.Now()
	set := "SET SESSION lock_wait_timeout = 20;\nSET GLOBAL read_only = ON;"
	if !m.Source.MariaDB() {
		set += "\nSET GLOBAL super_read_only = ON;"
	}
	defer func() {
		if err == nil || m.Report.CutoverDone || wasRO {
			return
		}
		c, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if e := m.change(c, "Source writable again", "", m.undoReadOnly()); e != nil {
			u.Row(ui.Fail, "Source", "STILL READ-ONLY. Run on it now: "+m.undoReadOnly())
			return
		}
		u.Row(ui.OK, "Source", "takes writes again; nothing was cut over")
	}()
	if err = m.change(ctx, "Source set read-only", m.undoReadOnly(), set); err != nil {
		l.Done(ui.Fail, firstLine(err.Error()))
		return fmt.Errorf("pause writes: %w", err)
	}
	m.Report.Undo = m.undoReadOnly()
	l.Done(ui.OK, "the source is read-only")

	l = u.Start("Drain", "applying the last changes")
	p, err := m.Source.Position(ctx)
	if err == nil {
		err = m.waitFor(ctx, p, 2*time.Minute, nil)
	}
	if err != nil {
		l.Done(ui.Fail, firstLine(err.Error()))
		return err
	}
	m.Report.CutoverAt = p
	again, err := m.Source.Position(ctx)
	if err != nil {
		return err
	}
	if again != p {
		err = errors.New("something still writes to the source although it is read-only (an account with admin rights?)")
		l.Done(ui.Fail, err.Error())
		return err
	}
	l.Done(ui.OK, "every change applied")

	if err = m.stopReplication(ctx); err != nil {
		return fmt.Errorf("end replication: %w", err)
	}
	// Scheduled events come last, so none runs on both servers.
	if n := int(atoi(events)); n > 0 {
		l = u.Start("Scheduled events", "moving")
		a := "--events --no-data --no-create-info --no-create-db --skip-triggers --skip-lock-tables --single-transaction --no-tablespaces"
		if !m.tools.MariaDB {
			a += " --set-gtid-purged=OFF"
			if m.Dest.version() >= 80000 {
				a += " --column-statistics=0"
			}
		}
		if _, err = m.onHost(ctx, m.pipe(a+" --databases "+shq(m.Database))); err != nil {
			l.Done(ui.Fail, firstLine(err.Error()))
			return fmt.Errorf("events: %w", err)
		}
		m.Report.Events = n
		l.Done(ui.OK, plural(n, "event"))
	}

	// Freeze a view of the destination before anyone can write to it.
	snap, err := m.openSnapshot(ctx)
	if err != nil {
		return err
	}
	defer snap.close()
	m.Report.PauseSeconds = time.Since(paused).Seconds()
	m.Report.CutoverDone = true
	u.Row(ui.OK, "Ready", fmt.Sprintf("point the application at %s now  ·  writes were paused %.1f s", m.Dest.Target.Address(), m.Report.PauseSeconds))

	if err := m.verify(ctx, snap); err != nil {
		return err
	}

	// The user can only be dropped while administrators may write. Ordinary
	// accounts stay read-only throughout, and the binary log shows whether an
	// administrator wrote: dropping the user is not logged.
	if !m.Source.MariaDB() && !wasSuper {
		_ = m.change(ctx, "Administrators may write, to drop "+replUser, "", "SET GLOBAL super_read_only = OFF;")
	}
	if err := m.dropUser(ctx); err != nil {
		u.Row(ui.Warn, "Source", "user "+replUser+" was not dropped ("+firstLine(err.Error())+")")
	}
	if !m.Source.MariaDB() {
		_ = m.change(ctx, "Source fully read-only again", m.undoReadOnly(), "SET GLOBAL super_read_only = ON;")
	}
	if last, err := m.Source.Position(ctx); err != nil || last != p {
		return fmt.Errorf("the source's binary log moved after the cutover (%s to %s): an account with admin rights wrote to it, and those writes are not on the destination", p, last)
	}
	return nil
}

func (m *Move) countSQL(s *Server) string {
	var b strings.Builder
	for i, t := range m.tableList {
		name := ident(m.Database) + "." + ident(t)
		fmt.Fprintf(&b, "SELECT 'rows', %d, COUNT(*) FROM %s;\n", i, name)
		if m.Checksum {
			fmt.Fprintf(&b, "SELECT 'sum', %d;\nCHECKSUM TABLE %s;\n", i, name)
		}
	}
	return b.String()
}

func (m *Move) fill(out string, src bool) {
	last := -1
	for _, l := range lines(out) {
		f := strings.Split(l, "\t")
		switch {
		case f[0] == "rows" && len(f) == 3:
			if i := int(atoi(f[1])); i < len(m.Report.Tables) {
				if src {
					m.Report.Tables[i].SourceRows = atoi(f[2])
				} else {
					m.Report.Tables[i].DestRows = atoi(f[2])
				}
			}
		case f[0] == "sum" && len(f) == 2:
			last = int(atoi(f[1]))
		case last >= 0 && len(f) == 2:
			if src {
				m.Report.Tables[last].SourceChecksum = f[1]
			} else {
				m.Report.Tables[last].DestChecksum = f[1]
			}
			last = -1
		}
	}
}

func (m *Move) verify(ctx context.Context, snap *snapshot) error {
	l := m.UI.Start("Verify", "counting rows on both servers")
	m.Report.Tables = nil
	for _, t := range m.tableList {
		m.Report.Tables = append(m.Report.Tables, TableCheck{Table: t, SourceRows: -1, DestRows: -2})
	}
	var wg sync.WaitGroup
	var so, do string
	var se, de error
	wg.Add(2)
	go func() { defer wg.Done(); so, se = m.Source.run(ctx, m.countSQL(m.Source)) }()
	go func() { defer wg.Done(); do, de = snap.ask(m.countSQL(m.Dest)) }()
	wg.Wait()
	if err := errors.Join(se, de); err != nil {
		l.Done(ui.Warn, "could not count: "+firstLine(err.Error()))
		return fmt.Errorf("the cutover is done, but the rows were not verified: %w", err)
	}
	m.fill(so, true)
	m.fill(do, false)
	var bad []string
	var rows int64
	for _, t := range m.Report.Tables {
		rows += max(t.SourceRows, 0)
		if t.SourceRows != t.DestRows || t.SourceChecksum != t.DestChecksum || m.Checksum && t.SourceChecksum == "" {
			bad = append(bad, t.Table)
		}
	}
	if len(bad) > 0 {
		m.Report.Verified = "mismatch"
		l.Done(ui.Fail, "different: "+strings.Join(bad, ", "))
		return errors.New("some tables differ; move the application back to the source and see the report")
	}
	m.Report.Verified = "match"
	what := "rows"
	if m.Checksum {
		what = "rows and checksums"
	}
	l.Done(ui.OK, fmt.Sprintf("%s match: %d rows in %s", what, rows, plural(len(bad)+len(m.Report.Tables), "table")))
	return nil
}

// snapshot is one open client session on the destination, holding a
// consistent view from before the application was let in.
type snapshot struct {
	in   *io.PipeWriter
	out  *bufio.Reader
	pr   *io.PipeReader
	done chan error
}

const marker = "komolos-ready"

func (m *Move) openSnapshot(ctx context.Context) (*snapshot, error) {
	ir, iw := io.Pipe()
	or, ow := io.Pipe()
	s := &snapshot{in: iw, out: bufio.NewReader(or), pr: or, done: make(chan error, 1)}
	go func() {
		err := m.Dest.Exec(ctx, m.Dest.Client, m.Dest.args(), m.Dest.env(), ir, ow)
		ir.CloseWithError(errors.New("client ended"))
		if err == nil {
			err = io.EOF
		}
		ow.CloseWithError(err)
		s.done <- err
	}()
	_, err := s.ask("SET SESSION TRANSACTION ISOLATION LEVEL REPEATABLE READ;\nSTART TRANSACTION WITH CONSISTENT SNAPSHOT;\n")
	if err != nil {
		s.close()
		return nil, fmt.Errorf("open a snapshot on the destination: %w", err)
	}
	return s, nil
}

// ask sends statements and returns what they print, up to a marker line.
func (s *snapshot) ask(sql string) (string, error) {
	werr := make(chan error, 1)
	go func() { _, err := io.WriteString(s.in, sql+"SELECT '"+marker+"';\n"); werr <- err }()
	var b strings.Builder
	for {
		line, err := s.out.ReadString('\n')
		if err != nil {
			return "", err
		}
		if strings.TrimSpace(line) == marker {
			return b.String(), <-werr
		}
		b.WriteString(line)
	}
}

func (s *snapshot) close() {
	s.in.Close()
	s.pr.Close()
	<-s.done
}
