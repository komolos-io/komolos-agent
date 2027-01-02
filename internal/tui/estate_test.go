package tui

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"

	"github.com/komolos-io/komolos-agent/internal/estate"
	"github.com/komolos-io/komolos-agent/internal/pgwire/pgtest"
	"github.com/komolos-io/komolos-agent/internal/sessions"
)

// estateRun answers kubectl and aws from the estate package's test answers.
func estateRun(_ context.Context, c sessions.Command) ([]byte, error) {
	has := func(w ...string) bool {
		for _, x := range w {
			if !slices.Contains(c.Args, x) {
				return false
			}
		}
		return true
	}
	file := func(n string) ([]byte, error) { return os.ReadFile(filepath.Join("..", "estate", "testdata", n)) }
	switch {
	case c.Name == "kubectl" && has("top"):
		return file("top.txt")
	case c.Name == "kubectl" && has("get", "secret"):
		return []byte("czNjcmV0"), nil // s3cret
	case c.Name == "kubectl" && has("get"):
		return file("kube.json")
	case c.Name == "aws" && has("sts"):
		return file("sts.json")
	case c.Name == "aws" && has("describe-regions"):
		return file("regions.json")
	case c.Name == "aws" && has("describe-db-instances") && has("eu-west-1"):
		return file("rds-instances.json")
	case c.Name == "aws" && has("describe-db-clusters") && has("eu-west-1"):
		return file("rds-clusters.json")
	case c.Name == "aws" && has("describe-db-instances"):
		return []byte(`{"DBInstances":[]}`), nil
	case c.Name == "aws" && has("describe-db-clusters"):
		return []byte(`{"DBClusters":[]}`), nil
	case c.Name == "aws" && has("get-metric-data"):
		return []byte(`{"MetricDataResults":[]}`), nil
	}
	return nil, fmt.Errorf("no answer for %s %v", c.Name, c.Args)
}

func estateReport() *sessions.Report {
	return &sessions.Report{Sessions: []sessions.Session{
		{Provider: sessions.Kubernetes, Name: "eks-prod", Account: "prod", Status: sessions.Unverified},
		{Provider: sessions.Kubernetes, Name: "old-lab", Status: sessions.Expired, Detail: "the token has expired", SignIn: []string{"aws", "sso", "login"}},
		{Provider: sessions.AWS, Name: "prod", Default: true, Region: "eu-west-1", Status: sessions.Unverified},
	}}
}

func newEstateHarness(t *testing.T, w, h int, srv *pgtest.Server) *harness {
	t.Helper()
	dir := t.TempDir()
	for _, k := range []string{"TMP", "TEMP", "TMPDIR"} {
		t.Setenv(k, dir)
	}
	e := estate.Env{Env: sessions.Env{Home: dir, GOOS: "linux", Getenv: func(string) string { return "" }, Now: time.Now,
		LookPath: func(string) (string, error) { return "", errors.New("no") }, Run: estateRun}}
	e.Probe = func(context.Context, string) (net.Conn, error) { return nil, errors.New("connection refused") }
	e.Dial = func(context.Context, string) (net.Conn, error) {
		if srv == nil {
			return nil, errors.New("connection refused")
		}
		a, b := net.Pipe()
		go srv.Serve(b)
		return a, nil
	}
	e.Forward = func(context.Context, []string) (string, func(), error) { return "127.0.0.1:61234", func() {}, nil }
	hs := &harness{t: t, msgs: make(chan tea.Msg, 256)}
	hs.m = New(context.Background(), Options{
		Version: "test", Dir: "move", NoAnimation: true, Estate: &e,
		Discover: func(context.Context) *sessions.Report { return estateReport() },
		Check:    func(context.Context, *sessions.Report) {},
		Run:      func(context.Context, *Job, *sessions.Choice) error { return nil },
	})
	hs.m.SetSend(func(msg tea.Msg) { hs.msgs <- msg })
	hs.m.Update(tea.WindowSizeMsg{Width: w, Height: h})
	hs.m.Init()
	t.Cleanup(func() { hs.m.cancel(); waitTimeout(&hs.m.wg, time.Second) })
	return hs
}

