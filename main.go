// komolos-agent is the customer-side komolos binary. "komolos-agent init"
// (or plain "komolos-agent") opens a move's workspace, komolos.yaml, and
// starts the guided flow: Choose source lists the cloud and Kubernetes logins
// already on this machine, plus servers and databases you point at; then
// scope, destination, read-only checks and the plan, saved after each stage.
// The mode flags run one stage directly, for scripts: --collect ssh
// inventories Linux servers into one JSON file, read-only; --migrate k8s
// moves a Kubernetes namespace to another cluster, reading the source and
// writing only to the destination you name, after you type yes.
//
// It contacts only the servers, databases and clusters you name (and, with
// --check, each provider's own CLI) and sends nothing to komolos.
//
//	komolos-agent init                                 # start here: choose a source, then go on
//	komolos-agent init ./shop-move                     # the same, with the workspace in ./shop-move
//	komolos-agent --json                               # the sources as JSON, for scripts
//	komolos-agent --scan --json                        # every database found, where and how, as JSON
//	komolos-agent --reads ssh --targets hosts.txt      # show the exact commands, run nothing
//	komolos-agent --collect ssh --targets hosts.txt    # Linux servers over SSH
//	komolos-agent --print-wrapper > komolos-discover   # script for target servers
//	komolos-agent --ready aws-lagos                    # is this AWS account set up for Lagos
//	komolos-agent --precheck postgres                  # what a move would trip on or leave behind
//	komolos-agent --connect postgres                   # set up and test the source database's connection
//	komolos-agent --plan k8s --from eks-prod --to lagos -n shop
//	komolos-agent --migrate k8s --from eks-prod --to lagos -n shop
package main

import (
	"context"
	_ "embed"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/komolos-io/komolos-agent/internal/inventory"
	sshhost "github.com/komolos-io/komolos-agent/internal/providers/ssh"
	"github.com/komolos-io/komolos-agent/internal/ui"
)

// version is set at release time: -ldflags "-X main.version=v0.1.0".
var version = "dev"

// The wrapper sits at the repository root and is embedded, so the binary
// prints exactly what was reviewed.
//
//go:embed komolos-discover.sh
var wrapper []byte

const usage = `komolos-agent moves your databases and apps to infrastructure you choose.

  komolos-agent                      start here: pick what to move, then where to
  komolos-agent init DIR             the same, keeping the move's files in DIR

Before a move. These only read:
  komolos-agent --scan [--json]      every database your logins reach: where, how found, its numbers
  komolos-agent --precheck postgres [ADDRESS] [--to ADDRESS]
                                     what would stop it, and what it leaves behind
  komolos-agent --connect postgres [ADDRESS]
                                     test the connection from the destination
  komolos-agent --ready aws-lagos    can your AWS account run servers in Lagos
  komolos-agent --plan k8s --from CTX --to CTX -n NAMESPACE
                                     what a move between clusters would copy
  komolos-agent --collect ssh --host [USER@]HOST
                                     what runs on a server (--reads: the commands)

Move an app between Kubernetes clusters:
  komolos-agent --migrate k8s --from CTX --to CTX -n NAMESPACE

For scripts: --json, --plain, --print-wrapper, --version.
Add -h after any of these for its options. Nothing is sent to Komolos.
The terms of use and the privacy notice: --terms, --privacy.
`

// splitMode reads the mode flag, which must be the first argument, so that a
// mode's own options (--region, --host, ...) can follow it unchanged. It
// accepts "--collect ssh" and "--collect=ssh". "init", no arguments, or
// options of init only, give mode "init".
func splitMode(args []string) (mode, target string, rest []string, err error) {
	if len(args) == 0 {
		return "init", "", nil, nil
	}
	if args[0] == "init" {
		return "init", "", args[1:], nil
	}
	if !strings.HasPrefix(args[0], "-") {
		return "", "", nil, fmt.Errorf("unexpected argument %q", args[0])
	}
	mode, target, hasValue := strings.Cut(strings.TrimLeft(args[0], "-"), "=")
	if initFlags[mode] {
		return "init", "", args, nil
	}
	rest = args[1:]
	switch mode {
	case "collect", "reads", "plan", "migrate":
		if !hasValue && len(rest) > 0 {
			target, rest = rest[0], rest[1:]
		}
		switch {
		case (mode == "collect" || mode == "reads") && target == "ssh":
		case (mode == "plan" || mode == "migrate") && target == "k8s":
		case mode == "plan" || mode == "migrate":
			return "", "", nil, fmt.Errorf("--%s needs a target: k8s", mode)
		default:
			return "", "", nil, fmt.Errorf("--%s needs a target: ssh", mode)
		}
	case "ready":
		if !hasValue && len(rest) > 0 {
			target, rest = rest[0], rest[1:]
		}
		if target != "aws-lagos" {
			return "", "", nil, fmt.Errorf("--%s needs a target: aws-lagos", mode)
		}
	case "connect", "precheck":
		if !hasValue && len(rest) > 0 {
			target, rest = rest[0], rest[1:]
		}
		if target != "postgres" {
			return "", "", nil, fmt.Errorf("--%s needs a target: postgres", mode)
		}
	case "scan":
		if hasValue {
			return "", "", nil, fmt.Errorf("--%s takes no value", mode)
		}
	case "print-wrapper", "version", "v", "help", "h", "terms", "privacy":
		if hasValue {
			return "", "", nil, fmt.Errorf("--%s takes no value", mode)
		}
	default:
		return "", "", nil, fmt.Errorf("unknown mode %q", args[0])
	}
	return mode, target, rest, nil
}

