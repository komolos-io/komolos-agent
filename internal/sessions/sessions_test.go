package sessions

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/komolos-io/komolos-agent/internal/ui"
)

// secret appears in every fake credential. No output may contain it.
const secret = "SENTINEL-SECRET-d41d8cd98f00b204"

var now = time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)

type fake struct {
	t     *testing.T
	home  string
	vars  map[string]string
	noCLI map[string]bool
	mu    sync.Mutex
	ran   []Command
	// reply maps a command line prefix to its stdout and error.
	reply map[string]func(Command) ([]byte, error)
}

func newFake(t *testing.T) *fake {
	return &fake{t: t, home: t.TempDir(), vars: map[string]string{}, noCLI: map[string]bool{},
		reply: map[string]func(Command) ([]byte, error){}}
}

func (f *fake) env() Env {
	return Env{
		Home: f.home, GOOS: "linux",
		Getenv: func(k string) string { return f.vars[k] },
		Now:    func() time.Time { return now },
		LookPath: func(name string) (string, error) {
			if f.noCLI[name] {
				return "", errors.New("not found")
			}
			return "/usr/bin/" + name, nil
		},
		Run: func(_ context.Context, c Command) ([]byte, error) {
			f.mu.Lock()
			f.ran = append(f.ran, c)
			f.mu.Unlock()
			line := c.CommandLine()
			best := ""
			for prefix := range f.reply {
				if strings.HasPrefix(line, prefix) && len(prefix) >= len(best) {
					best = prefix
				}
			}
			if fn, ok := f.reply[best]; ok {
				return fn(c)
			}
			return nil, fmt.Errorf("unexpected command %q", line)
		},
	}
}

func (f *fake) write(rel, content string) string {
	p := filepath.Join(f.home, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		f.t.Fatal(err)
	}
	return p
}

func ok(out string) func(Command) ([]byte, error) {
	return func(Command) ([]byte, error) { return []byte(out), nil }
}

func fail(msg string) func(Command) ([]byte, error) {
	return func(Command) ([]byte, error) { return nil, errors.New(msg) }
}

func jwt(exp time.Time) string {
	enc := base64.RawURLEncoding.EncodeToString
	return enc([]byte(`{"alg":"RS256"}`)) + "." +
		enc([]byte(fmt.Sprintf(`{"sub":"%s","exp":%d}`, secret, exp.Unix()))) + "." + enc([]byte(secret))
}

func ssoCachePath(key string) string {
	sum := sha1.Sum([]byte(key))
	return filepath.Join(".aws", "sso", "cache", hex.EncodeToString(sum[:])+".json")
}

func find(t *testing.T, r *Report, provider, name string) Session {
	t.Helper()
	for _, s := range r.Sessions {
		if s.Provider == provider && s.Name == name {
			return s
		}
	}
	t.Fatalf("no %s session %q in %+v", provider, name, r.Sessions)
	return Session{}
}

const kubeJSON = `{
  "current-context": "kind-dev",
  "contexts": [
    {"name": "kind-dev", "context": {"cluster": "kind-dev", "user": "kind-dev", "namespace": "shop"}},
    {"name": "eks-prod", "context": {"cluster": "arn:aws:eks:af-south-1:111122223333:cluster/prod", "user": "eks-user"}},
    {"name": "gke-data", "context": {"cluster": "gke_p1_europe-west1_data", "user": "gke-user"}},
    {"name": "aks-lagos", "context": {"cluster": "aks-lagos", "user": "aks-user"}},
    {"name": "orphan", "context": {"cluster": "kind-dev", "user": "gone"}}
  ],
  "clusters": [
    {"name": "kind-dev", "cluster": {"server": "https://127.0.0.1:6443", "certificate-authority-data": "DATA+OMITTED"}},
    {"name": "arn:aws:eks:af-south-1:111122223333:cluster/prod", "cluster": {"server": "https://ABC.gr7.af-south-1.eks.amazonaws.com"}}
  ],
  "users": [
    {"name": "kind-dev", "user": {"client-certificate-data": "DATA+OMITTED", "client-key-data": "DATA+OMITTED"}},
    {"name": "eks-user", "user": {"exec": {"command": "aws", "args": ["--region", "af-south-1", "eks", "get-token", "--cluster-name", "prod", "--profile", "staging"]}}},
    {"name": "gke-user", "user": {"exec": {"command": "gke-gcloud-auth-plugin"}}},
    {"name": "aks-user", "user": {"exec": {"command": "kubelogin", "args": ["get-token", "--login", "spn", "--client-secret", "` + secret + `"]}}}
  ]
}`

