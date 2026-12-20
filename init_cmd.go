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
	"unicode/utf8"

	"github.com/komolos-io/komolos-agent/internal/dbcheck"
	sshhost "github.com/komolos-io/komolos-agent/internal/providers/ssh"
	"github.com/komolos-io/komolos-agent/internal/sessions"
	"github.com/komolos-io/komolos-agent/internal/ui"
	"github.com/komolos-io/komolos-agent/internal/workspace"
)

// initFlags are the options of init. A command line that starts with one of
// them (or is empty) runs init in the current folder.
var initFlags = map[string]bool{
	"check": true, "json": true, "no-input": true, "kubeconfig": true, "parallel": true, "timeout": true,
}

// stages are what the guided flow calls out to. Tests replace them with
// fakes.
type stages struct {
	migrate func(ctx context.Context, args []string, in io.Reader) error
	collect func(ctx context.Context, args []string) error
	exists  func(path string) bool
	dial    dbcheck.Dial
	db      dbcheck.Env
	save    func(dir string, s *workspace.State) error
}

var realStages = stages{
	migrate: func(ctx context.Context, args []string, in io.Reader) error { return runMigrate(ctx, args, false, in) },
	collect: runSSH,
	exists: func(p string) bool {
		st, err := os.Stat(p)
		return err == nil && !st.IsDir()
	},
	dial: dbcheck.NetDial,
	db:   dbcheck.SystemEnv(),
	save: func(dir string, s *workspace.State) error { return workspace.Save(dir, s, time.Now()) },
}

// runInit is "komolos-agent init [DIR]", and what plain "komolos-agent"
// does: it opens the move's workspace (DIR/komolos.yaml), shows Choose
// source, and walks through scope, destination, read-only checks and the
// plan, saving after each stage. It changes nothing on any source or
// destination; the one step that writes (the Kubernetes copy) asks for yes.
// With --json it prints the sources for scripts and asks nothing.
func runInit(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("komolos-agent init", flag.ContinueOnError)
	check := fs.Bool("check", false, "confirm each session with a read-only call through its provider's CLI (contacts the providers)")
	asJSON := fs.Bool("json", false, "print the sources as JSON and exit; asks nothing and writes nothing")
	noInput := fs.Bool("no-input", false, "print the Choose source screen and exit without asking")
	kubeconfig := fs.String("kubeconfig", "", "kubeconfig file (default: kubectl's own: $KUBECONFIG or ~/.kube/config)")
	parallel := fs.Int("parallel", 4, "sessions to check at once")
	timeout := fs.Duration("timeout", 20*time.Second, "time allowed for each check")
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

	in := bufio.NewReader(os.Stdin)
	u := ui.New(os.Stdout)
	interactive := !*noInput && ui.Interactive(os.Stdin) && ui.Interactive(os.Stdout)

	intro := u.Welcome(version, "Looking for the cloud and Kubernetes logins on this machine")
	r := sessions.Detect(ctx, env)
	if *check {
		sessions.Check(ctx, env, r, *parallel, *timeout)
	}
	intro.Done(ui.OK, "Logins", plural(len(r.Sessions), "found", "login", "logins"))

	if interactive && workspace.Exists(dir) {
		u.Blank()
		u.Note(ui.Warn, workspace.Path(dir)+" already holds a move: "+workspace.Describe(dir))
		u.Prompt("Start a new move here? The file is replaced once you pick a source.")
		if readLine(in) != "yes" {
			u.Text("Nothing was changed. To keep both, start the new move in another folder: komolos-agent init ./another-move")
			u.Blank()
			return nil
		}
	}

	sc := &sessions.Screen{
		UI: u, In: in, Env: env, Version: version, Initial: r,
		Interactive: interactive, Parallel: *parallel, Timeout: *timeout,
		SignIn: func(ctx context.Context, argv []string) error {
			cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
			cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
			return cmd.Run()
		},
	}
	c, err := sc.Run(ctx)
	if err != nil || c == nil {
		return err
	}
	f := &flow{stages: realStages, ctx: ctx, u: u, in: in, dir: dir, kubeconfig: *kubeconfig,
		report: c.Report, state: workspace.New(version, time.Now())}
	return f.next(c)
}

// flow is one run of the guided flow after Choose source.
type flow struct {
	stages
	ctx        context.Context
	u          *ui.UI
	in         *bufio.Reader
	dir        string
	kubeconfig string
	report     *sessions.Report
	state      *workspace.State
	saved      bool
}