// settle passes messages on until the scan has finished.
func (h *harness) settle() {
	h.t.Helper()
	deadline := time.After(8 * time.Second)
	for {
		select {
		case msg := <-h.msgs:
			h.m.Update(msg)
		case <-deadline:
			h.t.Fatal("the scan did not finish")
		case <-time.After(30 * time.Millisecond):
			if h.m.report != nil && !h.m.est.scanning {
				return
			}
		}
	}
}

func (h *harness) screen() string { return ansi.Strip(h.m.View()) }

func TestEstateShowsWhatWasFoundWithoutAsking(t *testing.T) {
	h := newEstateHarness(t, 140, 40, nil)
	h.settle()
	s := h.screen()
	for _, want := range []string{
		"PLACES", "eks-prod", "old-lab", "sign in", "FOUND IN", "k8s eks-prod › payments › cnpg", "aws prod › eu-west-1 › rds",
		"PostgreSQL 16.4", "100 GiB", "7 databases in 3 places", "Overview", "Where", "Way in", "q quit",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("the screen has no %q:\n%s", want, s)
		}
	}
	h.press("/")
	h.typeText("ledger")
	h.press("enter")
	s = h.screen()
	for _, want := range []string{"eks-prod › payments › cnpg/ledger", "cluster prod",
		"svc/ledger-rw:5432 in the cluster", "port-forward", "password in secret", "payments/ledger-app (password)"} {
		if !strings.Contains(s, want) {
			t.Errorf("ledger's detail has no %q:\n%s", want, s)
		}
	}
	if strings.Contains(s, "What are you moving?") || strings.Contains(s, "?") && strings.Contains(s, "Which") {
		t.Fatalf("the estate asks a question:\n%s", s)
	}
	if strings.Contains(s, "plaintext-root-pw") {
		t.Fatal("a password from a pod spec is on the screen")
	}
}

func TestEstateFitsSmallWindows(t *testing.T) {
	for _, size := range [][2]int{{80, 24}, {100, 30}, {60, 16}} {
		h := newEstateHarness(t, size[0], size[1], nil)
		h.settle()
		lines := strings.Split(h.m.View(), "\n")
		if len(lines) != size[1] {
			t.Fatalf("%dx%d: %d lines", size[0], size[1], len(lines))
		}
		for i, l := range lines {
			if n := ansi.StringWidth(l); n > size[0] {
				t.Fatalf("%dx%d: line %d is %d wide: %q", size[0], size[1], i, n, ansi.Strip(l))
			}
		}
		s := h.screen()
		if !strings.Contains(s, "ledger") || !strings.Contains(s, "q quit") {
			t.Fatalf("%dx%d:\n%s", size[0], size[1], s)
		}
		if size[0] >= 80 && !strings.Contains(s, "eks-prod › payments") {
			t.Fatalf("%dx%d: where it was found is not shown:\n%s", size[0], size[1], s)
		}
	}
}

func TestFilterPlacesAndTabs(t *testing.T) {
	h := newEstateHarness(t, 140, 40, nil)
	h.settle()
	h.press("/")
	h.typeText("rds")
	h.press("enter")
	s := h.screen()
	if !strings.Contains(s, "billing") || strings.Contains(s, "cnpg/ledger") {
		t.Fatalf("filter:\n%s", s)
	}
	h.press("esc", "tab")
	for placeList(h.m.est.es.View())[h.m.est.placeCursor].Name != "eks-prod" {
		h.press("down")
	}
	h.press("enter")
	s = h.screen()
	if !strings.Contains(s, "only eks-prod") || strings.Contains(s, "rds/billing") {
		t.Fatalf("place:\n%s", s)
	}
	h.press("3") // still only eks-prod: its first database
	s = h.screen()
	if !strings.Contains(s, "kubeconfig context eks-prod") || !strings.Contains(s, "kubectl --context eks-prod get pods") {
		t.Fatalf("how found:\n%s", s)
	}
	h.press("2")
	if s = h.screen(); !strings.Contains(s, "CPU") || !strings.Contains(s, "kubectl top") {
		t.Fatalf("metrics:\n%s", s)
	}
}

