package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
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
	fs.IntVar(&need.DiskGB, "disk-gb", 0, "disk the move needs in Lagos, in GiB as AWS counts it")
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
	l := &lagosFlow{need: need, roles: *roles, ctx: ctx, t: lt, closed: lt.Closed, env: sessions.SystemEnv(), profile: *profile, out: *out, dir: ".", ask: !*noInput, runSignIn: runHere}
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
	// runSignIn hands the terminal to AWS's own sign-in and returns when
	// it ends; nil offers none.
	runSignIn func(ctx context.Context, argv []string) error
	// guided is the check inside init, where src is what is known of the
	// source: what the check needs and init does not know is asked, once.
	guided bool
	src    lagosSource
	// hasLogin says whether this machine's aws has "aws login"; nil asks
	// aws itself.
	hasLogin func() bool
}

// lagosSource is what init knows of the source database.
type lagosSource struct {
	Host string
	Port int
	Size int64 // bytes; 0 when not known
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
	if l.guided && l.ask && !l.askNeeds(logins) {
		return false, nil
	}
	wrote := l.roles != ""
	for {
		l.t.Section("Checking the account")
		acc := l.need
		a := &acc
		a.Env, a.Profile, a.SignIn = l.env, l.profile, l.signIn
		a.Login = l.signIn == nil && l.loginHere()
		watch := &lagosWatch{t: l.t}
		r, err := a.Run(l.ctx, watch)
		if err != nil {
			return false, err
		}
		watch.done()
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
		for again := false; !again; {
			// Only what can be done now is offered, the likeliest first.
			type choice struct {
				ui.Option
				do string
			}
			var cs []choice
			if r.SignIn != nil && l.runSignIn != nil {
				cs = append(cs, choice{ui.Option{Label: "Sign in to AWS", Detail: "AWS's own sign-in, then checks again"}, "sign in"})
			}
			cs = append(cs, choice{ui.Option{Label: "Check again", Detail: "after a fix"}, "check"})
			if r.Account != "" && !wrote {
				cs = append(cs, choice{ui.Option{Label: "Write the commands and roles", Detail: "for your AWS admin"}, "write"})
			}
			if len(logins) > 1 {
				cs = append(cs, choice{ui.Option{Label: "Another login"}, "login"})
			}
			cs = append(cs, choice{ui.Option{Label: "Stop", Detail: "nothing was changed"}, "stop"})
			opts := make([]ui.Option, len(cs))
			for i, c := range cs {
				opts[i] = c.Option
			}
			k, _ := l.t.Pick("What next?", fmt.Sprintf("1 to %d", len(opts)), opts)
			if k == 0 {
				if l.isClosed() {
					return false, nil
				}
				continue
			}
			switch cs[k-1].do {
			case "sign in":
				if again = l.signInNow(r.SignIn); again {
					logins = l.logins()
				}
			case "check":
				again = true
			case "write":
				wrote = l.writeRoles(a, r)
			case "login":
				again = l.choose(logins)
			case "stop":
				return false, nil
			}
		}
	}
}

// signInNow runs AWS's own sign-in in this terminal. It reports whether it
// finished; if not, the same choices come back.
func (l *lagosFlow) signInNow(argv []string) bool {
	l.t.Text("This opens AWS's own sign-in. Komolos does not see what you type.")
	l.t.Line("", strings.Join(argv, " "))
	if err := l.runSignIn(l.ctx, argv); err != nil {
		if l.ctx.Err() == nil {
			l.t.Note(ui.Warn, "The sign-in did not finish: "+firstLine(err.Error()))
		}
		return false
	}
	return true
}

// writeRoles writes a policy for each job, and how an admin makes the
// roles, beside komolos.yaml. Nothing is sent to AWS.
func (l *lagosFlow) writeRoles(a *awslagos.Account, r *awslagos.Report) bool {
	p, err := a.WriteRoles(r, filepath.Join(l.dir, "komolos-aws-roles"))
	if err != nil {
		l.t.Note(ui.Warn, "Not written: "+err.Error())
		return false
	}
	l.t.Note(ui.OK, "Written for your AWS admin: "+p)
	l.t.Text("Nothing was sent to AWS.")
	return true
}

// loginHere reports whether this machine's aws has "aws login" (2.32 on).
func (l *lagosFlow) loginHere() bool {
	if l.hasLogin != nil {
		return l.hasLogin()
	}
	ctx, cancel := context.WithTimeout(l.ctx, 15*time.Second)
	defer cancel()
	out, err := l.env.Run(ctx, sessions.Command{Name: "aws", Args: []string{"--version"}, Env: []string{"AWS_PAGER="}})
	return err == nil && cliHasLogin(string(out))
}

// cliHasLogin reads "aws-cli/2.38.5 Python/..." and says whether that
// version has aws login.
func cliHasLogin(version string) bool {
	v, ok := strings.CutPrefix(strings.TrimSpace(version), "aws-cli/")
	if !ok {
		return false
	}
	v, _, _ = strings.Cut(v, " ")
	var major, minor int
	if _, err := fmt.Sscanf(v, "%d.%d", &major, &minor); err != nil {
		return false
	}
	return major > 2 || major == 2 && minor >= 32
}

