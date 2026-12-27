package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/komolos-io/komolos-agent/internal/dbcheck"
	"github.com/komolos-io/komolos-agent/internal/precheck"
	"github.com/komolos-io/komolos-agent/internal/setup"
	"github.com/komolos-io/komolos-agent/internal/ui"
)

// runPrecheck is "komolos-agent --precheck postgres": it reads a source
// database, and the destination server when there is one, and says what would
// stop a live move, what would be left behind and what is worth knowing. It
// changes nothing, takes no lock and can be run as often as wanted.
func runPrecheck(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("komolos-agent --precheck postgres", flag.ContinueOnError)
	src := &connectFlow{ctx: ctx, env: setup.SystemEnv(), dir: ".", reading: true}
	fs.StringVar(&src.conn.Database, "database", "", "database name")
	fs.StringVar(&src.conn.User, "user", "", "user to sign in as (its password is asked for, or read from $PGPASSWORD or the password file)")
	fs.StringVar(&src.conn.TLS, "encryption", "", "verify-full, verify-ca, require or disable")
	fs.StringVar(&src.conn.CA, "ca", "", "CA certificate's path on the machine that connects, or \"system\" (psql 16 or later)")
	fs.StringVar(&src.host, "from-host", "", "read from this server over SSH, when this machine cannot reach the database: [USER@]HOST[:PORT]")
	fs.StringVar(&src.identity, "identity", "", "SSH private key for --from-host (default: ssh's own)")
	fs.StringVar(&src.jump, "jump", "", "SSH jump host for --from-host")
	fs.StringVar(&src.pod, "from-pod", "", "read from this pod: NAMESPACE/POD (needs --context)")
	fs.StringVar(&src.kctx, "context", "", "kubeconfig context of the pod's cluster")
	fs.StringVar(&src.container, "container", "", "container in the pod (default: its first)")
	fs.StringVar(&src.kubeconfig, "kubeconfig", "", "kubeconfig file (default: kubectl's own)")
	fs.StringVar(&src.kubectl, "kubectl", "kubectl", "kubectl binary to run")
	to := fs.String("to", "", "destination server to compare with: postgresql://user@host:5432/?sslmode=... (its password: the password file)")
	noInput := fs.Bool("no-input", false, "ask nothing: check once with the options given")
	out := fs.String("o", "", "report file; .json gives JSON (default: komolos-precheck-HOST-DATABASE.md here)")
	fs.Usage = func() {
		fmt.Fprintln(fs.Output(), "usage: komolos-agent --precheck postgres [ADDRESS] [options]\n\nADDRESS is the source database: host, host:port or postgresql://user@host:5432/db.")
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
		if err := src.setAddress(address); err != nil {
			return err
		}
	}
	u := ui.New(os.Stdout)
	in := bufio.NewReader(os.Stdin)
	lt := newLineTerm(u, in)
	src.t, src.closed = lt, lt.Closed
	p := &precheckFlow{ctx: ctx, t: lt, src: src, out: *out, dir: "."}
	if *to != "" {
		p.dst = p.side()
		if err := p.dst.setAddress(*to); err != nil {
			return fmt.Errorf("--to: %w", err)
		}
	}
	u.Banner("Early check", version)
	if *noInput {
		return p.once()
	}
	src.secret = func(q, hint string) string { return askSecret(ctx, u, in, q, hint) }
	defer context.AfterFunc(ctx, func() {
		time.Sleep(300 * time.Millisecond)
		fmt.Fprintln(os.Stdout)
		os.Exit(130)
	})()
	return p.run()
}

type precheckFlow struct {
	ctx      context.Context
	t        term
	src, dst *connectFlow
	out, dir string
}

// side is the destination's connection, asked for the way the source's is
// and read from the same place.
func (p *precheckFlow) side() *connectFlow {
	return &connectFlow{ctx: p.ctx, t: p.t, env: p.src.env, secret: p.src.secret, closed: p.src.closed, dir: p.dir, reading: true}
}

// complete fills in what was not given from this machine, for --no-input.
func (p *precheckFlow) complete(c *connectFlow, name string) error {
	if c == p.src {
		c.conn = withFound(c.conn, c.env.Found())
	}
	if c.conn.Port == 0 {
		c.conn.Port = dbcheck.PostgreSQL.DefaultPort()
	}
	if c.conn.TLS == "" {
		return fmt.Errorf("%s: how to encrypt is required with --no-input: --encryption, or ?sslmode= in the address", name)
	}
	if !c.conn.HasPassword() {
		pw, _ := c.env.Password(c.conn)
		c.conn.SetPassword(pw)
	}
	if _, err := c.conn.Validate(); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	return nil
}