func (f *flow) save(stage string) error {
	f.state.Stage = stage
	if err := f.stages.save(f.dir, f.state); err != nil {
		return fmt.Errorf("saving %s: %w", workspace.Path(f.dir), err)
	}
	f.saved = true
	return nil
}

func (f *flow) ask(q, hint string) string {
	f.u.Ask(q, hint)
	return readLine(f.in)
}

// pick reads a number from 1 to n, or 0 for anything else.
func (f *flow) pick(q, hint string, n int) int {
	k, err := strconv.Atoi(f.ask(q, hint))
	if err != nil || k < 1 || k > n {
		return 0
	}
	return k
}

// stop ends the flow with a sentence, saying what was kept.
func (f *flow) stop(msg string) error {
	if f.saved {
		msg += " What was chosen so far is in " + workspace.Path(f.dir) + "."
	} else {
		msg += " Nothing was saved."
	}
	f.u.Text(msg)
	f.u.Blank()
	return nil
}

// next runs the stages that follow Choose source for the source picked.
func (f *flow) next(c *sessions.Choice) error {
	switch {
	case c.Kind == "server":
		return f.servers()
	case c.Kind == "database":
		return f.database("")
	case c.Session.Provider == sessions.Kubernetes:
		return f.cluster(c.Session.Name)
	}
	f.u.Blank()
	return f.stop(sessions.Info(c.Session.Provider).Name + " accounts can't be picked in this version yet.")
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
	width := 0
	for _, s := range list {
		width = max(width, utf8.RuneCountInString(s.Name))
	}
	for i, s := range list {
		mark := ui.Item
		if !s.Status.Usable() {
			mark = ui.Warn
		}
		f.u.Choice(strconv.Itoa(i+1), mark, s.Name, min(width, 40), s.Detail)
	}
	answer := f.ask(q, "number or context name")
	if n, err := strconv.Atoi(answer); err == nil && n >= 1 && n <= len(list) {
		return list[n-1].Name
	}
	for _, s := range list {
		if s.Name == answer {
			return s.Name
		}
	}
	return ""
}

// cluster: scope is one namespace, the destination is another context, and
// the migration shows its plan and writes nothing until the engineer types
// yes.
func (f *flow) cluster(src string) error {
	dests := f.kubeContexts(src)
	if len(dests) == 0 {
		f.u.Blank()
		f.u.Note(ui.Warn, src+" is the only Kubernetes context here. Add the destination cluster to your kubeconfig, then run komolos-agent init again.")
		f.u.Blank()
		return nil
	}
	f.state.Source = workspace.Source{Kind: "kubernetes", Provider: string(sessions.Kubernetes), Name: src}
	if err := f.save(workspace.StageSource); err != nil {
		return err
	}
	f.u.Section("Scope")
	f.u.Row(ui.Item, "One namespace", "this version moves one namespace at a time; a whole cluster comes later")
	ns := f.ask("Namespace to move?", "on "+src)
	if ns == "" {
		return f.stop("No namespace given.")
	}
	f.state.Scope = &workspace.Scope{Kind: "namespace", Items: []string{ns}}
	if err := f.save(workspace.StageScope); err != nil {
		return err
	}
	f.u.Section("Destination")
	to := f.chooseContext("Move to which cluster?", dests)
	if to == "" {
		return f.stop("No destination chosen.")
	}
	args := []string{"--from", src, "--to", to, "-n", ns}
	if f.kubeconfig != "" {
		args = append(args, "--kubeconfig", f.kubeconfig)
	}
	f.state.Destination = &workspace.Destination{Kind: "namespace", Context: to, Namespace: ns}
	f.state.Next = "Plan and copy: komolos-agent --migrate k8s " + strings.Join(args, " ") + " (writes nothing until you type yes)"
	if err := f.save(workspace.StageDestination); err != nil {
		return err
	}
	err := f.migrate(f.ctx, args, f.in)
	if errors.Is(err, errNotApplied) {
		f.state.Next = "Not applied. To apply later: komolos-agent --migrate k8s " + strings.Join(args, " ")
		if err := f.save(workspace.StagePlan); err != nil {
			return err
		}
		f.u.Text("Nothing was written. To apply this later: komolos-agent --migrate k8s " + strings.Join(args, " "))
		f.u.Blank()
		return nil
	}
	if err == nil {
		f.state.Next = "Copied. Cut over when the destination is ready."
		if err := f.save(workspace.StagePlan); err != nil {
			return err
		}
	}
	return err
}

