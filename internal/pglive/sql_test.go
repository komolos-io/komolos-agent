package pglive

import (
	"strings"
	"testing"
)

// The replication role's password never reaches the source: only its SCRAM
// verifier does, and only in the one CREATE ROLE shape the writer accepts.
func TestReplicationRoleStatements(t *testing.T) {
	pw := NewPassword()
	if len(pw) != 48 || pw == NewPassword() {
		t.Fatalf("password %q", pw)
	}
	v, err := SCRAMVerifier(pw)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(v, "SCRAM-SHA-256$4096:") || strings.Count(v, "$") != 2 || strings.Contains(v, pw) {
		t.Fatalf("verifier %q", v)
	}
	stmt := CreateRoleSQL(v)
	if strings.Contains(stmt, "SUPERUSER") || strings.Contains(stmt, pw) || !StatementAllowed(stmt) {
		t.Errorf("create role %q", stmt)
	}
	for _, ok := range []string{SQLDropRole, SQLGrantRead, SQLPauseWrites, SQLResumeWrites, SQLEndSessions, "CREATE PUBLICATION komolos_pub FOR ALL TABLES", "DROP PUBLICATION IF EXISTS komolos_pub"} {
		if !StatementAllowed(ok) {
			t.Errorf("refused %q", ok)
		}
	}
	for _, bad := range []string{
		createRolePrefix + "x' SUPERUSER '",
		createRolePrefix + "SCRAM-SHA-256$4096:a$b:c' SUPERUSER; --'",
		createRolePrefix + pw + "'",
		"DROP TABLE orders",
		"ALTER ROLE komolos_repl SUPERUSER",
		"ALTER DATABASE shop SET default_transaction_read_only = off",
		SQLPauseWrites + "; DROP TABLE orders",
		SQLGrantRead + "; DROP TABLE orders",
	} {
		if StatementAllowed(bad) {
			t.Errorf("allowed %q", bad)
		}
	}
	if !strings.Contains(SQLGrantRead, "GRANT SELECT") || strings.Contains(SQLGrantRead, "INSERT") || strings.Contains(SQLGrantRead, "ALL PRIVILEGES") {
		t.Error("the role reads only")
	}
}

func TestQuote(t *testing.T) {
	for in, want := range map[string]string{
		"public.orders_id_seq":   "'public.orders_id_seq'",
		`"Odd"".seq"`:            `'"Odd"".seq"'`,
		"it's":                   "'it''s'",
		`a\b'c`:                  `E'a\\b''c'`,
		"host=h password=abc123": "'host=h password=abc123'",
	} {
		if got := Quote(in); got != want {
			t.Errorf("Quote(%q) = %s, want %s", in, got, want)
		}
	}
}

func TestEndSessionsSparesReplication(t *testing.T) {
	for _, want := range []string{"pg_backend_pid()", "'client backend'", "'" + ReplRole + "'", "current_database()"} {
		if !strings.Contains(SQLEndSessions, want) {
			t.Errorf("SQLEndSessions lacks %s", want)
		}
	}
}
