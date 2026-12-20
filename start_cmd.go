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
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/komolos-io/komolos-agent/internal/sessions"
	"github.com/komolos-io/komolos-agent/internal/ui"
)

// startFlags are the options of the default run, the guided flow. A command
// line that starts with one of them (or is empty) runs the flow.
var startFlags = map[string]bool{
	"check": true, "json": true, "no-input": true, "kubeconfig": true, "parallel": true, "timeout": true,
}

// stages are the steps the guided flow hands over to after Choose source.
// Tests replace them with fakes.
type stages struct {
	migrate func(ctx context.Context, args []string, in io.Reader) error
	collect func(ctx context.Context, args []string) error
	exists  func(path string) bool
}

var realStages = stages{
	migrate: func(ctx context.Context, args []string, in io.Reader) error { return runMigrate(ctx, args, false, in) },
	collect: runSSH,
	exists: func(p string) bool {
		st, err := os.Stat(p)
		return err == nil && !st.IsDir()
	},
}

// runStart is what plain "komolos-agent" does: Choose source is always the
// first stage, and the source picked there feeds the stage after it.
// With --json it prints the same sources for scripts and asks nothing.
func runStart(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("komolos-agent", flag.ContinueOnError)
	check := fs.Bool("check", false, "confirm each session with a read-only call through its provider's CLI (contacts the providers)")
	asJSON := fs.Bool("json", false, "print the sources as JSON and exit; asks nothing")
	noInput := fs.Bool("no-input", false, "print the Choose source screen and exit without asking")
	kubeconfig := fs.String("kubeconfig", "", "kubeconfig file (default: kubectl's own: $KUBECONFIG or ~/.kube/config)")
	parallel := fs.Int("parallel", 4, "sessions to check at once")
	timeout := fs.Duration("timeout", 20*time.Second, "time allowed for each check")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q", fs.Arg(0))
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
	sc := &sessions.Screen{
		UI: u, In: in, Env: env, Version: version,
		Interactive: !*noInput && ui.Interactive(os.Stdin) && ui.Interactive(os.Stdout),
		CheckFirst:  *check, Parallel: *parallel, Timeout: *timeout,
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
	return realStages.next(ctx, u, in, c, *kubeconfig)
}

// next runs the stage that follows Choose source for the source picked.
func (st stages) next(ctx context.Context, u *ui.UI, in *bufio.Reader, c *sessions.Choice, kubeconfig string) error {
	switch {
	case c.Kind == "ssh":
		return st.servers(ctx, u, in)
	case c.Session.Provider == sessions.Kubernetes:
		return st.cluster(ctx, u, in, c, kubeconfig)
	default:
		u.Blank()
		u.Text("Build the move, the stage after this one, is not in this build yet for " +
			sessions.Info(c.Session.Provider).Name + ". Nothing was saved or sent.")
		u.Blank()
		return nil
	}
}

// servers asks which Linux servers to inventory and runs the read-only
// SSH collection on them.
func (st stages) servers(ctx context.Context, u *ui.UI, in *bufio.Reader) error {
	u.Blank()
	u.Ask("Which servers?", "a file with one [user@]host[:port] per line, or hosts separated by spaces")
	answer := readLine(in)
	if answer == "" {
		u.Text("No servers given. Nothing was run.")
		u.Blank()
		return nil
	}
	var args []string
	if fields := strings.Fields(answer); len(fields) == 1 && st.exists(fields[0]) {
		args = []string{"--targets", fields[0]}
	} else {
		for _, h := range fields {
			args = append(args, "--host", h)
		}
	}
	u.Text("To see the exact commands first, without running them: komolos-agent --reads ssh " + strings.Join(args, " "))
	return st.collect(ctx, args)
}

// cluster asks for the destination and the namespace, then hands over to the
// migration, which shows its plan and writes nothing until the engineer types
// yes.
func (st stages) cluster(ctx context.Context, u *ui.UI, in *bufio.Reader, c *sessions.Choice, kubeconfig string) error {
	src := c.Session.Name
	var dests []sessions.Session
	if c.Report != nil {
		for _, s := range c.Report.Sessions {
			if s.Provider == sessions.Kubernetes && s.Name != src {
				dests = append(dests, s)
			}
		}
	}
	if len(dests) == 0 {
		u.Blank()
		u.Note(ui.Warn, src+" is the only Kubernetes context here. Add the destination cluster to your kubeconfig, then run komolos-agent again.")
		u.Blank()
		return nil
	}
	u.Section("Destination")
	width := 0
	for _, s := range dests {
		width = max(width, utf8.RuneCountInString(s.Name))
	}
	for i, s := range dests {
		mark := ui.Item
		if !s.Status.Usable() {
			mark = ui.Warn
		}
		u.Choice(strconv.Itoa(i+1), mark, s.Name, min(width, 40), s.Detail)
	}
	u.Blank()
	u.Ask("Move to which cluster?", "number or context name")
	answer := readLine(in)
	var to string
	if n, err := strconv.Atoi(answer); err == nil && n >= 1 && n <= len(dests) {
		to = dests[n-1].Name
	} else {
		for _, s := range dests {
			if s.Name == answer {
				to = s.Name
			}
		}
	}
	if to == "" {
		u.Text("No destination chosen. Nothing was run.")
		u.Blank()
		return nil
	}
	u.Ask("Namespace to move?", "on "+src)
	ns := readLine(in)
	if ns == "" {
		u.Text("No namespace given. Nothing was run.")
		u.Blank()
		return nil
	}
	args := []string{"--from", src, "--to", to, "-n", ns}
	if kubeconfig != "" {
		args = append(args, "--kubeconfig", kubeconfig)
	}
	err := st.migrate(ctx, args, in)
	if errors.Is(err, errNotApplied) {
		u.Text("Nothing was written. To apply this later: komolos-agent --migrate k8s " + strings.Join(args, " "))
		u.Blank()
		return nil
	}
	return err
}

func readLine(in *bufio.Reader) string {
	line, _ := in.ReadString('\n')
	return strings.TrimSpace(line)
}