// estate sets up a machine signed in to every provider, with some sessions
// valid and some expired.
func estate(t *testing.T) *fake {
	f := newFake(t)

	// AWS: an SSO session that is valid, a legacy SSO profile never signed
	// in, a role through it, static keys, expired temporary keys, an SSO
	// profile that renews itself, and a settings-only profile.
	f.write(".aws/config", `
[default]
sso_session = corp
sso_account_id = 111122223333
sso_role_name = Admin
region = af-south-1

[sso-session corp]
sso_start_url = https://corp.awsapps.com/start
sso_region = eu-west-1

[profile staging]
sso_start_url = https://legacy.awsapps.com/start
sso_account_id = 444455556666
sso_role_name = ReadOnly

[profile ops]
role_arn = arn:aws:iam::777788889999:role/ops
source_profile = staging

[profile renew]
sso_session = renewer
sso_account_id = 121212121212

[sso-session renewer]
sso_start_url = https://renew.awsapps.com/start

[profile console]
login_session = arn:aws:iam::101010101010:user/dev
region = af-south-1

[profile settings-only]
region = eu-west-1
output = json
`)
	f.write(".aws/credentials", `
[keys]
aws_access_key_id = AKIA`+secret+`
aws_secret_access_key = `+secret+`

[temp]
aws_access_key_id = ASIA`+secret+`
aws_secret_access_key = `+secret+`
aws_session_token = `+secret+`
aws_expiration = 2026-12-20T08:00:00Z
`)
	f.write(ssoCachePath("corp"), `{"startUrl":"https://corp.awsapps.com/start","accessToken":"`+secret+`","expiresAt":"2026-12-20T15:00:00Z"}`)
	f.write(ssoCachePath("renewer"), `{"accessToken":"`+secret+`","expiresAt":"2026-12-20T07:00:00Z","refreshToken":"`+secret+`","clientSecret":"`+secret+`","registrationExpiresAt":"2027-03-01T00:00:00Z"}`)

	// Azure: azureProfile.json with a BOM, as az writes it.
	f.write(".azure/azureProfile.json", "\xef\xbb\xbf"+`{"installationId":"x","subscriptions":[
 {"id":"sub-1","name":"Contoso Prod","state":"Enabled","tenantId":"t1","isDefault":true,"user":{"name":"timi@contoso.com","type":"user"}},
 {"id":"sub-2","name":"Old Tenant","state":"Disabled","tenantId":"t2","isDefault":false,"user":{"name":"former@other.com","type":"user"}},
 {"id":"sub-3","name":"CI","state":"Enabled","tenantId":"t1","isDefault":false,"user":{"name":"app-id-1","type":"servicePrincipal"}}
]}`)
	f.write(".azure/msal_token_cache.json", `{"AccessToken":{"k":{"secret":"`+secret+`"}},"RefreshToken":{"k":{"secret":"`+secret+`"}},"Account":{"k":{"username":"Timi@Contoso.com"}}}`)
	f.write(".azure/service_principal_entries.json", `[{"client_id":"app-id-1","tenant":"t1","client_secret":"`+secret+`"}]`)

	// Google Cloud: two configurations, one signed out; a signed-in service
	// account no configuration uses; application default credentials.
	f.write(".config/gcloud/active_config", "work\n")
	f.write(".config/gcloud/configurations/config_work", "[core]\naccount = timi@example.com\nproject = komolos-prod\n[compute]\nregion = africa-south1\n")
	f.write(".config/gcloud/configurations/config_old", "[core]\naccount = gone@example.com\n")
	f.write(".config/gcloud/configurations/config_empty", "[core]\nproject = nothing\n")
	f.write(".config/gcloud/legacy_credentials/timi@example.com/adc.json", `{"refresh_token":"`+secret+`"}`)
	f.write(".config/gcloud/legacy_credentials/ci@komolos-prod.iam.gserviceaccount.com/adc.json", `{"private_key":"`+secret+`"}`)
	f.write(".config/gcloud/credentials.db", secret)
	f.write(".config/gcloud/application_default_credentials.json", `{"type":"authorized_user","client_secret":"`+secret+`","refresh_token":"`+secret+`","quota_project_id":"komolos-prod"}`)

	// Oracle Cloud: an API-key DEFAULT and an expired session profile that
	// inherits DEFAULT's region.
	key := f.write(".oci/key.pem", "-----BEGIN PRIVATE KEY-----\n"+secret+"\n")
	tok := f.write(".oci/sessions/LAGOS/token", jwt(now.Add(-2*time.Hour)))
	f.write(".oci/config", fmt.Sprintf(`[DEFAULT]
user=ocid1.user.oc1..aaa
fingerprint=aa:bb
tenancy=ocid1.tenancy.oc1..ten
region=af-johannesburg-1
key_file=%s

[LAGOS]
tenancy=ocid1.tenancy.oc1..ten2
security_token_file=%s
key_file=%s

[LIVE]
tenancy=ocid1.tenancy.oc1..ten3
security_token_file=~/.oci/sessions/LIVE/token
`, key, tok, key))
	f.write(".oci/sessions/LIVE/token", jwt(now.Add(30*time.Minute)))

	// DigitalOcean and Hetzner.
	f.write(".config/doctl/config.yaml", `access-token: `+secret+`
auth-contexts:
  team: `+secret+`
  empty: ""
context: team
output: text
`)
	f.write(".config/hcloud/cli.toml", `active_context = "lagos"

[[contexts]]
  name = "lagos"
  token = "`+secret+`"

[[contexts]]
  name = "blank"
  token = ""
`)

	// Kubernetes.
	f.write(".kube/config", "apiVersion: v1\n# "+secret+"\n")
	f.reply["kubectl config view -o json"] = ok(kubeJSON)
	return f
}

