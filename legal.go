package main

import (
	"bufio"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/komolos-io/komolos-agent/internal/tui"
	"github.com/komolos-io/komolos-agent/internal/ui"
)

// The texts sit at the repository root and are embedded, so what was reviewed
// is what is shown and accepted.
var (
	//go:embed TERMS.md
	termsText string
	//go:embed PRIVACY.md
	privacyText string
)

var errDeclined = errors.New("the terms were not accepted, so nothing was read or changed. Read them with: komolos-agent --terms")

var consentPoints = []string{
	"Komolos runs on this machine with your own logins. We receive nothing.",
	"You need permission for every system you point it at, and a backup you can restore.",
	"It is provided as is, without warranty. Moving live systems carries risk.",
}

const consentQuestion = "Do you accept the terms of use and the privacy notice?"

// accepted is the record of a yes: which texts, by their fingerprint, and
// when. It stays on this machine and does not say who.
type accepted struct {
	Texts string    `json:"texts"`
	At    time.Time `json:"accepted_at"`
	Agent string    `json:"agent"`
}

// textsID changes with any change to either text, so a new version is asked
// about again. Line endings do not count.
func textsID() string {
	h := sha256.Sum256([]byte(strings.ReplaceAll(termsText+"\x00"+privacyText, "\r\n", "\n")))
	return hex.EncodeToString(h[:8])
}

// consentPath is where the yes is kept; tests replace it.
var consentPath = func() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "komolos", "accepted-terms.json"), nil
}

func hasAccepted() bool {
	path, err := consentPath()
	if err != nil {
		return false
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	var a accepted
	return json.Unmarshal(b, &a) == nil && a.Texts == textsID() && !a.At.IsZero()
}

func recordAccepted() error {
	path, err := consentPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(accepted{Texts: textsID(), At: time.Now().UTC(), Agent: version}, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(b, '\n'), 0o600)
}

// consentScreen is the question for the full-screen interface, or nil when
// these texts were accepted before.
func consentScreen() *tui.Consent {
	if hasAccepted() {
		return nil
	}
	return &tui.Consent{Title: "Before you start", Points: consentPoints, Question: consentQuestion,
		Terms: termsText, Privacy: privacyText, Accept: recordAccepted, Declined: errDeclined}
}

// askConsent is the same question in line mode. Only yes accepts.
func askConsent(u *ui.UI, in *bufio.Reader) error {
	if hasAccepted() {
		return nil
	}
	u.Section("Before you start")
	for _, p := range consentPoints {
		u.Text(p)
	}
	u.Text("Read them: komolos-agent --terms, komolos-agent --privacy")
	for {
		u.Ask(consentQuestion, "yes or no")
		line, err := in.ReadString('\n')
		switch strings.ToLower(strings.TrimSpace(line)) {
		case "yes", "y":
			if err := recordAccepted(); err != nil {
				u.Note(ui.Warn, "Your answer could not be saved, so it will be asked again next time: "+err.Error())
			}
			return nil
		case "no", "n":
			return errDeclined
		}
		if err != nil {
			return errDeclined
		}
	}
}

// confirmMove asks, before the first change to anyone's system, for the two
// things only the engineer can know. No is first, so Enter alone never
// confirms.
func confirmMove(t term, what string) bool {
	k, _ := t.Pick(fmt.Sprintf("Are you allowed to move %s, and is there a backup you can restore?", what), "", []ui.Option{
		{Label: "No", Detail: "stop here, nothing is changed", Mark: ui.Item},
		{Label: "Yes, to both", Detail: "go on", Mark: ui.Item}})
	return k == 2
}
