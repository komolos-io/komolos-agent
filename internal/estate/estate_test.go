package estate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/komolos-io/komolos-agent/internal/sessions"
)

// fake answers kubectl and aws from testdata, and records every call.
type fake struct {
	mu    sync.Mutex
	calls []string
	fail  map[string]string // a word in the call → the error
}

func (f *fake) run(_ context.Context, c sessions.Command) ([]byte, error) {
	line := c.Name + " " + strings.Join(c.Args, " ")
	f.mu.Lock()
	f.calls = append(f.calls, line)
	f.mu.Unlock()
	for k, v := range f.fail {
		if strings.Contains(line, k) {
			return nil, errors.New(v)
		}
	}
	has := func(w ...string) bool {
		for _, x := range w {
			if !slices.Contains(c.Args, x) {
				return false
			}
		}
		return true
	}
	file := func(n string) ([]byte, error) { return os.ReadFile(filepath.Join("testdata", n)) }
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
	case c.Name == "aws" && has("describe-db-instances"):
		if has("eu-west-1") {
			return file("rds-instances.json")
		}
		return []byte(`{"DBInstances":[]}`), nil
	case c.Name == "aws" && has("describe-db-clusters"):
		if has("eu-west-1") {
			return file("rds-clusters.json")
		}
		return []byte(`{"DBClusters":[]}`), nil
	case c.Name == "aws" && has("get-metric-data"):
		return cloudwatchAnswer(), nil
	case c.Name == "aws" && has("get-secret-value"):
		return []byte(`{"SecretString":"{\"username\":\"billing_admin\",\"password\":\"from-sm\"}"}`), nil
	}
	return nil, fmt.Errorf("no fake for %s", line)
}

func cloudwatchAnswer() []byte {
	type r struct {
		Id         string
		Timestamps []time.Time
		Values     []float64
	}
	var out struct{ MetricDataResults []r }
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	for i, base := range []float64{30, 120, 150 << 30, 900, 400} {
		x := r{Id: fmt.Sprintf("m%d", i)}
		for k := 0; k < 36; k++ { // newest first, as CloudWatch sends
			x.Timestamps = append(x.Timestamps, now.Add(-time.Duration(k)*5*time.Minute))
			x.Values = append(x.Values, base+float64(k))
		}
		out.MetricDataResults = append(out.MetricDataResults, x)
	}
	b, _ := json.Marshal(out)
	return b
}

func testEnv(f *fake) Env {
	home := filepathTemp()
	return Env{Env: sessions.Env{Home: home, GOOS: "linux", Getenv: func(string) string { return "" }, Now: time.Now,
		LookPath: func(n string) (string, error) { return "", errors.New("not installed") }, Run: f.run},
		Probe: func(context.Context, string) (net.Conn, error) { return nil, errors.New("connection refused") }}
}

var tempOnce sync.Once
var tempDir string

func filepathTemp() string {
	tempOnce.Do(func() { tempDir, _ = os.MkdirTemp("", "estate") })
	return tempDir
}

func report() *sessions.Report {
	return &sessions.Report{Sessions: []sessions.Session{
		{Provider: sessions.Kubernetes, Name: "eks-prod", Account: "prod", Detail: "server ABCD.gr7.eu-west-1.eks.amazonaws.com", Status: sessions.Unverified},
		{Provider: sessions.Kubernetes, Name: "old-lab", Status: sessions.Expired, Detail: "the token has expired", SignIn: []string{"aws", "sso", "login"}},
		{Provider: sessions.AWS, Name: "prod", Default: true, Region: "eu-west-1", Status: sessions.Unverified},
		{Provider: sessions.AWS, Name: "prod-admin", Region: "eu-west-1", Status: sessions.Unverified},
		{Provider: sessions.Azure, Name: "sub-1", Status: sessions.Unverified},
	}}
}

func scan(t *testing.T, f *fake) View {
	t.Helper()
	es := New(nil)
	Scan(context.Background(), testEnv(f), es, report())
	return es.View()
}

func find(t *testing.T, v View, name string) Database {
	t.Helper()
	for _, d := range v.Databases {
		if d.Name == name {
			return d
		}
	}
	t.Fatalf("no database %q in %v", name, names(v))
	return Database{}
}

func names(v View) []string {
	var out []string
	for _, d := range v.Databases {
		out = append(out, d.Name)
	}
	return out
}

