package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	xterm "github.com/charmbracelet/x/term"

	"github.com/komolos-io/komolos-agent/internal/dbcheck"
	"github.com/komolos-io/komolos-agent/internal/setup"
	"github.com/komolos-io/komolos-agent/internal/ui"
)

// errNotReady means the connection was tested and did not pass. It exits
// with code 3, like a migration that finished with issues.
var errNotReady = fmt.Errorf("the connection is not ready: %w", errIssues)

// runConnect is "komolos-agent --connect postgres": it fills in the
// connection a live copy uses, tests it from the machine that will use it,
// and goes on only when every check passed. It changes nothing on either
// side and starts no move.
func runConnect(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("komolos-agent --connect postgres", flag.ContinueOnError)
	c := &connectFlow{ctx: ctx, env: setup.SystemEnv(), dir: "."}
	fs.StringVar(&c.conn.Database, "database", "", "database name")
	fs.StringVar(&c.conn.User, "user", "", "user to sign in as (its password is asked for, or read from $PGPASSWORD or the password file)")
	fs.StringVar(&c.conn.TLS, "encryption", "", "verify-full, verify-ca, require or disable")
	fs.StringVar(&c.conn.CA, "ca", "", "CA certificate's path on the machine that connects, or \"system\" (psql 16 or later)")
	fs.StringVar(&c.host, "from-host", "", "test from this server over SSH: [USER@]HOST[:PORT]")
	fs.StringVar(&c.identity, "identity", "", "SSH private key for --from-host (default: ssh's own)")
	fs.StringVar(&c.jump, "jump", "", "SSH jump host for --from-host")
	fs.StringVar(&c.pod, "from-pod", "", "test from this pod: NAMESPACE/POD (needs --context)")
	fs.StringVar(&c.kctx, "context", "", "kubeconfig context of the pod's cluster")
	fs.StringVar(&c.container, "container", "", "container in the pod (default: its first)")
	fs.StringVar(&c.kubeconfig, "kubeconfig", "", "kubeconfig file (default: kubectl's own)")
	fs.StringVar(&c.kubectl, "kubectl", "kubectl", "kubectl binary to run")
	speed := fs.Bool("speed", false, "also measure how fast rows can move, with made-up ones")
	noInput := fs.Bool("no-input", false, "ask nothing: test once with the options given (without --from-host or --from-pod, from this machine)")
	fs.StringVar(&c.out, "o", "", "report file (default: komolos-connection-HOST-DATABASE.json here)")
	fs.Usage = func() {
		fmt.Fprintln(fs.Output(), "usage: komolos-agent --connect postgres [ADDRESS] [options]\n\nADDRESS is the source database as the destination will reach it: host, host:port or postgresql://user@host:5432/db.")
		fs.PrintDefaults()
	}
	address := ""
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		address, args = args[0], args[1:]
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q; the address comes first", fs.Arg(0))
	}
	if address != "" {
		if err := c.setAddress(address); err != nil {
			return err
		}
	}
	u := ui.New(os.Stdout)
	in := bufio.NewReader(os.Stdin)
	c.t = newLineTerm(u, in)
	c.speed = *speed
	c.closed = c.t.(*lineTerm).Closed
	u.Banner("Connection setup", version)
	if *noInput {
		c.elsewhere = c.host == "" && c.pod == ""
		return c.once()
	}
	c.secret = func(q, hint string) string { return askSecret(ctx, u, in, q, hint) }
	// Ctrl+C at a question: the read itself cannot be interrupted, so leave.
	// The pause lets a test under way end its client first.
	defer context.AfterFunc(ctx, func() {
		time.Sleep(300 * time.Millisecond)
		fmt.Fprintln(os.Stdout)
		os.Exit(130)
	})()
	return c.run()
}

// connectFlow asks for one connection's values and tests them.
type connectFlow struct {
	ctx    context.Context
	t      term
	env    setup.Env
	secret func(q, hint string) string
	closed func() bool
	dir    string
	out    string

	conn  setup.Conn
	place setup.Place
	speed bool
	// elsewhere is set when the destination is not where the test runs, or
	// nobody said that it is.
	elsewhere bool
	// reading is set by the early check, which measures no speed.
	reading bool

	host, identity, jump                      string
	pod, kctx, container, kubeconfig, kubectl string
	// newPlace is replaced by tests.
	newPlace func(*connectFlow) (setup.Place, error)
}

