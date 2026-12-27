package precheck

import (
	"fmt"
	"strings"

	"github.com/komolos-io/komolos-agent/internal/ui"
)

// Headings are the levels as people read them.
var Headings = []struct {
	Level Level
	Title string
}{
	{Stop, "Fix before the move"},
	{During, "Do during the copy"},
	{Stays, "Won't move by itself"},
	{Look, "Worth knowing"},
}

// Verdict is the report in one line.
func (r *Report) Verdict() string {
	stop, stays := r.Count(Stop), r.Count(Stays)
	switch {
	case stop == 1:
		return "Not ready yet: 1 thing to fix first."
	case stop > 1:
		return fmt.Sprintf("Not ready yet: %d things to fix first.", stop)
	case stays == 1:
		return "Ready to move. 1 thing won't move by itself."
	case stays > 1:
		return fmt.Sprintf("Ready to move. %d things won't move by themselves.", stays)
	}
	return "Ready to move."
}

// Markdown is the report as a file to share. Unlike the screen it names
// every table and login behind each finding.
func (r *Report) Markdown() string {
	var b strings.Builder
	p := func(f string, a ...any) { fmt.Fprintf(&b, f+"\n", a...) }
	p("# Before moving %s\n", r.Source)
	p("**%s**\n", r.Verdict())
	p("- PostgreSQL %s, %d tables, %s", r.Version, r.Tables, ui.Bytes(r.Bytes))
	if r.Destination != "" {
		p("- Compared with %s", r.Destination)
	} else {
		p("- Not compared with a destination")
	}
	p("- Checked %s from %s. Nothing was changed.", r.CheckedAt.Format("2 January 2006 15:04 MST"), r.CheckedFrom)
	for _, h := range Headings {
		if r.Count(h.Level) == 0 {
			continue
		}
		p("\n## %s", h.Title)
		for _, f := range r.Findings {
			if f.Level != h.Level {
				continue
			}
			p("\n### %s\n", f.Title)
			p("%s\n", f.What)
			code := false
			for _, l := range f.Fix {
				cmd := strings.HasPrefix(l, "    ")
				if cmd != code {
					if cmd {
						p("\n```")
					} else {
						p("```\n")
					}
					code = cmd
				}
				p("%s", strings.TrimPrefix(l, "    "))
			}
			if code {
				p("```")
			}
			if len(f.Items) > 4 {
				p("\nAll %d:\n", len(f.Items))
				for _, i := range f.Items {
					p("- `%s`", strings.ReplaceAll(i, "`", "'"))
				}
			}
		}
	}
	return b.String()
}