func main() {
	mode, _, rest, err := splitMode(os.Args[1:])
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n\n%s", err, usage)
		os.Exit(2)
	}
	// A closed window or a shutdown stops a move as Ctrl-C does, so it can put
	// the source back.
	signals := []os.Signal{os.Interrupt, syscall.SIGTERM}
	if !signal.Ignored(syscall.SIGHUP) { // nohup asked to go on without a window
		signals = append(signals, syscall.SIGHUP)
	}
	ctx, stop := signal.NotifyContext(context.Background(), signals...)
	defer stop()

	switch mode {
	case "terms":
		fmt.Print(termsText)
	case "privacy":
		fmt.Print(privacyText)
	case "init":
		err = runInit(ctx, rest)
	case "scan":
		err = runScan(ctx, rest)
	case "collect":
		err = runSSH(ctx, rest)
	case "reads":
		err = runReads(rest)
	case "plan":
		err = runMigrate(ctx, rest, true, os.Stdin)
	case "migrate":
		err = runMigrate(ctx, rest, false, os.Stdin)
	case "ready":
		err = runReady(ctx, rest)
	case "precheck":
		err = runPrecheck(ctx, rest)
	case "connect":
		err = runConnect(ctx, rest)
	case "print-wrapper":
		_, err = os.Stdout.Write(wrapper)
	case "version", "v":
		fmt.Println("komolos-agent", version, "schema", inventory.SchemaVersion, "wrapper", sshhost.WrapperVersion)
	case "help", "h":
		fmt.Print(usage)
	}
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			os.Exit(0)
		}
		var shown errReported
		if !errors.As(err, &shown) && !errors.Is(err, errIssues) {
			fmt.Fprintln(os.Stderr, "error:", err)
		}
		if errors.Is(err, errIssues) {
			os.Exit(3)
		}
		if errors.Is(err, errNotApplied) {
			os.Exit(exitNotApplied)
		}
		os.Exit(1)
	}
}

func newInventory(provider string) *inventory.Inventory {
	return &inventory.Inventory{
		SchemaVersion: inventory.SchemaVersion, CollectorVersion: version,
		Provider: provider, CollectedAt: time.Now().UTC(), Gaps: []inventory.Gap{},
	}
}

func finish(inv *inventory.Inventory, path string) error {
	if err := inventory.WriteFile(path, inv); err != nil {
		return err
	}
	u := ui.New(os.Stderr)
	u.Section("Inventory")
	for _, h := range inv.Hosts {
		desc := h.OS.PrettyName
		if desc == "" {
			desc = "unreachable"
		}
		u.Row(ui.Item, h.Address, fmt.Sprintf("%s  ·  %d services  ·  %d listening ports", desc, len(h.Services), len(h.Listeners)))
	}
	printDatabases(u, inv)
	if len(inv.Gaps) > 0 {
		u.Blank()
		const show = 6
		for i, g := range inv.Gaps {
			if i == show {
				u.Text(fmt.Sprintf("   … %d more gaps listed in the file", len(inv.Gaps)-show))
				break
			}
			u.Row(ui.Warn, strings.TrimPrefix(g.Scope, "host:"), humanGap(g.Area, g.Code))
		}
	}
	u.Section("Saved")
	u.Row(ui.OK, "File", path)
	u.Text("Nothing was sent. The file stays on this machine.")
	u.Blank()
	return nil
}

// printDatabases lists the database engines found, one row each, so the
// customer sees what a database migration would cover without opening the file.
func printDatabases(u *ui.UI, inv *inventory.Inventory) {
	var rows [][2]string
	var unconfirmed int
	for _, h := range inv.Hosts {
		for _, d := range h.Databases {
			parts := []string{d.Engine}
			if d.Version != "" {
				parts[0] += " " + d.Version
			}
			where := "on host"
			if d.Runtime == "container" {
				where = "container " + d.Container
			}
			parts = append(parts, d.Status, where)
			if len(d.Ports) > 0 {
				ports := make([]string, len(d.Ports))
				for i, p := range d.Ports {
					ports[i] = fmt.Sprintf(":%d", p)
				}
				parts = append(parts, strings.Join(ports, " "))
			}
			if d.Status == "port_only" {
				unconfirmed++
			}
			rows = append(rows, [2]string{h.Address, strings.Join(parts, "  ·  ")})
		}
	}
	if len(rows) == 0 {
		return
	}
	u.Section("Databases")
	for _, r := range rows {
		u.Row(ui.Item, r[0], r[1])
	}
	if unconfirmed > 0 {
		u.Text("port_only: something listens on a database port, but the owner was not visible to the discovery account.")
	}
}