func (p *precheckFlow) once() error {
	if err := p.complete(p.src, "the source"); err != nil {
		return err
	}
	if p.dst != nil {
		if p.dst.conn.Database == "" {
			p.dst.conn.Database = "postgres"
		}
		if err := p.complete(p.dst, "the destination"); err != nil {
			return err
		}
	}
	r, failed, err := p.check()
	switch {
	case err != nil:
		return err
	case failed != nil:
		return errReported{errNotReady}
	}
	return p.show(r)
}

func (p *precheckFlow) run() error {
	p.t.Text("Looks through the database and lists what a move would trip on or leave behind.")
	p.t.Text("It only reads. Run it as often as you like.")
	p.t.Section("Source database")
	for _, s := range []string{askAddress, askPort, askDatabase, askUser, askPassword} {
		if !p.src.ask(s, false) {
			return errReported{errStopped}
		}
	}
	var err error
	if p.src.place, err = p.src.makePlace(); err != nil {
		return err
	}
	if !p.src.askTLS(false) {
		return errReported{errStopped}
	}
	if p.dst == nil {
		p.t.Section("Destination")
		k := 0
		for k == 0 {
			k, _ = p.t.Pick("Is the destination database server running yet?", "1 or 2", []ui.Option{
				{Label: "Yes", Detail: "compare the two"},
				{Label: "Not yet", Detail: "check the source alone"}})
			if k == 0 && p.src.closed() {
				return errReported{errStopped}
			}
		}
		if k == 1 {
			p.dst = p.side()
			p.dst.env.Getenv = func(string) string { return "" } // $PGHOST and the like describe one server, and that was the source
		}
	}
	if p.dst != nil {
		p.dst.place = p.src.place
		if p.dst.conn.Database == "" {
			p.dst.conn.Database = "postgres"
		}
		for _, s := range []string{askAddress, askPort, askUser, askPassword} {
			if !p.dst.ask(s, false) {
				return errReported{errStopped}
			}
		}
		if !p.dst.askTLS(false) {
			return errReported{errStopped}
		}
	}
	for {
		r, failed, err := p.check()
		if err != nil {
			return err
		}
		side := p.src
		if failed == nil {
			if err := p.show(r); err == nil {
				return nil
			}
		} else if p.dst != nil && failed.dst {
			side = p.dst
		}
		p.t.Blank()
		opts := []ui.Option{{Label: "Check again", Detail: "after a fix"}, {Label: "Stop", Detail: "nothing was changed"}}
		if failed != nil {
			opts = []ui.Option{opts[0], {Label: "Change a value", Detail: "keep the rest"}, opts[1]}
		}
		again := false
		for !again {
			k, _ := p.t.Pick("What next?", fmt.Sprintf("1 to %d", len(opts)), opts)
			switch {
			case k == 1:
				again = true
			case k == 2 && failed != nil:
				again = side.change()
			case k == len(opts) || p.src.closed():
				return errReported{errNotReady}
			}
		}
	}
}

// sideFailed is a connection that did not work, and whose it was.
type sideFailed struct {
	setup.Check
	dst bool
}