func (c *connectFlow) setAddress(s string) error {
	t, err := dbcheck.Parse(s)
	if err != nil {
		return err
	}
	if t.Engine != "" && t.Engine != dbcheck.PostgreSQL && strings.Contains(s, "://") {
		return fmt.Errorf("this sets up PostgreSQL; the address is for %s", t.Engine.Name())
	}
	c.conn.Host, c.conn.Port = t.Host, t.Port
	if t.Database != "" {
		c.conn.Database = t.Database
	}
	if t.User != "" {
		c.conn.User = t.User
	}
	if m := t.Params["sslmode"]; m != "" {
		c.conn.TLS = m
	}
	if p := t.Params["sslrootcert"]; p != "" {
		c.conn.CA = p
	}
	if t.HasPassword() {
		c.conn.SetPassword(t.Secret())
	}
	return nil
}

func (c *connectFlow) makePlace() (setup.Place, error) {
	switch {
	case c.newPlace != nil:
		return c.newPlace(c)
	case c.host != "" && c.pod != "":
		return nil, errors.New("--from-host and --from-pod: choose one")
	case c.host != "":
		return setup.NewSSH(c.host, c.identity, c.jump)
	case c.pod != "":
		ns, pod, ok := strings.Cut(c.pod, "/")
		if !ok {
			return nil, errors.New("give the pod as NAMESPACE/POD")
		}
		return setup.NewPod(c.kubectl, c.kubeconfig, c.kctx, ns, pod, c.container)
	}
	return setup.Local{}, nil
}

// once tests the options as given, for scripts.
func (c *connectFlow) once() error {
	c.conn = withFound(c.conn, c.env.Found())
	if c.conn.Port == 0 {
		c.conn.Port = dbcheck.PostgreSQL.DefaultPort()
	}
	if c.conn.TLS == "" {
		return errors.New("--encryption is required with --no-input: verify-full, verify-ca, require or disable")
	}
	if !c.conn.HasPassword() {
		p, _ := c.env.Password(c.conn)
		c.conn.SetPassword(p)
	}
	if _, err := c.conn.Validate(); err != nil {
		return err
	}
	var err error
	if c.place, err = c.makePlace(); err != nil {
		return err
	}
	r, err := c.test()
	if err != nil {
		return err
	}
	if !r.Passed {
		c.save(r)
		return errReported{errNotReady}
	}
	c.ready(r)
	return nil
}

func withFound(c, f setup.Conn) setup.Conn {
	if c.Host == "" {
		c.Host = f.Host
	}
	if c.Port == 0 {
		c.Port = f.Port
	}
	if c.Database == "" {
		c.Database = f.Database
	}
	if c.User == "" {
		c.User = f.User
	}
	return c
}

// errStopped is a set-up the engineer left before it passed.
var errStopped = errors.New("stopped before the connection passed")

// The values, in the order they are asked for and as Change lists them.
const (
	askAddress  = "Address"
	askPort     = "Port"
	askDatabase = "Database"
	askUser     = "User"
	askPassword = "Password"
	askPlace    = "Test from"
	askTLS      = "Encryption"
	askCA       = "CA certificate"
	askSpeed    = "Speed test"
)