func TestDetectAWS(t *testing.T) {
	f := estate(t)
	r := Detect(context.Background(), f.env())

	def := find(t, r, AWS, "default")
	if def.Kind != "SSO" || def.Status != Active || !def.Default || def.Account != "111122223333" || def.Region != "af-south-1" {
		t.Errorf("default: %+v", def)
	}
	if def.Expires == nil || !def.Expires.Equal(time.Date(2026, 12, 20, 15, 0, 0, 0, time.UTC)) {
		t.Errorf("default expiry: %v", def.Expires)
	}
	if len(def.Evidence) != 2 || def.Evidence[1].Fact != "expiry" || def.Evidence[0].Modified == nil {
		t.Errorf("default evidence: %+v", def.Evidence)
	}

	st := find(t, r, AWS, "staging")
	if st.Status != Expired || !strings.Contains(st.Detail, "legacy.awsapps.com") {
		t.Errorf("staging: %+v", st)
	}
	if strings.Join(st.SignIn, " ") != "aws sso login --profile staging" {
		t.Errorf("staging sign-in: %v", st.SignIn)
	}

	ops := find(t, r, AWS, "ops")
	if ops.Kind != "assumed role" || ops.Account != "777788889999" || ops.Status != Expired {
		t.Errorf("ops should be expired through staging: %+v", ops)
	}
	if strings.Join(ops.SignIn, " ") != "aws sso login --profile staging" {
		t.Errorf("ops sign-in should be staging's: %v", ops.SignIn)
	}

	if k := find(t, r, AWS, "keys"); k.Kind != "access keys" || k.Status != Unverified {
		t.Errorf("keys: %+v", k)
	}
	if tmp := find(t, r, AWS, "temp"); tmp.Kind != "temporary keys" || tmp.Status != Expired {
		t.Errorf("temp: %+v", tmp)
	}
	if c := find(t, r, AWS, "console"); c.Kind != "console sign-in" || c.Account != "101010101010" || c.Identity != "dev" ||
		strings.Join(SignInCommand(c), " ") != "aws login --profile console" {
		t.Errorf("console: %+v", c)
	}
	if rn := find(t, r, AWS, "renew"); rn.Status != Active || rn.Expires == nil || rn.Expires.Year() != 2027 {
		t.Errorf("renew should renew itself: %+v", rn)
	}
	for _, s := range r.Sessions {
		if s.Name == "settings-only" {
			t.Error("a profile with no login was listed")
		}
	}
	if r.Sessions[0].Provider != AWS || r.Sessions[0].Name != "default" {
		t.Errorf("default session should come first, got %s", r.Sessions[0].Name)
	}
}

func TestDetectAWSEnvironment(t *testing.T) {
	f := newFake(t)
	f.write(".aws/config", "[profile a]\nsso_start_url = https://a\n")
	f.vars["AWS_ACCESS_KEY_ID"] = "AKIA" + secret
	f.vars["AWS_PROFILE"] = "a"
	r := Detect(context.Background(), f.env())
	env := find(t, r, AWS, "environment")
	if !env.Default || env.Evidence[0].Method != "environment" {
		t.Errorf("environment: %+v", env)
	}
	if find(t, r, AWS, "a").Default {
		t.Error("environment keys win over AWS_PROFILE")
	}
}

func TestDetectAzure(t *testing.T) {
	r := Detect(context.Background(), estate(t).env())
	p := find(t, r, Azure, "Contoso Prod")
	if p.Status != Unverified || !p.Default || p.Account != "sub-1" || p.Identity != "timi@contoso.com" || p.Kind != "user" {
		t.Errorf("prod: %+v", p)
	}
	if strings.Join(p.SignIn, " ") != "" {
		t.Errorf("usable session has a sign-in: %v", p.SignIn)
	}
	old := find(t, r, Azure, "Old Tenant")
	if old.Status != Expired || !strings.Contains(old.Detail, "Disabled") || strings.Join(old.SignIn, " ") != "az login" {
		t.Errorf("old: %+v", old)
	}
	if ci := find(t, r, Azure, "CI"); ci.Kind != "service principal" || ci.Status != Unverified {
		t.Errorf("ci: %+v", ci)
	}
}

