package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/komolos-io/komolos-agent/internal/sessions"
	"github.com/komolos-io/komolos-agent/internal/ui"
)

// standInAWS answers as an account that lets this login sign in and read
// who it is, and refuses everything else.
type standInAWS struct {
	signedIn bool
	asked    []string
}

func (c *standInAWS) env(home string) sessions.Env {
	return sessions.Env{Home: home, GOOS: "linux", Now: time.Now, Getenv: func(string) string { return "" },
		LookPath: func(name string) (string, error) {
			if name == "aws" {
				return "/usr/bin/aws", nil
			}
			return "", errors.New("not installed")
		},
		Run: func(_ context.Context, cmd sessions.Command) ([]byte, error) {
			if cmd.Name != "aws" {
				return nil, errors.New("not installed")
			}
			c.asked = append(c.asked, strings.Join(cmd.Args, " "))
			switch {
			case cmd.Args[0] == "--version":
				return []byte("aws-cli/2.38.5 Python/3.13.11 Windows/11 exe/AMD64\n"), nil
			case !c.signedIn:
				return nil, errors.New(`Unable to locate credentials. You can configure credentials by running "aws configure".`)
			case cmd.Args[0] == "sts":
				return []byte(`{"Account":"123456789012","Arn":"arn:aws:iam::123456789012:user/ada"}`), nil
			}
			return nil, errors.New("An error occurred (UnauthorizedOperation) when calling the DescribeX operation: You are not authorized to perform this operation.")
		}}
}

func (c *standInAWS) count(prefix string) int {
	n := 0
	for _, a := range c.asked {
		if strings.HasPrefix(a, prefix) {
			n++
		}
	}
	return n
}

