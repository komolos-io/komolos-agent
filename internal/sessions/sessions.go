// Package sessions finds the cloud and Kubernetes logins already on this
// machine: the Sessions component of the v0.4 Choose source stage.
//
// It follows the spec's "borrowed sessions, stored nothing" rule:
//
//   - It reads the provider CLIs' own configuration (aws, az, gcloud, oci,
//     doctl, hcloud and kubeconfig) and never writes to it.
//   - It never keeps, prints or returns a secret. Files that hold tokens are
//     read only for the facts needed (a profile name, an expiry time, whether
//     a token is present), and no field of a Session can hold a credential.
//   - By default it makes no network calls. Check asks each provider's own CLI
//     to confirm a session with a read-only call, and only when asked to.
//   - Every session carries the evidence it was built from: which file or
//     command, how it was read, and how old the file is.
package sessions

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"time"
)

// SchemaVersion is the version of the JSON that --sessions --json prints.
const SchemaVersion = "0.1"

// Status says whether a session can be used now.
type Status string

const (
	// Active: confirmed by the provider (with Check), or holding an expiry
	// time that is still in the future.
	Active Status = "active"
	// Unverified: a login is configured, but its validity can only be known
	// by asking the provider. Run Check to confirm.
	Unverified Status = "unverified"
	// Expired: the login has run out or was signed out. Signing in again
	// with the provider's own CLI fixes it.
	Expired Status = "expired"
	// Unreachable: Check could not reach the provider or cluster, so the
	// login's state is unknown. Usually a network or VPN matter.
	Unreachable Status = "unreachable"
)

// Usable reports whether a source can be chosen without signing in first.
func (s Status) Usable() bool { return s == Active || s == Unverified }

// Provider IDs.
const (
	AWS          = "aws"
	Azure        = "azure"
	GoogleCloud  = "gcloud"
	OracleCloud  = "oci"
	DigitalOcean = "digitalocean"
	Hetzner      = "hetzner"
	Kubernetes   = "kubernetes"
)

// ProviderInfo describes a provider the screen can offer.
type ProviderInfo struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	CLI  string `json:"cli"`
}

// Providers is every provider this package detects, in the order the screen
// lists them: the three large clouds, the next ones in the coverage matrix,
// then Kubernetes.
var Providers = []ProviderInfo{
	{AWS, "AWS", "aws"},
	{Azure, "Azure", "az"},
	{GoogleCloud, "Google Cloud", "gcloud"},
	{OracleCloud, "Oracle Cloud", "oci"},
	{DigitalOcean, "DigitalOcean", "doctl"},
	{Hetzner, "Hetzner Cloud", "hcloud"},
	{Kubernetes, "Kubernetes", "kubectl"},
}

// Info returns the ProviderInfo for an ID.
func Info(id string) ProviderInfo {
	for _, p := range Providers {
		if p.ID == id {
			return p
		}
	}
	return ProviderInfo{ID: id, Name: id, CLI: id}
}

// Session is one login found on this machine: an AWS profile, an Azure
// subscription, a gcloud configuration, a kubeconfig context and so on.
// It never holds a secret.
type Session struct {
	Provider string `json:"provider"`
	// Name is what the provider's CLI calls it: profile, subscription,
	// configuration or context name.
	Name string `json:"name"`
	// Account is the cloud account it reaches: AWS account ID, Azure
	// subscription ID, Google Cloud project, OCI tenancy, cluster name.
	Account string `json:"account,omitempty"`
	// Identity is who it signs in as, where the config says: an email, a
	// role ARN, a service account.
	Identity string `json:"identity,omitempty"`
	Region   string `json:"region,omitempty"`
	// Kind is how it signs in, in plain words: "SSO", "access keys",
	// "user", "service principal", "API key", "session token", "token",
	// "exec plugin (aws)".
	Kind string `json:"kind"`
	// Default is true for the session the provider's CLI uses when none is
	// named (AWS_PROFILE or default, isDefault, the active configuration,
	// current-context).
	Default bool       `json:"default"`
	Status  Status     `json:"status"`
	Expires *time.Time `json:"expires,omitempty"`
	// Detail says in plain words why the status is what it is.
	Detail   string     `json:"detail,omitempty"`
	Evidence []Evidence `json:"evidence"`
	// Via names the provider a kubeconfig context signs in through (its exec
	// plugin), and ViaName the session there, when known.
	Via     string `json:"via,omitempty"`
	ViaName string `json:"via_name,omitempty"`
	// SignIn is the provider's own command that signs this session in again.
	// Empty when there is none to run (for example a service account key).
	SignIn []string `json:"sign_in,omitempty"`
	// configFile is passed to checks for providers whose CLI takes one.
	configFile string
}

// Evidence records where a fact came from, how it was read and how old it is.
type Evidence struct {
	// Fact is what this evidence supports: "session", "expiry", "status".
	Fact string `json:"fact"`
	// Source is a file path, an environment variable name or a command line.
	Source string `json:"source"`
	// Method is "read file", "environment" or "ran".
	Method string    `json:"method"`
	ReadAt time.Time `json:"read_at"`
	// Modified is the file's modification time, so its age can be shown.
	Modified *time.Time `json:"modified,omitempty"`
}

// ProviderState says, per provider, whether its CLI is installed and how
// many sessions were found. The screen uses it for "Not signed in".
type ProviderState struct {
	ProviderInfo
	CLIInstalled bool     `json:"cli_installed"`
	Sessions     int      `json:"sessions"`
	SignIn       []string `json:"sign_in,omitempty"`
}