func TestDetectAzureEncryptedCache(t *testing.T) {
	f := newFake(t)
	f.write(".azure/azureProfile.json", `{"subscriptions":[{"id":"s","name":"N","isDefault":true,"user":{"name":"u@x","type":"user"}}]}`)
	f.write(".azure/msal_token_cache.bin", secret)
	r := Detect(context.Background(), f.env())
	if s := find(t, r, Azure, "N"); s.Status != Unverified {
		t.Errorf("encrypted cache present: want unverified, got %+v", s)
	}
	os.Remove(filepath.Join(f.home, ".azure", "msal_token_cache.bin"))
	r = Detect(context.Background(), f.env())
	if s := find(t, r, Azure, "N"); s.Status != Expired {
		t.Errorf("no cache: want expired, got %+v", s)
	}
}

func TestDetectGCloud(t *testing.T) {
	r := Detect(context.Background(), estate(t).env())
	w := find(t, r, GoogleCloud, "work")
	if w.Status != Unverified || !w.Default || w.Account != "komolos-prod" || w.Region != "africa-south1" || w.Kind != "user" {
		t.Errorf("work: %+v", w)
	}
	old := find(t, r, GoogleCloud, "old")
	if old.Status != Expired || strings.Join(old.SignIn, " ") != "gcloud auth login gone@example.com" {
		t.Errorf("old: %+v", old)
	}
	sa := find(t, r, GoogleCloud, "ci@komolos-prod.iam.gserviceaccount.com")
	if sa.Kind != "service account" || sa.Status != Unverified {
		t.Errorf("service account: %+v", sa)
	}
	adc := find(t, r, GoogleCloud, "application default credentials")
	if adc.Kind != "authorized user" || adc.Account != "komolos-prod" {
		t.Errorf("adc: %+v", adc)
	}
	for _, s := range r.Sessions {
		if s.Provider == GoogleCloud && s.Name == "empty" {
			t.Error("configuration with no account listed")
		}
	}
}

func TestDetectOCI(t *testing.T) {
	r := Detect(context.Background(), estate(t).env())
	d := find(t, r, OracleCloud, "DEFAULT")
	if d.Kind != "API key" || d.Status != Unverified || !d.Default || d.Account != "ocid1.tenancy.oc1..ten" {
		t.Errorf("DEFAULT: %+v", d)
	}
	l := find(t, r, OracleCloud, "LAGOS")
	if l.Kind != "session token" || l.Status != Expired || l.Region != "af-johannesburg-1" {
		t.Errorf("LAGOS: %+v", l)
	}
	if got := strings.Join(l.SignIn, " "); got != "oci session authenticate --profile-name LAGOS --region af-johannesburg-1" {
		t.Errorf("LAGOS sign-in: %s", got)
	}
	if live := find(t, r, OracleCloud, "LIVE"); live.Status != Active || live.Expires == nil {
		t.Errorf("LIVE (token path with ~): %+v", live)
	}
}

func TestDetectDoctlAndHcloud(t *testing.T) {
	r := Detect(context.Background(), estate(t).env())
	if s := find(t, r, DigitalOcean, "team"); s.Status != Unverified || !s.Default {
		t.Errorf("team: %+v", s)
	}
	if s := find(t, r, DigitalOcean, "default"); s.Status != Unverified || s.Default {
		t.Errorf("default: %+v", s)
	}
	if s := find(t, r, DigitalOcean, "empty"); s.Status != Expired || strings.Join(s.SignIn, " ") != "doctl auth init --context empty" {
		t.Errorf("empty: %+v", s)
	}
	if s := find(t, r, Hetzner, "lagos"); s.Status != Unverified || !s.Default {
		t.Errorf("lagos: %+v", s)
	}
	if s := find(t, r, Hetzner, "blank"); s.Status != Expired || s.SignIn != nil {
		t.Errorf("blank: %+v", s)
	}
}