func TestKubernetesSaysWhereEachDatabaseIs(t *testing.T) {
	v := scan(t, &fake{})
	ledger := find(t, v, "ledger")
	if ledger.Kind != "CloudNativePG cluster" || ledger.Version != "16.4" || ledger.Engine != "postgresql" {
		t.Fatalf("ledger = %+v", ledger)
	}
	if got := strings.Join(ledger.Place.Path(), " › "); got != "eks-prod › payments › cnpg/ledger" {
		t.Fatalf("path = %q", got)
	}
	if ledger.Fact("Pods") != "3 of 3 ready" || ledger.Fact("Restarts") != "1" || !ledger.Healthy {
		t.Fatalf("facts = %+v", ledger.Facts)
	}
	if ledger.Route.Forward != "svc/ledger-rw" || ledger.Route.Port != 5432 {
		t.Fatalf("the primary's service was not picked: %+v", ledger.Route)
	}
	if ledger.SizeBytes != 100<<30 || !strings.Contains(ledger.Fact("Storage"), "100 GiB gp3, 3 claims") {
		t.Fatalf("storage = %q, %d", ledger.Fact("Storage"), ledger.SizeBytes)
	}
	if ledger.Login.User != "app" || ledger.Login.PasswordIn != "secret payments/ledger-app (password)" {
		t.Fatalf("login = %+v", ledger.Login)
	}
	if cpu, ok := ledger.Metric("cpu"); !ok || fmt.Sprintf("%.3f", cpu.Points[0]) != "0.278" {
		t.Fatalf("cpu = %+v", ledger.Series)
	}

	orders := find(t, v, "orders-db")
	if orders.Kind != "StatefulSet" || orders.Version != "15.6" || orders.Route.Forward != "svc/orders-db" {
		t.Fatalf("orders = %+v", orders)
	}
	if orders.Login.User != "shop" || orders.Login.Database != "orders" || orders.Login.PasswordIn != "secret shop/orders-db-secret (password)" {
		t.Fatalf("login = %+v", orders.Login)
	}
	if orders.Fact("Age") == "" || orders.Fact("CPU") != "asks 250m, no limit" {
		t.Fatalf("facts = %+v", orders.Facts)
	}
	if mem, ok := orders.Metric("memory"); !ok || mem.Points[0] != 412<<20 {
		t.Fatalf("a pod named like another database's was counted: %+v", orders.Series)
	}

	cms := find(t, v, "cms-mysql")
	if cms.Kind != "Deployment" || cms.Engine != "mysql" || cms.Moves || !strings.Contains(cms.Fact("Storage"), "no volume claim") {
		t.Fatalf("cms = %+v", cms)
	}
	if !strings.Contains(cms.Fact("Service"), "outside at a1b2c3.elb") {
		t.Fatalf("service = %q", cms.Fact("Service"))
	}
	for _, d := range v.Databases {
		if d.Name == "web" || d.Name == "web-5f" {
			t.Fatal("nginx was taken for a database")
		}
	}
}

func TestAPasswordInAPodSpecIsNeverShown(t *testing.T) {
	v := scan(t, &fake{})
	b, _ := json.Marshal(v)
	if strings.Contains(string(b), "plaintext-root-pw") {
		t.Fatal("the pod spec's password is in the estate's JSON")
	}
	cms := find(t, v, "cms-mysql")
	if !strings.Contains(cms.Login.PasswordIn, "in plain text") {
		t.Fatalf("password in = %q", cms.Login.PasswordIn)
	}
	if strings.Contains(fmt.Sprintf("%+v", cms), "plaintext-root-pw") {
		t.Fatal("the password is in the database's printed form")
	}
}

