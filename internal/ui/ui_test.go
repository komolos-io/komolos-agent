package ui

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

func TestPlainLayout(t *testing.T) {
	var b bytes.Buffer
	u := Plain(&b)
	u.Banner("Kubernetes migration", "v0.2.0")
	u.KV("From", "eks-prod", "read only")
	u.Section("Plan")
	u.Row(OK, "Configuration", "3 objects")
	u.Note(Warn, "storage class gp3 → local-path")
	l := u.Start("site-content", "copying")
	l.Write(make([]byte, 2500))
	l.Done(OK, "2 files · 2.5 KB")
	out := b.String()
	if strings.Contains(out, "\x1b") {
		t.Errorf("escape codes in plain output: %q", out)
	}
	if strings.Contains(out, "/_/") {
		t.Error("logo printed when not a terminal")
	}
	for _, want := range []string{"Kubernetes migration", "From       eks-prod  read only", "── Plan ──",
		"✓  Configuration       3 objects", "!  storage class gp3", "✓  site-content        2 files · 2.5 KB"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if l.Bytes() != 2500 {
		t.Errorf("bytes %d", l.Bytes())
	}
}

func TestColorBanner(t *testing.T) {
	var b bytes.Buffer
	u := &UI{w: &b, color: true, live: true}
	u.Banner("t", "v1")
	if !strings.Contains(b.String(), "\x1b[38;5;") || !strings.Contains(b.String(), "/_/ |_") {
		t.Errorf("no styled banner: %q", b.String())
	}
}

func TestFormatters(t *testing.T) {
	if Bytes(6100) != "6.1 KB" || Bytes(12) != "12 B" || Bytes(2_400_000) != "2.4 MB" {
		t.Error("Bytes")
	}
	if Duration(41*time.Second) != "41s" || Duration(184*time.Second) != "3m 4s" {
		t.Error("Duration")
	}
}

func TestWelcomePlainPrintsNothing(t *testing.T) {
	var b bytes.Buffer
	in := Plain(&b).Welcome("v0.4.0", "looking")
	in.Done(OK, "Logins", "3 found")
	if b.Len() != 0 {
		t.Errorf("plain output: %q", b.String())
	}
}

func TestWelcomeOnATerminal(t *testing.T) {
	t.Setenv("KOMOLOS_NO_BANNER", "")
	for _, c := range []struct {
		name    string
		width   int
		ci      string
		scene   bool
		animate bool
	}{
		{"wide", 120, "", true, true},
		{"ci", 120, "true", true, false},
		{"narrow", 40, "", false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("CI", c.ci)
			logoShown.Store(false)
			var b bytes.Buffer
			u := &UI{w: &b, live: true, width: c.width}
			in := u.Welcome("v0.4.0", "looking")
			time.Sleep(250 * time.Millisecond)
			in.Done(OK, "Logins", "3 found")
			out := b.String()
			if !strings.Contains(out, "Welcome to Komolos") || !strings.Contains(out, "Logins") || !logoShown.Load() {
				t.Errorf("output:\n%s", out)
			}
			if got := strings.Contains(out, "onshore"); got != c.scene {
				t.Errorf("scene shown %v, want %v", got, c.scene)
			}
			if got := strings.Contains(out, "\x1b7"); got != c.animate {
				t.Errorf("packets move %v, want %v", got, c.animate)
			}
			if c.animate && !strings.Contains(out, "▶") {
				t.Error("finished path not drawn")
			}
			// The screen after it does not repeat the version.
			b.Reset()
			u.Banner("Choose source", "v0.4.0")
			if !strings.Contains(b.String(), "Choose source") || strings.Contains(b.String(), "v0.4.0") {
				t.Errorf("version shown twice: %q", b.String())
			}
		})
	}
	logoShown.Store(false)
	versionShown.Store(false)
}

func TestStartFlowPlain(t *testing.T) {
	var b bytes.Buffer
	l := Plain(&b).StartFlow("Source", "asking")
	l.Done(OK, "PostgreSQL 16.4")
	if strings.Contains(b.String(), "●") || !strings.Contains(b.String(), "PostgreSQL 16.4") {
		t.Errorf("output %q", b.String())
	}
}
