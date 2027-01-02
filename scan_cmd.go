package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/komolos-io/komolos-agent/internal/estate"
	"github.com/komolos-io/komolos-agent/internal/sessions"
	"github.com/komolos-io/komolos-agent/internal/ui"
)

// runScan is "komolos-agent --scan": every database found with the logins
// on this machine, where and how each was found, and what its platform
// reports, without a question. It is what the full-screen estate shows, as
// lines for a plain terminal or JSON for scripts.
func runScan(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("komolos-agent --scan", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "print everything found as JSON")
	kubeconfig := fs.String("kubeconfig", "", "kubeconfig file (default: kubectl's own)")
	servers := fs.Bool("ssh", false, "also read the servers named in ~/.ssh/config, over SSH (needs komolos-discover on each)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	env := sessions.SystemEnv()
	env.Kubeconfig = *kubeconfig
	e := estate.SystemEnv(env)
	es := estate.New(nil)
	estate.Scan(ctx, e, es, sessions.Detect(ctx, env))
	if *servers {
		for _, s := range es.View().Sources {
			if s.Kind == estate.Server {
				e.ScanServer(ctx, es, s.ID)
			}
		}
	}
	v := es.View()
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(v)
	}
	printEstate(ui.New(os.Stdout), v)
	return nil
}

func nonEmptyStrings(ss ...string) []string {
	var out []string
	for _, s := range ss {
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

func printEstate(u *ui.UI, v estate.View) {
	u.Section("Databases found")
	if len(v.Databases) == 0 {
		u.Text("None where this machine has a login.")
	}
	for _, d := range v.Databases {
		mk := ui.OK
		if !d.Healthy {
			mk = ui.Warn
		}
		e := estate.EngineName(d.Engine)
		if d.Version != "" {
			e += " " + d.Version
		}
		parts := []string{e, strings.Join(d.Place.Path(), " › ")}
		if d.SizeBytes > 0 {
			size := estate.Bytes(d.SizeBytes)
			if d.SizeKind == "used" {
				size += " used"
			}
			parts = append(parts, size)
		}
		parts = append(parts, d.Status)
		if !d.Moves {
			parts = append(parts, "found, not moved by this version")
		}
		u.Row(mk, d.Name, strings.TrimSpace(strings.Join(parts, "  ·  ")))
	}
	u.Section("Places read")
	for _, s := range v.Sources {
		mk, val := ui.OK, fmt.Sprintf("%s  ·  %d found", s.Kind, s.Found)
		if s.Detail != "" {
			val += "  ·  " + s.Detail
		}
		switch s.State {
		case estate.Partial:
			mk, val = ui.Warn, val+"  ·  "+s.Note
		case estate.SignIn:
			mk, val = ui.Warn, "sign in first: "+strings.Join(nonEmptyStrings(s.Note, s.Fix), ": ")
		case estate.Failed:
			mk, val = ui.Fail, strings.Join(nonEmptyStrings(s.Note, s.Fix), ": ")
		case estate.NotScanned:
			mk, val = ui.Item, s.Note
		default:
			if s.Note != "" {
				val = s.Note
			}
		}
		u.Row(mk, s.Name, val)
	}
	u.Blank()
	u.Text("Read only, with this machine's own logins. Nothing was sent to Komolos. --json gives every detail.")
	u.Blank()
}