func TestConnectFormAndLive(t *testing.T) {
	st := &liveStats{}
	srv := &pgtest.Server{Password: "s3cret", Answer: st.answer}
	h := newEstateHarness(t, 140, 40, srv)
	h.settle()
	// For ledger, port-forward and the secret are chosen already.
	h.press("/")
	h.typeText("ledger")
	h.press("enter", "enter")
	s := h.screen()
	for _, want := range []string{"Connect to ledger", "kubectl port-forward svc/ledger-rw", "127.0.0.1, opened by port-forward",
		"read from secret payments/ledger-app", "Database  app", "prefer", "read-only session"} {
		if !strings.Contains(s, want) {
			t.Fatalf("the form has no %q:\n%s", want, s)
		}
	}
	h.press("enter")
	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) && !strings.Contains(h.screen(), "Transactions") {
		select {
		case msg := <-h.msgs:
			h.m.Update(msg)
		case <-time.After(50 * time.Millisecond):
		}
	}
	s = h.screen()
	for _, want := range []string{"live", "read-only", "Transactions", "Connections", "48 of 200", "idle in a transaction",
		"public.events", "For a move", "wal_level"} {
		if !strings.Contains(s, want) {
			t.Fatalf("the live tab has no %q:\n%s", want, s)
		}
	}
}

func TestTypedPasswordIsNeverDrawn(t *testing.T) {
	h := newEstateHarness(t, 140, 40, nil)
	h.settle()
	h.press("down") // billing: AWS, the password can be typed
	h.press("c")
	f := h.m.est.form
	for f.fields[f.at].key != "password" {
		h.press("tab")
	}
	h.press("left") // "type it"
	for f.fields[f.at].choice != 0 {
		h.press("left")
	}
	h.typeText(secret)
	if s := h.m.View(); strings.Contains(s, secret) {
		t.Fatal("the typed password is drawn")
	}
	h.press("enter")
	if f.get("password").value() != "" {
		t.Fatal("the typed password was kept in the form")
	}
}

// liveStats answers the live view's queries.
type liveStats struct{ n int }

func (s *liveStats) answer(q string) ([]string, [][]string, string) {
	one := func(v ...string) ([]string, [][]string, string) { return make([]string, len(v)), [][]string{v}, "" }
	switch {
	case strings.Contains(q, "server_version"):
		return one("16.4", "1209600", "f", "app", "app", "200", "logical", "10", "10")
	case strings.Contains(q, "pg_stat_activity"):
		return one("48", "12", "33", "3", "0")
	case strings.Contains(q, "pg_stat_database"):
		s.n++
		return one(fmt.Sprint(s.n*2400), fmt.Sprint(s.n*50000), fmt.Sprint(s.n*400), fmt.Sprint(s.n*96000), fmt.Sprint(s.n*2400))
	case strings.Contains(q, "client_addr"):
		return make([]string, 3), [][]string{{"10.0.2.40/32", "streaming", "16384"}}, ""
	case strings.Contains(q, "pg_replication_slots"):
		return one("1", "1")
	case strings.Contains(q, "datname"):
		return make([]string, 2), [][]string{{"app", "45097156608"}}, ""
	case strings.Contains(q, "relispartition"):
		return one("42", "2")
	case strings.Contains(q, "pg_stat_user_tables"):
		return make([]string, 3), [][]string{{"public.events", "19327352832", "120000000"}}, ""
	case strings.Contains(q, "pg_extension"):
		return make([]string, 1), [][]string{{"plpgsql 1.0"}}, ""
	case strings.Contains(q, "rolsuper"):
		return one("f", "t", "f")
	}
	return nil, nil, "unexpected"
}

// typeText types s, one key per letter.
func (h *harness) typeText(s string) {
	for _, r := range s {
		h.m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
	}
}
