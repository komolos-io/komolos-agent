package setup

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	sshhost "github.com/komolos-io/komolos-agent/internal/providers/ssh"
)

// psqlArgs are psql's options everywhere: no rc file, never ask for a
// password, stop at the first error, bare tab-separated rows, SQL from
// standard input.
var psqlArgs = []string{"-X", "-q", "-w", "-A", "-t", "-F", "\t", "-v", "ON_ERROR_STOP=1", "-f", "-"}

// Local runs tests from this machine.
type Local struct {
	// Bin finds psql (default exec.LookPath). Tests replace it.
	Bin func(string) (string, error)
}

func (Local) Name() string { return "this machine" }
func (Local) Here() bool   { return true }
func (Local) Null() string {
	if runtime.GOOS == "windows" {
		return "NUL"
	}
	return "/dev/null"
}

func (l Local) find() (string, error) {
	look := l.Bin
	if look == nil {
		look = exec.LookPath
	}
	return look("psql")
}

func (l Local) Facts(ctx context.Context, host, ca string) (Facts, error) {
	var f Facts
	if p, err := l.find(); err == nil {
		if out, err := exec.CommandContext(ctx, p, "--version").Output(); err == nil {
			f.Client = clientVersion(string(out))
		}
	}
	if ca != "" && runtime.GOOS != "windows" {
		f.Hidden = hidden(ca)
	}
	f.Looked = true
	rctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	f.Addresses, _ = net.DefaultResolver.LookupHost(rctx, host)
	if len(f.Addresses) > 0 {
		// Connecting a UDP socket sends nothing; it only picks the route.
		if c, err := net.Dial("udp", net.JoinHostPort(f.Addresses[0], "9")); err == nil {
			if h, _, err := net.SplitHostPort(c.LocalAddr().String()); err == nil {
				f.From = h
			}
			c.Close()
		}
	}
	return f, nil
}

// hidden is the outermost part of path that other users cannot enter or read.
func hidden(path string) string {
	st, err := os.Stat(path)
	if err != nil {
		return "" // the connection itself says so
	}
	out := ""
	if st.Mode().Perm()&0o004 == 0 {
		out = path
	}
	for d := filepath.Dir(path); ; d = filepath.Dir(d) {
		if st, err := os.Stat(d); err == nil && st.Mode().Perm()&0o001 == 0 {
			out = d
		}
		if d == filepath.Dir(d) || d == "." {
			return out
		}
	}
}

func (Local) Open(ctx context.Context, host string, port int) (open, known bool) {
	d := net.Dialer{Timeout: 4 * time.Second}
	c, err := d.DialContext(ctx, "tcp", net.JoinHostPort(host, strconv.Itoa(port)))
	if err != nil {
		return false, true
	}
	c.Close()
	return true, true
}

func (Local) Certificate(ctx context.Context, address, _ string) (Certificate, bool) {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	nc, err := (&net.Dialer{}).DialContext(ctx, "tcp", address)
	if err != nil {
		return Certificate{}, false
	}
	defer nc.Close()
	if d, ok := ctx.Deadline(); ok {
		_ = nc.SetDeadline(d)
	}
	// PostgreSQL's SSLRequest: length 8, code 80877103. "S" means go on.
	if _, err := nc.Write([]byte{0, 0, 0, 8, 0x04, 0xd2, 0x16, 0x2f}); err != nil {
		return Certificate{}, false
	}
	b := make([]byte, 1)
	if _, err := io.ReadFull(nc, b); err != nil || b[0] != 'S' {
		return Certificate{}, false
	}
	// Only the certificate is read here, to say what is wrong with it; no
	// login or data goes over this connection.
	tc := tls.Client(nc, &tls.Config{InsecureSkipVerify: true}) //nolint:gosec
	if err := tc.HandshakeContext(ctx); err != nil {
		return Certificate{}, false
	}
	chain := tc.ConnectionState().PeerCertificates
	if len(chain) == 0 {
		return Certificate{}, false
	}
	leaf := chain[0]
	c := Certificate{Issuer: leaf.Issuer.CommonName, Until: leaf.NotAfter}
	if time.Now().Before(leaf.NotBefore) {
		c.Reason = "certificate is not yet valid"
	}
	return c, true
}

