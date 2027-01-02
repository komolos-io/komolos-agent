package sessions

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"time"

	"github.com/komolos-io/komolos-agent/internal/redact"
)

// CheckCommand is the read-only call that confirms a session with its
// provider, through the provider's own CLI. None of these prints a secret
// that komolos reads: where the only proof of a working login is a token,
// the token goes straight to the null device.
func CheckCommand(s Session, kubeconfig string) (Command, bool) {
	switch s.Provider {
	case AWS:
		c := Command{Name: "aws", Args: []string{"sts", "get-caller-identity", "--output", "json"}}
		if s.Name != "environment" {
			c.Args = append(c.Args, "--profile", s.Name)
		}
		return c, true
	case Azure:
		c := Command{Name: "az", Args: []string{"account", "get-access-token", "--query", "expiresOn", "--output", "tsv"}, DiscardStdout: true}
		if strings.HasPrefix(s.Name, "tenant ") {
			c.Args = append(c.Args, "--tenant", s.Account)
		} else {
			c.Args = append(c.Args, "--subscription", s.Account)
		}
		return c, true
	case GoogleCloud:
		if s.Name == "application default credentials" {
			return Command{Name: "gcloud", Args: []string{"auth", "application-default", "print-access-token", "--verbosity=error"}, DiscardStdout: true}, true
		}
		return Command{Name: "gcloud", Args: []string{"auth", "print-access-token", s.Identity, "--verbosity=error"}, DiscardStdout: true}, true
	case OracleCloud:
		// A session token is validated by "oci session validate"; an API
		// key by reading the tenancy's object storage namespace, which
		// every user may read.
		args := []string{"os", "ns", "get"}
		if s.Kind == "session token" {
			args = []string{"session", "validate"}
		}
		args = append(args, "--profile", s.Name)
		if s.configFile != "" {
			args = append(args, "--config-file", s.configFile)
		}
		return Command{Name: "oci", Args: args, DiscardStdout: true}, true
	case DigitalOcean:
		c := Command{Name: "doctl", Args: []string{"account", "get", "--output", "json"}}
		if s.Name != "environment" {
			c.Args = append(c.Args, "--context", s.Name)
		}
		return c, true
	case Hetzner:
		c := Command{Name: "hcloud", Args: []string{"location", "list", "-o", "noheader"}, DiscardStdout: true}
		if s.Name != "environment" {
			c.Env = []string{"HCLOUD_CONTEXT=" + s.Name}
		}
		return c, true
	case Kubernetes:
		args := []string{"--context", s.Name, "version", "-o", "json", "--request-timeout=10s"}
		if kubeconfig != "" {
			args = append([]string{"--kubeconfig", kubeconfig}, args...)
		}
		return Command{Name: "kubectl", Args: args}, true
	}
	return Command{}, false
}

// CommandLine renders a command for evidence and --reads-style output.
func (c Command) CommandLine() string {
	parts := append([]string{}, c.Env...)
	parts = append(parts, c.Name)
	return strings.Join(append(parts, c.Args...), " ")
}

// Check confirms each session with its provider's CLI, at most parallel at
// a time, each within timeout. It is the only part of this package that
// makes network calls, and only to the providers the sessions belong to.
func Check(ctx context.Context, e Env, r *Report, parallel int, timeout time.Duration) {
	if parallel < 1 {
		parallel = 1
	}
	installed := map[string]bool{}
	for _, p := range r.Providers {
		installed[p.CLI] = p.CLIInstalled
	}
	sem := make(chan struct{}, parallel)
	var wg sync.WaitGroup
	var mu sync.Mutex
	for i := range r.Sessions {
		s := &r.Sessions[i]
		c, ok := CheckCommand(*s, e.Kubeconfig)
		if !ok {
			continue
		}
		if !installed[c.Name] {
			s.Detail = joinDetail(s.Detail, "not checked: "+c.Name+" is not installed")
			mu.Lock()
			r.Gaps = append(r.Gaps, Gap{s.Provider, s.Name, c.Name + " is not installed, so this session was not checked"})
			mu.Unlock()
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			cctx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			out, err := e.Run(cctx, c)
			applyCheck(e, s, c, out, err, cctx.Err())
		}()
	}
	wg.Wait()
	r.Checked = true
	r.fillSignIn()
}