func TestDetectKube(t *testing.T) {
	f := estate(t)
	r := Detect(context.Background(), f.env())
	kind := find(t, r, Kubernetes, "kind-dev")
	if kind.Kind != "client certificate" || !kind.Default || kind.Status != Unverified ||
		!strings.Contains(kind.Detail, "127.0.0.1:6443") || !strings.Contains(kind.Detail, "namespace shop") {
		t.Errorf("kind-dev: %+v", kind)
	}
	if kind.Evidence[0].Method != "ran" || kind.Evidence[0].Source != "kubectl config view -o json" {
		t.Errorf("kube evidence: %+v", kind.Evidence)
	}
	eks := find(t, r, Kubernetes, "eks-prod")
	if eks.Via != AWS || eks.ViaName != "staging" || eks.Account != "prod" || eks.Status != Expired {
		t.Errorf("eks-prod should be expired through AWS staging: %+v", eks)
	}
	if strings.Join(eks.SignIn, " ") != "aws sso login --profile staging" {
		t.Errorf("eks sign-in: %v", eks.SignIn)
	}
	if gke := find(t, r, Kubernetes, "gke-data"); gke.Via != GoogleCloud || gke.Status != Unverified {
		t.Errorf("gke-data (default gcloud config is signed in): %+v", gke)
	}
	if aks := find(t, r, Kubernetes, "aks-lagos"); aks.Via != "" || aks.Kind != "exec plugin" {
		t.Errorf("kubelogin with spn must not borrow az: %+v", aks)
	}
	if o := find(t, r, Kubernetes, "orphan"); o.Status != Expired {
		t.Errorf("orphan: %+v", o)
	}
}

func TestDetectKubeWithoutKubectl(t *testing.T) {
	f := estate(t)
	f.noCLI["kubectl"] = true
	r := Detect(context.Background(), f.env())
	for _, s := range r.Sessions {
		if s.Provider == Kubernetes {
			t.Fatal("contexts listed without kubectl")
		}
	}
	if len(r.Gaps) != 1 || r.Gaps[0].Provider != Kubernetes {
		t.Errorf("want one kubernetes gap, got %+v", r.Gaps)
	}
}

func TestEmptyMachine(t *testing.T) {
	f := newFake(t)
	r := Detect(context.Background(), f.env())
	if len(r.Sessions) != 0 || len(r.Gaps) != 0 || len(f.ran) != 0 {
		t.Errorf("empty machine: %+v, ran %v", r, f.ran)
	}
	if len(r.Providers) != len(Providers) || strings.Join(r.Providers[1].SignIn, " ") != "az login" {
		t.Errorf("providers: %+v", r.Providers)
	}
}

// The whole point of borrowed sessions: nothing komolos produces holds a
// credential, whatever the CLIs keep next to the facts it reads.
func TestNoSecretInOutput(t *testing.T) {
	f := estate(t)
	r := Detect(context.Background(), f.env())
	b, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(b, []byte(secret)) || bytes.Contains(b, []byte("SENTINEL")) {
		t.Fatalf("secret in JSON: %s", b)
	}
	var screen bytes.Buffer
	sc := &Screen{UI: ui.Plain(&screen), In: strings.NewReader(""), Env: f.env(), Version: "test"}
	if _, err := sc.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(screen.String(), "SENTINEL") {
		t.Fatalf("secret on screen:\n%s", screen.String())
	}
	for _, c := range f.ran {
		if strings.Contains(c.CommandLine(), "SENTINEL") {
			t.Errorf("secret in a command: %s", c.CommandLine())
		}
	}
}

func TestDetectRunsNothingButKubectlConfigView(t *testing.T) {
	f := estate(t)
	Detect(context.Background(), f.env())
	if len(f.ran) != 1 || f.ran[0].CommandLine() != "kubectl config view -o json" {
		t.Errorf("Detect ran %v", f.ran)
	}
}

func TestCheckCommandsKeepTokensOffStdout(t *testing.T) {
	// Commands whose only output is a token must discard stdout.
	cases := []Session{
		{Provider: Azure, Name: "x", Account: "sub"},
		{Provider: GoogleCloud, Name: "w", Identity: "a@b"},
		{Provider: GoogleCloud, Name: "application default credentials"},
	}
	for _, s := range cases {
		c, ok := CheckCommand(s, "")
		if !ok || !c.DiscardStdout {
			t.Errorf("%s %s: stdout must be discarded: %+v", s.Provider, s.Name, c)
		}
	}
	if c, _ := CheckCommand(Session{Provider: Azure, Name: "tenant t1", Account: "t1"}, ""); !strings.Contains(c.CommandLine(), "--tenant t1") {
		t.Errorf("tenant-level account: %s", c.CommandLine())
	}
	c, _ := CheckCommand(Session{Provider: Kubernetes, Name: "dev"}, "/tmp/kc")
	if c.CommandLine() != "kubectl --kubeconfig /tmp/kc --context dev version -o json --request-timeout=10s" {
		t.Errorf("kubectl check: %s", c.CommandLine())
	}
	c, _ = CheckCommand(Session{Provider: Hetzner, Name: "lagos"}, "")
	if c.CommandLine() != "HCLOUD_CONTEXT=lagos hcloud location list -o noheader" {
		t.Errorf("hcloud check: %s", c.CommandLine())
	}
}