// Gap is something that could not be read. Unknown, not guessed.
type Gap struct {
	Provider string `json:"provider"`
	Source   string `json:"source,omitempty"`
	Detail   string `json:"detail"`
}

// Report is the one state model the terminal screen and --json both show.
type Report struct {
	SchemaVersion string          `json:"schema_version"`
	CollectedAt   time.Time       `json:"collected_at"`
	Checked       bool            `json:"checked"`
	Sessions      []Session       `json:"sessions"`
	Providers     []ProviderState `json:"providers"`
	Gaps          []Gap           `json:"gaps"`
}

// Command is a program this package runs. Stdout is discarded, never read,
// when DiscardStdout is set: used for checks whose only output is a token.
type Command struct {
	Name          string
	Args          []string
	Env           []string // extra KEY=value pairs
	DiscardStdout bool
}

// Env is everything detection touches on the machine, so tests can fake it.
type Env struct {
	Home     string
	GOOS     string
	Getenv   func(string) string
	Now      func() time.Time
	LookPath func(string) (string, error)
	// Run runs a command and returns its stdout (nil when discarded) and,
	// on failure, an error whose text includes stderr.
	Run func(ctx context.Context, c Command) ([]byte, error)
	// Kubeconfig, when set, is passed to kubectl as --kubeconfig.
	Kubeconfig string
}

// SystemEnv is the real machine.
func SystemEnv() Env {
	home, _ := os.UserHomeDir()
	return Env{
		Home: home, GOOS: runtime.GOOS, Getenv: os.Getenv, Now: time.Now,
		LookPath: exec.LookPath, Run: runCommand,
	}
}

// userConfigDir mirrors os.UserConfigDir for Env, so tests control it.
func (e Env) userConfigDir() string {
	switch e.GOOS {
	case "windows":
		if d := e.Getenv("APPDATA"); d != "" {
			return d
		}
		return filepath.Join(e.Home, "AppData", "Roaming")
	case "darwin":
		return filepath.Join(e.Home, "Library", "Application Support")
	}
	if d := e.Getenv("XDG_CONFIG_HOME"); d != "" {
		return d
	}
	return filepath.Join(e.Home, ".config")
}

func (e Env) now() time.Time { return e.Now().UTC() }

// fileEvidence reads the file's modification time for its age.
func (e Env) fileEvidence(fact, path string) Evidence {
	ev := Evidence{Fact: fact, Source: path, Method: "read file", ReadAt: e.now()}
	if fi, err := os.Stat(path); err == nil {
		m := fi.ModTime().UTC()
		ev.Modified = &m
	}
	return ev
}

func (e Env) envEvidence(fact, name string) Evidence {
	return Evidence{Fact: fact, Source: name, Method: "environment", ReadAt: e.now()}
}

type detector func(ctx context.Context, e Env) ([]Session, []Gap)

var detectors = map[string]detector{
	AWS:          detectAWS,
	Azure:        detectAzure,
	GoogleCloud:  detectGCloud,
	OracleCloud:  detectOCI,
	DigitalOcean: detectDoctl,
	Hetzner:      detectHcloud,
	Kubernetes:   detectKube,
}

// Detect reads every provider's local login state. It makes no network calls
// and runs no program except "kubectl config view", which prints the merged
// kubeconfig with credentials redacted.
func Detect(ctx context.Context, e Env) *Report {
	r := &Report{SchemaVersion: SchemaVersion, CollectedAt: e.now(), Sessions: []Session{}, Gaps: []Gap{}}
	for _, p := range Providers {
		found, gaps := detectors[p.ID](ctx, e)
		sortSessions(found)
		r.Sessions = append(r.Sessions, found...)
		r.Gaps = append(r.Gaps, gaps...)
		_, err := e.LookPath(p.CLI)
		r.Providers = append(r.Providers, ProviderState{
			ProviderInfo: p, CLIInstalled: err == nil, Sessions: len(found), SignIn: NewSignInCommand(p.ID),
		})
	}
	linkVia(r)
	r.fillSignIn()
	return r
}

// sortSessions puts the default session first, then by name.
func sortSessions(s []Session) {
	sort.SliceStable(s, func(i, j int) bool {
		if s[i].Default != s[j].Default {
			return s[i].Default
		}
		return s[i].Name < s[j].Name
	})
}

// linkVia marks a session expired when the login it signs in through has
// expired (an EKS context whose exec plugin uses an expired AWS SSO profile,
// or an AWS role whose source profile has expired), and offers that login's
// sign-in.
func linkVia(r *Report) {
	for i := range r.Sessions {
		k := &r.Sessions[i]
		if k.Via == "" {
			continue
		}
		for _, s := range r.Sessions {
			if s.Provider != k.Via || !matchesVia(s, k.ViaName) {
				continue
			}
			if s.Status == Expired && k.Status == Unverified {
				k.Status = Expired
				k.Detail = "signs in through " + Info(s.Provider).Name + " " + s.Name + ", which has expired"
			}
			break
		}
	}
}

// matchesVia finds the cloud session a kube context uses: a named profile or
// account, or the provider's default when the plugin names none.
func matchesVia(s Session, name string) bool {
	if name == "" {
		return s.Default
	}
	return s.Name == name || s.Identity == name
}

// Usable lists the sessions that can be chosen now.
func (r *Report) Usable() []Session {
	var out []Session
	for _, s := range r.Sessions {
		if s.Status.Usable() {
			out = append(out, s)
		}
	}
	return out
}

func timePtr(t time.Time) *time.Time { t = t.UTC(); return &t }
