package sessions

import (
	"context"
	"os"
	"path/filepath"
	"sort"
)

// DigitalOcean reads doctl's config.yaml: the default context's
// access-token and the named auth-contexts. Only whether each token is set
// is read. DIGITALOCEAN_ACCESS_TOKEN, when set, is one more session.
func detectDoctl(_ context.Context, e Env) ([]Session, []Gap) {
	path := filepath.Join(e.userConfigDir(), "doctl", "config.yaml")
	var out []Session
	b, err := os.ReadFile(path)
	switch {
	case err == nil:
		top, sub := flatYAML(b, "auth-contexts")
		current := top["context"]
		if current == "" {
			current = "default"
		}
		tokens := map[string]bool{}
		if _, ok := top["access-token"]; ok {
			tokens["default"] = top["access-token"] != ""
		}
		for name, tok := range sub["auth-contexts"] {
			tokens[name] = tok != ""
		}
		names := make([]string, 0, len(tokens))
		for n := range tokens {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, name := range names {
			s := Session{Provider: DigitalOcean, Name: name, Kind: "token", Default: name == current,
				Evidence: []Evidence{e.fileEvidence("session", path)}}
			if tokens[name] {
				s.Status = Unverified
			} else {
				s.Status = Expired
				s.Detail = "no token saved for this context"
			}
			out = append(out, s)
		}
	case !os.IsNotExist(err):
		return nil, []Gap{{DigitalOcean, path, "could not read: " + err.Error()}}
	}
	if e.Getenv("DIGITALOCEAN_ACCESS_TOKEN") != "" {
		for i := range out {
			out[i].Default = false
		}
		out = append(out, Session{Provider: DigitalOcean, Name: "environment", Kind: "token", Status: Unverified,
			Default: true, Detail: "DIGITALOCEAN_ACCESS_TOKEN is set, so doctl uses it ahead of any context",
			Evidence: []Evidence{e.envEvidence("session", "DIGITALOCEAN_ACCESS_TOKEN")}})
	}
	return out, nil
}

// Hetzner Cloud reads hcloud's cli.toml (or HCLOUD_CONFIG): its contexts and
// the active one. Only whether each context has a token is read.
func detectHcloud(_ context.Context, e Env) ([]Session, []Gap) {
	path := e.Getenv("HCLOUD_CONFIG")
	if path == "" {
		path = filepath.Join(e.userConfigDir(), "hcloud", "cli.toml")
	}
	var out []Session
	b, err := os.ReadFile(path)
	switch {
	case err == nil:
		active, names, hasToken := tomlContexts(b)
		if c := e.Getenv("HCLOUD_CONTEXT"); c != "" {
			active = c
		}
		for _, name := range names {
			s := Session{Provider: Hetzner, Name: name, Kind: "token", Default: name == active,
				Evidence: []Evidence{e.fileEvidence("session", path)}}
			if hasToken[name] {
				s.Status = Unverified
			} else {
				s.Status = Expired
				s.Detail = "no token saved for this context"
			}
			out = append(out, s)
		}
	case !os.IsNotExist(err):
		return nil, []Gap{{Hetzner, path, "could not read: " + err.Error()}}
	}
	if e.Getenv("HCLOUD_TOKEN") != "" {
		for i := range out {
			out[i].Default = false
		}
		out = append(out, Session{Provider: Hetzner, Name: "environment", Kind: "token", Status: Unverified,
			Default: true, Detail: "HCLOUD_TOKEN is set, so hcloud uses it ahead of any context",
			Evidence: []Evidence{e.envEvidence("session", "HCLOUD_TOKEN")}})
	}
	return out, nil
}
