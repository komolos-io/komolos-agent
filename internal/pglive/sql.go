package pglive

import (
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
)

// Names of what the copy creates. The same on every run, so a run that was
// interrupted is cleaned up by the next one.
const (
	PubName  = "komolos_pub"
	SubName  = "komolos_sub"
	ReplRole = "komolos_repl"
)

// ReadOnlySet makes every query sent to the source run in a read-only
// transaction, so a SELECT cannot write.
const ReadOnlySet = "SET default_transaction_read_only = on"

// Statements that change the source. Nothing else is ever sent to it as a
// change: Copy and the server client both check StatementAllowed.
const (
	SQLCreatePublication = "CREATE PUBLICATION " + PubName + " FOR ALL TABLES"
	SQLDropPublication   = "DROP PUBLICATION IF EXISTS " + PubName

	// SQLDropRole ends the replication role's sessions, revokes what it was
	// granted in this database and drops it. It does nothing if there is no
	// role.
	SQLDropRole = `DO $$ BEGIN IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = '` + ReplRole + `') THEN ` +
		`PERFORM pg_terminate_backend(pid) FROM pg_stat_activity WHERE usename = '` + ReplRole + `'; ` +
		`EXECUTE 'DROP OWNED BY ` + ReplRole + `'; EXECUTE 'DROP ROLE ` + ReplRole + `'; END IF; END $$`

	// SQLGrantRead lets the replication role read every table in the user
	// schemas, which the subscription's first copy needs. Nothing else.
	SQLGrantRead = `DO $$ DECLARE s text; BEGIN FOR s IN SELECT nspname FROM pg_namespace ` +
		`WHERE nspname NOT IN ('pg_catalog','information_schema') AND nspname NOT LIKE 'pg_toast%' AND nspname NOT LIKE 'pg_temp%' LOOP ` +
		`EXECUTE format('GRANT USAGE ON SCHEMA %I TO ` + ReplRole + `', s); ` +
		`EXECUTE format('GRANT SELECT ON ALL TABLES IN SCHEMA %I TO ` + ReplRole + `', s); END LOOP; END $$`

	// SQLPauseWrites makes new transactions in the source database read-only.
	// Sessions already open keep their setting until they end, which is why
	// SQLEndSessions follows it.
	SQLPauseWrites = `DO $$ BEGIN EXECUTE format('ALTER DATABASE %I SET default_transaction_read_only = on', current_database()); END $$`
	// SQLResumeWrites undoes SQLPauseWrites.
	SQLResumeWrites = `DO $$ BEGIN EXECUTE format('ALTER DATABASE %I RESET default_transaction_read_only', current_database()); END $$`
	// SQLEndSessions ends the other client sessions on the source database so
	// they reconnect read-only. The replication stream (a walsender, signed in
	// as the replication role) and komolos's own session are left alone.
	SQLEndSessions = `SELECT count(pg_terminate_backend(pid)) FROM pg_stat_activity WHERE datname = current_database() ` +
		`AND pid <> pg_backend_pid() AND backend_type = 'client backend' AND usename IS DISTINCT FROM '` + ReplRole + `'`
)

var allowedSourceStatements = map[string]bool{
	SQLCreatePublication: true,
	SQLDropPublication:   true,
	SQLDropRole:          true,
	SQLGrantRead:         true,
	SQLPauseWrites:       true,
	SQLResumeWrites:      true,
	SQLEndSessions:       true,
}

const leasePrefix = "COMMENT ON PUBLICATION " + PubName + " IS 'komolos run "

// LeaseSQL writes who runs the copy on its publication, so another run
// against the same database finds it instead of replacing it. lease holds
// only letters, digits and . _ @ : - + and spaces.
func LeaseSQL(lease string) string { return leasePrefix + lease + "'" }

// SafeLease reports whether s may be written by LeaseSQL.
func SafeLease(s string) bool {
	if s == "" || len(s) > 200 {
		return false
	}
	for _, r := range s {
		if !(r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || strings.ContainsRune(" ._@:-+", r)) {
			return false
		}
	}
	return true
}

// sqlLease reads the publication's lease: "none" when there is no
// publication, else "pub:" and its comment.
const sqlLease = `SELECT coalesce((SELECT 'pub:' || coalesce(obj_description(oid, 'pg_publication'), '') FROM pg_publication WHERE pubname = '` + PubName + `'), 'none')`

const createRolePrefix = "CREATE ROLE " + ReplRole + " LOGIN REPLICATION PASSWORD '"

// CreateRoleSQL creates the replication role. The password is given as a
// SCRAM-SHA-256 verifier, so the password itself never reaches the source,
// its process list or its logs.
func CreateRoleSQL(verifier string) string { return createRolePrefix + verifier + "'" }

// StatementAllowed reports whether stmt is one of the few statements that
// may change the source: the fixed ones above, the run's lease on the
// publication (LeaseSQL), or CREATE ROLE with a SCRAM verifier and nothing
// else.
func StatementAllowed(stmt string) bool {
	if allowedSourceStatements[stmt] {
		return true
	}
	if l, ok := strings.CutPrefix(stmt, leasePrefix); ok {
		l, ok = strings.CutSuffix(l, "'")
		return ok && SafeLease(l)
	}
	v, ok := strings.CutPrefix(stmt, createRolePrefix)
	if !ok || !strings.HasSuffix(v, "'") {
		return false
	}
	v = strings.TrimSuffix(v, "'")
	if !strings.HasPrefix(v, "SCRAM-SHA-256$4096:") {
		return false
	}
	for _, r := range v {
		if !(r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || strings.ContainsRune("+/=$:-", r)) {
			return false
		}
	}
	return true
}