func (c *connectFlow) run() error {
	c.t.Text("The copy runs straight from the source database to the destination, so the")
	c.t.Text("destination has to reach the source. Fill in how, then it is tested from there.")
	c.t.Text("Nothing is changed on either side.")
	c.t.Section("Source database")
	for _, step := range []string{askAddress, askPort, askDatabase, askUser, askPassword} {
		if !c.ask(step, false) {
			return errReported{errStopped}
		}
	}
	c.t.Section("Destination")
	if !c.ask(askPlace, false) {
		return errReported{errStopped}
	}
	c.t.Section("Encryption")
	if !c.ask(askTLS, false) {
		return errReported{errStopped}
	}
	c.t.Section("Speed")
	if !c.ask(askSpeed, false) {
		return errReported{errStopped}
	}
	for {
		if field, err := c.conn.Validate(); err != nil {
			c.t.Blank()
			c.t.Note(ui.Fail, err.Error())
			if !c.ask(fieldStep[field], true) {
				return errReported{errStopped}
			}
			continue
		}
		r, err := c.test()
		if err != nil {
			return err
		}
		if r.Passed {
			c.ready(r)
			return nil
		}
		c.t.Blank()
		again := false
		for !again {
			k, _ := c.t.Pick("What next?", "1 to 3", []ui.Option{
				{Label: "Test again", Detail: "after the fix is made"},
				{Label: "Change a value", Detail: "keep the rest"},
				{Label: "Stop", Detail: "nothing was changed on either side"}})
			switch {
			case k == 1:
				again = true
			case k == 2:
				if again = c.change(); !again && c.closed() {
					return errReported{errStopped}
				}
			case k == 3 || c.closed():
				c.save(r)
				return errReported{errNotReady}
			}
		}
	}
}

var fieldStep = map[string]string{"address": askAddress, "port": askPort, "database": askDatabase, "user": askUser,
	"password": askPassword, "encryption": askTLS, "certificate": askCA}

// change asks for one value again and keeps the rest.
func (c *connectFlow) change() bool {
	steps := []string{askAddress, askPort, askDatabase, askUser, askPassword, askPlace, askTLS}
	if c.checksCertificate() {
		steps = append(steps, askCA)
	}
	if !c.reading {
		steps = append(steps, askSpeed)
	}
	opts := make([]ui.Option, len(steps))
	for i, s := range steps {
		opts[i] = ui.Option{Label: s, Detail: c.value(s)}
	}
	c.t.Blank()
	k, _ := c.t.Pick("Change which?", fmt.Sprintf("1 to %d", len(steps)), opts)
	if k == 0 {
		return false
	}
	return c.ask(steps[k-1], true)
}

func (c *connectFlow) checksCertificate() bool {
	return c.conn.TLS == setup.TLSFull || c.conn.TLS == setup.TLSCA
}

// value is a field as it is shown. The password is only ever "set".
func (c *connectFlow) value(step string) string {
	switch step {
	case askAddress:
		return c.conn.Host
	case askPort:
		if c.conn.Port != 0 {
			return strconv.Itoa(c.conn.Port)
		}
	case askDatabase:
		return c.conn.Database
	case askUser:
		return c.conn.User
	case askPassword:
		if c.conn.HasPassword() {
			return "set, in memory only"
		}
		return "none"
	case askPlace:
		if c.place != nil {
			return c.place.Name()
		}
	case askTLS:
		for _, o := range tlsOptions {
			if o.mode == c.conn.TLS {
				return o.label
			}
		}
	case askCA:
		return c.conn.CA
	case askSpeed:
		if c.speed {
			return "yes"
		}
		return "no"
	}
	return ""
}

// ask fills in one value. With change, a value already there is asked for
// again; without, one given as an option is only shown. It reports false
// when the answers ran out.
func (c *connectFlow) ask(step string, change bool) bool {
	found := c.env.Found()
	switch step {
	case askAddress:
		hint := "the server as the destination reaches it: host, host:port or postgresql://..."
		if c.reading {
			hint = "host, host:port or postgresql://..."
		}
		return c.text(step, hint, found.Host, "$PGHOST", change, func(s string) error {
			had := c.conn.Port
			if err := c.setAddress(s); err != nil {
				return err
			}
			if c.conn.Port == 0 {
				c.conn.Port = had
			}
			return nil
		})
	case askPort:
		def, where := strconv.Itoa(dbcheck.PostgreSQL.DefaultPort()), "PostgreSQL's usual port"
		if found.Port != 0 {
			def, where = strconv.Itoa(found.Port), "$PGPORT"
		}
		return c.text(step, "", def, where, change, func(s string) error {
			n, err := strconv.Atoi(s)
			if err != nil || n < 1 || n > 65535 {
				return errors.New("a port is a number from 1 to 65535")
			}
			c.conn.Port = n
			return nil
		})
	case askDatabase:
		return c.text(step, "the one being moved", found.Database, "$PGDATABASE", change, func(s string) error { c.conn.Database = s; return nil })
	case askUser:
		return c.text(step, "a superuser, often postgres", found.User, "$PGUSER", change, func(s string) error { c.conn.User = s; return nil })
	case askPassword:
		return c.askPassword(change)
	case askPlace:
		return c.askPlace(change)
	case askTLS:
		return c.askTLS(change)
	case askCA:
		return c.askCA(change)
	case askSpeed:
		return c.askSpeed(change)
	}
	return false
}

