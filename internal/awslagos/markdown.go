package awslagos

import (
	"fmt"
	"strings"
)

// Markdown is the report as a file to share.
func (r *Report) Markdown() string {
	var b strings.Builder
	p := func(f string, a ...any) { fmt.Fprintf(&b, f+"\n", a...) }
	p("# AWS Lagos: is this account ready?\n")
	p("**%s**\n", r.Verdict())
	if r.Account != "" {
		p("- AWS account %s, checked as %s", r.Account, r.Identity)
	}
	p("- Checked %s. Nothing was changed.\n", r.CheckedAt.Format("2 January 2006 15:04 MST"))
	p("| Check | Result | What was found |")
	p("|---|---|---|")
	words := map[string]string{"pass": "ready", "warn": "look at this", "fail": "to do", "waiting": "not checked yet"}
	for _, c := range r.Checks {
		p("| %s | %s | %s |", c.Name, words[c.State], c.Value)
	}
	for _, c := range r.Checks {
		if len(c.Fix) == 0 {
			continue
		}
		p("\n## %s: what to do\n", c.Name)
		for _, f := range c.Fix {
			if strings.HasPrefix(f, "  ") {
				p("```sh\n%s\n```\n", strings.TrimSpace(f))
			} else {
				p("%s\n", f)
			}
		}
		if len(c.Undo) > 0 {
			p("To undo:\n")
			for _, f := range c.Undo {
				if strings.HasPrefix(f, "  ") {
					p("```sh\n%s\n```\n", strings.TrimSpace(f))
				} else {
					p("%s\n", f)
				}
			}
		}
		if c.Raw != "" {
			p("AWS's own words: `%s`", strings.ReplaceAll(firstLine(c.Raw), "`", "'"))
		}
	}
	p("\n## Worth knowing\n")
	for _, s := range Notes {
		p("- %s", s)
	}
	p("- Lagos is one site. If it has a problem, everything there has it, so keep a second copy somewhere else in Nigeria.")
	p("- Disks in Lagos are type gp2. Pick gp2 when starting a server; the newer gp3 is not there.")
	p("- A size on the list can still be sold out on the day. AWS says so when a server is started.")
	if len(r.Subnets) > 0 {
		p("\n## Networks in Lagos\n")
		p("| Subnet | Network | Range | Free addresses | Way out |")
		p("|---|---|---|---|---|")
		for _, s := range r.Subnets {
			out := outWords[s.Out]
			if out == "" {
				out = "none"
			}
			p("| %s | %s | %s | %d | %s |", s.ID, s.VPC, s.CIDR, s.Free, out)
		}
	}
	if len(r.Sizes) > 0 {
		p("\n## Server sizes in Lagos\n")
		p("%s", strings.Join(r.Sizes, ", "))
	}
	p("\n## What this check ran\n")
	p("Each of these only reads. Access is what IAM says it would allow, not proof: nothing was tried.\n")
	p("```sh")
	for _, c := range r.Commands {
		p("%s", c)
	}
	p("```")
	return b.String()
}

// Notes are what surprises people about AWS Lagos.
var Notes = []string{
	"In Lagos AWS has servers and disks, not its managed databases (RDS) or file storage (S3). You run your own PostgreSQL there.",
	"Disk snapshots are kept in Cape Town. If your rules say data and backups stay in Nigeria, back up to a second place in Nigeria instead.",
}
