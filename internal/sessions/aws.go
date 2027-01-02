package sessions

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// present records whether a JSON value is set, without keeping the value.
// Used for fields that hold secrets.
type present bool

func (p *present) UnmarshalJSON(b []byte) error {
	s := string(b)
	*p = present(s != "null" && s != `""`)
	return nil
}

// AWS reads ~/.aws/config and ~/.aws/credentials (or AWS_CONFIG_FILE and
// AWS_SHARED_CREDENTIALS_FILE). SSO profiles get their expiry from the CLI's
// SSO token cache. Static keys are noted as present, never read.
func detectAWS(_ context.Context, e Env) ([]Session, []Gap) {
	cfgPath := e.Getenv("AWS_CONFIG_FILE")
	if cfgPath == "" {
		cfgPath = filepath.Join(e.Home, ".aws", "config")
	}
	credPath := e.Getenv("AWS_SHARED_CREDENTIALS_FILE")
	if credPath == "" {
		credPath = filepath.Join(e.Home, ".aws", "credentials")
	}
	var gaps []Gap
	cfg, err := readINI(cfgPath)
	if err != nil && !os.IsNotExist(err) {
		gaps = append(gaps, Gap{AWS, cfgPath, "could not read: " + err.Error()})
	}
	creds, err := readINI(credPath)
	if err != nil && !os.IsNotExist(err) {
		gaps = append(gaps, Gap{AWS, credPath, "could not read: " + err.Error()})
	}

	defaultName := e.Getenv("AWS_PROFILE")
	if defaultName == "" {
		defaultName = e.Getenv("AWS_DEFAULT_PROFILE")
	}
	if defaultName == "" {
		defaultName = "default"
	}

	type profile struct {
		conf, cred map[string]string
	}
	profiles := map[string]*profile{}
	var order []string
	get := func(name string) *profile {
		if p, ok := profiles[name]; ok {
			return p
		}
		p := &profile{conf: map[string]string{}, cred: map[string]string{}}
		profiles[name] = p
		order = append(order, name)
		return p
	}
	ssoSessions := map[string]map[string]string{}
	if cfg != nil {
		for _, sec := range cfg.order {
			switch {
			case sec == "default":
				get("default").conf = cfg.sections[sec]
			case strings.HasPrefix(sec, "profile "):
				get(strings.TrimSpace(strings.TrimPrefix(sec, "profile "))).conf = cfg.sections[sec]
			case strings.HasPrefix(sec, "sso-session "):
				ssoSessions[strings.TrimSpace(strings.TrimPrefix(sec, "sso-session "))] = cfg.sections[sec]
			}
		}
	}
	if creds != nil {
		for _, sec := range creds.order {
			if sec != "" {
				get(sec).cred = creds.sections[sec]
			}
		}
	}

	var out []Session
	for _, name := range order {
		p := profiles[name]
		s := Session{Provider: AWS, Name: name, Default: name == defaultName, Region: p.conf["region"], configFile: cfgPath}
		if len(p.conf) > 0 {
			s.Evidence = append(s.Evidence, e.fileEvidence("session", cfgPath))
		}
		if len(p.cred) > 0 {
			s.Evidence = append(s.Evidence, e.fileEvidence("session", credPath))
		}
		switch {
		case p.conf["sso_session"] != "" || p.conf["sso_start_url"] != "":
			s.Kind = "SSO"
			s.Account = p.conf["sso_account_id"]
			if r := p.conf["sso_role_name"]; r != "" {
				s.Identity = "role " + r
			}
			key := p.conf["sso_session"]
			start := p.conf["sso_start_url"]
			if key != "" {
				if ss, ok := ssoSessions[key]; ok && start == "" {
					start = ss["sso_start_url"]
				}
			} else {
				key = start
			}
			ssoStatus(e, &s, key, start)
		case p.conf["role_arn"] != "":
			s.Kind = "assumed role"
			s.Identity = p.conf["role_arn"]
			s.Account = arnAccount(p.conf["role_arn"])
			s.Status = Unverified
			switch {
			case p.conf["source_profile"] != "":
				s.Detail = "assumes the role using profile " + p.conf["source_profile"]
				s.Via, s.ViaName = AWS, p.conf["source_profile"]
			case p.conf["credential_source"] != "":
				s.Detail = "assumes the role using " + p.conf["credential_source"]
			case p.conf["web_identity_token_file"] != "":
				s.Detail = "assumes the role with a web identity token"
			}
		case p.conf["login_session"] != "":
			// Made by aws login: the browser sign-in to the console. Its
			// short-lived keys are in the CLI's own cache and are not read.
			s.Kind = "console sign-in"
			s.Status = Unverified
			s.Account = arnAccount(p.conf["login_session"])
			if i := strings.LastIndexAny(p.conf["login_session"], ":/"); i >= 0 {
				s.Identity = p.conf["login_session"][i+1:]
			}
			s.Detail = "lasts up to 12 hours, then aws login again"
		case p.conf["credential_process"] != "":
			s.Kind = "credential process"
			s.Status = Unverified
			s.Detail = "keys come from an external program each time"
		case p.cred["aws_access_key_id"] != "" || p.conf["aws_access_key_id"] != "":
			keys := p.cred
			if keys["aws_access_key_id"] == "" {
				keys = p.conf
			}
			s.Kind = "access keys"
			s.Status = Unverified
			if keys["aws_session_token"] != "" {
				s.Kind = "temporary keys"
				for _, k := range []string{"aws_expiration", "x_security_token_expires", "expiration"} {
					if t, ok := parseTime(keys[k]); ok {
						setExpiry(e, &s, t)
						break
					}
				}
				if s.Expires == nil {
					s.Detail = "temporary keys with no recorded expiry"
				}
			}
		default:
			// A profile with only settings (region, output) has no login.
			continue
		}
		out = append(out, s)
	}

	if e.Getenv("AWS_ACCESS_KEY_ID") != "" {
		s := Session{Provider: AWS, Name: "environment", Kind: "access keys", Status: Unverified,
			Default: true, Region: e.Getenv("AWS_REGION"),
			Detail:   "AWS_ACCESS_KEY_ID is set, so the CLI uses it ahead of any profile",
			Evidence: []Evidence{e.envEvidence("session", "AWS_ACCESS_KEY_ID")}}
		if e.Getenv("AWS_SESSION_TOKEN") != "" {
			s.Kind = "temporary keys"
		}
		for i := range out {
			out[i].Default = false
		}
		out = append(out, s)
	}
	return out, gaps
}

