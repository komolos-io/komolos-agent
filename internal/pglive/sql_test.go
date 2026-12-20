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

// The run lease is the one comment the copy writes on the source, and only
// in a shape that cannot close the quote.
func TestLeaseStatement(t *testing.T) {
	ok := "1a2b3c4d by timi@laptop pid 42 since 2026-12-20T22:00:00Z"
	if !SafeLease(ok) || !StatementAllowed(LeaseSQL(ok)) {
		t.Fatalf("lease %q refused", ok)
	}
	for _, bad := range []string{"", "x'; DROP TABLE t; --", "a\nb", "über", strings.Repeat("a", 201)} {
		if SafeLease(bad) || StatementAllowed(LeaseSQL(bad)) {
			t.Errorf("lease %q accepted", bad)
		}
	}
	if StatementAllowed(LeaseSQL(ok) + "; DROP TABLE t") {
		t.Error("lease with a trailing statement accepted")
	}
	if StatementAllowed("COMMENT ON PUBLICATION other IS 'komolos run x'") {
		t.Error("comment on another publication accepted")
	}
}