func TestCheck(t *testing.T) {
	f := estate(t)
	f.reply["aws sts get-caller-identity --output json --profile default"] = ok(`{"Account":"111122223333","Arn":"arn:aws:sts::111122223333:assumed-role/Admin/timi"}`)
	f.reply["aws sts get-caller-identity --output json --profile keys"] = fail("An error occurred (InvalidClientTokenId): The security token included in the request is invalid. aws_secret_access_key=" + secret)
	f.reply["aws sts"] = fail("Error when retrieving token from sso: Token has expired and refresh failed")
	f.reply["az account get-access-token"] = func(c Command) ([]byte, error) {
		if strings.Contains(c.CommandLine(), "sub-3") {
			return nil, errors.New("AADSTS7000222: The provided client secret keys are expired.")
		}
		return nil, nil
	}
	f.reply["gcloud"] = ok("")
	f.reply["oci session validate"] = fail("ERROR: The config file session token has expired")
	f.reply["oci"] = ok("")
	f.reply["doctl account get --output json --context team"] = ok(`{"email":"timi@komolos.com","status":"active"}`)
	f.reply["doctl"] = fail("Unable to initialize DigitalOcean API client: access token is required. (hint: run 'doctl auth init')")
	f.reply["HCLOUD_CONTEXT"] = ok("")
	f.reply["kubectl --context kind-dev"] = ok(`{"clientVersion":{},"serverVersion":{"gitVersion":"v1.31.0"}}`)
	f.reply["kubectl --context eks-prod"] = fail("getting credentials: exec: executable aws failed with exit code 255: Token has expired")
	f.reply["kubectl --context"] = fail("Unable to connect to the server: dial tcp: lookup data.example: no such host")
	e := f.env()
	r := Detect(context.Background(), e)
	Check(context.Background(), e, r, 3, time.Second)
	if !r.Checked {
		t.Fatal("not marked checked")
	}

	d := find(t, r, AWS, "default")
	if d.Status != Active || !strings.Contains(d.Identity, "assumed-role/Admin") || d.Evidence[len(d.Evidence)-1].Method != "ran" {
		t.Errorf("aws default: %+v", d)
	}
	k := find(t, r, AWS, "keys")
	if k.Status != Expired || strings.Contains(k.Detail, secret) || !strings.Contains(k.Detail, "[REDACTED]") {
		t.Errorf("aws keys (error text must be redacted): %+v", k)
	}
	if strings.Join(k.SignIn, " ") != "aws configure --profile keys" {
		t.Errorf("aws keys sign-in: %v", k.SignIn)
	}
	if s := find(t, r, Azure, "Contoso Prod"); s.Status != Active {
		t.Errorf("azure prod: %+v", s)
	}
	if s := find(t, r, Azure, "CI"); s.Status != Expired || s.SignIn != nil {
		t.Errorf("azure CI service principal: %+v", s)
	}
	if s := find(t, r, GoogleCloud, "work"); s.Status != Active {
		t.Errorf("gcloud work: %+v", s)
	}
	if s := find(t, r, OracleCloud, "DEFAULT"); s.Status != Active {
		t.Errorf("oci DEFAULT: %+v", s)
	}
	if s := find(t, r, DigitalOcean, "team"); s.Status != Active || s.Identity != "timi@komolos.com" {
		t.Errorf("doctl team: %+v", s)
	}
	if s := find(t, r, DigitalOcean, "default"); s.Status != Expired {
		t.Errorf("doctl default: %+v", s)
	}
	if s := find(t, r, Kubernetes, "kind-dev"); s.Status != Active || s.Detail != "Kubernetes v1.31.0" {
		t.Errorf("kind-dev: %+v", s)
	}
	if s := find(t, r, Kubernetes, "eks-prod"); s.Status != Expired || strings.Join(s.SignIn, " ") != "aws sso login --profile staging" {
		t.Errorf("eks-prod: %+v", s)
	}
	if s := find(t, r, Kubernetes, "gke-data"); s.Status != Unreachable {
		t.Errorf("gke-data should be unreachable, not expired: %+v", s)
	}
	for _, c := range f.ran {
		if (c.Name == "az" || c.Name == "gcloud") && !c.DiscardStdout {
			t.Errorf("%s ran without discarding stdout", c.CommandLine())
		}
	}
}

func TestCheckSkipsMissingCLI(t *testing.T) {
	f := estate(t)
	f.noCLI["oci"] = true
	f.reply[""] = ok("{}")
	e := f.env()
	r := Detect(context.Background(), e)
	Check(context.Background(), e, r, 4, time.Second)
	for _, c := range f.ran {
		if c.Name == "oci" {
			t.Fatal("ran oci although it is not installed")
		}
	}
	if s := find(t, r, OracleCloud, "DEFAULT"); s.Status != Unverified || !strings.Contains(s.Detail, "not installed") {
		t.Errorf("DEFAULT: %+v", s)
	}
}

