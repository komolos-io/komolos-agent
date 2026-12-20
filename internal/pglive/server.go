package pglive

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"

	"github.com/komolos-io/komolos-agent/internal/dbcheck"
)

// Server is one side of the copy on a server, a VM or anywhere else
// PostgreSQL listens on the network: psql and pg_dump run on this machine
// and connect to it. Only the schema (no rows) and the copy's own queries
// pass through this machine; rows go from the source to the destination
// directly.
//
// The password, when the address held one, reaches the clients through
// PGPASSWORD and is taken out of any error. Without one, the clients' own
// files (~/.pgpass, pg_service.conf) are used.
type Server struct {
	Target dbcheck.Target
	// Database is the database to connect to (default: the target's).
	Database string
	// Source makes every query read-only and lets only the copy's fixed
	// statements through Exec.
	Source bool
	// Bin finds psql and pg_dump (default exec.LookPath). Tests replace it.
	Bin func(name string) (string, error)
}

func (s Server) command(ctx context.Context, name string, args ...string) (*exec.Cmd, error) {
	look := s.Bin
	if look == nil {
		look = exec.LookPath
	}
	path, err := look(name)
	if err != nil {
		return nil, fmt.Errorf("%s is not installed on this machine; install the PostgreSQL client tools", name)
	}
	uri, env := s.Target.ClientConn(s.Database)
	cmd := exec.CommandContext(ctx, path, append(args, "-d", uri)...)
	cmd.Env = append(os.Environ(), env...)
	if s.Source {
		cmd.Env = append(cmd.Env, "PGOPTIONS=-c default_transaction_read_only=on")
	}
	return cmd, nil
}

func (s Server) run(ctx context.Context, in io.Reader, out io.Writer, name string, args ...string) error {
	cmd, err := s.command(ctx, name, args...)
	if err != nil {
		return err
	}
	var stderr bytes.Buffer
	cmd.Stdin, cmd.Stdout, cmd.Stderr = in, out, &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		if len(msg) > 600 {
			msg = msg[:600] + "..."
		}
		return errors.New(s.scrub(msg))
	}
	return nil
}

func (s Server) scrub(msg string, secrets ...string) string {
	for _, sec := range append(secrets, s.Target.Secret()) {
		if sec != "" {
			msg = strings.ReplaceAll(msg, sec, "•••")
		}
	}
	return msg
}

var psqlBase = []string{"-X", "-q", "-w", "-v", "ON_ERROR_STOP=1"}

func (s Server) Query(ctx context.Context, sql string) (string, error) {
	args := append(append([]string{}, psqlBase...), "-At", "-F", "\t")
	if s.Source {
		args = append(args, "-c", ReadOnlySet)
	}
	var out bytes.Buffer
	err := s.run(ctx, nil, &out, "psql", append(args, "-c", sql)...)
	return strings.TrimSpace(out.String()), err
}

func (s Server) Exec(ctx context.Context, stmt string) error {
	if s.Source && !StatementAllowed(stmt) {
		return errors.New("refused: statement on the source database is not one the copy makes")
	}
	cmd, err := s.command(ctx, "psql", append(append([]string{}, psqlBase...), "-At", "-c", stmt)...)
	if err != nil {
		return err
	}
	if s.Source {
		// The changes the copy makes are not read-only. The session option
		// also outranks the database's own default, which is read-only
		// once writes are paused, so the copy can still clean up and undo.
		cmd.Env = append(withoutPGOptions(cmd.Env), "PGOPTIONS=-c default_transaction_read_only=off")
	}
	var stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = io.Discard, &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return errors.New(s.scrub(msg))
	}
	return nil
}

func withoutPGOptions(env []string) []string {
	out := env[:0:0]
	for _, e := range env {
		if !strings.HasPrefix(e, "PGOPTIONS=") {
			out = append(out, e)
		}
	}
	return out
}

func (s Server) ExecSecret(ctx context.Context, stmt, secret string) error {
	if s.Source {
		return errors.New("refused: nothing holding a secret is sent to the source")
	}
	err := s.run(ctx, strings.NewReader(stmt+";\n"), io.Discard, "psql", psqlBase...)
	if err != nil {
		return errors.New(s.scrub(err.Error(), secret))
	}
	return nil
}

func (s Server) Session(ctx context.Context, in io.Reader, out io.Writer) error {
	if s.Source {
		return errors.New("refused: no session is opened on the source")
	}
	return s.run(ctx, in, out, "psql", "-X", "-w", "-v", "ON_ERROR_STOP=1", "-At")
}

func (s Server) DumpSchema(ctx context.Context, w io.Writer) error {
	return s.run(ctx, nil, w, "pg_dump", "-w", "--schema-only", "--no-owner", "--no-privileges", "--no-publications", "--no-subscriptions")
}

func (s Server) LoadSchema(ctx context.Context, r io.Reader) error {
	if s.Source {
		return errors.New("refused: nothing is loaded into the source")
	}
	return s.run(ctx, r, io.Discard, "psql", psqlBase...)
}

// ClientVersion is the major version of this machine's pg_dump, 0 when it
// cannot be read. pg_dump refuses a server newer than itself.
func (s Server) ClientVersion(ctx context.Context) (int, error) {
	look := s.Bin
	if look == nil {
		look = exec.LookPath
	}
	path, err := look("pg_dump")
	if err != nil {
		return 0, fmt.Errorf("pg_dump is not installed on this machine; install the PostgreSQL client tools")
	}
	out, err := exec.CommandContext(ctx, path, "--version").Output()
	if err != nil {
		return 0, err
	}
	// "pg_dump (PostgreSQL) 16.4"
	f := strings.Fields(string(out))
	if len(f) == 0 {
		return 0, nil
	}
	v := f[len(f)-1]
	n := 0
	for _, r := range v {
		if r < '0' || r > '9' {
			break
		}
		n = n*10 + int(r-'0')
	}
	return n, nil
}