func TestAWSReadsEveryRegionOnceAndMergesAurora(t *testing.T) {
	f := &fake{}
	v := scan(t, f)
	billing := find(t, v, "billing")
	if got := strings.Join(billing.Place.Path(), " › "); got != "prod › eu-west-1 › rds/billing" {
		t.Fatalf("path = %q", got)
	}
	if billing.Place.Account != "111122223333" || billing.Place.Network != "vpc-0a1b2c3d" || billing.Place.Zone != "eu-west-1a" {
		t.Fatalf("place = %+v", billing.Place)
	}
	if billing.Login.PasswordIn != "AWS Secrets Manager" || billing.Login.User != "billing_admin" || billing.Login.Database != "billing" {
		t.Fatalf("login = %+v", billing.Login)
	}
	cpu, ok := billing.Metric("cpu")
	if !ok || len(cpu.Points) != 36 || cpu.Points[0] != 65 || cpu.Points[35] != 30 {
		t.Fatalf("CloudWatch points are not oldest first: %+v", cpu)
	}
	// 400 GiB allocated, 150 GiB free at the last point: 250 GiB used.
	if billing.SizeBytes != 250<<30 || billing.SizeKind != "used" || !strings.HasPrefix(billing.Fact("Storage"), "250 GiB used of 400 GiB gp3") {
		t.Fatalf("storage = %q, %d", billing.Fact("Storage"), billing.SizeBytes)
	}
	an := find(t, v, "analytics")
	if an.Kind != "Aurora cluster" || an.Fact("Instances") != "analytics-1 (writer), analytics-2" || an.Fact("Class") != "db.r6g.xlarge" {
		t.Fatalf("analytics = %+v", an)
	}
	if !strings.Contains(an.Login.PasswordIn, "IAM sign-in") {
		t.Fatalf("login = %+v", an.Login)
	}
	for _, d := range v.Databases {
		if d.Name == "analytics-1" || d.Name == "analytics-2" {
			t.Fatal("an Aurora member was listed on its own")
		}
	}
	if r := find(t, v, "billing-replica"); r.Kind != "RDS read replica" {
		t.Fatalf("replica = %+v", r)
	}
	// Two profiles reach the same account: it is read once.
	n := 0
	for _, c := range f.calls {
		if strings.Contains(c, "describe-db-instances") && strings.Contains(c, "eu-west-1") {
			n++
		}
		if c2 := strings.Fields(c); c2[0] == "aws" && !awsReadOnly(c2[1:]) {
			t.Fatalf("a call that is not read-only was run: %s", c)
		}
	}
	if n != 1 {
		t.Fatalf("eu-west-1 was read %d times", n)
	}
	var admin Source
	for _, s := range v.Sources {
		if s.Name == "prod-admin" {
			admin = s
		}
	}
	if !strings.Contains(admin.Note, "same account as prod") {
		t.Fatalf("prod-admin = %+v", admin)
	}
}

func TestSourcesSayWhatWasNotRead(t *testing.T) {
	v := scan(t, &fake{})
	by := map[string]Source{}
	for _, s := range v.Sources {
		by[s.ID] = s
	}
	if s := by["k8s:old-lab"]; s.State != SignIn || s.Fix != "aws sso login" {
		t.Fatalf("expired context = %+v", s)
	}
	if s := by["azure:sub-1"]; s.State != NotScanned || !strings.Contains(s.Note, "not read, by this version") {
		t.Fatalf("azure = %+v", s)
	}
	if s := by["k8s:eks-prod"]; s.State != Read || s.Found != 3 || len(s.Ran) < 2 {
		t.Fatalf("eks-prod = %+v", s)
	}
	if s := by["aws:prod"]; s.State != Read || s.Found != 4 || s.Regions != 3 || !strings.Contains(s.Detail, "1 with databases") {
		t.Fatalf("aws prod = %+v", s)
	}
	if !v.Done {
		t.Fatal("the scan did not say it was done")
	}
}

func TestFailuresAreSortedIntoWhatToDo(t *testing.T) {
	f := &fake{fail: map[string]string{
		"--context eks-prod":      "error: You must be logged in to the server (Unauthorized)",
		"sts get-caller-identity": "Error when retrieving token from sso: Token has expired and refresh failed",
	}}
	v := scan(t, f)
	for _, s := range v.Sources {
		switch s.ID {
		case "k8s:eks-prod", "aws:prod", "aws:prod-admin":
			if s.State != SignIn {
				t.Fatalf("%s = %+v", s.ID, s)
			}
		}
	}
	f = &fake{fail: map[string]string{"--context eks-prod get": "Unable to connect to the server: dial tcp 10.0.0.1:443: i/o timeout"}}
	v = scan(t, f)
	for _, s := range v.Sources {
		if s.ID == "k8s:eks-prod" && (s.State != Failed || !strings.Contains(s.Note, "did not answer from here")) {
			t.Fatalf("unreachable = %+v", s)
		}
	}
}

