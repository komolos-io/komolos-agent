package sessions

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

// The provider CLIs keep their settings in INI (aws, gcloud, oci), TOML
// (hcloud) and YAML (doctl). Only small, flat parts of each are needed, so
// this file reads just those, with no dependencies. Values of keys that hold
// secrets are never returned: readers report only whether such a key is set.

// iniFile is a parsed INI file: section name -> key -> value. Keys are lower
// case. Lines before any section go in section "".
type iniFile struct {
	order    []string
	sections map[string]map[string]string
}

func readINI(path string) (*iniFile, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return parseINI(b), nil
}

func parseINI(b []byte) *iniFile {
	f := &iniFile{sections: map[string]map[string]string{}}
	cur := ""
	sc := bufio.NewScanner(bytes.NewReader(bytes.TrimPrefix(b, []byte("\xef\xbb\xbf"))))
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || line[0] == '#' || line[0] == ';' {
			continue
		}
		if line[0] == '[' && strings.HasSuffix(line, "]") {
			cur = strings.TrimSpace(line[1 : len(line)-1])
			if _, ok := f.sections[cur]; !ok {
				f.sections[cur] = map[string]string{}
				f.order = append(f.order, cur)
			}
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue // a continuation line of a nested value (aws s3 = ...)
		}
		if f.sections[cur] == nil {
			f.sections[cur] = map[string]string{}
		}
		f.sections[cur][strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
	}
	return f
}

// flatYAML reads the top-level "key: value" pairs of a YAML file and, for
// the keys in nested, the "key: value" pairs one level under them. That is
// all doctl's config.yaml needs. Values are unquoted.
func flatYAML(b []byte, nested ...string) (top map[string]string, sub map[string]map[string]string) {
	top, sub = map[string]string{}, map[string]map[string]string{}
	inside := ""
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		raw := sc.Text()
		trim := strings.TrimSpace(raw)
		if trim == "" || strings.HasPrefix(trim, "#") {
			continue
		}
		indented := raw[0] == ' ' || raw[0] == '\t'
		k, v, ok := strings.Cut(trim, ":")
		if !ok {
			continue
		}
		k, v = unquote(strings.TrimSpace(k)), unquote(strings.TrimSpace(v))
		if !indented {
			inside = ""
			for _, n := range nested {
				if k == n {
					inside = n
					sub[n] = map[string]string{}
				}
			}
			if inside == "" {
				top[k] = v
			}
			continue
		}
		if inside != "" {
			sub[inside][k] = v
		}
	}
	return top, sub
}

// tomlContexts reads hcloud's cli.toml: active_context and the name of each
// [[contexts]] entry, with whether it has a token.
func tomlContexts(b []byte) (active string, names []string, hasToken map[string]bool) {
	hasToken = map[string]bool{}
	inContext := false
	cur := ""
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || line[0] == '#' {
			continue
		}
		if strings.HasPrefix(line, "[") {
			inContext = line == "[[contexts]]"
			cur = ""
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k, v = strings.TrimSpace(k), unquote(strings.TrimSpace(v))
		switch {
		case !inContext && k == "active_context":
			active = v
		case inContext && k == "name":
			cur = v
			names = append(names, v)
		case inContext && k == "token" && cur != "":
			hasToken[cur] = v != ""
		}
	}
	return active, names, hasToken
}

func unquote(s string) string {
	if i := strings.Index(s, " #"); i >= 0 && !strings.HasPrefix(s, `"`) && !strings.HasPrefix(s, "'") {
		s = strings.TrimSpace(s[:i])
	}
	if len(s) >= 2 && (s[0] == '"' && s[len(s)-1] == '"' || s[0] == '\'' && s[len(s)-1] == '\'') {
		return s[1 : len(s)-1]
	}
	return s
}

// jwtExpiry returns the "exp" claim of a JWT stored in a file. Only the
// claims part is decoded and only exp is kept; the token itself is dropped.
func jwtExpiry(path string) (time.Time, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return time.Time{}, err
	}
	parts := strings.Split(strings.TrimSpace(string(b)), ".")
	if len(parts) < 2 {
		return time.Time{}, errors.New("not a JWT")
	}
	claims, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return time.Time{}, errors.New("not a JWT")
	}
	var c struct {
		Exp json.Number `json:"exp"`
	}
	if err := json.Unmarshal(claims, &c); err != nil || c.Exp == "" {
		return time.Time{}, errors.New("no expiry in token")
	}
	n, err := c.Exp.Int64()
	if err != nil {
		return time.Time{}, errors.New("no expiry in token")
	}
	return time.Unix(n, 0).UTC(), nil
}

// parseTime reads the time formats the CLIs write: RFC 3339, AWS's older
// "2006-01-02T15:04:05UTC", and az's "2006-01-02 15:04:05.000000".
func parseTime(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05UTC"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), true
		}
	}
	// az prints local time without a zone.
	if t, err := time.ParseInLocation("2006-01-02 15:04:05.999999", s, time.Local); err == nil {
		return t.UTC(), true
	}
	return time.Time{}, false
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// runCommand runs a provider CLI. Stdin is closed so a CLI can never wait on
// a prompt. With DiscardStdout the output goes straight to the null device
// and is never read.
func runCommand(ctx context.Context, c Command) ([]byte, error) {
	cmd := exec.CommandContext(ctx, c.Name, c.Args...)
	cmd.Env = append(os.Environ(), c.Env...)
	var out, errb bytes.Buffer
	if !c.DiscardStdout {
		cmd.Stdout = &out
	}
	cmd.Stderr = &errb
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(errb.String())
		if msg == "" {
			msg = err.Error()
		}
		return nil, fmt.Errorf("%s", msg)
	}
	if c.DiscardStdout {
		return nil, nil
	}
	return out.Bytes(), nil
}