func TestCheckTimeout(t *testing.T) {
	f := newFake(t)
	f.write(".config/doctl/config.yaml", "access-token: "+secret+"\n")
	e := f.env()
	e.Run = func(ctx context.Context, c Command) ([]byte, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	r := Detect(context.Background(), e)
	Check(context.Background(), e, r, 1, 10*time.Millisecond)
	if s := find(t, r, DigitalOcean, "default"); s.Status != Unreachable || s.Detail != "check timed out" {
		t.Errorf("timeout: %+v", s)
	}
}

func TestScreenNonInteractive(t *testing.T) {
	var out bytes.Buffer
	sc := &Screen{UI: ui.Plain(&out), In: strings.NewReader(""), Env: estate(t).env(), Version: "test"}
	c, err := sc.Run(context.Background())
	if err != nil || c != nil {
		t.Fatalf("got %v, %v", c, err)
	}
	s := strings.Join(strings.Fields(out.String()), " ")
	for _, want := range []string{
		"Choose source", "── Cloud logins ──",
		// What can be picked is numbered.
		"1 · A database PostgreSQL",
		"2 · kind-dev Kubernetes",
		"4 ! eks-prod Kubernetes · prod · exec plugin (AWS) · sign in again signs in through AWS staging",
		"6 ! orphan Kubernetes",
		// Cloud accounts follow, listed without a number.
		"user gone is missing from kubeconfig 7 · Servers over SSH, plan only",
		"✓ AWS default 111122223333 · SSO · default · active, expires in 6h",
		"! AWS staging 444455556666 · SSO · sign in again not signed in to SSO on this machine (https://legacy.awsapps.com/start); sign in with aws sso login --profile staging",
		"! AWS temp temporary keys · expired 1h ago, sign in again",
		"· Azure Contoso Prod sub-1 · user · default · not checked",
		"· Google Cloud ci@komolos-prod.iam.gserviceaccount.com service account · not checked",
		"Nothing was sent anywhere, and no password or key is shown or stored.",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("missing %q in:\n%s", want, s)
		}
	}
	if strings.Contains(s, "not installed") {
		t.Error("every provider has a session; none is without")
	}
}

// screenEntries draws once and returns each entry's number by name.
func screenEntries(sc *Screen, r *Report) map[string]int {
	n := map[string]int{}
	for i, e := range sc.draw(r) {
		name := e.kind
		if e.kind == "session" {
			name = e.session.Name
		}
		n[name] = i + 1
	}
	return n
}

func TestScreenPickAndSignIn(t *testing.T) {
	f := newFake(t)
	f.write(".aws/config", "[profile staging]\nsso_start_url = https://legacy.awsapps.com/start\nsso_account_id = 444455556666\n")
	f.write(".kube/config", "apiVersion: v1\n")
	f.reply["kubectl config view -o json"] = ok(kubeJSON)
	var ran [][]string
	var out bytes.Buffer
	sc := &Screen{UI: ui.Plain(&out), Env: f.env(), Version: "test", Interactive: true,
		SignIn: func(_ context.Context, argv []string) error {
			ran = append(ran, argv)
			f.write(ssoCachePath("https://legacy.awsapps.com/start"), `{"expiresAt":"2026-12-20T17:00:00Z"}`)
			return nil
		},
	}
	n := screenEntries(sc, Detect(context.Background(), f.env()))
	if n["staging"] != 0 {
		t.Fatal("a cloud account must not be pickable")
	}
	out.Reset()
	sc.drawn = false
	// 9: out of range. orphan: no sign-in known. eks-prod: expired through
	// AWS staging, yes to sign in, then picked once it reads as usable.
	sc.In = strings.NewReader(fmt.Sprintf("99\n%d\n%d\nyes\n%d\n", n["orphan"], n["eks-prod"], n["eks-prod"]))
	c, err := sc.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(ran) != 1 || strings.Join(ran[0], " ") != "aws sso login --profile staging" {
		t.Fatalf("sign-in ran %v", ran)
	}
	if c == nil || c.Kind != "session" || c.Session.Name != "eks-prod" || !c.Session.Status.Usable() || c.Report == nil {
		t.Fatalf("choice: %+v", c)
	}
	s := out.String()
	for _, want := range []string{"Type a number from 1 to", "Sign in to orphan with its own CLI", "Run it now?", "Signed in. Reading logins again.", "── Chosen ──"} {
		if !strings.Contains(s, want) {
			t.Errorf("missing %q in:\n%s", want, s)
		}
	}
	if strings.Count(s, "KOMOLOS") > 0 || strings.Count(s, "Choose source") != 1 {
		t.Errorf("title should print once:\n%s", s)
	}
}

