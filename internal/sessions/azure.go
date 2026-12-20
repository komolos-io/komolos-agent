package sessions

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

// Azure reads azureProfile.json in ~/.azure (or AZURE_CONFIG_DIR): one
// session per subscription. Whether the signed-in user still has a token
// cache entry is read from the account list of msal_token_cache.json; the
// tokens in it are not read. On Windows the cache is encrypted
// (msal_token_cache.bin) and only its presence is noted.
func detectAzure(_ context.Context, e Env) ([]Session, []Gap) {
	dir := e.Getenv("AZURE_CONFIG_DIR")
	if dir == "" {
		dir = filepath.Join(e.Home, ".azure")
	}
	path := filepath.Join(dir, "azureProfile.json")
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, []Gap{{Azure, path, "could not read: " + err.Error()}}
	}
	var prof struct {
		Subscriptions []struct {
			ID        string `json:"id"`
			Name      string `json:"name"`
			State     string `json:"state"`
			TenantID  string `json:"tenantId"`
			IsDefault bool   `json:"isDefault"`
			User      struct {
				Name string `json:"name"`
				Type string `json:"type"`
			} `json:"user"`
		} `json:"subscriptions"`
	}
	if err := json.Unmarshal(bytes.TrimPrefix(b, []byte("\xef\xbb\xbf")), &prof); err != nil {
		return nil, []Gap{{Azure, path, "not valid JSON: " + err.Error()}}
	}

	// Which users and service principals still have cached sign-ins.
	cached, cacheEv, cacheKnown := azureCache(e, dir)

	var out []Session
	for _, sub := range prof.Subscriptions {
		s := Session{Provider: Azure, Name: sub.Name, Account: sub.ID, Identity: sub.User.Name,
			Default: sub.IsDefault, Evidence: []Evidence{e.fileEvidence("session", path)}}
		switch sub.User.Type {
		case "servicePrincipal":
			s.Kind = "service principal"
		case "user":
			s.Kind = "user"
		default:
			s.Kind = sub.User.Type
		}
		if strings.Contains(sub.Name, "tenant level account") {
			s.Name = "tenant " + sub.TenantID
		}
		if cacheEv != nil {
			s.Evidence = append(s.Evidence, *cacheEv)
		}
		switch {
		case cacheKnown && !cached[strings.ToLower(sub.User.Name)]:
			s.Status = Expired
			s.Detail = "signed out: the CLI has no sign-in cached for " + sub.User.Name
		case cacheEv == nil:
			s.Status = Expired
			s.Detail = "no sign-in cached on this machine"
		default:
			s.Status = Unverified
		}
		if sub.State != "" && sub.State != "Enabled" {
			s.Detail = joinDetail(s.Detail, "subscription is "+sub.State)
		}
		out = append(out, s)
	}
	return out, nil
}

// azureCache returns the lower-case usernames in the MSAL cache's account
// list. known is false when the cache is encrypted or missing, so nothing
// can be said per user.
func azureCache(e Env, dir string) (users map[string]bool, ev *Evidence, known bool) {
	for _, name := range []string{"msal_token_cache.json", "msal_token_cache.bin", "service_principal_entries.json", "service_principal_entries.bin"} {
		p := filepath.Join(dir, name)
		if !exists(p) {
			continue
		}
		x := e.fileEvidence("status", p)
		if ev == nil {
			ev = &x
		}
		if name != "msal_token_cache.json" && name != "service_principal_entries.json" {
			continue
		}
		b, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		if users == nil {
			users = map[string]bool{}
		}
		if name == "msal_token_cache.json" {
			var c struct {
				Account map[string]struct {
					Username string `json:"username"`
				} `json:"Account"`
			}
			if json.Unmarshal(b, &c) == nil {
				known = true
				for _, a := range c.Account {
					users[strings.ToLower(a.Username)] = true
				}
			}
			continue
		}
		var sps []struct {
			ClientID string `json:"client_id"`
		}
		if json.Unmarshal(b, &sps) == nil {
			for _, sp := range sps {
				users[strings.ToLower(sp.ClientID)] = true
			}
		}
	}
	return users, ev, known
}

func joinDetail(a, b string) string {
	if a == "" {
		return b
	}
	return a + "; " + b
}