func applyCheck(e Env, s *Session, c Command, out []byte, err, ctxErr error) {
	s.Evidence = append(s.Evidence, Evidence{Fact: "status", Source: c.CommandLine(), Method: "ran", ReadAt: e.now()})
	if err != nil {
		msg := redact.String(firstLine(err.Error()))
		switch {
		case ctxErr != nil:
			s.Status = Unreachable
			s.Detail = "check timed out"
		case looksExpired(msg):
			s.Status = Expired
			s.Detail = msg
			s.Expires = nil
		default:
			s.Status = Unreachable
			s.Detail = "check failed: " + msg
		}
		return
	}
	s.Status = Active
	s.Detail = ""
	switch s.Provider {
	case AWS:
		var id struct{ Account, Arn string }
		if json.Unmarshal(out, &id) == nil {
			if id.Account != "" {
				s.Account = id.Account
			}
			if id.Arn != "" {
				s.Identity = id.Arn
			}
		}
	case DigitalOcean:
		var a struct {
			Email string `json:"email"`
		}
		if json.Unmarshal(out, &a) == nil && a.Email != "" {
			s.Identity = a.Email
		}
	case Kubernetes:
		var v struct {
			Server struct {
				GitVersion string `json:"gitVersion"`
			} `json:"serverVersion"`
		}
		if json.Unmarshal(out, &v) == nil && v.Server.GitVersion != "" {
			s.Detail = "Kubernetes " + v.Server.GitVersion
		}
	}
}

// looksExpired tells a sign-in problem from a network one in a CLI's error.
func looksExpired(msg string) bool {
	m := strings.ToLower(msg)
	for _, w := range []string{"expired", "unauthorized", "invalid_grant", "aadsts", "login", "log in", "sign in",
		"reauth", "credentials", "not authenticated", "authentication", "401", "invalid token", "token is invalid",
		"refresh token", "no access token", "invalidclienttokenid", "expiredtoken", "signaturedoesnotmatch",
		"token included in the request is invalid", "access token is required", "auth init", "invalid_client"} {
		if strings.Contains(m, w) {
			return true
		}
	}
	return false
}

// fillSignIn gives every session that needs signing in the command for it.
// A session that signs in through another (a kube context through its
// cloud, an AWS role through its source profile) gets that one's command.
func (r *Report) fillSignIn() {
	for i := range r.Sessions {
		s := &r.Sessions[i]
		if s.Status != Expired {
			continue
		}
		if s.Via != "" {
			for _, v := range r.Sessions {
				if v.Provider == s.Via && matchesVia(v, s.ViaName) {
					if cmd := SignInCommand(v); cmd != nil {
						s.SignIn = cmd
					}
					break
				}
			}
		}
		if s.SignIn == nil {
			s.SignIn = SignInCommand(*s)
		}
	}
}

// SignInCommand is the provider's own command that signs a session in
// again. The screen runs it with the terminal handed over, so komolos never
// sees what is typed. It returns nil where no single command does it.
func SignInCommand(s Session) []string {
	switch s.Provider {
	case AWS:
		switch {
		case s.Name == "environment":
			return nil
		case s.Kind == "SSO":
			return []string{"aws", "sso", "login", "--profile", s.Name}
		case s.Kind == "console sign-in":
			return []string{"aws", "login", "--profile", s.Name}
		case s.Kind == "access keys" || s.Kind == "temporary keys":
			return []string{"aws", "configure", "--profile", s.Name}
		}
	case Azure:
		if s.Kind == "user" {
			return []string{"az", "login"}
		}
	case GoogleCloud:
		switch {
		case s.Name == "application default credentials":
			return []string{"gcloud", "auth", "application-default", "login"}
		case s.Kind == "user":
			return []string{"gcloud", "auth", "login", s.Identity}
		}
	case OracleCloud:
		if s.Kind == "session token" {
			c := []string{"oci", "session", "authenticate", "--profile-name", s.Name}
			if s.Region != "" {
				c = append(c, "--region", s.Region)
			}
			return c
		}
	case DigitalOcean:
		if s.Name == "environment" {
			return nil
		}
		return []string{"doctl", "auth", "init", "--context", s.Name}
	}
	return nil
}

// NewSignInCommand starts a first sign-in for a provider with no session.
func NewSignInCommand(provider string) []string {
	switch provider {
	case AWS:
		return []string{"aws", "configure", "sso"}
	case Azure:
		return []string{"az", "login"}
	case GoogleCloud:
		return []string{"gcloud", "auth", "login"}
	case OracleCloud:
		return []string{"oci", "session", "authenticate"}
	case DigitalOcean:
		return []string{"doctl", "auth", "init"}
	case Hetzner:
		return []string{"hcloud", "context", "create", "default"}
	}
	return nil
}