// askNeeds asks, once, for what the check needs and init does not know:
// whether the source is in AWS too, the disk and the CPUs. It reports false
// when the answers ran out.
func (l *lagosFlow) askNeeds(logins []sessions.Session) bool {
	if l.need.Source == nil && l.src.Host != "" {
		if ip, ok := privateIPv4(l.ctx, l.src.Host); ok {
			l.t.Section("Source")
			switch k, _ := l.t.Pick("Is the source in AWS too?", "1 or 2", []ui.Option{
				{Label: "Yes", Detail: "checks the peering to Lagos"}, {Label: "No", Detail: "it is somewhere else"}}); {
			case k == 0 && l.isClosed():
				return false
			case k == 1:
				if src := l.askSourceAWS(ip, logins); src != nil {
					l.need.Source = src
				} else if l.isClosed() {
					return false
				}
			}
		}
	}
	if l.need.DiskGB == 0 || l.need.CPUs == 0 {
		l.t.Section("The server in Lagos")
	}
	if l.need.DiskGB == 0 && l.src.Size > 0 {
		// AWS counts disks in GiB, and so does everything said here about one.
		gib := max(20, int((2*l.src.Size+1<<30-1)>>30))
		l.need.DiskGB = gib
		l.t.Row(ui.Item, "Disk", fmt.Sprintf("%d GiB: twice the %.1f GiB the database holds now", gib, float64(l.src.Size)/(1<<30)))
	}
	if l.need.DiskGB == 0 {
		n, ok := l.askNumber("How much disk will it need, in GiB?")
		if !ok {
			return false
		}
		l.need.DiskGB = n
	}
	if l.need.CPUs == 0 {
		n, ok := l.askNumber("How many CPUs will it need?")
		if !ok {
			return false
		}
		l.need.CPUs = n
	}
	return true
}

// askSourceAWS asks the region, and the login when there are several.
func (l *lagosFlow) askSourceAWS(ip string, logins []sessions.Session) *awslagos.Source {
	region := ""
	for region == "" {
		a := l.t.Ask("Which AWS region is it in?", "such as eu-west-1. Enter to skip the peering check")
		switch {
		case a == "":
			return nil
		case awsRegion.MatchString(a):
			region = a
		default:
			l.t.Note(ui.Warn, a+" is not a region's name, such as eu-west-1.")
			if l.isClosed() {
				return nil
			}
		}
	}
	port := l.src.Port
	if port == 0 {
		port = 5432
	}
	src := &awslagos.Source{IP: ip, Port: port, Region: region}
	if len(logins) > 1 {
		opts := []ui.Option{{Label: "The same login", Detail: l.profile}}
		var others []sessions.Session
		for _, s := range logins {
			if s.Name != l.profile && s.Name != "environment" {
				others = append(others, s)
				opts = append(opts, ui.Option{Label: s.Name})
			}
		}
		if k, _ := l.t.Pick("Which AWS login can see it?", fmt.Sprintf("1 to %d", len(opts)), opts); k > 1 {
			src.Profile = others[k-2].Name
		}
	}
	return src
}

var awsRegion = regexp.MustCompile(`^[a-z]{2}(-[a-z]+)+-\d$`)

// askNumber asks for a whole number above 0; Enter skips it (0).
func (l *lagosFlow) askNumber(q string) (int, bool) {
	for {
		a := l.t.Ask(q, "Enter to skip")
		if a == "" {
			return 0, !l.isClosed()
		}
		if n, err := strconv.Atoi(a); err == nil && n > 0 && n < 100_000 {
			return n, true
		}
		l.t.Note(ui.Warn, a+" is not a number above 0.")
	}
}

// privateIPv4 is host's private IPv4 address, when it has one: a source in
// a private network may be in AWS. A name is looked up, briefly.
func privateIPv4(ctx context.Context, host string) (string, bool) {
	if ip, err := netip.ParseAddr(host); err == nil {
		return ip.String(), ip.Is4() && ip.IsPrivate()
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip4", host)
	if err != nil {
		return "", false
	}
	for _, ip := range ips {
		if ip = ip.Unmap(); ip.Is4() && ip.IsPrivate() {
			return ip.String(), true
		}
	}
	return "", false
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

// lagosWatch shows each check as a row, with what to do under it. The
// checks left for after a fix are one line, said by done.
type lagosWatch struct {
	t term
	// gap leaves a line between what to do about one check and the next.
	gap     bool
	waiting int
}

func (w *lagosWatch) Start(name string) func() { return watch{w.t}.Start(name, "asking AWS") }

func (w *lagosWatch) Result(c awslagos.Check) {
	if c.State == "waiting" {
		w.waiting++
		return
	}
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

// done says how many checks are left for after the fix, in one line. The
// report lists them.
func (w *lagosWatch) done() {
	if w.waiting == 0 {
		return
	}
	if w.gap {
		w.t.Blank()
	}
	w.t.Row(ui.Item, "Not checked yet", plural(w.waiting, "", "check", "checks")+", once that is done")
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
