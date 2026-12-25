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
	"strings"
	"time"

	"github.com/komolos-io/komolos-agent/internal/dbcheck"
	"github.com/komolos-io/komolos-agent/internal/migrate/mysql"
	sshhost "github.com/komolos-io/komolos-agent/internal/providers/ssh"
	"github.com/komolos-io/komolos-agent/internal/ui"
)

// databaseTarget reads an address and recognises the engine there. The
// password can come from an environment variable, so it need not be typed on
// a command line.
func databaseTarget(ctx context.Context, what, addr, passwordVar string) (dbcheck.Target, error) {
	t, err := dbcheck.Parse(addr)
	if err != nil {
		return t, fmt.Errorf("%s: %w", what, err)
	}
	if p := os.Getenv(passwordVar); p != "" && !t.HasPassword() {
		t.SetPassword(p)
	}
	asked := t.Engine
	p := dbcheck.Identify(ctx, dbcheck.NetDial, &t)
	if !p.Reachable {
		return t, fmt.Errorf("%s: %s does not answer: %s", what, t.Address(), p.Error)
	}
	if p.Error != "" {
		return t, fmt.Errorf("%s: %s refused the connection: %s", what, t.Address(), p.Error)
	}
	if p.Engine == "" && asked == "" {
		return t, fmt.Errorf("%s: no known database answered at %s", what, t.Address())
	}
	return t, nil
}

// runMigrateDB moves one database between two servers of the same engine.
// With plan=true it only reads both.
func runMigrateDB(ctx context.Context, args []string, plan bool, stdin io.Reader) error {
	name := "migrate db"
	if plan {
		name = "plan db"
	}
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	from := fs.String("from", "", "source database: [mysql://]USER@HOST[:PORT]/DATABASE; the engine is recognised by itself")
	to := fs.String("to", "", "destination server: USER@HOST[:PORT]")
	toSSH := fs.String("to-ssh", "", "[USER@]HOST[:PORT] of the destination server's shell, where the copy runs (not needed when this machine is the destination server)")
	sourceAddr := fs.String("source-address", "", "HOST:PORT where the destination reaches the source (default: the --from address)")
	plaintext := fs.Bool("allow-plaintext", false, "copy unencrypted when the source offers no TLS; only for a private link")
	whole := fs.Bool("pause-whole-server", false, "accept that cutover also pauses writes to the source server's other databases")
	checksum := fs.Bool("checksum", false, "after cutover compare a checksum of every table as well as its rows (reads every row again)")
	out := fs.String("o", "", "folder for report.json (default: komolos-database-<name>-<time>)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *from == "" || *to == "" {
		return errors.New("--from and --to are required. Give passwords in KOMOLOS_SOURCE_PASSWORD and KOMOLOS_DEST_PASSWORD, or in the client's own password file")
	}
	src, err := databaseTarget(ctx, "source", *from, "KOMOLOS_SOURCE_PASSWORD")
	if err != nil {
		return err
	}
	if src.Engine != dbcheck.MySQL && src.Engine != dbcheck.MariaDB {
		return errors.New(dbcheck.NotBuilt(src.Engine))
	}
	if src.Database == "" {
		return errors.New("--from needs the database to move: USER@HOST/DATABASE")
	}
	dst, err := databaseTarget(ctx, "destination", *to, "KOMOLOS_DEST_PASSWORD")
	if err != nil {
		return err
	}
	if dst.Engine != src.Engine {
		return fmt.Errorf("the source is %s and the destination is %s; a live move needs the same engine on both", src.Engine.Name(), dst.Engine.Name())
	}
	if src.Address() == dst.Address() {
		return errors.New("the source and the destination are the same server")
	}
	client := ""
	for _, c := range []string{"mysql", "mariadb"} {
		if _, err := exec.LookPath(c); err == nil {
			client = c
			break
		}
	}
	if client == "" {
		return errors.New("neither the mysql nor the mariadb client is installed here")
	}

	m := &mysql.Move{
		Source: &mysql.Server{Target: src, Client: client, Exec: mysql.SystemExec},
		Dest:   &mysql.Server{Target: dst, Client: client, Exec: mysql.SystemExec},
		Host:   mysql.Host{SSHBin: "ssh", Exec: mysql.SystemExec}, Database: src.Database,
		SourceHost: src.Host, SourcePort: src.Port,
		AllowPlaintext: *plaintext, PauseWholeServer: *whole, Checksum: *checksum, UI: ui.New(os.Stdout),
	}
	if *toSSH != "" {
		t, err := sshhost.ParseTarget(*toSSH)
		if err != nil {
			return err
		}
		m.Host.SSH = &t
	} else if !dst.Loopback() {
		return errors.New("the copy runs on the destination server, so no data passes through this machine. Give its shell with --to-ssh USER@HOST, or run komolos-agent on that server")
	}
	if *sourceAddr != "" {
		t, err := dbcheck.Parse(*sourceAddr)
		if err != nil || t.Port == 0 {
			return errors.New("--source-address must be HOST:PORT")
		}
		m.SourceHost, m.SourcePort = t.Host, t.Port
	} else if src.Loopback() && m.Host.SSH != nil {
		return errors.New("the source is addressed as " + src.Host + ", which the destination cannot reach; give --source-address HOST:PORT")
	}
	return moveDatabase(ctx, m, plan, *out, stdin)
}