func (l Local) PSQL(ctx context.Context, conn, password, sql string) (string, error) {
	p, err := l.find()
	if err != nil {
		return "", errNoClient
	}
	cmd := exec.CommandContext(ctx, p, append(append([]string{}, psqlArgs...), "-d", conn)...)
	cmd.Env = cleanEnv(os.Environ(), password)
	return runClient(ctx, cmd, sql, l.Name(), password, nil)
}

// cleanEnv drops this shell's own PostgreSQL settings (PGHOSTADDR,
// PGSERVICE, PGOPTIONS...), which would test something other than what was
// filled in, and adds the password.
func cleanEnv(env []string, password string) []string {
	out := make([]string, 0, len(env)+3)
	for _, e := range env {
		if up := strings.ToUpper(e); strings.HasPrefix(up, "PG") || strings.HasPrefix(up, "LC_ALL=") {
			continue
		}
		out = append(out, e)
	}
	out = append(out, "LC_ALL=C", "LC_MESSAGES=C")
	if password != "" {
		out = append(out, "PGPASSWORD="+password)
	}
	return out
}

// The scripts a remote place runs. They are constant: every value (the
// address, the password, the SQL) arrives on standard input, so none of them
// is on a command line or in a shell's history.
const (
	findPSQL = `P=$(command -v psql || ls -d /usr/pgsql-*/bin/psql /usr/lib/postgresql/*/bin/psql 2>/dev/null | tail -n 1); `

	factsScript = `IFS= read -r H; IFS= read -r C; export LC_ALL=C; ` + findPSQL +
		`echo "komolos=facts"; ` +
		`[ -n "$P" ] && echo "client=$("$P" --version)"; ` +
		`if command -v getent >/dev/null 2>&1; then echo looked=1; ` +
		`A=$( (getent ahosts "$H" || getent hosts "$H") 2>/dev/null | awk '!s[$1]++{print $1}'); ` +
		`for a in $A; do echo "addr=$a"; done; ` +
		`set -- $A; if [ -n "$1" ] && command -v ip >/dev/null 2>&1; then ` +
		`echo "from=$(ip -o route get "$1" 2>/dev/null | sed -n 's/.* src \([^ ]*\).*/\1/p')"; fi; fi; ` +
		`if [ -n "$C" ] && [ -e "$C" ]; then ` +
		`case $(ls -ldL "$C" | cut -c8) in r) ;; *) echo "hidden=$C";; esac; ` +
		`d=$(dirname "$C"); while :; do case $(ls -ldL "$d" | cut -c10) in x|t) ;; *) echo "hidden=$d";; esac; ` +
		`case $d in /|.) break;; esac; d=$(dirname "$d"); done; ` +
		`if [ "$(id -un)" = postgres ]; then echo dbreads=yes; ` +
		`elif [ "$(id -u)" = 0 ] && id postgres >/dev/null 2>&1; then ` +
		`if su -s /bin/sh postgres -c '[ -r "$0" ]' "$C" 2>/dev/null </dev/null; then echo dbreads=yes; else echo dbreads=no; fi; fi; ` +
		`fi; exit 0`

	openScript = `IFS= read -r H; IFS= read -r N; ` +
		`if command -v nc >/dev/null 2>&1; then if nc -z -w 4 "$H" "$N" >/dev/null 2>&1; then echo open=yes; else echo open=no; fi; ` +
		`elif command -v bash >/dev/null 2>&1 && command -v timeout >/dev/null 2>&1; then ` +
		`if timeout 4 bash -c ': <"/dev/tcp/$0/$1"' "$H" "$N" 2>/dev/null; then echo open=yes; else echo open=no; fi; fi; exit 0`

	psqlScript = `IFS= read -r PGPASSWORD; IFS= read -r D; export LC_ALL=C; ` +
		`unset PGHOSTADDR PGSERVICE PGOPTIONS PGSSLMODE PGSSLROOTCERT; ` +
		`if [ -n "$PGPASSWORD" ]; then export PGPASSWORD; else unset PGPASSWORD; fi; ` + findPSQL +
		`[ -n "$P" ] || { echo "komolos: no psql" >&2; exit 127; }; ` +
		`exec "$P" -X -q -w -A -t -F "$(printf '\t')" -v ON_ERROR_STOP=1 -f - -d "$D"`
)