// text asks for one typed value until set accepts it. Enter keeps the value
// shown: the current one, or one found on this machine.
func (c *connectFlow) text(step, hint, def, where string, change bool, set func(string) error) bool {
	cur := c.value(step)
	if cur != "" && !change {
		c.t.Row(ui.OK, step, cur)
		return true
	}
	if cur != "" {
		def, where = cur, "now"
	}
	h := hint
	if def != "" {
		h = strings.TrimSpace(h + "  [" + def + ", " + where + "]")
	}
	for {
		s := c.t.Ask(step, h)
		if s == "" {
			if c.closed() {
				return false
			}
			s = def
		}
		if s == "" {
			c.t.Note(ui.Warn, "This one is needed.")
			continue
		}
		if err := set(s); err != nil {
			c.t.Note(ui.Warn, err.Error())
			continue
		}
		return true
	}
}

func (c *connectFlow) askPassword(change bool) bool {
	if c.conn.HasPassword() && !change {
		c.t.Row(ui.OK, askPassword, "given, in memory only")
		return true
	}
	hint := "hidden as you type, kept in memory only"
	p, where := c.env.Password(c.conn)
	if p != "" {
		hint += "  [enter uses the one found in " + where + "]"
	}
	if s := c.secret(askPassword, hint); s != "" {
		c.conn.SetPassword(s)
		return true
	}
	if c.closed() {
		return false
	}
	c.conn.SetPassword(p)
	if p != "" {
		c.t.Row(ui.OK, askPassword, "found in "+where)
	} else {
		c.t.Row(ui.Item, askPassword, "none")
	}
	return true
}

func (c *connectFlow) askPlace(change bool) bool {
	if !change && (c.host != "" || c.pod != "") {
		if p, err := c.makePlace(); err != nil {
			c.t.Note(ui.Warn, err.Error())
		} else {
			c.place = p
			c.t.Row(ui.OK, askPlace, p.Name())
			return true
		}
	}
	for {
		k, _ := c.t.Pick("Where will the destination database run?", "1 to 4", []ui.Option{
			{Label: "On a server", Detail: "VM, bare metal or VPS · tested there over SSH"},
			{Label: "In Kubernetes", Detail: "tested inside a pod, with kubectl"},
			{Label: "On this machine", Detail: "tested from here"},
			{Label: "A managed service", Detail: "nothing can run on it, so this only shows what this machine can reach"}})
		c.host, c.pod, c.elsewhere = "", "", k == 4
		ok := true
		need := func(q, hint, def string, v *string) {
			if !ok {
				return
			}
			h := hint
			if def != "" {
				h += "  [" + def + "]"
			}
			for {
				s := c.t.Ask(q, h)
				if s == "" {
					s = def
				}
				if s != "" {
					*v = s
					return
				}
				if c.closed() {
					ok = false
					return
				}
				c.t.Note(ui.Warn, "This one is needed.")
			}
		}
		switch k {
		case 1:
			need("Destination server", "[user@]host[:port], with your own SSH keys", "", &c.host)
		case 2:
			var ns, pod string
			need("Cluster", "its kubectl context", c.kctx, &c.kctx)
			need("Namespace", "", "default", &ns)
			need("Pod", "the destination database's pod, or any with psql", "", &pod)
			c.pod = ns + "/" + pod
		case 3, 4:
		default:
			if c.closed() {
				return false
			}
			continue
		}
		if !ok {
			return false
		}
		p, err := c.makePlace()
		if err != nil {
			c.t.Note(ui.Warn, err.Error())
			continue
		}
		c.place = p
		return true
	}
}

