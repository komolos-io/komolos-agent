package sessions

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Google Cloud reads gcloud's configurations (one session per configuration
// that names an account) from ~/.config/gcloud, %APPDATA%\gcloud on Windows,
// or CLOUDSDK_CONFIG. Signed-in accounts are the folders under
// legacy_credentials; the credential files inside are not opened.
// Application default credentials, if set up, are one more session.
func detectGCloud(_ context.Context, e Env) ([]Session, []Gap) {
	dir := e.Getenv("CLOUDSDK_CONFIG")
	if dir == "" {
		if e.GOOS == "windows" {
			dir = filepath.Join(e.userConfigDir(), "gcloud")
		} else {
			dir = filepath.Join(e.Home, ".config", "gcloud")
		}
	}
	if !exists(dir) {
		return nil, nil
	}

	active := e.Getenv("CLOUDSDK_ACTIVE_CONFIG_NAME")
	if active == "" {
		if b, err := os.ReadFile(filepath.Join(dir, "active_config")); err == nil {
			active = strings.TrimSpace(string(b))
		}
	}
	if active == "" {
		active = "default"
	}

	// Accounts with stored credentials. When gcloud has never kept
	// legacy_credentials, nothing can be said per account.
	credDir := filepath.Join(dir, "legacy_credentials")
	signedIn := map[string]bool{}
	var credEv *Evidence
	if entries, err := os.ReadDir(credDir); err == nil {
		x := e.fileEvidence("status", credDir)
		credEv = &x
		for _, en := range entries {
			if en.IsDir() {
				signedIn[en.Name()] = true
			}
		}
	}
	credKnown := credEv != nil || !exists(filepath.Join(dir, "credentials.db"))

	var out []Session
	used := map[string]bool{}
	confDir := filepath.Join(dir, "configurations")
	names, _ := filepath.Glob(filepath.Join(confDir, "config_*"))
	sort.Strings(names)
	for _, p := range names {
		f, err := readINI(p)
		if err != nil {
			continue
		}
		account := f.sections["core"]["account"]
		if account == "" {
			continue
		}
		name := strings.TrimPrefix(filepath.Base(p), "config_")
		s := Session{Provider: GoogleCloud, Name: name, Identity: account, Account: f.sections["core"]["project"],
			Region: f.sections["compute"]["region"], Default: name == active, Kind: gcloudKind(account),
			Evidence: []Evidence{e.fileEvidence("session", p)}}
		gcloudStatus(&s, signedIn, credKnown, credEv)
		used[account] = true
		out = append(out, s)
	}
	// Signed-in accounts that no configuration uses.
	var extra []string
	for a := range signedIn {
		if !used[a] {
			extra = append(extra, a)
		}
	}
	sort.Strings(extra)
	for _, a := range extra {
		s := Session{Provider: GoogleCloud, Name: a, Identity: a, Kind: gcloudKind(a),
			Detail: "signed in, but no configuration uses this account"}
		gcloudStatus(&s, signedIn, credKnown, credEv)
		out = append(out, s)
	}

	adc := e.Getenv("GOOGLE_APPLICATION_CREDENTIALS")
	adcEv := e.envEvidence("session", "GOOGLE_APPLICATION_CREDENTIALS")
	if adc == "" {
		adc = filepath.Join(dir, "application_default_credentials.json")
		adcEv = e.fileEvidence("session", adc)
	}
	if b, err := os.ReadFile(adc); err == nil {
		var c struct {
			Type         string `json:"type"`
			QuotaProject string `json:"quota_project_id"`
			ProjectID    string `json:"project_id"`
			ClientEmail  string `json:"client_email"`
		}
		_ = json.Unmarshal(b, &c)
		project := c.ProjectID
		if project == "" {
			project = c.QuotaProject
		}
		kind := strings.ReplaceAll(c.Type, "_", " ")
		if kind == "" {
			kind = "unknown"
		}
		out = append(out, Session{Provider: GoogleCloud, Name: "application default credentials",
			Identity: c.ClientEmail, Account: project, Kind: kind, Status: Unverified,
			Detail:   "used by programs and libraries, not by the gcloud CLI",
			Evidence: []Evidence{adcEv}})
	}
	return out, nil
}

func gcloudKind(account string) string {
	if strings.HasSuffix(account, ".gserviceaccount.com") {
		return "service account"
	}
	return "user"
}

func gcloudStatus(s *Session, signedIn map[string]bool, known bool, ev *Evidence) {
	if ev != nil {
		s.Evidence = append(s.Evidence, *ev)
	}
	switch {
	case !known:
		s.Status = Unverified
	case signedIn[s.Identity]:
		s.Status = Unverified
	default:
		s.Status = Expired
		s.Detail = joinDetail(s.Detail, "signed out: gcloud has no credentials for "+s.Identity)
	}
}