func lagosRun(t *testing.T, l *lagosFlow, aws *standInAWS, answers string) string {
	t.Helper()
	var out bytes.Buffer
	lt := newLineTerm(ui.Plain(&out), bufio.NewReader(strings.NewReader(answers)))
	l.ctx, l.t, l.closed, l.env, l.ask = context.Background(), lt, lt.Closed, aws.env(t.TempDir()), true
	if l.dir == "" {
		l.dir = t.TempDir()
	}
	if _, err := l.run(); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

// Not signed in: signing in is offered first, runs AWS's own command, and
// the check runs again by itself.
func TestLagosSignsIn(t *testing.T) {
	aws := &standInAWS{}
	var ran [][]string
	l := &lagosFlow{runSignIn: func(_ context.Context, argv []string) error {
		ran = append(ran, argv)
		aws.signedIn = true
		return nil
	}}
	out := lagosRun(t, l, aws, "1\n3\n")
	if len(ran) != 1 || strings.Join(ran[0], " ") != "aws login" {
		t.Errorf("ran %v", ran)
	}
	if n := aws.count("sts get-caller-identity"); n != 2 {
		t.Errorf("asked who it is %d times, not 2", n)
	}
	if !strings.Contains(out, "1  ·  Sign in to AWS") || !strings.Contains(out, "does not see what you type") {
		t.Error(out)
	}
	// Before the sign-in, the checks left for after it are one line, and
	// the result names what failed.
	first := out[:strings.Index(out, "What next?")]
	if strings.Count(first, "once that is done") != 1 || !strings.Contains(first, "Not checked yet") ||
		!strings.Contains(first, "1 thing to do: Signed in. Then check again") {
		t.Error(out)
	}
	// Signed in now, with an account number: the roles can be written.
	if !strings.Contains(out, "Write the commands and roles") || strings.Count(out, "Sign in to AWS") != 1 {
		t.Error(out)
	}
}

// A sign-in that does not finish brings the same choices back.
func TestLagosSignInNotFinished(t *testing.T) {
	aws := &standInAWS{}
	l := &lagosFlow{runSignIn: func(context.Context, []string) error { return errors.New("exit status 255") }}
	out := lagosRun(t, l, aws, "1\n3\n")
	if !strings.Contains(out, "The sign-in did not finish: exit status 255") || strings.Count(out, "Sign in to AWS") != 2 {
		t.Error(out)
	}
	if n := aws.count("sts get-caller-identity"); n != 1 {
		t.Errorf("checked %d times", n)
	}
}

// An older aws has no aws login: aws configure is offered instead, and a
// login that has its own way to sign in keeps it.
func TestLagosSignInCommand(t *testing.T) {
	for _, c := range []struct {
		has     bool
		profile string
		signIn  []string
		want    string
	}{
		{false, "", nil, "aws configure"},
		{true, "work", nil, "aws login --profile work"},
		{true, "corp", []string{"aws", "sso", "login", "--profile", "corp"}, "aws sso login --profile corp"},
	} {
		var ran string
		l := &lagosFlow{profile: c.profile, signIn: c.signIn, hasLogin: func() bool { return c.has },
			runSignIn: func(_ context.Context, argv []string) error { ran = strings.Join(argv, " "); return errors.New("no") }}
		lagosRun(t, l, &standInAWS{}, "1\n3\n")
		if ran != c.want {
			t.Errorf("%+v: ran %q", c, ran)
		}
	}
	for v, want := range map[string]bool{"aws-cli/2.38.5 Python/3.13": true, "aws-cli/2.32.0 x": true, "aws-cli/2.31.9 x": false, "aws-cli/1.44.0": false, "": false} {
		if cliHasLogin(v) != want {
			t.Errorf("%q: %v", v, !want)
		}
	}
}

// Inside init, what the check needs is asked once, and Check again asks
// nothing. The disk comes from the database's size.
func TestLagosAsksOnce(t *testing.T) {
	aws := &standInAWS{signedIn: true}
	dir := t.TempDir()
	l := &lagosFlow{dir: dir, guided: true, src: lagosSource{Host: "10.0.3.7", Port: 5433, Size: 18_000_000_000}}
	// Yes, eu-west-1, 4 CPUs; then Check again, Write, Stop.
	out := lagosRun(t, l, aws, "1\neu-west-1\n4\n1\n2\n2\n")
	for _, q := range []string{"Is the source in AWS too?", "Which AWS region is it in?", "How many CPUs will it need?"} {
		if n := strings.Count(out, q); n != 1 {
			t.Errorf("%q asked %d times\n%s", q, n, out)
		}
	}
	if strings.Contains(out, "How much disk") || !strings.Contains(out, "34 GiB: twice the 16.8 GiB") {
		t.Error(out)
	}
	if s := l.need.Source; s == nil || s.IP != "10.0.3.7" || s.Port != 5433 || s.Region != "eu-west-1" || l.need.CPUs != 4 || l.need.DiskGB != 34 {
		t.Errorf("needs %+v, source %+v", l.need, l.need.Source)
	}
	if n := aws.count("sts get-caller-identity"); n != 2 {
		t.Errorf("checked %d times", n)
	}
	if files, _ := filepath.Glob(filepath.Join(dir, "komolos-aws-roles", "*")); len(files) < 2 {
		t.Errorf("roles written: %v", files)
	}
	if !strings.Contains(out, "Nothing was sent to AWS.") {
		t.Error(out)
	}
	for _, a := range aws.asked {
		if f := strings.Fields(a); f[0] != "--version" && !strings.HasPrefix(f[1], "get-") && !strings.HasPrefix(f[1], "describe-") && !strings.HasPrefix(f[1], "list-") && f[1] != "simulate-principal-policy" {
			t.Errorf("not a reading command: aws %s", a)
		}
	}
}

// A public source is not asked about; a wrong region is asked again, and
// Enter skips.
func TestLagosSourceQuestions(t *testing.T) {
	l := &lagosFlow{guided: true, src: lagosSource{Host: "203.0.113.9"}}
	if out := lagosRun(t, l, &standInAWS{signedIn: true}, "\n\n3\n"); strings.Contains(out, "in AWS too") {
		t.Error(out)
	}
	l = &lagosFlow{guided: true, src: lagosSource{Host: "172.16.4.2"}}
	out := lagosRun(t, l, &standInAWS{signedIn: true}, "1\nlagos\n\n\n\n3\n")
	if !strings.Contains(out, "lagos is not a region's name") || l.need.Source != nil {
		t.Errorf("source %+v\n%s", l.need.Source, out)
	}
}

func TestPrivateIPv4(t *testing.T) {
	for host, want := range map[string]bool{"10.1.2.3": true, "192.168.0.9": true, "8.8.8.8": false, "::1": false, "127.0.0.1": false} {
		if _, ok := privateIPv4(context.Background(), host); ok != want {
			t.Errorf("%s: %v", host, ok)
		}
	}
}
