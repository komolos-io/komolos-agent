package estate

import (
	"context"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/komolos-io/komolos-agent/internal/pgwire/pgtest"
	"github.com/komolos-io/komolos-agent/internal/sessions"
)

// stats answers the queries the live view asks, with counters that grow
// between reads, as a busy database's do.
type stats struct {
	mu      sync.Mutex
	reads   int
	startup map[string]string
	queries []string
}

func (s *stats) answer(q string) ([]string, [][]string, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queries = append(s.queries, q)
	one := func(vals ...string) ([]string, [][]string, string) {
		cols := make([]string, len(vals))
		return cols, [][]string{vals}, ""
	}
	switch {
	case strings.Contains(q, "server_version"):
		return one("16.4", "1209600", "f", "app", "app", "200", "logical", "10", "10")
	case strings.Contains(q, "pg_stat_activity"):
		return one("48", "12", "33", "3", "0")
	case strings.Contains(q, "pg_stat_database"):
		s.reads++
		n := s.reads
		return one(fmt.Sprint(1000+n*2400), fmt.Sprint(990000+n*50000), fmt.Sprint(1000+n*400), fmt.Sprint(n*96000), fmt.Sprint(n*2400))
	case strings.Contains(q, "client_addr"):
		return []string{"", "", ""}, [][]string{{"10.0.2.40/32", "streaming", "16384"}}, ""
	case strings.Contains(q, "pg_replication_slots"):
		return one("1", "1")
	case strings.Contains(q, "datname"):
		return []string{"", ""}, [][]string{{"app", "45097156608"}, {"postgres", "8388608"}}, ""
	case strings.Contains(q, "relispartition"):
		return one("42", "2")
	case strings.Contains(q, "pg_stat_user_tables"):
		return []string{"", "", ""}, [][]string{{"public.events", "19327352832", "120000000"}, {"public.orders", "6442450944", "9000000"}}, ""
	case strings.Contains(q, "pg_extension"):
		return []string{""}, [][]string{{"pg_stat_statements 1.10"}, {"plpgsql 1.0"}}, ""
	case strings.Contains(q, "rolsuper"):
		return one("f", "f", "f")
	}
	return nil, nil, "unexpected query"
}

func liveEnv(t *testing.T, srv *pgtest.Server) Env {
	e := testEnv(&fake{})
	e.Dial = func(context.Context, string) (net.Conn, error) {
		a, b := net.Pipe()
		go srv.Serve(b)
		return a, nil
	}
	return e
}

