package main

import (
	"bufio"
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/komolos-io/komolos-agent/internal/ui"
)

func tempConsent(t *testing.T) string {
	path := filepath.Join(t.TempDir(), "komolos", "accepted-terms.json")
	old := consentPath
	consentPath = func() (string, error) { return path, nil }
	t.Cleanup(func() { consentPath = old })
	return path
}

func TestConsentIsAskedOnceForEachText(t *testing.T) {
	path := tempConsent(t)
	ask := func(in string) error {
		return askConsent(ui.Plain(&bytes.Buffer{}), bufio.NewReader(strings.NewReader(in)))
	}
	for _, no := range []string{"no\n", "n\n", "", "\n\n", "maybe\n"} {
		if err := ask(no); !errors.Is(err, errDeclined) || hasAccepted() {
			t.Errorf("%q: %v", no, err)
		}
	}
	if err := ask("what\nyes\n"); err != nil || !hasAccepted() {
		t.Fatalf("not accepted: %v", err)
	}
	if err := ask(""); err != nil || consentScreen() != nil {
		t.Error("asked again")
	}
	old := termsText
	defer func() { termsText = old }()
	// A checkout on Windows can give either kind.
	unix := strings.ReplaceAll(old, "\r\n", "\n")
	for _, s := range []string{unix, strings.ReplaceAll(unix, "\n", "\r\n")} {
		if termsText = s; !hasAccepted() {
			t.Error("line endings count as a change")
		}
	}
	termsText = old + "\nA new clause."
	if hasAccepted() || consentScreen() == nil {
		t.Error("changed terms are not asked about")
	}
	termsText = old
	if err := os.WriteFile(path, []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if hasAccepted() {
		t.Error("a broken record counts as a yes")
	}
}

// Only the second option confirms a move: not Enter, not y.
func TestConfirmMove(t *testing.T) {
	for in, want := range map[string]bool{"": false, "\n": false, "1\n": false, "y\n": false, "No\n": false, "2\n": true, "yes, to both\n": true} {
		var out bytes.Buffer
		if got := confirmMove(newLineTerm(ui.Plain(&out), strings.NewReader(in)), "shop"); got != want {
			t.Errorf("%q: %v", in, got)
		}
	}
}

func TestLegalModes(t *testing.T) {
	for _, m := range []string{"terms", "privacy"} {
		if got, _, _, err := splitMode([]string{"--" + m}); err != nil || got != m {
			t.Errorf("--%s: %q %v", m, got, err)
		}
	}
}
