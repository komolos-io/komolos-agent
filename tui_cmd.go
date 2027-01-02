package main

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"

	xterm "github.com/charmbracelet/x/term"

	"github.com/komolos-io/komolos-agent/internal/estate"
	"github.com/komolos-io/komolos-agent/internal/sessions"
	"github.com/komolos-io/komolos-agent/internal/tui"
	"github.com/komolos-io/komolos-agent/internal/ui"
	"github.com/komolos-io/komolos-agent/internal/workspace"
)

// exitNotApplied is the exit code of --migrate k8s when the engineer did not
// type yes, so the full-screen interface can tell "not applied" from a
// failure after handing it the terminal.
const exitNotApplied = 4

type tuiConfig struct {
	dir, kubeconfig string
	env             sessions.Env
	check           bool
	parallel        int
	timeout         time.Duration
}

// fullScreen reports whether the terminal suits the full-screen interface:
// colour allowed, not a dumb terminal, and at least 72 by 20.
func fullScreen() bool {
	if os.Getenv("NO_COLOR") != "" || os.Getenv("TERM") == "dumb" || os.Getenv("KOMOLOS_PLAIN") != "" {
		return false
	}
	w, h, err := xterm.GetSize(os.Stdout.Fd())
	return err != nil || (w >= 72 && h >= 20)
}

// runTUI is init in the full-screen interface. Each source picked runs the
// same guided flow as line mode, as a job of its own; jobs run at once and
// each saves its own part of komolos.yaml.
func runTUI(ctx context.Context, c tuiConfig) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	est := estate.SystemEnv(c.env)
	return tui.Run(ctx, tui.Options{
		Estate:      &est,
		Version:     version,
		Dir:         c.dir,
		Consent:     consentScreen(),
		NoAnimation: os.Getenv("KOMOLOS_REDUCE_MOTION") != "",
		Discover: func(ctx context.Context) *sessions.Report {
			r := sessions.Detect(ctx, c.env)
			if c.check {
				sessions.Check(ctx, c.env, r, c.parallel, c.timeout)
			}
			return r
		},
		Check: func(ctx context.Context, r *sessions.Report) { sessions.Check(ctx, c.env, r, c.parallel, c.timeout) },
		Load:  workspace.Load,
		Run: func(ctx context.Context, j *tui.Job, ch *sessions.Choice) error {
			return jobFlow(ctx, j, ch, realStages, exe, c)
		},
	})
}

// jobFlow runs the guided flow for one source inside job j. The server
// inventory runs as a child process with its output in the job's view; the
// Kubernetes copy gets the whole terminal, because it asks for yes.
func jobFlow(ctx context.Context, j *tui.Job, ch *sessions.Choice, st stages, exe string, c tuiConfig) error {
	st.collect = func(ctx context.Context, args []string) error { return streamCollect(ctx, j, exe, args) }
	st.migrate = func(ctx context.Context, args []string, _ io.Reader) error { return handOverMigrate(ctx, j, exe, args) }
	f := &flow{stages: st, ctx: ctx, t: j, dir: c.dir, kubeconfig: c.kubeconfig,
		report: ch.Report, part: workspace.NewPart(time.Now())}
	return f.next(ch)
}

func streamCollect(ctx context.Context, j *tui.Job, exe string, args []string) error {
	cmd := exec.CommandContext(ctx, exe, append([]string{"--collect", "ssh"}, args...)...)
	cmd.Env = append(os.Environ(), "NO_COLOR=1", "KOMOLOS_NO_BANNER=1")
	pr, pw := io.Pipe()
	cmd.Stdout, cmd.Stderr = pw, pw
	cmd.WaitDelay = 3 * time.Second // ssh may hold the pipe after a stop
	live := j.Start("Collecting", "starting ssh, read-only")
	if err := cmd.Start(); err != nil {
		live.Done(ui.Fail, err.Error())
		return err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait(); pw.Close() }()
	sc := bufio.NewScanner(pr)
	for sc.Scan() {
		if t := strings.TrimSpace(sc.Text()); t != "" {
			live.Set(t)
			j.Line("", t)
		}
	}
	if err := <-done; err != nil {
		live.Done(ui.Fail, "the inventory did not finish: "+err.Error())
		return errReported{err}
	}
	live.Done(ui.OK, "inventory written")
	return nil
}

func handOverMigrate(ctx context.Context, j *tui.Job, exe string, args []string) error {
	j.Text("The copy step shows exactly what moves and writes nothing until you type yes. It takes the whole terminal while it runs; your other jobs keep going.")
	k, _ := j.Pick("Open the Kubernetes copy now?", "", []ui.Option{
		{Label: "Open it", Detail: "plan, then your yes", Mark: ui.Item},
		{Label: "Not now", Detail: "save the command for later", Mark: ui.Item}})
	if k != 1 {
		return errReported{errNotApplied}
	}
	if !confirmMove(j, "this app") {
		return errReported{errNotApplied}
	}
	err := j.Exec(exec.CommandContext(ctx, exe, append([]string{"--migrate", "k8s"}, args...)...))
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == exitNotApplied {
		return errReported{errNotApplied}
	}
	if err != nil {
		return errReported{err}
	}
	return nil
}