func TestANamespaceOnlyLoginIsReadWhereItMay(t *testing.T) {
	f := &fake{fail: map[string]string{"--all-namespaces -o json": `pods is forbidden: User "dev" cannot list resource "pods" in API group "" at the cluster scope`}}
	v := scan(t, f)
	for _, s := range v.Sources {
		if s.ID == "k8s:eks-prod" && (s.State != Partial || s.Found != 3) {
			t.Fatalf("eks-prod = %+v", s)
		}
	}
}

func TestReadSecret(t *testing.T) {
	e := testEnv(&fake{})
	p, err := ReadSecret(context.Background(), e, &SecretRef{Kind: Kubernetes, Context: "c", Namespace: "n", Name: "s", Key: "password"})
	if err != nil || p != "s3cret" {
		t.Fatalf("kube = %q, %v", p, err)
	}
	p, err = ReadSecret(context.Background(), e, &SecretRef{Kind: AWS, Profile: "prod", Region: "eu-west-1", ARN: "arn"})
	if err != nil || p != "from-sm" {
		t.Fatalf("aws = %q, %v", p, err)
	}
}

func TestImageVersionAndQuantity(t *testing.T) {
	for in, want := range map[string]string{
		"postgres:16.2-bookworm": "16.2", "bitnami/postgresql:15.4.0-debian-11-r0": "15.4.0", "postgres:latest": "",
		"ghcr.io/zalando/spilo-16:3.2-p2": "16", "registry.developers.crunchydata.com/crunchydata/crunchy-postgres:ubi8-16.2-0": "16.2",
		"postgres": "", "mysql:8.0": "8.0", "postgres@sha256:abc": "", "localhost:5000/postgres:14": "14",
	} {
		if got := imageVersion(in); got != want {
			t.Errorf("imageVersion(%q) = %q, want %q", in, got, want)
		}
	}
	for in, want := range map[string]float64{"100Gi": 100 << 30, "500m": 0.5, "2": 2, "512Mi": 512 << 20, "1G": 1e9, "1.5": 1.5} {
		if got, ok := quantity(in); !ok || got != want {
			t.Errorf("quantity(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestReadinessFollowsWhatTheMoveNeeds(t *testing.T) {
	c := readiness(Snapshot{WALLevel: "replica", MaxSlots: 10, Slots: 10, MaxSenders: 10, Tables: 40, NoKey: 3})
	got := map[string]string{}
	for _, x := range c {
		got[x.Name] = x.State
	}
	want := map[string]string{"wal_level": "fail", "Replication slots": "fail", "WAL senders": "pass", "Replication right": "warn", "Primary keys": "warn"}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %s, want %s (%v)", k, got[k], v, c)
		}
	}
}

func TestSavedLoginFromPgpass(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, ".pgpass"), []byte("# comment\nother:5432:*:x:no\nbilling.c1x2y3z4.eu-west-1.rds.amazonaws.com:5432:*:billing_admin:pa\\:ss\n"), 0o600)
	e := Env{Env: sessions.Env{Home: dir, GOOS: "linux", Getenv: func(string) string { return "" }}}
	s, ok := SavedLogin(e, "billing.c1x2y3z4.eu-west-1.rds.amazonaws.com", 5432, "", "billing")
	if !ok || s.User != "billing_admin" || s.password != "pa:ss" || s.From != "the pgpass file" {
		t.Fatalf("saved = %+v, %v", s, ok)
	}
	if _, ok := SavedLogin(e, "nowhere", 5432, "", ""); ok {
		t.Fatal("a login was found for a host that has none")
	}
}

func TestSSHConfigHosts(t *testing.T) {
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, ".ssh"), 0o700)
	os.WriteFile(filepath.Join(dir, ".ssh", "config"), []byte("Host *\n  ServerAliveInterval 30\nHost db1 db2\n  HostName 10.0.0.5\n  User ops\nHost bastion-*\n  User x\nMatch host foo\n  User y\n"), 0o600)
	hs := sshConfigHosts(Env{Env: sessions.Env{Home: dir}})
	if len(hs) != 2 || hs[0].alias != "db1" || hs[1].hostname != "10.0.0.5" || hs[1].user != "ops" {
		t.Fatalf("hosts = %+v", hs)
	}
}