// certScript shows who signed the server's certificate, until when it is
// valid and what the check says.
const certScript = `IFS= read -r A; IFS= read -r C; command -v openssl >/dev/null 2>&1 || exit 0; ` +
	`R=$(echo | openssl s_client -starttls postgres -connect "$A" ${C:+-CAfile "$C"} 2>/dev/null); ` +
	`echo "$R" | sed -n 's/.*Verify return code: [0-9]* (\(.*\)).*/reason=\1/p' | tail -n 1; ` +
	`echo "$R" | openssl x509 -noout -issuer -enddate 2>/dev/null; exit 0`

// remote is a place reached through another command that runs a shell there.
type remote struct {
	name string
	argv func(script string) []string
	fix  func(stderr string) []string
}

func (r remote) Name() string { return r.name }
func (remote) Here() bool     { return false }
func (remote) Null() string   { return "/dev/null" }

func (r remote) command(ctx context.Context, script string) *exec.Cmd {
	a := r.argv(script)
	return exec.CommandContext(ctx, a[0], a[1:]...)
}

func (r remote) Facts(ctx context.Context, host, ca string) (Facts, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := r.command(ctx, factsScript)
	cmd.Stdin = strings.NewReader(host + "\n" + ca + "\n")
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	if err != nil || !strings.Contains(out.String(), "komolos=facts") {
		return Facts{}, r.placeError(ctx, errb.String(), err)
	}
	var f Facts
	for _, line := range strings.Split(out.String(), "\n") {
		k, v, _ := strings.Cut(strings.TrimSpace(line), "=")
		switch k {
		case "client":
			f.Client = clientVersion(v)
		case "looked":
			f.Looked = true
		case "addr":
			f.Addresses = append(f.Addresses, v)
		case "from":
			f.From = v
		case "hidden":
			f.Hidden = v // the outermost one is what has to be opened first
		case "dbreads":
			f.DBReads = v
		}
	}
	return f, nil
}

func (r remote) Open(ctx context.Context, host string, port int) (open, known bool) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	cmd := r.command(ctx, openScript)
	cmd.Stdin = strings.NewReader(host + "\n" + strconv.Itoa(port) + "\n")
	out, err := cmd.Output()
	return strings.Contains(string(out), "open=yes"), err == nil && strings.Contains(string(out), "open=")
}

func (r remote) Certificate(ctx context.Context, address, ca string) (Certificate, bool) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	cmd := r.command(ctx, certScript)
	cmd.Stdin = strings.NewReader(address + "\n" + ca + "\n")
	out, err := cmd.Output()
	if err != nil {
		return Certificate{}, false
	}
	return parseCertificate(string(out))
}

func parseCertificate(out string) (c Certificate, ok bool) {
	for _, l := range strings.Split(out, "\n") {
		k, v, _ := strings.Cut(strings.TrimSpace(l), "=")
		switch k {
		case "reason":
			c.Reason = v
		case "issuer":
			if i := strings.LastIndex(v, "CN"); i >= 0 {
				v = strings.TrimLeft(v[i+2:], " =")
			}
			c.Issuer = strings.TrimSpace(v)
		case "notAfter":
			c.Until, _ = time.Parse("Jan _2 15:04:05 2006 MST", v)
		}
	}
	return c, c.Issuer != "" || !c.Until.IsZero()
}