var tlsOptions = []struct{ mode, label, detail string }{
	{setup.TLSFull, "Encrypted, server checked", "certificate and name · the safe choice, needed over the internet"},
	{setup.TLSCA, "Encrypted, certificate checked", "for a server whose name is not on its certificate"},
	{setup.TLSRequire, "Encrypted only", "does not check who answers"},
	{setup.TLSOff, "Not encrypted", "only inside a private network or tunnel you control"},
}

func (c *connectFlow) askTLS(change bool) bool {
	if c.conn.TLS != "" && !change {
		c.t.Row(ui.OK, askTLS, c.value(askTLS))
	} else {
		opts := make([]ui.Option, len(tlsOptions))
		for i, o := range tlsOptions {
			opts[i] = ui.Option{Label: o.label, Detail: o.detail}
		}
		for {
			k, _ := c.t.Pick("How should the connection be protected?", "1 to 4", opts)
			if k > 0 {
				c.conn.TLS = tlsOptions[k-1].mode
				break
			}
			if c.closed() {
				return false
			}
		}
	}
	if !c.checksCertificate() {
		return true
	}
	if c.conn.TLS == setup.TLSCA && c.conn.CA == setup.SystemCA {
		c.conn.CA = ""
	}
	return c.askCA(false)
}

func (c *connectFlow) askCA(change bool) bool {
	hint := "its path on " + c.place.Name()
	if c.conn.TLS == setup.TLSFull {
		hint += ", or system for a public authority"
	}
	return c.text(askCA, hint, "", "", change, func(s string) error { c.conn.CA = s; return nil })
}

func (c *connectFlow) askSpeed(change bool) bool {
	if c.speed && !change {
		c.t.Row(ui.OK, askSpeed, "yes")
		return true
	}
	for {
		k, _ := c.t.Pick("Measure how fast rows can move?", "1 or 2", []ui.Option{
			{Label: "Yes", Detail: "sends made-up rows for a few seconds; reads no table"},
			{Label: "No", Detail: "check the connection only"}})
		if k > 0 {
			c.speed = k == 1
			return true
		}
		if c.closed() {
			return false
		}
	}
}

// watch shows checks as rows of the flow.
type watch struct{ t term }

func (w watch) Start(name, status string) func() {
	p := w.t.Start(name, status)
	if l, ok := p.(interface{ Clear() }); ok {
		return l.Clear
	}
	return func() {}
}

func (w watch) Result(c setup.Check) {
	lines := wrap(c.Value, wrapAt)
	w.t.Row(c.Mark, c.Name, lines[0])
	for _, l := range lines[1:] {
		w.t.Line("", l)
	}
	if len(c.Fix) == 0 {
		return
	}
	if c.Mark == ui.Fail {
		w.t.Blank()
		w.t.Line("To fix", fixedBy[c.Side])
	}
	for _, f := range c.Fix {
		for _, l := range wrap(f, wrapAt) {
			w.t.Line("", l)
		}
	}
}

// wrapAt keeps a check's text beside its label on a 100-column terminal.
const wrapAt = 74

// wrap breaks s at spaces. A line that starts with spaces is something to
// copy, such as a line for pg_hba.conf, and is left whole.
func wrap(s string, at int) []string {
	if strings.HasPrefix(s, "  ") || utf8.RuneCountInString(s) <= at {
		return []string{s}
	}
	var out []string
	line := ""
	for _, w := range strings.Fields(s) {
		if line != "" && utf8.RuneCountInString(line)+1+utf8.RuneCountInString(w) > at {
			out = append(out, line)
			line = ""
		}
		if line != "" {
			line += " "
		}
		line += w
	}
	return append(out, line)
}

var fixedBy = map[setup.Side]string{
	setup.SideSource:  "on the source server",
	setup.SideDest:    "on the destination",
	setup.SideNetwork: "on the network between them",
	setup.SideYou:     "in the values filled in here",
}

func (c *connectFlow) test() (*setup.Report, error) {
	c.t.Section("Testing " + c.conn.Address() + " from " + c.place.Name())
	t := &setup.Test{Conn: c.conn, Place: c.place, Speed: c.speed, Watch: watch{c.t}}
	return t.Run(c.ctx)
}