// servers: the engineer names Linux servers, picks how much of them moves,
// the read-only SSH inventory runs, then they name the destination and get
// the plan.
func (f *flow) servers() error {
	f.u.Section("Servers")
	answer := f.ask("Which servers?", "a file with one [user@]host[:port] per line, or hosts separated by spaces")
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
	f.state.Source = workspace.Source{Kind: "servers", Hosts: hosts}
	if err := f.save(workspace.StageSource); err != nil {
		return err
	}

	f.u.Section("Scope")
	f.u.Choice("1", ui.Item, "Everything", 22, plural(len(hosts), "and what runs on them", "server", "servers"))
	f.u.Choice("2", ui.Item, "One server", 22, "one host and what runs on it")
	f.u.Choice("3", ui.Item, "One database", 22, "a database on one of these servers")
	var collectArgs []string
	switch f.pick("Move what?", "1, 2 or 3", 3) {
	case 1:
		f.state.Scope = &workspace.Scope{Kind: "estate", Items: hosts}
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
		f.state.Scope = &workspace.Scope{Kind: "host", Items: []string{h}}
		collectArgs = []string{"--host", h}
	case 3:
		h := f.oneHost(hosts, "On which server?")
		if h == "" {
			return f.stop("No server chosen.")
		}
		return f.database(hostOnly(h))
	default:
		return f.stop("Nothing chosen.")
	}
	f.u.Text("To see the exact commands first, without running them: komolos-agent --reads ssh " + strings.Join(collectArgs, " "))
	f.state.Source.Inventory = "inventory-ssh.json"
	if err := f.save(workspace.StageScope); err != nil {
		return err
	}
	if err := f.collect(f.ctx, append(collectArgs, "-o", filepath.Join(f.dir, "inventory-ssh.json"))); err != nil {
		return err
	}

	f.u.Section("Destination")
	f.u.Choice("1", ui.Item, "Servers (VMs)", 22, "onshore machines you name")
	f.u.Choice("2", ui.Item, "A Kubernetes namespace", 22, "on a cluster in your kubeconfig")
	switch f.pick("Move to?", "1 or 2", 2) {
	case 1:
		h := f.ask("Which machines?", "hosts separated by spaces")
		if h == "" {
			return f.stop("No destination given.")
		}
		f.state.Destination = &workspace.Destination{Kind: "vm", Host: h}
	case 2:
		ctxName, ns := f.namespace()
		if ns == "" {
			return f.stop("No destination given.")
		}
		f.state.Destination = &workspace.Destination{Kind: "namespace", Context: ctxName, Namespace: ns}
	default:
		return f.stop("No destination chosen.")
	}
	if err := f.save(workspace.StageDestination); err != nil {
		return err
	}
	f.state.Plan = []dbcheck.Step{
		{Where: "you", Text: "Read the inventory in inventory-ssh.json: services, ports, data directories and databases on each server."},
		{Where: "destination", Text: "Install a node agent on each destination machine. It pulls files and data straight from the source servers; nothing passes through this machine."},
		{Where: "destination", Text: "Build the move: set up each service on the destination, copy its data, and keep databases in sync with their own replication."},
		{Where: "you", Text: "Cut over when you type yes; the source servers stay as they are as the fallback."},
	}
	f.state.Next = "Build the move and the node agents are not in this build yet. Nothing was changed on any server."
	if err := f.save(workspace.StagePlan); err != nil {
		return err
	}
	f.printPlan(f.state.Plan)
	f.u.Text(f.state.Next)
	f.u.Text("The plan is saved in " + workspace.Path(f.dir) + ".")
	f.u.Blank()
	return nil
}