func waitFor(t *testing.T, es *Estate, id string, ok func(LiveView) bool) LiveView {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if l, found := es.View().Live[id]; found && ok(l) {
			return l
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("not reached: %+v", es.View().Live[id])
	return LiveView{}
}

func TestLiveReadsTheDatabaseReadOnly(t *testing.T) {
	st := &stats{}
	srv := &pgtest.Server{Password: "s3cret", Params: map[string]string{"server_version": "16.4"}, Answer: st.answer,
		Startup: func(m map[string]string) { st.mu.Lock(); st.startup = m; st.mu.Unlock() }}
	e := liveEnv(t, srv)
	es := New(nil)
	es.found("local", []Database{{ID: "db", Engine: "postgresql", Name: "app", Route: Route{Host: "127.0.0.1", Port: 5432}}})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e.Connect(ctx, es, "db", Form{Host: "127.0.0.1", Port: 5432, User: "app", Database: "app", Password: "s3cret", SSLMode: "disable"})
	l := waitFor(t, es, "db", func(l LiveView) bool { return l.Samples >= 2 })
	if l.State != "live" || l.Snap.Version != "16.4" || l.Snap.Conns.Max != 200 || l.Snap.Conns.IdleTx != 3 {
		t.Fatalf("live = %+v", l)
	}
	if l.Snap.TPS < 100 || l.Snap.CacheHit < 90 {
		t.Fatalf("rates = %v tps, %v%% hits", l.Snap.TPS, l.Snap.CacheHit)
	}
	if len(l.Snap.Largest) != 2 || l.Snap.Largest[0].Name != "public.events" || len(l.Snap.Replicas) != 1 {
		t.Fatalf("snapshot = %+v", l.Snap)
	}
	checks := map[string]string{}
	for _, c := range l.Snap.Ready {
		checks[c.Name] = c.State
	}
	if checks["wal_level"] != "pass" || checks["Primary keys"] != "warn" || checks["Replication right"] != "warn" {
		t.Fatalf("checks = %+v", l.Snap.Ready)
	}
	st.mu.Lock()
	ro := st.startup["default_transaction_read_only"]
	for _, q := range st.queries {
		low := strings.ToLower(q)
		for _, w := range []string{"insert ", "update ", "delete ", "create ", "drop ", "alter ", "grant "} {
			if strings.Contains(low, w) && !strings.Contains(low, "tup_") {
				t.Errorf("a query writes: %s", q)
			}
		}
	}
	st.mu.Unlock()
	if ro != "on" {
		t.Fatal("the session was not read-only")
	}
	es.Disconnect("db")
	if _, ok := es.View().Live["db"]; ok {
		t.Fatal("the connection is still listed")
	}
}

func TestLiveSaysAWrongPasswordPlainly(t *testing.T) {
	srv := &pgtest.Server{Password: "right", Answer: (&stats{}).answer}
	e := liveEnv(t, srv)
	es := New(nil)
	es.found("local", []Database{{ID: "db", Engine: "postgresql", Name: "app"}})
	e.Connect(context.Background(), es, "db", Form{Host: "h", Port: 5432, User: "app", Database: "app", Password: "wrong-one"})
	l := waitFor(t, es, "db", func(l LiveView) bool { return l.State == "failed" })
	if l.Error != "the password for app was refused" || strings.Contains(l.Error, "wrong-one") {
		t.Fatalf("error = %q", l.Error)
	}
}

func TestLiveThroughPortForwardAndSecret(t *testing.T) {
	st := &stats{}
	srv := &pgtest.Server{Password: "s3cret", Answer: st.answer}
	e := liveEnv(t, srv)
	var forwarded []string
	stopped := false
	e.Forward = func(_ context.Context, args []string) (string, func(), error) {
		forwarded = args
		return "127.0.0.1:61234", func() { stopped = true }, nil
	}
	es := New(nil)
	es.found("k8s:eks-prod", []Database{{ID: "db", Engine: "postgresql", Name: "ledger",
		Route: Route{Host: "ledger-rw.payments.svc", Port: 5432, Forward: "svc/ledger-rw", ForwardContext: "eks-prod", ForwardNS: "payments"},
		Login: Login{User: "app", Database: "app", PasswordIn: "secret payments/ledger-app (password)",
			Secret: &SecretRef{Kind: Kubernetes, Context: "eks-prod", Namespace: "payments", Name: "ledger-app", Key: "password"}}}})
	ctx, cancel := context.WithCancel(context.Background())
	e.Connect(ctx, es, "db", Form{Port: 5432, User: "app", Database: "app", UseSecret: true, Forward: true})
	l := waitFor(t, es, "db", func(l LiveView) bool { return l.Samples >= 1 })
	if got := strings.Join(forwarded, " "); got != "--context eks-prod -n payments port-forward svc/ledger-rw :5432 --address 127.0.0.1" {
		t.Fatalf("port-forward = %q", got)
	}
	if !strings.Contains(strings.Join(l.Steps, "\n"), "password read from secret payments/ledger-app") {
		t.Fatalf("steps = %v", l.Steps)
	}
	cancel()
	waitFor(t, es, "db", func(l LiveView) bool { return l.State == "closed" })
	time.Sleep(50 * time.Millisecond)
	if !stopped {
		t.Fatal("the port-forward was left open")
	}
}

func TestOnlyPostgresIsReadLive(t *testing.T) {
	es := New(nil)
	es.found("local", []Database{{ID: "db", Engine: "mysql", Name: "cms"}})
	testEnv(&fake{}).Connect(context.Background(), es, "db", Form{})
	l := waitFor(t, es, "db", func(l LiveView) bool { return l.State == "failed" })
	if !strings.Contains(l.Error, "PostgreSQL only") {
		t.Fatalf("error = %q", l.Error)
	}
	_ = sessions.Env{}
}