var fileUnsafe = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// save writes the report, which holds no password.
func (c *connectFlow) save(r *setup.Report) {
	path := c.out
	if path == "" {
		path = filepath.Join(c.dir, "komolos-connection-"+fileUnsafe.ReplaceAllString(c.conn.Host+"-"+c.conn.Database, "-")+".json")
	}
	b, err := json.MarshalIndent(r, "", "  ")
	if err == nil {
		err = os.WriteFile(path, append(b, '\n'), 0o600)
	}
	if err != nil {
		c.t.Note(ui.Warn, "The report could not be written: "+err.Error())
		return
	}
	c.t.Text("Report, without the password: " + path)
}

// ready says how to use a connection that passed, and what the test does not
// prove.
func (c *connectFlow) ready(r *setup.Report) {
	title := "Ready"
	if c.elsewhere {
		title = "Works from this machine"
	}
	c.t.Section(title)
	switch n := r.Warnings(); {
	case c.elsewhere:
		c.t.Note(ui.Warn, "Every check passed from this machine. The copy connects from the destination:")
		c.t.Text("   if that is another machine, its own address must be let in the same way.")
	case n > 0:
		c.t.Note(ui.OK, "Every check passed from "+c.place.Name()+", with "+plural(n, "", "thing", "things")+" to look at above.")
	default:
		c.t.Note(ui.OK, "Every check passed from "+c.place.Name()+".")
	}
	c.t.Blank()
	c.t.Text("Use this address in the move:")
	c.kubernetesMove()
	if c.pod == "" {
		c.serverMove()
	}
	c.t.Blank()
	c.save(r)
	c.t.Blank()
}

// kubernetesMove shows the options that make --migrate k8s connect the way
// this test did.
func (c *connectFlow) kubernetesMove() {
	c.t.Line("Kubernetes", "--migrate k8s ... --db-endpoint "+c.conn.Address())
	switch {
	case c.conn.CA == setup.SystemCA && c.checksCertificate():
		c.t.Line("", "  --db-encryption "+c.conn.TLS+" --db-ca system")
	case c.checksCertificate():
		c.t.Line("", "  --db-encryption "+c.conn.TLS+" --db-ca FILE")
		c.t.Line("", "FILE is the same CA certificate, on this machine.")
	case c.conn.TLS == setup.TLSRequire:
		c.t.Line("", "  --db-encryption require")
	}
}

// serverMove shows the address to give init, and whether init can use it
// from this machine: a server move reads the schema through it.
func (c *connectFlow) serverMove() {
	u := url.URL{Scheme: "postgresql", User: url.User(c.conn.User), Host: c.conn.Address(), Path: "/" + c.conn.Database, RawQuery: "sslmode=" + c.conn.TLS}
	if c.checksCertificate() {
		u.RawQuery += "&sslrootcert=" + strings.ReplaceAll(url.QueryEscape(c.conn.CA), "%2F", "/")
	}
	c.t.Line("Servers", "init, then this source: "+u.String())
	if !c.place.Here() && !c.reachable() {
		c.t.Line("", "This machine cannot reach the source itself, and init needs to:")
		c.t.Line("", "for a server move, run komolos-agent on the destination server.")
	}
}

// reachable reports whether this machine can open the source's port.
func (c *connectFlow) reachable() bool {
	d := net.Dialer{Timeout: 3 * time.Second}
	conn, err := d.DialContext(c.ctx, "tcp", c.conn.Address())
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

// askSecret reads a password without showing it. Off a terminal it reads a
// line, like every other answer.
func askSecret(ctx context.Context, u *ui.UI, in *bufio.Reader, q, hint string) string {
	fd := os.Stdin.Fd()
	u.Ask(q, hint)
	if !ui.Interactive(os.Stdin) {
		s, _ := in.ReadString('\n')
		return strings.TrimRight(s, "\r\n")
	}
	if st, err := xterm.GetState(fd); err == nil {
		// Ctrl+C while the echo is off must not leave the terminal silent.
		stop := context.AfterFunc(ctx, func() { _ = xterm.Restore(fd, st) })
		defer stop()
	}
	b, err := xterm.ReadPassword(fd)
	u.Blank()
	if err != nil && !errors.Is(err, io.EOF) {
		return ""
	}
	return string(b)
}
