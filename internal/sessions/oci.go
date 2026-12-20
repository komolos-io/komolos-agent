package sessions

import (
	"context"
	"os"
	"path/filepath"
	"strings"
)

// Oracle Cloud reads ~/.oci/config (or OCI_CLI_CONFIG_FILE). Profiles that
// use a session token (oci session authenticate) get their expiry from the
// token's exp claim; API-key profiles are noted as present, and the key file
// is only checked to exist.
func detectOCI(_ context.Context, e Env) ([]Session, []Gap) {
	path := e.Getenv("OCI_CLI_CONFIG_FILE")
	if path == "" {
		path = filepath.Join(e.Home, ".oci", "config")
	}
	f, err := readINI(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, []Gap{{OracleCloud, path, "could not read: " + err.Error()}}
	}
	def := e.Getenv("OCI_CLI_PROFILE")
	if def == "" {
		def = "DEFAULT"
	}
	base := f.sections["DEFAULT"]
	var out []Session
	for _, name := range f.order {
		if name == "" {
			continue
		}
		// Every profile inherits DEFAULT's keys.
		v := map[string]string{}
		for k, x := range base {
			v[k] = x
		}
		for k, x := range f.sections[name] {
			v[k] = x
		}
		if v["tenancy"] == "" && v["security_token_file"] == "" && v["key_file"] == "" {
			continue
		}
		s := Session{Provider: OracleCloud, Name: name, Account: v["tenancy"], Identity: v["user"],
			Region: v["region"], Default: name == def, configFile: path,
			Evidence: []Evidence{e.fileEvidence("session", path)}}
		switch tok := expandHome(e, v["security_token_file"]); {
		case tok != "":
			s.Kind = "session token"
			if exp, err := jwtExpiry(tok); err == nil {
				s.Evidence = append(s.Evidence, e.fileEvidence("expiry", tok))
				setExpiry(e, &s, exp)
				if s.Status == Expired {
					s.Detail = "session expired; oci can refresh it for up to 24 hours from sign-in, then sign in again"
				}
			} else if os.IsNotExist(err) {
				s.Status = Expired
				s.Detail = "session token file not found"
			} else {
				s.Status = Unverified
				s.Detail = "session token expiry could not be read"
			}
		default:
			s.Kind = "API key"
			if k := expandHome(e, v["key_file"]); k != "" && !exists(k) {
				s.Status = Expired
				s.Detail = "API key file not found"
			} else {
				s.Status = Unverified
			}
		}
		out = append(out, s)
	}
	return out, nil
}

func expandHome(e Env, p string) string {
	if p == "~" {
		return e.Home
	}
	if strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		return filepath.Join(e.Home, p[2:])
	}
	return p
}
