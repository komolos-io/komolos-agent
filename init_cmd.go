package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/komolos-io/komolos-agent/internal/dbcheck"
	"github.com/komolos-io/komolos-agent/internal/migrate/k8s"
	"github.com/komolos-io/komolos-agent/internal/precheck"
	sshhost "github.com/komolos-io/komolos-agent/internal/providers/ssh"
	"github.com/komolos-io/komolos-agent/internal/sessions"
	"github.com/komolos-io/komolos-agent/internal/ui"
	"github.com/komolos-io/komolos-agent/internal/workspace"
)

// initFlags are the options of init. A command line that starts with one of
// them (or is empty) runs init in the current folder.
var initFlags = map[string]bool{
	"check": true, "json": true, "no-input": true, "plain": true, "kubeconfig": true, "parallel": true, "timeout": true,
}

// stages are what the guided flow calls out to. Tests replace them with
// fakes.
type stages struct {
	migrate func(ctx context.Context, args []string, in io.Reader) error
	collect func(ctx context.Context, args []string) error
	// apps lists what runs on a cluster; hidden counts Kubernetes' own
	// namespaces, which are left out.
	apps func(ctx context.Context, kubeconfig, cluster string) (apps []k8s.App, hidden int, err error)
	// databases reads the databases the server inventory found.
	databases func(inventoryPath string) []hostDatabase
	// lagos checks that an AWS account can run servers in Lagos; only reads.
	// src is what is known of the source database, if one is moving.
	lagos  func(ctx context.Context, t term, dir string, src lagosSource) (ready bool, err error)
	exists func(path string) bool
	dial   dbcheck.Dial
	db     dbcheck.Env
	// trouble looks through both databases for what a move would trip on or
	// leave behind; nil skips it.
	trouble func(ctx context.Context, src, dst dbcheck.Side) ([]precheck.Finding, error)
	// save writes one part of the move to dir/komolos.yaml.
	save func(dir string, p *workspace.Part) error
}

var realStages = stages{
	migrate: func(ctx context.Context, args []string, in io.Reader) error { return runMigrate(ctx, args, false, in) },
	collect: runSSH,
	apps: func(ctx context.Context, kubeconfig, cluster string) ([]k8s.App, int, error) {
		ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
		defer cancel()
		return k8s.ListApps(ctx, k8s.Kubectl{Kubeconfig: kubeconfig, Context: cluster})
	},
	databases: serverDatabases,
	lagos: func(ctx context.Context, t term, dir string, src lagosSource) (bool, error) {
		l := &lagosFlow{ctx: ctx, t: t, env: sessions.SystemEnv(), dir: dir, ask: true, guided: true, src: src, runSignIn: signInRunner(t)}
		if c, ok := t.(interface{ Closed() bool }); ok {
			l.closed = c.Closed
		}
		return l.run()
	},
	exists: func(p string) bool {
		st, err := os.Stat(p)
		return err == nil && !st.IsDir()
	},
	dial:    dbcheck.NetDial,
	db:      dbcheck.SystemEnv(),
	trouble: readTrouble,
	save:    func(dir string, p *workspace.Part) error { return workspace.Update(dir, version, p, time.Now()) },
}

