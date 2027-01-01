package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/komolos-io/komolos-agent/internal/awslagos"
	"github.com/komolos-io/komolos-agent/internal/sessions"
	"github.com/komolos-io/komolos-agent/internal/ui"
)

// runReady is "komolos-agent --ready aws-lagos": it looks at an AWS account
// and says whether servers can be started in Lagos, and what to turn on
// first. It only reads; the commands it shows are for the account's admin.
func runReady(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("komolos-agent --ready aws-lagos", flag.ContinueOnError)
	profile := fs.String("profile", "", "aws login to check (default: asked for when there are several)")
	noInput := fs.Bool("no-input", false, "ask nothing: check once (exit code 3 when something is left to do)")
	out := fs.String("o", "", "report file; .json gives JSON (default: komolos-aws-lagos.md here)")
	need := awslagos.Account{}
	fs.IntVar(&need.CPUs, "cpus", 0, "CPUs the move needs in Lagos")
	fs.IntVar(&need.DiskGB, "disk-gb", 0, "disk the move needs in Lagos, in GB")
	fs.StringVar(&need.VPC, "vpc", "", "network in Cape Town to use (default: the best one)")
	src := awslagos.Source{}
	fs.StringVar(&src.IP, "source-ip", "", "the source database's private address, when it is in AWS: checks the peering to it")
	fs.StringVar(&src.Region, "source-region", "", "its region, such as eu-west-1")
	fs.StringVar(&src.Profile, "source-profile", "", "aws login for its account (default: the same login)")
	fs.StringVar(&src.VPC, "source-vpc", "", "its network, when several use that address")
	fs.IntVar(&src.Port, "source-port", 5432, "its port")
	roles := fs.String("roles", "", "also write an IAM policy for each job, and how to make the roles, into this folder")
	fs.Usage = func() {
		fmt.Fprintln(fs.Output(), "usage: komolos-agent --ready aws-lagos [options]")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	if err := sourceOptions(fs, &need, &src); err != nil {
		return err
	}
	u := ui.New(os.Stdout)
	lt := newLineTerm(u, bufio.NewReader(os.Stdin))
	l := &lagosFlow{need: need, roles: *roles, ctx: ctx, t: lt, closed: lt.Closed, env: sessions.SystemEnv(), profile: *profile, out: *out, dir: ".", ask: !*noInput}
	u.Banner("AWS Lagos", version)
	if !*noInput {
		u.Text("Looks at your AWS account and lists what to turn on before servers can run in Lagos.")
		u.Text("It only reads. Run it as often as you like.")
		defer context.AfterFunc(ctx, func() {
			time.Sleep(300 * time.Millisecond)
			fmt.Fprintln(os.Stdout)
			os.Exit(130)
		})()
	}
	ready, err := l.run()
	if err != nil {
		return err
	}
	if !ready {
		return errReported{errNotReady}
	}
	return nil
}

// sourceOptions checks what was said about the source before AWS is asked.
func sourceOptions(fs *flag.FlagSet, need *awslagos.Account, src *awslagos.Source) error {
	if need.CPUs < 0 || need.DiskGB < 0 {
		return errors.New("--cpus and --disk-gb can't be below zero")
	}
	given := ""
	fs.Visit(func(f *flag.Flag) {
		if strings.HasPrefix(f.Name, "source-") && f.Name != "source-ip" {
			given = f.Name
		}
	})
	if src.IP == "" {
		if given != "" {
			return fmt.Errorf("--%s needs --source-ip", given)
		}
		return nil
	}
	ip, err := netip.ParseAddr(src.IP)
	switch {
	case err != nil || !ip.Is4():
		return fmt.Errorf("--source-ip %q is not an IPv4 address", src.IP)
	case src.Region == "":
		return errors.New("--source-ip needs --source-region")
	case src.Port < 1 || src.Port > 65535:
		return fmt.Errorf("--source-port %d is not a port", src.Port)
	}
	need.Source = src
	return nil
}

// lagosFlow is the check as a stage: on its own, or inside the guided flow.
type lagosFlow struct {
	ctx      context.Context
	t        term
	closed   func() bool
	env      sessions.Env
	profile  string
	signIn   []string
	out, dir string
	ask      bool
	need     awslagos.Account // what the move needs
	roles    string           // folder for the IAM policies
}

// run checks, and checks again after each fix, until the account is ready
// or the person stops.
func (l *lagosFlow) run() (bool, error) {
	logins := l.logins()
	if l.profile == "" && len(logins) > 1 {
		if !l.ask {
			for _, s := range logins {
				if s.Default {
					l.use(s)
				}
			}
		} else if !l.choose(logins) {
			return false, nil
		}
	} else {
		for _, s := range logins {
			if l.profile == s.Name || l.profile == "" {
				l.use(s)
			}
		}
	}
	for {
		l.t.Section("Checking the account")
		acc := l.need
		a := &acc
		a.Env, a.Profile, a.SignIn = l.env, l.profile, l.signIn
		r, err := a.Run(l.ctx, &lagosWatch{t: l.t})
		if err != nil {
			return false, err
		}
		l.show(r)
		if l.roles != "" {
			if p, err := a.WriteRoles(r, l.roles); err != nil {
				l.t.Note(ui.Warn, "No roles written: "+err.Error())
			} else {
				l.t.Text("Roles: " + p)
			}
			l.t.Blank()
		}
		if r.Ready() || !l.ask {
			return r.Ready(), nil
		}
		opts := []ui.Option{{Label: "Check again", Detail: "after a fix"}, {Label: "Stop", Detail: "nothing was changed"}}
		if len(logins) > 1 {
			opts = []ui.Option{opts[0], {Label: "Another login"}, opts[1]}
		}
		for again := false; !again; {
			k, _ := l.t.Pick("What next?", fmt.Sprintf("1 to %d", len(opts)), opts)
			switch {
			case k == 1:
				again = true
			case k == 2 && len(opts) == 3:
				again = l.choose(logins)
			case k == len(opts) || l.isClosed():
				return false, nil
			}
		}
	}
}

func (l *lagosFlow) isClosed() bool { return l.closed != nil && l.closed() }

// logins are the aws logins on this machine.
func (l *lagosFlow) logins() []sessions.Session {
	var out []sessions.Session
	for _, s := range sessions.Detect(l.ctx, l.env).Sessions {
		if s.Provider == sessions.AWS {
			out = append(out, s)
		}
	}
	return out
}

func (l *lagosFlow) use(s sessions.Session) {
	l.profile, l.signIn = s.Name, sessions.SignInCommand(s)
	if s.Name == "environment" { // keys in the environment: aws picks them up when no profile is named
		l.profile = ""
	}
}

func (l *lagosFlow) choose(logins []sessions.Session) bool {
	l.t.Section("AWS login")
	opts := make([]ui.Option, len(logins))
	for i, s := range logins {
		m, d := sessions.Describe(s, time.Now())
		opts[i] = ui.Option{Label: s.Name, Detail: d, Mark: m}
	}
	for {
		k, _ := l.t.Pick("Check which AWS account?", fmt.Sprintf("1 to %d", len(opts)), opts)
		if k > 0 {
			l.use(logins[k-1])
			return true
		}
		if l.isClosed() {
			return false
		}
	}
}

// lagosWatch shows each check as a row, with what to do under it.
type lagosWatch struct {
	t term
	// gap leaves a line between what to do about one check and the next.
	gap bool
}

func (w *lagosWatch) Start(name string) func() { return watch{w.t}.Start(name, "asking AWS") }

func (w *lagosWatch) Result(c awslagos.Check) {
	if w.gap {
		w.t.Blank()
	}
	w.gap = len(c.Fix) > 0
	lines := wrap(c.Value, wrapAt)
	w.t.Row(c.Mark, c.Name, lines[0])
	for _, s := range lines[1:] {
		w.t.Line("", s)
	}
	for _, f := range c.Fix {
		for _, s := range wrap(f, wrapAt) {
			w.t.Line("", s)
		}
	}
	if len(c.Undo) > 0 {
		w.t.Line("", "How to undo it is in the report.")
	}
}

func (l *lagosFlow) show(r *awslagos.Report) {
	l.t.Section("Result")
	mark := ui.OK
	if !r.Ready() {
		mark = ui.Fail
	}
	l.t.Note(mark, r.Verdict())
	if r.Ready() {
		for _, n := range awslagos.Notes {
			for i, s := range wrap(n, wrapAt+10) {
				if i == 0 {
					l.t.Note(ui.Item, s)
				} else {
					l.t.Text("  " + s)
				}
			}
		}
	}
	path := l.out
	if path == "" {
		path = filepath.Join(l.dir, "komolos-aws-lagos.md")
	}
	b := []byte(r.Markdown())
	var err error
	if strings.EqualFold(filepath.Ext(path), ".json") {
		b, err = json.MarshalIndent(r, "", "  ")
		b = append(b, '\n')
	}
	if err = errors.Join(err, os.WriteFile(path, b, 0o600)); err != nil {
		l.t.Note(ui.Warn, "The report could not be written: "+err.Error())
	} else {
		l.t.Text("Report: " + path)
	}
	l.t.Blank()
}
