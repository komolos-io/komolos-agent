package pglive

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/komolos-io/komolos-agent/internal/ui"
)

// Fact is one pre-flight reading before cutover: a short key, its value,
// and whether it lets the cutover go ahead (Fail blocks it).
type Fact struct {
	Key, Value string
	Mark       ui.Mark
}

// Lag limits for cutover, in bytes of WAL. At or under LagOK the drain is
// near instant; over LagMax the cutover is blocked until the destination
// catches up, so writes are not paused for long.
const (
	LagOK  = 16 << 20
	LagMax = 64 << 20
)

const (
	sqlSeqNames    = `SELECT quote_ident(schemaname) || '.' || quote_ident(sequencename) FROM pg_sequences ORDER BY 1`
	sqlVersion     = `SELECT split_part(current_setting('server_version'), ' ', 1)`
	sqlSlotActive  = `SELECT coalesce((SELECT active FROM pg_replication_slots WHERE slot_name = '` + SubName + `'), false)`
	sqlReplTLS     = `SELECT coalesce((SELECT bool_or(s.ssl) FROM pg_stat_replication r JOIN pg_stat_ssl s USING (pid) WHERE r.application_name = '` + SubName + `'), false)`
	sqlOwnTLS      = `SELECT coalesce((SELECT ssl FROM pg_stat_ssl WHERE pid = pg_backend_pid()), false)`
	sqlInRecovery  = `SELECT pg_is_in_recovery()`
	sqlWriteProbe  = `BEGIN; CREATE TEMP TABLE komolos_probe (x int); INSERT INTO komolos_probe VALUES (1); ROLLBACK;`
	sqlSubNotReady = `SELECT count(*) FILTER (WHERE srsubstate <> 'r') || '/' || count(*) FROM pg_subscription_rel`
)

// Preflight reads, just before the cutover question, whether cutting over
// now is safe: lag, replication, sessions on the source, sequences, a test
// write on the destination, TLS and engine versions, and that this run
// still holds the source's publication. It changes nothing; the test write
// is rolled back. Any Fail blocks the cutover.
func (c *Copy) Preflight(ctx context.Context) []Fact {
	var out []Fact
	add := func(key string, m ui.Mark, format string, a ...any) {
		out = append(out, Fact{key, fmt.Sprintf(format, a...), m})
	}

	if lag, err := c.Lag(ctx); err != nil || lag < 0 {
		add("lag", ui.Fail, "unknown: the replication slot is gone")
	} else {
		m := ui.OK
		switch {
		case lag > LagMax:
			m = ui.Fail
		case lag > LagOK:
			m = ui.Warn
		}
		add("lag", m, "%s behind (blocks over %s)", ui.Bytes(lag), ui.Bytes(LagMax))
	}

	active, _ := c.Source.Query(ctx, sqlSlotActive)
	ready, _ := c.Dest.Query(ctx, sqlSubNotReady)
	notReady, total, _ := strings.Cut(ready, "/")
	switch {
	case active != "t":
		add("replication", ui.Fail, "the destination is not streaming from the source")
	case notReady != "0":
		add("replication", ui.Fail, "%s of %s tables still copying", notReady, total)
	default:
		add("replication", ui.OK, "streaming · %s of %s tables ready", total, total)
	}

	if n, err := c.Source.Query(ctx, SQLOtherSessions); err == nil {
		add("source sessions", ui.Item, "%s open · ended at cutover", n)
	}

	src, err1 := c.Source.Query(ctx, sqlSeqNames)
	dst, err2 := c.Dest.Query(ctx, sqlSeqNames)
	if err1 != nil || err2 != nil {
		add("sequences", ui.Fail, "could not list them on both sides")
	} else {
		have := SplitLines(dst)
		var missing []string
		for _, s := range SplitLines(src) {
			if !slices.Contains(have, s) {
				missing = append(missing, s)
			}
		}
		n := len(SplitLines(src))
		if len(missing) > 0 {
			add("sequences", ui.Fail, "missing on the destination: %s", strings.Join(missing, ", "))
		} else {
			add("sequences", ui.OK, "%d on both sides · values move at cutover", n)
		}
	}

	if rec, err := c.Dest.Query(ctx, sqlInRecovery); err != nil || rec == "t" {
		add("destination write", ui.Fail, "the destination is a standby, or could not be read")
	} else if err := c.Dest.Exec(ctx, sqlWriteProbe); err != nil {
		add("destination write", ui.Fail, "a test write failed: %s", firstLine(err.Error()))
	} else {
		add("destination write", ui.OK, "test write accepted, rolled back")
	}

	tls := func(q string, conn Conn) string {
		if v, err := conn.Query(ctx, q); err == nil && v == "t" {
			return "on"
		}
		return "off"
	}
	repl, toSrc, toDst := tls(sqlReplTLS, c.Source), tls(sqlOwnTLS, c.Source), tls(sqlOwnTLS, c.Dest)
	m := ui.OK
	if repl == "off" && !loopback(c.Result.Endpoint) {
		m = ui.Warn
	}
	add("tls", m, "replication %s · to source %s · to destination %s", repl, toSrc, toDst)

	sv, _ := c.Source.Query(ctx, sqlVersion)
	dv, _ := c.Dest.Query(ctx, sqlVersion)
	m = ui.OK
	if major(dv) < major(sv) {
		m = ui.Warn
	}
	add("versions", m, "source %s · destination %s", or(sv, "?"), or(dv, "?"))

	if c.Lease != "" {
		lease, err := c.Source.Query(ctx, sqlLease)
		if err != nil || lease != "pub:komolos run "+c.Lease {
			holder := strings.TrimPrefix(strings.TrimPrefix(lease, "pub:"), "komolos run ")
			add("run lease", ui.Fail, "the source's publication is no longer this run's (%s)", or(holder, "gone"))
		} else {
			id, _, _ := strings.Cut(c.Lease, " ")
			add("run lease", ui.OK, "publication held by run %s", id)
		}
	}
	return out
}

// Blocked reports whether any fact stops the cutover.
func Blocked(facts []Fact) bool {
	return slices.ContainsFunc(facts, func(f Fact) bool { return f.Mark == ui.Fail })
}

func loopback(endpoint string) bool {
	h := endpoint
	if i := strings.LastIndex(endpoint, ":"); i > 0 {
		h = endpoint[:i]
	}
	h = strings.Trim(h, "[]")
	return h == "localhost" || strings.HasPrefix(h, "127.") || h == "::1"
}

func major(v string) int {
	n, _ := strconv.Atoi(strings.SplitN(v, ".", 2)[0])
	return n
}

func or(s, d string) string {
	if s == "" {
		return d
	}
	return s
}