func (r remote) placeError(ctx context.Context, stderr string, err error) error {
	d := lastLine(stderr)
	switch {
	case ctx.Err() == context.DeadlineExceeded:
		d = "no answer in time"
	case d == "" && err != nil:
		d = err.Error()
	case d == "":
		d = "it did not run the test commands"
	}
	return PlaceError{Place: r.name, Detail: d, Fix: r.fix(stderr)}
}

func (r remote) PSQL(ctx context.Context, conn, password, sql string) (string, error) {
	in := password + "\n" + conn + "\n" + sql
	return runClient(ctx, r.command(ctx, psqlScript), in, r.name, password,
		func(stderr string, err error) error { return r.placeError(ctx, stderr, err) })
}

// NewSSH is a server reached with this machine's own ssh, keys and
// known_hosts. It never asks for a password and never accepts a new host key.
func NewSSH(target, identity, jump string) (Place, error) {
	t, err := sshhost.ParseTarget(target)
	if err != nil {
		return nil, err
	}
	if strings.HasPrefix(jump, "-") || strings.ContainsAny(jump, " \t'\"`$;&|<>\\") {
		return nil, fmt.Errorf("bad jump host %q", jump)
	}
	shown := t.Host
	if t.User != "" {
		shown = t.User + "@" + shown
	}
	if t.Port != 0 && t.Port != 22 {
		shown += ":" + strconv.Itoa(t.Port)
	}
	return remote{
		name: shown,
		argv: func(script string) []string {
			a := []string{"ssh", "-T", "-o", "BatchMode=yes", "-o", "ConnectTimeout=10", "-o", "StrictHostKeyChecking=yes",
				"-o", "ForwardAgent=no", "-o", "ForwardX11=no", "-o", "ClearAllForwardings=yes"}
			if identity != "" {
				a = append(a, "-i", identity, "-o", "IdentitiesOnly=yes")
			}
			if jump != "" {
				a = append(a, "-J", jump)
			}
			if t.Port != 0 {
				a = append(a, "-p", strconv.Itoa(t.Port))
			}
			if t.User != "" {
				a = append(a, "-l", t.User)
			}
			return append(a, "--", t.Host, "sh -c "+shellQuote(script))
		},
		fix: func(e string) []string {
			switch {
			case strings.Contains(e, "Host key verification failed"), strings.Contains(e, "host key is known"):
				return []string{"This machine has not met that server yet. Run ssh " + shown + " once, compare the fingerprint with the server's, and accept it."}
			case strings.Contains(e, "Permission denied"):
				return []string{"The server refused this machine's SSH key. Add your key to the server, or pass the right one with --identity."}
			case strings.Contains(e, "timed out"):
				return []string{"Nothing answers on its SSH port. Check the address, and that its firewall lets this machine in."}
			case strings.Contains(e, "refused"):
				return []string{"The server is up but SSH is not listening on that port. Give the port as host:port."}
			case strings.Contains(e, "resolve hostname"):
				return []string{"This machine cannot find that server's name. Use its IP address, or fix the name."}
			}
			return []string{"Check that ssh " + shown + " works from this machine, then test again."}
		},
	}, nil
}

var podName = regexp.MustCompile(`^[a-z0-9]([-a-z0-9./]*[a-z0-9])?$`)