// hostCounter turns the SSH collector's per-host progress lines into a live
// "n of total hosts" status.
type hostCounter struct {
	live  *ui.Live
	total int
	n     int
}

func (h *hostCounter) Write(b []byte) (int, error) {
	h.n += strings.Count(string(b), "\n")
	h.live.Set(fmt.Sprintf("%d of %d hosts", h.n, h.total))
	return len(b), nil
}

type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }

type sshOptions struct {
	cfg     sshhost.Config
	targets []sshhost.Target
	out     string
}

func parseSSH(name string, args []string) (*sshOptions, error) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	targetsFile := fs.String("targets", "", "file with one [user@]host[:port] per line")
	var hosts multiFlag
	fs.Var(&hosts, "host", "target [user@]host[:port] (repeatable)")
	user := fs.String("user", "komolos-discovery", "login for targets that do not name one")
	identity := fs.String("i", "", "private key or certificate file (default: your ssh config and agent)")
	jump := fs.String("J", "", "jump host, as for ssh -J")
	acceptNew := fs.Bool("accept-new-host-keys", false, "trust host keys not yet in known_hosts (default: refuse unknown hosts)")
	parallel := fs.Int("parallel", 4, "hosts to inventory at once")
	sshBin := fs.String("ssh", "ssh", "OpenSSH client to run")
	out := fs.String("o", "inventory-ssh.json", "output file")
	if err := fs.Parse(args); err != nil {
		return nil, err
	}

	var targets []sshhost.Target
	if *targetsFile != "" {
		f, err := os.Open(*targetsFile)
		if err != nil {
			return nil, err
		}
		targets, err = sshhost.ParseTargets(f)
		f.Close()
		if err != nil {
			return nil, fmt.Errorf("%s: %w", *targetsFile, err)
		}
	}
	for _, h := range hosts {
		t, err := sshhost.ParseTarget(h)
		if err != nil {
			return nil, err
		}
		targets = append(targets, t)
	}
	if len(targets) == 0 {
		return nil, errors.New("no targets: pass --targets FILE or --host HOST")
	}
	return &sshOptions{
		cfg: sshhost.Config{
			SSHBinary: *sshBin, DefaultUser: *user, IdentityFile: *identity, JumpHost: *jump,
			AcceptNewKeys: *acceptNew, Parallel: *parallel,
		},
		targets: targets, out: *out,
	}, nil
}

func runSSH(ctx context.Context, args []string) error {
	o, err := parseSSH("--collect ssh", args)
	if err != nil {
		return err
	}
	if err := sshhost.LookPath(o.cfg.SSHBinary); err != nil {
		return err
	}
	u := ui.New(os.Stderr)
	u.Banner("Server inventory", version)
	u.KV("Hosts", fmt.Sprint(len(o.targets)), "read only, through komolos-discover")
	u.Blank()
	l := u.Start("Collecting", fmt.Sprintf("0 of %d hosts", len(o.targets)))
	found, gaps := sshhost.Collect(ctx, o.cfg, o.targets, &hostCounter{live: l, total: len(o.targets)})
	l.Done(ui.OK, fmt.Sprintf("%d hosts", len(o.targets)))
	inv := newInventory("ssh")
	inv.Hosts = found
	inv.Gaps = append(inv.Gaps, gaps...)
	return finish(inv, o.out)
}

// runReads prints exactly what --collect ssh would run, without touching the
// network or the targets, so a security team can approve the exact behaviour.
func runReads(args []string) error {
	o, err := parseSSH("--reads ssh", args)
	if err != nil {
		return err
	}
	fmt.Println("komolos-agent --collect ssh would run, from this machine:")
	for _, t := range o.targets {
		fmt.Println("  " + strings.Join(o.cfg.Command(t), " "))
	}
	fmt.Println("\nOn each server, sshd runs the forced command /usr/local/bin/komolos-discover with")
	fmt.Println("SSH_ORIGINAL_COMMAND=all. The wrapper accepts only: all " + strings.Join(sshhost.Keywords, " "))
	fmt.Println("and refuses anything else (exit 126). Read it with: komolos-agent --print-wrapper")
	fmt.Println("Output: a local JSON file. Network: the SSH targets (and jump host) above only.")
	return nil
}

// humanGap says in plain words what could not be collected. The file keeps
// the exact codes.
func humanGap(area, code string) string {
	area = strings.ReplaceAll(area, "_", " ")
	switch {
	case strings.HasPrefix(code, "unavailable:"):
		return area + " not available on this host"
	case strings.HasPrefix(code, "exit_"):
		return area + " could not be read"
	case code == "missing" || code == "truncated":
		return area + " incomplete"
	case code == "auth_failed":
		return "SSH sign-in refused"
	case code == "host_key_unverified":
		return "host key not trusted (check known_hosts)"
	case code == "timeout" || code == "connect_timeout":
		return "timed out"
	case code == "refused":
		return "komolos-discover refused the request"
	case code == "connection_refused" || code == "unreachable" || code == "dns_failed":
		return "could not connect"
	}
	return area + ": " + strings.ReplaceAll(code, "_", " ")
}