func TestScreenDeclineSignInAndPickKube(t *testing.T) {
	f := estate(t)
	var out bytes.Buffer
	sc := &Screen{UI: ui.Plain(&out), Env: f.env(), Version: "test", Interactive: true,
		SignIn: func(context.Context, []string) error { t.Fatal("sign-in ran after no"); return nil }}
	r := Detect(context.Background(), f.env())
	n := screenEntries(sc, r)
	out.Reset()
	sc.Initial = r
	sc.In = strings.NewReader(fmt.Sprintf("%d\nno\n%d\n", n["eks-prod"], n["kind-dev"]))
	c, err := sc.Run(context.Background())
	if err != nil || c == nil || c.Session.Name != "kind-dev" {
		t.Fatalf("choice %+v, %v", c, err)
	}
	if !strings.Contains(out.String(), "Not run.") || c.Report != r {
		t.Errorf("choice %+v, output:\n%s", c, out.String())
	}
}

func TestScreenPickServersOrDatabase(t *testing.T) {
	f := newFake(t)
	var out bytes.Buffer
	sc := &Screen{UI: ui.Plain(&out), Env: f.env(), Interactive: true, In: strings.NewReader("l\nq\n")}
	if c, _ := sc.Run(context.Background()); c != nil {
		t.Errorf("q should quit, got %+v", c)
	}
	// The logins come on l, not before.
	if before, after, ok := strings.Cut(out.String(), "── Cloud logins ──"); !ok || strings.Contains(before, "Azure") || !strings.Contains(after, "Azure") {
		t.Errorf("logins:\n%s", out.String())
	}
	// Empty machine: A database is 1 and Servers is 2. A shared bufio.Reader is used as is,
	// so the next stage reads on from it.
	in := bufio.NewReader(strings.NewReader("2\nhosts.txt\n"))
	sc = &Screen{UI: ui.Plain(&out), Env: f.env(), Interactive: true, In: in}
	if c, _ := sc.Run(context.Background()); c == nil || c.Kind != "server" {
		t.Errorf("want server, got %+v", c)
	}
	if rest, _ := in.ReadString('\n'); rest != "hosts.txt\n" {
		t.Errorf("the screen read past its own answer: left %q", rest)
	}
	sc = &Screen{UI: ui.Plain(&out), Env: f.env(), Interactive: true, In: strings.NewReader("1\n")}
	if c, _ := sc.Run(context.Background()); c == nil || c.Kind != "database" {
		t.Errorf("want database, got %+v", c)
	}
}

func TestParsers(t *testing.T) {
	ini := parseINI([]byte("\xef\xbb\xbf; comment\n[a]\nKey = v = w\n# c\n[b]\nk=1\n  nested = x\n"))
	if ini.sections["a"]["key"] != "v = w" || ini.sections["b"]["nested"] != "x" || strings.Join(ini.order, ",") != "a,b" {
		t.Errorf("ini: %+v", ini)
	}
	top, sub := flatYAML([]byte("a: 'x'\nm:\n  one: \"1\"\n  two: 2 # note\nb: y\n"), "m")
	if top["a"] != "x" || top["b"] != "y" || sub["m"]["one"] != "1" || sub["m"]["two"] != "2" {
		t.Errorf("yaml: %v %v", top, sub)
	}
	active, names, tok := tomlContexts([]byte("active_context = 'b'\n[[contexts]]\nname = \"a\"\ntoken = \"t\"\n[[contexts]]\nname = \"b\"\n"))
	if active != "b" || strings.Join(names, ",") != "a,b" || !tok["a"] || tok["b"] {
		t.Errorf("toml: %s %v %v", active, names, tok)
	}
	p := filepath.Join(t.TempDir(), "tok")
	os.WriteFile(p, []byte(jwt(now)+"\n"), 0o600)
	if exp, err := jwtExpiry(p); err != nil || !exp.Equal(now) {
		t.Errorf("jwt: %v %v", exp, err)
	}
	os.WriteFile(p, []byte("not-a-token"), 0o600)
	if _, err := jwtExpiry(p); err == nil {
		t.Error("jwt: want error")
	}
	for _, s := range []string{"2026-12-20T09:00:00Z", "2026-12-20T09:00:00UTC", "2026-12-20T10:00:00+01:00"} {
		if tm, ok := parseTime(s); !ok || !tm.Equal(now) {
			t.Errorf("parseTime(%q) = %v %v", s, tm, ok)
		}
	}
	if _, ok := parseTime("2026-12-20 09:00:00.000000"); !ok {
		t.Error("az local time")
	}
	if Until(6*time.Hour) != "6h" || Until(30*time.Minute) != "30m" || Until(72*time.Hour) != "3 days" {
		t.Error("Until")
	}
	if !looksExpired("AADSTS70043: The refresh token has expired") || looksExpired("dial tcp: i/o timeout") {
		t.Error("looksExpired")
	}
}