// NewPassword makes the replication role's password for one run.
func NewPassword() string {
	b := make([]byte, 24)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// SCRAMVerifier is what PostgreSQL stores for a SCRAM-SHA-256 password
// (RFC 5802, RFC 7677), so CREATE ROLE can be given it in place of the
// password.
func SCRAMVerifier(password string) (string, error) {
	const iter = 4096
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	salted, err := pbkdf2.Key(sha256.New, password, salt, iter, sha256.Size)
	if err != nil {
		return "", err
	}
	mac := func(key []byte, msg string) []byte {
		h := hmac.New(sha256.New, key)
		h.Write([]byte(msg))
		return h.Sum(nil)
	}
	stored := sha256.Sum256(mac(salted, "Client Key"))
	server := mac(salted, "Server Key")
	b64 := base64.StdEncoding.EncodeToString
	return fmt.Sprintf("SCRAM-SHA-256$%d:%s$%s:%s", iter, b64(salt), b64(stored[:]), b64(server)), nil
}

const userTables = `FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
 WHERE c.relkind IN ('r','p') AND n.nspname NOT IN ('pg_catalog','information_schema') AND n.nspname NOT LIKE 'pg_toast%'`

// Read-only queries.
const (
	SQLUserBytes = `SELECT coalesce(sum(pg_total_relation_size(c.oid)),0) ` + userTables
	SQLTableList = `SELECT quote_ident(n.nspname) || '.' || quote_ident(c.relname) ` + userTables + ` AND c.relkind = 'r' ORDER BY 1`
	SQLChanges   = `SELECT coalesce(sum(n_tup_ins + n_tup_upd + n_tup_del),0) FROM pg_stat_user_tables`
	SQLWalLevel  = `SHOW wal_level`
	sqlNoPK      = `SELECT quote_ident(n.nspname) || '.' || quote_ident(c.relname) ` + userTables + ` AND c.relkind = 'r'
 AND c.relreplident = 'd' AND NOT EXISTS (SELECT 1 FROM pg_index i WHERE i.indrelid = c.oid AND i.indisprimary) ORDER BY 1`
	sqlLag         = `SELECT coalesce((SELECT pg_current_wal_lsn() - confirmed_flush_lsn FROM pg_replication_slots WHERE slot_name = '` + SubName + `'), -1)`
	sqlCurrentLSN  = `SELECT pg_current_wal_lsn()`
	sqlSlotFlushed = `SELECT coalesce((SELECT confirmed_flush_lsn >= '%s'::pg_lsn FROM pg_replication_slots WHERE slot_name = '` + SubName + `'), false)`
	sqlSequences   = `SELECT quote_ident(schemaname) || '.' || quote_ident(sequencename), last_value FROM pg_sequences WHERE last_value IS NOT NULL ORDER BY 1`
	sqlRLSTables   = `SELECT quote_ident(n.nspname) || '.' || quote_ident(c.relname) ` + userTables + ` AND c.relrowsecurity ORDER BY 1`
	sqlSubStates   = `SELECT srsubstate, count(*) FROM pg_subscription_rel GROUP BY 1`
	// SQLOtherSessions counts the client sessions on the source database
	// other than komolos's own and the replication stream.
	// SQLSessionsBefore counts those of them that started before a time
	// (format it with the time as a quoted literal): sessions that may
	// still write after writes were paused.
	SQLSessionsBefore = `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND pid <> pg_backend_pid() ` +
		`AND backend_type = 'client backend' AND usename IS DISTINCT FROM '` + ReplRole + `' AND backend_start < %s::timestamptz`
	SQLOtherSessions = `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND pid <> pg_backend_pid() ` +
		`AND backend_type = 'client backend' AND usename IS DISTINCT FROM '` + ReplRole + `'`
)

// Quote is a PostgreSQL string literal. Quotes are doubled; a string with a
// backslash uses the E” form, so it reads the same whatever
// standard_conforming_strings is set to.
func Quote(s string) string {
	q := strings.ReplaceAll(s, "'", "''")
	if strings.Contains(s, `\`) {
		return "E'" + strings.ReplaceAll(q, `\`, `\\`) + "'"
	}
	return "'" + q + "'"
}

// SplitLines is the non-empty, trimmed lines of s.
func SplitLines(s string) []string {
	var out []string
	for _, l := range strings.Split(strings.TrimSpace(s), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, l)
		}
	}
	return out
}

// HumanInt is n with thousands separators: 12,345.
func HumanInt(n int64) string {
	s := strconv.FormatInt(n, 10)
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	var b strings.Builder
	for i, r := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(r)
	}
	if neg {
		return "-" + b.String()
	}
	return b.String()
}

// QuoteIdent quotes a name for SQL: "Shop" stays "Shop", a quote is doubled.
func QuoteIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}