// NewPod is a running pod, reached with kubectl exec: the destination
// database's own pod, or any pod in the destination cluster that has psql.
func NewPod(kubectl, kubeconfig, context, namespace, pod, container string) (Place, error) {
	if context == "" || !podName.MatchString(namespace) || !podName.MatchString(pod) || (container != "" && !podName.MatchString(container)) {
		return nil, errors.New("a pod needs its cluster's context, its namespace and its name")
	}
	if kubectl == "" {
		kubectl = "kubectl"
	}
	return remote{
		name: "pod " + namespace + "/" + pod + " on " + context,
		argv: func(script string) []string {
			a := []string{kubectl}
			if kubeconfig != "" {
				a = append(a, "--kubeconfig", kubeconfig)
			}
			a = append(a, "--context", context, "-n", namespace, "exec", "-i", pod)
			if container != "" {
				a = append(a, "-c", container)
			}
			return append(a, "--", "sh", "-c", script)
		},
		fix: func(e string) []string {
			switch {
			case strings.Contains(e, "NotFound"), strings.Contains(e, "not found"):
				return []string{"There is no pod by that name in that namespace. List them with kubectl --context " + context + " -n " + namespace + " get pods."}
			case strings.Contains(e, "Forbidden"), strings.Contains(e, "forbidden"):
				return []string{"This login may not run commands in that pod. It needs the pods/exec permission in namespace " + namespace + "."}
			case strings.Contains(e, "does not exist"):
				return []string{"kubectl has no context called " + context + ". List them with kubectl config get-contexts."}
			}
			return []string{"Check that kubectl --context " + context + " -n " + namespace + " exec " + pod + " works from this machine, then test again."}
		},
	}, nil
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

var errNoClient = errors.New("psql is not installed")

// ClientError is psql's own message, with the password taken out.
type ClientError struct{ Msg string }

func (e ClientError) Error() string { return e.Msg }

// errTimedOut means a query was sent and no full answer came back in time.
var errTimedOut = errors.New("no answer in time")

// runClient runs psql and tells its errors from those of the way to it.
func runClient(ctx context.Context, cmd *exec.Cmd, in, place, password string, notThere func(string, error) error) (string, error) {
	var out, errb bytes.Buffer
	cmd.Stdin, cmd.Stdout, cmd.Stderr = strings.NewReader(in), &out, &errb
	cmd.WaitDelay = 2 * time.Second
	err := cmd.Run()
	if err == nil {
		return strings.TrimRight(out.String(), "\r\n"), nil
	}
	msg := strings.TrimSpace(errb.String())
	if password != "" {
		msg = strings.ReplaceAll(msg, password, "•••")
	}
	switch {
	case strings.Contains(msg, "komolos: no psql"):
		return "", errNoClient
	case strings.Contains(msg, "psql:"):
		return "", ClientError{clientText(msg)}
	case ctx.Err() == context.DeadlineExceeded:
		return "", errTimedOut
	case ctx.Err() != nil:
		return "", ctx.Err()
	case notThere != nil:
		return "", notThere(msg, err)
	case msg == "":
		return "", ClientError{err.Error()}
	}
	return "", ClientError{msg}
}

// clientText keeps psql's own lines, without the prefixes that name the
// program and the line of input.
func clientText(msg string) string {
	var keep []string
	for _, l := range strings.Split(msg, "\n") {
		l = strings.TrimSpace(strings.TrimRight(l, "\r"))
		if l == "" || strings.Contains(l, "command terminated with exit code") || strings.Contains(l, "WARNING:") {
			continue
		}
		if i := strings.Index(l, "psql:"); i >= 0 {
			l = strings.TrimSpace(l[i+len("psql:"):])
			if m := inputLine.FindStringIndex(l); m != nil {
				l = l[m[1]:]
			}
			l = strings.TrimPrefix(l, "error: ")
		}
		keep = append(keep, strings.TrimSpace(l))
	}
	s := strings.Join(keep, "\n")
	if len(s) > 1200 {
		s = s[:1200] + "..."
	}
	return s
}

var inputLine = regexp.MustCompile(`^<stdin>:\d+: `)

// clientVersion reads "psql (PostgreSQL) 16.4 (Debian ...)".
func clientVersion(s string) string {
	for _, f := range strings.Fields(s) {
		if f[0] >= '0' && f[0] <= '9' {
			return f
		}
	}
	return ""
}

func lastLine(s string) string {
	l := strings.Split(strings.TrimSpace(s), "\n")
	return strings.TrimSpace(l[len(l)-1])
}