func moveDatabase(ctx context.Context, m *mysql.Move, plan bool, dir string, stdin io.Reader) error {
	u := m.UI
	title := "Database migration"
	if plan {
		title = "Migration plan"
	}
	u.Banner(title, version)
	u.KV("From", m.Source.Target.Address(), m.Source.Target.Engine.Name())
	u.KV("To", m.Dest.Target.Address(), m.Dest.Target.Engine.Name())
	u.KV("Database", m.Database, "")
	l := u.Start("Reading", "both servers")
	checks, err := m.Check(ctx)
	l.Clear()
	if err != nil {
		u.Note(ui.Fail, err.Error())
		u.Blank()
		return errReported{err}
	}
	u.Section("Checks")
	marks := map[dbcheck.Status]ui.Mark{dbcheck.Pass: ui.OK, dbcheck.Warn: ui.Warn, dbcheck.Fail: ui.Fail, dbcheck.Unknown: ui.Warn}
	for _, c := range checks {
		u.Row(marks[c.Status], c.Name, c.Detail)
		if c.Fix != "" {
			u.Line("", c.Fix)
		}
	}
	_, _, fails, _ := dbcheck.Counts(checks)
	u.Section("Changes to the source")
	for i, c := range m.Changes() {
		u.Text(fmt.Sprintf("%d. %s", i+1, c.What))
		u.Text("   why:  " + c.Why)
		u.Text("   undo: " + c.Undo)
	}
	u.Blank()
	u.KV("Data", ui.Bytes(m.Report.SourceBytes), "straight from the source to "+m.Host.String())
	if fails > 0 {
		u.Blank()
		u.Note(ui.Fail, fmt.Sprintf("%d of the checks must be cleared first. Nothing was changed.", fails))
		u.Blank()
		return errReported{errors.New("checks failed")}
	}
	if plan {
		u.Text("Nothing was changed. Run with --migrate db to start.")
		u.Blank()
		return nil
	}

	reader := bufio.NewReader(stdin)
	ask := func(want string) bool {
		u.Blank()
		u.Ask("To go on, type  "+want, "anything else stops here")
		a, _ := reader.ReadString('\n')
		u.Blank()
		return strings.TrimSpace(a) == want
	}
	if !ask(m.Database) {
		return errReported{errNotApplied}
	}
	if dir == "" {
		dir = fmt.Sprintf("komolos-database-%s-%s", safeName(m.Database), time.Now().Format("20060102-150405"))
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	u.Section("Migrating")
	err = func() error {
		defer m.Cleanup()
		if err := m.Sync(ctx); err != nil {
			return err
		}
		u.Blank()
		u.Text("The destination is in sync and keeps receiving every write. Take as long as you like.")
		if !ask("cutover " + m.Database) {
			return errNotApplied
		}
		return m.Cutover(ctx)
	}()
	m.Report.FinishedAt = time.Now().UTC()
	if err != nil {
		m.Report.Error = err.Error()
	}
	b, _ := json.MarshalIndent(m.Report, "", "  ")
	path := filepath.Join(dir, "report.json")
	if werr := os.WriteFile(path, append(b, '\n'), 0o600); werr != nil && err == nil {
		err = werr
	}
	u.Section("Result")
	switch {
	case err != nil && !m.Report.CutoverDone:
		u.Note(ui.Fail, err.Error())
		u.Text("Not cut over; the application stays on the source. The copy so far is still in " + m.Database + " on the destination; remove it before another try.")
	case err != nil:
		u.Note(ui.Fail, err.Error())
	default:
		u.KV("Writes paused", fmt.Sprintf("%.1f s", m.Report.PauseSeconds), "")
		u.KV("Verified", m.Report.Verified, fmt.Sprintf("%d tables", len(m.Report.Tables)))
	}
	if m.Report.CutoverDone {
		u.Text("The source stays read-only as the fallback. To go back, before the destination takes new writes:")
		u.Text("  " + m.Report.Undo)
		u.Text("A restart of the source also makes it writable again.")
	}
	u.Text("Report: " + path)
	u.Blank()
	if err != nil {
		if m.Report.CutoverDone {
			return errReported{errors.Join(errIssues, err)}
		}
		return errReported{err}
	}
	return nil
}

func safeName(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' {
			return r
		}
		return '-'
	}, s)
}