// ssoStatus reads the AWS CLI's SSO token cache entry for a profile. The
// file name is the SHA-1 of the sso-session name, or of the start URL for
// older profiles. Only the expiry times and whether a refresh token exists
// are read.
func ssoStatus(e Env, s *Session, key, start string) {
	if key == "" {
		s.Status = Expired
		s.Detail = "SSO profile without a start URL"
		return
	}
	sum := sha1.Sum([]byte(key))
	path := filepath.Join(e.Home, ".aws", "sso", "cache", hex.EncodeToString(sum[:])+".json")
	b, err := os.ReadFile(path)
	if err != nil {
		s.Status = Expired
		s.Detail = "not signed in to SSO on this machine"
		if start != "" {
			s.Detail += " (" + start + ")"
		}
		return
	}
	s.Evidence = append(s.Evidence, e.fileEvidence("expiry", path))
	var c struct {
		ExpiresAt             string  `json:"expiresAt"`
		RegistrationExpiresAt string  `json:"registrationExpiresAt"`
		RefreshToken          present `json:"refreshToken"`
	}
	if json.Unmarshal(b, &c) != nil {
		s.Status = Unverified
		s.Detail = "SSO token cache could not be read"
		return
	}
	exp, ok := parseTime(c.ExpiresAt)
	if !ok {
		s.Status = Unverified
		s.Detail = "SSO token cache has no expiry"
		return
	}
	if exp.Before(e.now()) && bool(c.RefreshToken) {
		// The CLI renews the access token itself until the client
		// registration runs out.
		if reg, ok := parseTime(c.RegistrationExpiresAt); ok && reg.After(e.now()) {
			s.Status = Active
			s.Expires = timePtr(reg)
			s.Detail = "SSO renews itself until the expiry shown"
			return
		}
	}
	setExpiry(e, s, exp)
}

// setExpiry sets Active or Expired from an expiry time. The screen shows the
// time itself, so no detail is added.
func setExpiry(e Env, s *Session, t time.Time) {
	s.Expires = timePtr(t)
	if t.After(e.now()) {
		s.Status = Active
		return
	}
	s.Status = Expired
}

// arnAccount returns the account ID in an ARN: arn:aws:iam::123456789012:role/x.
func arnAccount(arn string) string {
	parts := strings.Split(arn, ":")
	if len(parts) >= 5 {
		return parts[4]
	}
	return ""
}