// oneHost picks one of hosts, by number or name; with one host, that one.
func (f *flow) oneHost(hosts []string, q string) string {
	if len(hosts) == 1 {
		return hosts[0]
	}
	for i, h := range hosts {
		f.u.Choice(strconv.Itoa(i+1), ui.Item, h, 0, "")
	}
	answer := f.ask(q, "number or host")
	if n, err := strconv.Atoi(answer); err == nil && n >= 1 && n <= len(hosts) {
		return hosts[n-1]
	}
	for _, h := range hosts {
		if h == answer {
			return h
		}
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

// readDB parses an address, asks the server what it is without signing in,
// then reads its catalog read-only. It prints one row for it.
func (f *flow) readDB(label, answer string) (dbcheck.Side, bool) {
	t, err := dbcheck.Parse(answer)
	if err != nil {
		f.u.Note(ui.Fail, err.Error())
		return dbcheck.Side{}, false
	}
	live := f.u.StartFlow(label, "asking "+t.String()+" what it is")
	p := dbcheck.Identify(f.ctx, f.dial, &t)
	if !p.Reachable {
		live.Done(ui.Fail, t.String()+": "+p.Error)
		return dbcheck.Side{Target: t, Probe: p}, false
	}
	live.Set("reading the catalog of " + t.String() + ", read-only")
	side := dbcheck.Side{Target: t, Probe: p, Catalog: dbcheck.ReadCatalog(f.ctx, f.db, t)}
	mark := ui.OK
	if !side.Catalog.Read {
		mark = ui.Warn
	}
	live.Done(mark, strings.TrimSpace(t.Engine.Name()+" "+side.Version())+"  ·  "+t.String())
	if side.Catalog.Error != "" {
		f.u.Line("", side.Catalog.Error)
	}
	if n := len(side.Catalog.Databases); n > 0 {
		f.u.Line("", plural(n, "", "database", "databases")+": "+strings.Join(side.Catalog.Databases, ", "))
	}
	return side, true
}

// database: the engineer points at a database server; komolos finds out
// what it is, then asks how much moves and where to. It reads, checks and
// plans, and changes nothing on either side.
func (f *flow) database(prefill string) error {
	f.u.Section("A database")
	hint := "host[:port] or a connection string; a password in it is used for this run only, never saved"
	if prefill != "" {
		hint = "Enter for " + prefill + ", or [user@]host[:port][/database] or a connection string"
	}
	answer := f.ask("Where is the database?", hint)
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
	hosts := f.state.Source.Hosts
	f.state.Source = workspace.Source{Kind: "database", Hosts: hosts, Database: src.Target.String(),
		Engine: string(src.Target.Engine), Version: src.Version()}
	if err := f.save(workspace.StageSource); err != nil {
		return err
	}

	f.u.Section("Scope")
	dbs := src.Catalog.Databases
	if name := src.Target.Database; name != "" {
		f.u.Choice("1", ui.Item, "Just "+name, 22, "one database")
	} else {
		f.u.Choice("1", ui.Item, "One database", 22, "pick it next")
	}
	whole := "every database on the server"
	if len(dbs) > 0 {
		whole = plural(len(dbs), "", "database", "databases")
	}
	f.u.Choice("2", ui.Item, "The whole server", 22, whole)
	switch f.pick("Move what?", "1 or 2", 2) {
	case 1:
		if src.Target.Database == "" {
			name := f.oneDatabase(dbs)
			if name == "" {
				return f.stop("No database chosen.")
			}
			src.Target.Database = name
			live := f.u.StartFlow("Source", "reading "+name+", read-only")
			src.Catalog = dbcheck.ReadCatalog(f.ctx, f.db, src.Target)
			mark := ui.OK
			if !src.Catalog.Read {
				mark = ui.Warn
			}
			live.Done(mark, src.Target.String())
			if src.Catalog.Error != "" {
				f.u.Line("", src.Catalog.Error)
			}
			f.state.Source.Database = src.Target.String()
		}
		f.state.Scope = &workspace.Scope{Kind: "database", Items: []string{src.Target.Database}}
	case 2:
		f.state.Scope = &workspace.Scope{Kind: "server", Items: dbs}
	default:
		return f.stop("Nothing chosen.")
	}
	if err := f.save(workspace.StageScope); err != nil {
		return err
	}
	wholeServer := f.state.Scope.Kind == "server"

	f.u.Section("Destination")
	f.u.Choice("1", ui.Item, "Another database", 22, "a server you point at; it copies straight from the source")
	f.u.Choice("2", ui.Item, "A Kubernetes namespace", 22, "a new database on a cluster in your kubeconfig")
	f.u.Choice("3", ui.Item, "A server (VM)", 22, "a new database on a machine you name")
	engine := strings.TrimSpace(src.Target.Engine.Name() + " " + src.Version())
	var checks []dbcheck.Check
	var plan []dbcheck.Step
	next := dbcheck.NotBuilt(src.Target.Engine)
	switch f.pick("Move to?", "1, 2 or 3", 3) {
	case 1:
		a := f.ask("Where is the destination database?", "host[:port] or a connection string")
		if a == "" {
			return f.stop("No destination given.")
		}
		dst, ok := f.readDB("Destination", a)
		if !ok {
			return f.stop("Nothing was changed.")
		}
		f.state.Destination = &workspace.Destination{Kind: "database", Database: dst.Target.String(),
			Engine: string(dst.Target.Engine), Version: dst.Version()}
		checks = append(dbcheck.SourceChecks(src), dbcheck.DestinationChecks(src, dst)...)
		plan = dbcheck.DatabasePlan(src, dst, wholeServer)
	case 2:
		ctxName, ns := f.namespace()
		if ns == "" {
			return f.stop("No destination given.")
		}
		f.state.Destination = &workspace.Destination{Kind: "namespace", Context: ctxName, Namespace: ns, Engine: string(src.Target.Engine)}
		label := "a new " + engine + " in namespace " + ns + " on " + ctxName
		checks = append(dbcheck.SourceChecks(src), dbcheck.PathCheck(src))
		plan = append([]dbcheck.Step{{Where: "destination", Text: "Start " + label + " for the move."}}, dbcheck.DatabasePlanTo(src, label, wholeServer)...)
		next = "Starting the destination database is not in this build yet. " + next
	case 3:
		h := f.ask("Which machine?", "[user@]host")
		if h == "" {
			return f.stop("No destination given.")
		}
		f.state.Destination = &workspace.Destination{Kind: "vm", Host: h, Engine: string(src.Target.Engine)}
		label := "a new " + engine + " on " + h
		checks = append(dbcheck.SourceChecks(src), dbcheck.PathCheck(src))
		plan = append([]dbcheck.Step{{Where: "destination", Text: "Install and start " + label + " for the move."}}, dbcheck.DatabasePlanTo(src, label, wholeServer)...)
		next = "Installing the destination database is not in this build yet. " + next
	default:
		return f.stop("No destination chosen.")
	}
	if err := f.save(workspace.StageDestination); err != nil {
		return err
	}

	f.u.Section("Checks")
	f.printChecks(checks)
	f.state.Checks = checks
	if err := f.save(workspace.StageChecks); err != nil {
		return err
	}
	f.u.Section("Plan")
	f.printPlan(plan)
	f.state.Plan, f.state.Next = plan, next
	if err := f.save(workspace.StagePlan); err != nil {
		return err
	}
	f.u.Blank()
	f.u.Text(next)
	f.u.Text("Nothing was changed on either database. The checks and the plan are saved in " + workspace.Path(f.dir) + ".")
	f.u.Blank()
	return nil
}

func (f *flow) oneDatabase(dbs []string) string {
	for i, d := range dbs {
		f.u.Choice(strconv.Itoa(i+1), ui.Item, d, 0, "")
	}
	hint := "name"
	if len(dbs) > 0 {
		hint = "number or name"
	}
	answer := f.ask("Which database?", hint)
	if n, err := strconv.Atoi(answer); err == nil && n >= 1 && n <= len(dbs) {
		return dbs[n-1]
	}
	return answer
}

func (f *flow) printChecks(cs []dbcheck.Check) {
	for _, c := range cs {
		mark := ui.Item
		switch c.Status {
		case dbcheck.Pass:
			mark = ui.OK
		case dbcheck.Warn:
			mark = ui.Warn
		case dbcheck.Fail:
			mark = ui.Fail
		}
		f.u.Row(mark, c.Name, c.Detail)
		if c.Fix != "" {
			fix := c.Fix
			if c.SourceChange {
				fix = "On the source, by you: " + fix
			}
			f.u.Line("", fix)
		}
	}
	pass, warn, fail, unknown := dbcheck.Counts(cs)
	f.u.Blank()
	f.u.Text(fmt.Sprintf("%d passed, %d to look at, %d blocking, %d checked when the copy starts", pass, warn, fail, unknown))
}

func (f *flow) printPlan(steps []dbcheck.Step) {
	for i, s := range steps {
		where := s.Where
		if where == "you" {
			where = "you decide"
		}
		f.u.Row(ui.Item, strconv.Itoa(i+1)+"  "+where, s.Text)
	}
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