// runInit is "komolos-agent init [DIR]", and what plain "komolos-agent"
// does: it opens the move's workspace (DIR/komolos.yaml), shows Choose
// source, and walks through scope, destination, read-only checks and the
// plan, saving after each stage. It changes nothing on any source or
// destination; the one step that writes (the Kubernetes copy) asks for yes.
// With --json it prints the sources for scripts and asks nothing.
//
// On a terminal it opens the full-screen interface, where several sources
// can be worked on at once as jobs. --plain, NO_COLOR, TERM=dumb, a small
// window or a pipe give numbered lines and typed answers instead.
func runInit(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("komolos-agent init", flag.ContinueOnError)
	check := fs.Bool("check", false, "confirm each session with a read-only call through its provider's CLI (contacts the providers)")
	asJSON := fs.Bool("json", false, "print the sources as JSON and exit; asks nothing and writes nothing")
	noInput := fs.Bool("no-input", false, "print the Choose source screen and exit without asking")
	kubeconfig := fs.String("kubeconfig", "", "kubeconfig file (default: kubectl's own: $KUBECONFIG or ~/.kube/config)")
	parallel := fs.Int("parallel", 4, "sessions to check at once")
	timeout := fs.Duration("timeout", 20*time.Second, "time allowed for each check")
	plain := fs.Bool("plain", false, "use numbered lines and typed answers instead of the full-screen interface")
	fs.Usage = func() {
		fmt.Fprintln(fs.Output(), "usage: komolos-agent init [DIR] [options]\n\nDIR holds the move's komolos.yaml (default: this folder).")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	dir := "."
	if fs.NArg() > 0 {
		dir = fs.Arg(0)
		if err := fs.Parse(fs.Args()[1:]); err != nil {
			return err
		}
		if fs.NArg() > 0 {
			return fmt.Errorf("unexpected argument %q", fs.Arg(0))
		}
	}
	env := sessions.SystemEnv()
	env.Kubeconfig = *kubeconfig

	if *asJSON {
		r := sessions.Detect(ctx, env)
		if *check {
			sessions.Check(ctx, env, r, *parallel, *timeout)
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(r)
	}

	interactive := !*noInput && ui.Interactive(os.Stdin) && ui.Interactive(os.Stdout)
	if interactive && !*plain && fullScreen() {
		return runTUI(ctx, tuiConfig{dir: dir, kubeconfig: *kubeconfig, env: env, check: *check, parallel: *parallel, timeout: *timeout})
	}

	in := bufio.NewReader(os.Stdin)
	u := ui.New(os.Stdout)
	if interactive {
		if err := askConsent(u, in); err != nil {
			return err
		}
	}
	intro := u.Welcome(version, "Looking for the cloud and Kubernetes logins on this machine")
	r := sessions.Detect(ctx, env)
	if *check {
		sessions.Check(ctx, env, r, *parallel, *timeout)
	}
	intro.Done(ui.OK, "Logins", plural(len(r.Sessions), "found", "login", "logins"))

	if interactive && workspace.Exists(dir) {
		if d := workspace.Describe(dir); d != "" {
			u.Blank()
			u.Note(ui.Item, workspace.Path(dir)+" already holds "+d+".")
			u.Text("The source you pick now is added to the same move; the others are kept as they are.")
		}
	}

	sc := &sessions.Screen{
		UI: u, In: in, Env: env, Version: version, Initial: r,
		Interactive: interactive, Parallel: *parallel, Timeout: *timeout,
		SignIn: runHere,
	}
	c, err := sc.Run(ctx)
	if err != nil || c == nil {
		return err
	}
	f := &flow{stages: realStages, ctx: ctx, t: newLineTerm(u, in), in: in, dir: dir, kubeconfig: *kubeconfig,
		report: c.Report, part: workspace.NewPart(time.Now())}
	return f.next(c)
}

// flow is one run of the guided flow after Choose source.
// One source is one part of the move; several flows can run at once, each
// saving its own part.
type flow struct {
	stages
	ctx context.Context
	t   term
	// given is a database address found for the engineer, used without
	// asking for it again.
	given string
	// in is handed to the Kubernetes copy in line mode, for its yes.
	in         io.Reader
	dir        string
	kubeconfig string
	report     *sessions.Report
	part       *workspace.Part
	saved      bool
}

// saver is told each time the part is saved: the full-screen interface
// moves its stage tracker and names the job after its source.
type saver interface{ Saved(p *workspace.Part) }

func (f *flow) save(stage string) error {
	f.part.Stage = stage
	if err := f.stages.save(f.dir, f.part); err != nil {
		return fmt.Errorf("saving %s: %w", workspace.Path(f.dir), err)
	}
	f.saved = true
	if s, ok := f.t.(saver); ok {
		s.Saved(f.part)
	}
	return nil
}

// fold closes a section: the full-screen interface keeps one line of it, and
// the rest on ctrl+o. Line mode has already printed it.
func (f *flow) fold(section, value string) { f.foldAs(ui.OK, section, value) }

func (f *flow) foldAs(m ui.Mark, section, value string) {
	if t, ok := f.t.(interface {
		Fold(m ui.Mark, section, value string)
	}); ok {
		t.Fold(m, section, value)
	}
}

func (f *flow) ask(q, hint string) string { return f.t.Ask(q, hint) }

// pick offers the options and returns the one picked, from 1, or 0.
func (f *flow) pick(q, hint string, opts ...ui.Option) int {
	k, _ := f.t.Pick(q, hint, opts)
	return k
}

func opt(label, detail string) ui.Option {
	return ui.Option{Label: label, Detail: detail, Mark: ui.Item}
}

// stop ends the flow with a sentence, saying what was kept.
func (f *flow) stop(msg string) error {
	if f.saved {
		msg += " Saved in " + workspace.Path(f.dir) + "."
	} else {
		msg += " Nothing was saved."
	}
	f.t.Text(msg)
	f.t.Blank()
	return nil
}

// next runs the stages that follow Choose source for the source picked.
func (f *flow) next(c *sessions.Choice) error {
	switch {
	case c.Kind == "server":
		return f.servers()
	case c.Kind == "database":
		f.given = c.Address
		return f.database(c.Address)
	case c.Session.Provider == sessions.Kubernetes:
		return f.cluster(c.Session.Name)
	}
	f.t.Blank()
	return f.stop(sessions.Info(c.Session.Provider).Name + " accounts can't be picked in this version yet.")
}

// awsLagos checks the account before a server there is asked for. When it is
// not ready the flow ends, with what to do on the screen and in the report.
func (f *flow) awsLagos(src lagosSource) (bool, error) {
	ready, err := f.lagos(f.ctx, f.t, f.dir, src)
	if err != nil {
		return false, err
	}
	if !ready {
		return false, f.stop("Do what is marked above, then start again.")
	}
	f.t.Text("Start the server in Lagos from the AWS console, then give its address. Komolos cannot start it for you yet.")
	return true, nil
}

func (f *flow) kubeContexts(except string) []sessions.Session {
	var out []sessions.Session
	if f.report != nil {
		for _, s := range f.report.Sessions {
			if s.Provider == sessions.Kubernetes && s.Name != except {
				out = append(out, s)
			}
		}
	}
	return out
}

// chooseContext lists contexts and reads one by number or name.
func (f *flow) chooseContext(q string, list []sessions.Session) string {
	opts := make([]ui.Option, len(list))
	for i, s := range list {
		opts[i] = ui.Option{Label: s.Name, Detail: s.Detail, Mark: ui.Item}
		if !s.Status.Usable() {
			opts[i].Mark = ui.Warn
		}
	}
	if k, _ := f.t.Pick(q, "number or context name", opts); k > 0 {
		return list[k-1].Name
	}
	return ""
}

// cluster: scope is one namespace, the destination is another context, and
// the migration shows its plan and writes nothing until the engineer types
// yes.
func (f *flow) cluster(src string) error {
	dests := f.kubeContexts(src)
	if len(dests) == 0 {
		f.t.Blank()
		f.t.Note(ui.Warn, src+" is the only Kubernetes context here. Add the destination cluster to your kubeconfig, then start again.")
		f.t.Blank()
		return nil
	}
	f.part.Source = workspace.Source{Kind: "kubernetes", Provider: string(sessions.Kubernetes), Name: src}
	if err := f.save(workspace.StageSource); err != nil {
		return err
	}
	f.t.Section("App")
	ns := f.chooseApp(src)
	if ns == "" {
		return f.stop("No app chosen.")
	}
	f.part.Scope = &workspace.Scope{Kind: "namespace", Items: []string{ns}}
	if err := f.save(workspace.StageScope); err != nil {
		return err
	}
	f.fold("App", ns)
	f.t.Section("Destination")
	to := f.chooseContext("Move to which cluster?", dests)
	if to == "" {
		return f.stop("No destination chosen.")
	}
	args := []string{"--from", src, "--to", to, "-n", ns}
	if f.kubeconfig != "" {
		args = append(args, "--kubeconfig", f.kubeconfig)
	}
	f.part.Destination = &workspace.Destination{Kind: "namespace", Context: to, Namespace: ns}
	f.part.Next = "Plan and copy: komolos-agent --migrate k8s " + strings.Join(args, " ") + " (writes nothing until you type yes)"
	if err := f.save(workspace.StageDestination); err != nil {
		return err
	}
	err := f.migrate(f.ctx, args, f.in)
	if errors.Is(err, errNotApplied) {
		f.part.Next = "Not applied. To apply later: komolos-agent --migrate k8s " + strings.Join(args, " ")
		if err := f.save(workspace.StagePlan); err != nil {
			return err
		}
		f.t.Text("Nothing was written. To do it later:")
		f.t.Text("komolos-agent --migrate k8s " + strings.Join(args, " "))
		f.t.Blank()
		return nil
	}
	if err == nil {
		f.part.Next = "Copied. Cut over when the destination is ready."
		if err := f.save(workspace.StagePlan); err != nil {
			return err
		}
	}
	return err
}

// chooseApp reads what runs on the cluster and lists it, so nobody has to
// know a namespace by heart. An app is one namespace. When this login may not
// list the whole cluster, its name is asked for instead.
func (f *flow) chooseApp(src string) string {
	typed := func() string {
		return f.ask("Namespace to move?", "the app's name on "+src+", from: kubectl get namespaces")
	}
	if f.apps == nil {
		return typed()
	}
	live := f.t.Start("Apps", "reading what runs on "+src)
	apps, hidden, err := f.apps(f.ctx, f.kubeconfig, src)
	if err != nil {
		live.Done(ui.Warn, "this login can't list them: "+firstLine(err.Error()))
		return typed()
	}
	if len(apps) == 0 {
		live.Done(ui.Warn, "nothing runs on "+src+" that could be moved")
		return ""
	}
	found := plural(len(apps), "found on "+src, "app", "apps")
	if hidden > 0 {
		found += ", without Kubernetes' own"
	}
	live.Done(ui.OK, found)
	f.t.Blank()
	opts := make([]ui.Option, len(apps))
	for i, a := range apps {
		opts[i] = opt(a.Name, describeApp(a))
	}
	for {
		k, s := f.t.Pick("Which app do you want to move?", "number or name", opts)
		if k > 0 {
			return apps[k-1].Name
		}
		if s == "" {
			return ""
		}
		f.t.Note(ui.Warn, "There is no app called "+s+" on "+src+".")
	}
}

// describeApp says what an app is made of, in a few words.
func describeApp(a k8s.App) string {
	var d []string
	if a.Programs > 0 {
		d = append(d, plural(a.Programs, "", "program", "programs"))
	}
	for _, e := range a.Databases {
		d = append(d, dbcheck.Engine(e).Name())
	}
	if a.Storage > 0 {
		d = append(d, ui.Bytes(a.Storage)+" of disk")
	}
	if a.Scheduled > 0 {
		d = append(d, plural(a.Scheduled, "", "scheduled job", "scheduled jobs"))
	}
	return strings.Join(d, " · ")
}

// servers: the engineer names Linux servers, picks how much of them moves,
// the read-only SSH inventory runs, then they name the destination and get
// the plan.
func (f *flow) servers() error {
	f.t.Section("Servers")
	answer := f.ask("Which servers?", "user@host, several with spaces, or a file that lists them")
	if answer == "" {
		return f.stop("No servers given.")
	}
	fields := strings.Fields(answer)
	if strings.Contains(answer, "://") || strings.Contains(answer, "=") {
		// Never echoed: it may carry a password.
		return f.stop("That looks like a database address. To move a database, pick A database on Choose source.")
	}
	var file string
	hosts := fields
	if len(fields) == 1 && f.exists(fields[0]) {
		file = fields[0]
		fh, err := os.Open(file)
		if err != nil {
			return f.stop("Can't read " + file + ": " + err.Error() + ".")
		}
		ts, err := sshhost.ParseTargets(fh)
		fh.Close()
		if err != nil {
			return f.stop(err.Error() + ".")
		}
		hosts = nil
		for _, t := range ts {
			hosts = append(hosts, t.String())
		}
	}
	if file == "" {
		if _, err := sshhost.ParseTargets(strings.NewReader(strings.Join(hosts, "\n"))); err != nil {
			return f.stop("Those are not hosts: give each as [user@]host[:port].")
		}
	}
	if len(hosts) == 0 {
		return f.stop("No servers given.")
	}
	f.part.Source = workspace.Source{Kind: "servers", Hosts: hosts}
	if err := f.save(workspace.StageSource); err != nil {
		return err
	}

	f.t.Section("Scope")
	var collectArgs []string
	switch f.pick("Move what?", "1, 2 or 3",
		opt("Everything", plural(len(hosts), "and what runs on them", "server", "servers")),
		opt("One server", "and what runs on it"),
		opt("One database", "found on one of them")) {
	case 1:
		f.part.Scope = &workspace.Scope{Kind: "estate", Items: hosts}
		if file != "" {
			collectArgs = []string{"--targets", file}
		} else {
			for _, h := range hosts {
				collectArgs = append(collectArgs, "--host", h)
			}
		}
	case 2:
		h := f.oneHost(hosts, "Which server?")
		if h == "" {
			return f.stop("No server chosen.")
		}
		f.part.Scope = &workspace.Scope{Kind: "host", Items: []string{h}}
		collectArgs = []string{"--host", h}
	case 3:
		h := f.oneHost(hosts, "On which server?")
		if h == "" {
			return f.stop("No server chosen.")
		}
		// The same read-only inventory finds the databases on the server,
		// from its processes, packages, services, ports and containers; it
		// signs in to none of them.
		f.part.Source.Inventory = "inventory-ssh.json"
		path := filepath.Join(f.dir, "inventory-ssh.json")
		var dbs []hostDatabase
		if err := f.collect(f.ctx, []string{"--host", h, "-o", path}); err != nil {
			f.t.Note(ui.Warn, "Could not read "+h+": "+err.Error()+". Give the database's address next.")
		} else {
			dbs = f.found(path)
		}
		return f.database(f.pickServerDatabase(hostOnly(h), dbs))
	default:
		return f.stop("Nothing chosen.")
	}
	f.part.Source.Inventory = "inventory-ssh.json"
	if err := f.save(workspace.StageScope); err != nil {
		return err
	}
	if err := f.collect(f.ctx, append(collectArgs, "-o", filepath.Join(f.dir, "inventory-ssh.json"))); err != nil {
		return err
	}
	dbs := f.found(filepath.Join(f.dir, "inventory-ssh.json"))
	f.showDatabases(dbs)

	f.t.Section("Destination")
	to := f.pick("Move to?", "1, 2 or 3",
		opt("Servers", "plan only"),
		opt("Kubernetes", "plan only"),
		opt("Servers in AWS Lagos", "checks your account, then plan only"))
	if to == 3 {
		if ok, err := f.awsLagos(lagosSource{}); err != nil || !ok {
			return err
		}
	}
	switch to {
	case 1, 3:
		h := f.ask("Which machines?", "hosts separated by spaces")
		if h == "" {
			return f.stop("No destination given.")
		}
		f.part.Destination = &workspace.Destination{Kind: "vm", Host: h}
	case 2:
		ctxName, ns := f.namespace()
		if ns == "" {
			return f.stop("No destination given.")
		}
		f.part.Destination = &workspace.Destination{Kind: "namespace", Context: ctxName, Namespace: ns}
	default:
		return f.stop("No destination chosen.")
	}
	if err := f.save(workspace.StageDestination); err != nil {
		return err
	}
	if len(dbs) > 0 {
		f.part.Checks = databaseChecks(dbs)
		if err := f.save(workspace.StageChecks); err != nil {
			return err
		}
	}
	build := "Build the move: set up each service on the destination and copy its data."
	if postgresFound(dbs) {
		build = "Build the move: set up each service on the destination, copy its data, and copy PostgreSQL live with its own logical replication, straight from source to destination, then pause writes for the cutover."
	}
	f.part.Plan = []dbcheck.Step{
		{Where: "you", Text: "Read the inventory in inventory-ssh.json: services, ports, data directories and databases on each server."},
		{Where: "destination", Text: "Install a node agent on each destination machine. It pulls files and data straight from the source servers; nothing passes through this machine."},
		{Where: "destination", Text: build},
		{Where: "you", Text: "Cut over when you type yes; the source servers stay as they are as the fallback."},
	}
	f.part.Next = "This version reads and plans servers. It does not move them yet. Nothing was changed on any server."
	if err := f.save(workspace.StagePlan); err != nil {
		return err
	}
	f.t.Section("Plan")
	f.t.Note(ui.OK, "Saved in "+workspace.Path(f.dir)+".")
	f.t.Text("This version reads and plans servers. It does not move them yet. Nothing was changed on any server.")
	f.t.Blank()
	return nil
}

// oneHost picks one of hosts, by number or name; with one host, that one.
func (f *flow) oneHost(hosts []string, q string) string {
	if len(hosts) == 1 {
		return hosts[0]
	}
	opts := make([]ui.Option, len(hosts))
	for i, h := range hosts {
		opts[i] = opt(h, "")
	}
	if k := f.pick(q, "number or host", opts...); k > 0 {
		return hosts[k-1]
	}
	return ""
}

// hostOnly drops the login and SSH port from [user@]host[:port].
func hostOnly(h string) string {
	if _, rest, ok := strings.Cut(h, "@"); ok {
		h = rest
	}
	if t, err := dbcheck.Parse(h); err == nil {
		return t.Host
	}
	return h
}

// namespace asks for a cluster and a namespace on it.
func (f *flow) namespace() (string, string) {
	var ctxName string
	if list := f.kubeContexts(""); len(list) > 0 {
		ctxName = f.chooseContext("Which cluster?", list)
	} else {
		ctxName = f.ask("Which cluster?", "kubeconfig context name")
	}
	if ctxName == "" {
		return "", ""
	}
	return ctxName, f.ask("Which namespace?", "on "+ctxName)
}

// engineName is "PostgreSQL 16.4", without the packager's own words.
func engineName(s dbcheck.Side) string {
	v, _, _ := strings.Cut(s.Version(), " ")
	return strings.TrimSpace(s.Target.Engine.Name() + " " + v)
}

// readDB parses an address, asks the server what it is without signing in,
// then reads its catalog read-only. It prints one row for it.
func (f *flow) readDB(label, answer string) (dbcheck.Side, bool) {
	t, err := dbcheck.Parse(answer)
	if err != nil {
		f.t.Note(ui.Fail, err.Error())
		return dbcheck.Side{}, false
	}
	live := f.t.Start(label, "asking "+t.Address()+" what it is")
	p := dbcheck.Identify(f.ctx, f.dial, &t)
	if !p.Reachable {
		live.Done(ui.Fail, t.String()+": "+p.Error)
		return dbcheck.Side{Target: t, Probe: p}, false
	}
	live.Set("reading " + t.Address())
	side := dbcheck.Side{Target: t, Probe: p, Catalog: dbcheck.ReadCatalog(f.ctx, f.db, t)}
	mark := ui.OK
	if !side.Catalog.Read {
		mark = ui.Warn
	}
	live.Done(mark, engineName(side)+"  ·  "+t.Address())
	if side.Catalog.Error != "" {
		f.t.Line("", side.Catalog.Error)
	}
	return side, true
}

// database: the engineer points at a database server; komolos finds out
// what it is, then asks how much moves and where to. It reads, checks and
// plans, and changes nothing on either side.
func (f *flow) database(prefill string) error {
	f.t.Section("Source")
	hint := "host:port, or a connection string. A password is never saved."
	if prefill != "" {
		hint = "Enter for " + prefill + ", or a connection string"
	}
	answer := ""
	if f.given == "" || prefill != f.given {
		answer = f.ask("Where is the database?", hint)
	}
	if answer == "" {
		answer = prefill
	}
	if answer == "" {
		return f.stop("No database given.")
	}
	src, ok := f.readDB("Source", answer)
	if !ok {
		return f.stop("Nothing was changed.")
	}
	hosts, inv := f.part.Source.Hosts, f.part.Source.Inventory
	f.part.Source = workspace.Source{Kind: "database", Hosts: hosts, Inventory: inv, Database: src.Target.String(),
		Engine: string(src.Target.Engine), Version: src.Version()}
	if err := f.save(workspace.StageSource); err != nil {
		return err
	}

	f.fold("Source", engineName(src)+"  ·  "+src.Target.Address())

	f.t.Section("Scope")
	dbs := src.Catalog.Databases
	one := opt("One database", "pick it next")
	if name := src.Target.Database; name != "" {
		one = opt("Just "+name, "")
	}
	whole := "plan only"
	if len(dbs) > 0 {
		whole = plural(len(dbs), "", "database", "databases") + ", plan only"
	}
	switch f.pick("Move what?", "1 or 2", one, opt("The whole server", whole)) {
	case 1:
		if src.Target.Database == "" {
			name := f.oneDatabase(dbs)
			if name == "" {
				return f.stop("No database chosen.")
			}
			src.Target.Database = name
			live := f.t.Start("Source", "reading "+name)
			src.Catalog = dbcheck.ReadCatalog(f.ctx, f.db, src.Target)
			mark := ui.OK
			if !src.Catalog.Read {
				mark = ui.Warn
			}
			live.Done(mark, name)
			if src.Catalog.Error != "" {
				f.t.Line("", src.Catalog.Error)
			}
			f.part.Source.Database = src.Target.String()
		}
		f.part.Scope = &workspace.Scope{Kind: "database", Items: []string{src.Target.Database}}
	case 2:
		f.part.Scope = &workspace.Scope{Kind: "server", Items: dbs}
	default:
		return f.stop("Nothing chosen.")
	}
	if err := f.save(workspace.StageScope); err != nil {
		return err
	}
	wholeServer := f.part.Scope.Kind == "server"
	if wholeServer {
		f.fold("Scope", "the whole server")
	} else {
		f.fold("Scope", src.Target.Database)
	}

	f.t.Section("Destination")
	engine := engineName(src)
	var checks []dbcheck.Check
	var plan []dbcheck.Step
	next := dbcheck.NotBuilt(src.Target.Engine)
	canRun, createDB := false, false
	var dst dbcheck.Side
	var given dbcheck.Target // the destination as typed
	to := f.pick("Move to?", "1, 2, 3 or 4",
		opt("A running "+src.Target.Engine.Name()+" server", "give its address"),
		opt("Kubernetes", "plan only"),
		opt("A server without a database", "plan only"),
		opt("AWS Lagos", "checks your account, then plan only"))
	if to == 4 {
		size, _ := strconv.ParseInt(src.Catalog.Facts[dbcheck.FactSizeBytes], 10, 64)
		if ok, err := f.awsLagos(lagosSource{Host: src.Target.Host, Port: src.Target.Port, Size: size}); err != nil || !ok {
			return err
		}
	}
	switch to {
	case 1:
		a := f.ask("Where is the destination database?", "host:port, or a connection string")
		if a == "" {
			return f.stop("No destination given.")
		}
		var ok bool
		dst, ok = f.readDB("Destination", a)
		if !ok {
			return f.stop("Nothing was changed.")
		}
		given = dst.Target
		if src.Target.Engine == dbcheck.PostgreSQL && dst.Target.Engine == dbcheck.PostgreSQL && !wholeServer {
			createDB = f.pgDestination(src, &dst)
		}
		f.part.Destination = &workspace.Destination{Kind: "database", Database: dst.Target.String(),
			Engine: string(dst.Target.Engine), Version: dst.Version()}
	case 2:
		ctxName, ns := f.namespace()
		if ns == "" {
			return f.stop("No destination given.")
		}
		f.part.Destination = &workspace.Destination{Kind: "namespace", Context: ctxName, Namespace: ns, Engine: string(src.Target.Engine)}
		label := "a new " + engine + " in namespace " + ns + " on " + ctxName
		checks = append(dbcheck.SourceChecks(src), dbcheck.PathCheck(src))
		plan = append([]dbcheck.Step{{Where: "destination", Text: "Start " + label + " for the move."}}, dbcheck.DatabasePlanTo(src, label, wholeServer)...)
		next = notSetUp
	case 3, 4:
		h := f.ask("Which machine?", "[user@]host")
		if h == "" {
			return f.stop("No destination given.")
		}
		f.part.Destination = &workspace.Destination{Kind: "vm", Host: h, Engine: string(src.Target.Engine)}
		label := "a new " + engine + " on " + h
		checks = append(dbcheck.SourceChecks(src), dbcheck.PathCheck(src))
		plan = append([]dbcheck.Step{{Where: "destination", Text: "Install and start " + label + " for the move."}}, dbcheck.DatabasePlanTo(src, label, wholeServer)...)
		next = notSetUp
	default:
		return f.stop("No destination chosen.")
	}
	if err := f.save(workspace.StageDestination); err != nil {
		return err
	}
	switch {
	case to != 1:
		f.fold("Destination", "plan only")
	case createDB:
		f.fold("Destination", engineName(dst)+"  ·  "+dst.Target.Address()+"  ·  "+dst.Target.Database+" is made there")
	default:
		f.fold("Destination", engineName(dst)+"  ·  "+dst.Target.Address()+"/"+dst.Target.Database)
	}

	f.t.Section("Checks")
	summary := ""
	for {
		if to == 1 {
			checks = append(dbcheck.SourceChecks(src), dbcheck.DestinationChecks(src, dst)...)
			plan = dbcheck.DatabasePlan(src, dst, wholeServer)
			if createDB {
				checks = createCheck(checks, dst)
				plan = append([]dbcheck.Step{{Where: "destination", Text: "Create database " + dst.Target.Database + " on " + dst.Target.Address() + ", empty."}}, plan...)
			}
			if f.trouble != nil && !wholeServer && src.Target.Engine == dbcheck.PostgreSQL && dst.Target.Engine == dbcheck.PostgreSQL && src.Catalog.Read && dst.Catalog.Read {
				checks = f.look(src, dst, checks)
			}
			if canRun, next = runnable(src, dst, wholeServer, checks); canRun {
				next = "Ready to run. Starting asks you to type the source database's name; cutting over asks you to type cutover and the name."
			}
		}
		summary = f.printChecks(checks)
		f.part.Checks, f.part.Plan, f.part.Next = checks, plan, next
		if err := f.save(workspace.StageChecks); err != nil {
			return err
		}
		if _, _, fail, _ := dbcheck.Counts(checks); to != 1 || fail == 0 {
			break
		}
		// Nothing has to be typed again after a fix.
		if f.pick("What next?", "1 or 2", opt("Check again", "after the fix"), opt("Stop", "nothing was changed")) != 1 {
			return f.stop("Nothing was changed on either database.")
		}
		src.Catalog = dbcheck.ReadCatalog(f.ctx, f.db, src.Target)
		dst = dbcheck.Side{Target: given, Probe: dst.Probe, Catalog: dbcheck.ReadCatalog(f.ctx, f.db, given)}
		if src.Target.Engine == dbcheck.PostgreSQL && dst.Target.Engine == dbcheck.PostgreSQL && !wholeServer {
			createDB = f.pgDestination(src, &dst)
		}
	}
	if err := f.save(workspace.StagePlan); err != nil {
		return err
	}
	if canRun {
		return f.runPostgres(src, dst, createDB, summary)
	}
	f.t.Section("Plan")
	f.t.Text(next)
	f.t.Text("Nothing was changed on either database. The plan is in " + workspace.Path(f.dir) + ".")
	f.t.Blank()
	return nil
}

// look adds what the early check finds in both databases to the checks.
func (f *flow) look(src, dst dbcheck.Side, checks []dbcheck.Check) []dbcheck.Check {
	live := f.t.Start("Looking through", src.Target.Database+", for what a move would trip on")
	found, err := f.trouble(f.ctx, src, dst)
	if err != nil {
		live.Done(ui.Fail, firstLine(err.Error()))
		return append(checks, dbcheck.Check{Name: "Early check", Status: dbcheck.Fail, Detail: "one side could not be read: " + firstLine(err.Error())})
	}
	if l, ok := live.(interface{ Clear() }); ok {
		l.Clear()
	}
	return withTrouble(checks, found)
}

// notSetUp is said when the destination has no database yet.
const notSetUp = "This version does not set up the destination database. Start one there, run this again and give its address."

func (f *flow) oneDatabase(dbs []string) string {
	if len(dbs) == 0 {
		return f.ask("Which database?", "name")
	}
	opts := make([]ui.Option, len(dbs))
	for i, d := range dbs {
		opts[i] = opt(d, "")
	}
	k, answer := f.t.Pick("Which database?", "number or name", opts)
	if k > 0 {
		return dbs[k-1]
	}
	return answer
}

// printChecks shows what needs a decision, one line and its fix each, then
// how many passed. What the move does not bring is one line of names. All of
// it, in full, is in komolos.yaml. It returns the summary.
func (f *flow) printChecks(cs []dbcheck.Check) string {
	var not, know []string
	for _, c := range cs {
		mark := ui.Item
		switch {
		case c.NotCopied:
			not = append(not, strings.ToLower(c.Name))
			continue
		case c.Status == dbcheck.Note:
			know = append(know, strings.ToLower(c.Name))
			continue
		case c.Status == dbcheck.Warn:
			mark = ui.Warn
		case c.Status == dbcheck.Fail:
			mark = ui.Fail
		case c.Status == dbcheck.Unknown && c.Fix != "":
		default:
			continue
		}
		f.t.Row(mark, c.Name, c.Detail)
		if c.Fix != "" {
			fix := c.Fix
			if c.SourceChange {
				fix = "On the source, by you: " + fix
			}
			for _, l := range strings.Split(fix, "\n") {
				f.t.Line("", l)
			}
		}
	}
	if len(not) > 0 {
		f.t.Row(ui.Warn, "Not copied", strings.Join(not, ", "))
	}
	if len(know) > 0 {
		f.t.Row(ui.Item, "Worth knowing", strings.Join(know, ", "))
	}
	if len(not)+len(know) > 0 {
		f.t.Line("", "what to do about each is in "+workspace.Path(f.dir))
	}
	pass, warn, fail, _ := dbcheck.Counts(cs)
	parts := []string{fmt.Sprintf("%d passed", pass)}
	if warn > 0 {
		parts = append(parts, fmt.Sprintf("%d to look at", warn))
	}
	if fail > 0 {
		parts = append(parts, fmt.Sprintf("%d to fix first", fail))
	}
	s := strings.Join(parts, ", ")
	mark := ui.OK
	if fail > 0 {
		mark = ui.Fail
	}
	f.t.Row(mark, "Checks", s)
	return s
}

// plural is "3 servers and ...": n, the noun, then rest.
func plural(n int, rest, one, many string) string {
	s := strconv.Itoa(n) + " " + many
	if n == 1 {
		s = "1 " + one
	}
	if n == 0 {
		s = "no " + many
	}
	if rest != "" {
		s += " " + rest
	}
	return s
}

func readLine(in *bufio.Reader) string {
	line, _ := in.ReadString('\n')
	return strings.TrimSpace(line)
}

// signInRunner runs a provider's own sign-in: in the full-screen interface
// it gets the whole terminal until it ends; in line mode it runs in place.
// Either way komolos does not see what is typed.
func signInRunner(t term) func(ctx context.Context, argv []string) error {
	if j, ok := t.(interface{ Exec(cmd *exec.Cmd) error }); ok {
		return func(ctx context.Context, argv []string) error {
			return j.Exec(exec.CommandContext(ctx, argv[0], argv[1:]...))
		}
	}
	return runHere
}

// runHere runs a command in this terminal, with its input and output.
func runHere(ctx context.Context, argv []string) error {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd.Run()
}