// check reads both sides. failed is set when one could not be signed in to;
// it has been shown.
func (p *precheckFlow) check() (*precheck.Report, *sideFailed, error) {
	if p.src.place == nil {
		pl, err := p.src.makePlace()
		if err != nil {
			return nil, nil, err
		}
		p.src.place = pl
	}
	c := p.src
	p.t.Section("Checking " + c.conn.Database + " on " + c.conn.Address())
	live := p.t.Start("Reading", "tables, logins, extensions, settings")
	stop := func() {
		if l, ok := live.(interface{ Clear() }); ok {
			l.Clear()
		}
	}
	read := func(c *connectFlow, dst bool, sql string) (precheck.Facts, *sideFailed, error) {
		client, bad, err := setup.Reach(p.ctx, p.src.place, c.conn)
		if err != nil || bad != nil {
			stop()
			if err != nil {
				return nil, nil, err
			}
			if dst {
				bad.Name = "Destination " + strings.ToLower(bad.Name)
			}
			watch{p.t}.Result(*bad)
			return nil, &sideFailed{*bad, dst}, nil
		}
		if setup.Major(client) < 10 {
			stop()
			return nil, nil, fmt.Errorf("psql %s on %s is too old for this; install version 10 or later", client, p.src.place.Name())
		}
		out, err := setup.Query(p.ctx, p.src.place, c.conn, client, sql, 90*time.Second)
		if err != nil {
			stop()
			return nil, nil, fmt.Errorf("reading %s: %w", c.conn.Address(), err)
		}
		f, err := precheck.Parse(out)
		return f, nil, err
	}
	src, bad, err := read(c, false, precheck.SourceSQL())
	if err != nil || bad != nil {
		return nil, bad, err
	}
	var dst precheck.Facts
	var tables int64
	if p.dst != nil {
		live.Set("the destination, to compare")
		if dst, bad, err = read(p.dst, true, precheck.DestSQL(c.conn.Database)); err != nil || bad != nil {
			return nil, bad, err
		}
		if there := dst["database"]; len(there) > 0 {
			for _, d := range there {
				if d.Name != c.conn.Database {
					continue
				}
				in := *p.dst
				in.conn.Database = d.Name
				t, bad, err := read(&in, true, precheck.DestTablesSQL())
				if err != nil || bad != nil {
					return nil, bad, err
				}
				if n := t["tables"]; len(n) > 0 {
					tables = n[0].N
				}
			}
		}
	}
	stop()
	r := &precheck.Report{Schema: precheck.Schema, Source: c.conn.Address() + "/" + c.conn.Database, CheckedFrom: p.src.place.Name(),
		CheckedAt: time.Now().Truncate(time.Second), Findings: precheck.Findings(src, dst, tables)}
	if s := src["server"]; len(s) > 0 {
		r.Version, r.Bytes = s[0].Name, s[0].N
	}
	if n := src["tables"]; len(n) > 0 {
		r.Tables = n[0].N
	}
	if p.dst != nil {
		r.Destination = p.dst.conn.Address()
	}
	return r, nil, nil
}

// show prints the findings, a few names each, and saves the full report.
func (p *precheckFlow) show(r *precheck.Report) error {
	p.t.Row(ui.OK, "Read", fmt.Sprintf("PostgreSQL %s · %s · %s", r.Version, plural(int(r.Tables), "", "table", "tables"), ui.Bytes(r.Bytes)))
	marks := map[precheck.Level]ui.Mark{precheck.Stop: ui.Fail, precheck.During: ui.Warn, precheck.Stays: ui.Warn, precheck.Look: ui.Item}
	for _, h := range precheck.Headings {
		if r.Count(h.Level) == 0 {
			continue
		}
		p.t.Section(h.Title)
		first := true
		for _, f := range r.Findings {
			if f.Level != h.Level {
				continue
			}
			act := f.Level == precheck.Stop || f.Level == precheck.During
			if act && !first {
				p.t.Blank()
			}
			first = false
			lines := wrap(f.What, wrapAt)
			p.t.Row(marks[f.Level], f.Title, lines[0])
			for _, l := range lines[1:] {
				p.t.Line("", l)
			}
			if !act {
				continue // the report says what to do; the screen stays short
			}
			for _, x := range f.Fix {
				for _, l := range wrap(x, wrapAt) {
					p.t.Line("", l)
				}
			}
		}
	}
	p.t.Section("Result")
	mark := ui.OK
	if r.Count(precheck.Stop) > 0 {
		mark = ui.Fail
	}
	p.t.Note(mark, r.Verdict())
	p.save(r)
	p.t.Blank()
	if mark == ui.Fail {
		return errReported{errNotReady}
	}
	return nil
}

func (p *precheckFlow) save(r *precheck.Report) {
	path := p.out
	if path == "" {
		path = filepath.Join(p.dir, "komolos-precheck-"+fileUnsafe.ReplaceAllString(p.src.conn.Host+"-"+p.src.conn.Database, "-")+".md")
	}
	b := []byte(r.Markdown())
	var err error
	if strings.EqualFold(filepath.Ext(path), ".json") {
		b, err = json.MarshalIndent(r, "", "  ")
		b = append(b, '\n')
	}
	if err = errors.Join(err, os.WriteFile(path, b, 0o600)); err != nil {
		p.t.Note(ui.Warn, "The report could not be written: "+err.Error())
		return
	}
	p.t.Text("What to do about each is in the report: " + path)
}
