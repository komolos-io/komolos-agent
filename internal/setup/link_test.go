package setup

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/komolos-io/komolos-agent/internal/pglive"
)

func TestLinkIsOffByDefault(t *testing.T) {
	var l Link
	if l.On() || l.Checks() || l.Options() != nil || l.Validate() != nil {
		t.Error("the zero link must ask for nothing")
	}
}

func TestLinkValidate(t *testing.T) {
	for _, l := range []Link{{Mode: TLSFull, CA: "/ca"}, {Mode: TLSFull, CA: SystemCA}, {Mode: TLSFull}, {Mode: TLSCA, CA: "/ca"}, {Mode: TLSRequire}} {
		if err := l.Validate(); err != nil {
			t.Errorf("%+v: %v", l, err)
		}
	}
	for _, l := range []Link{{CA: "/ca"}, {Mode: TLSRequire, CA: "/ca"}, {Mode: TLSCA, CA: SystemCA}, {Mode: "prefer"}, {Mode: TLSOff}, {Mode: TLSFull, CA: "a\nb"}} {
		if l.Validate() == nil {
			t.Errorf("%+v must be refused", l)
		}
	}
}

func TestLinkOptionsAreQuoted(t *testing.T) {
	o := Link{Mode: TLSFull, CA: `/a b/it's\ca.crt`}.Options()
	if o["sslmode"] != "verify-full" || o["sslrootcert"] != `'/a b/it\'s\\ca.crt'` {
		t.Error(o)
	}
}

// destDB is a destination whose database answers CREATE SUBSCRIPTION with msg.
type destDB struct {
	pglive.Conn
	msg  string
	stmt string
	pw   string
}

func (d *destDB) ExecSecret(_ context.Context, stmt, secret string) error {
	d.stmt, d.pw = stmt, secret
	if d.msg == "" {
		return nil
	}
	return errors.New(strings.ReplaceAll(d.msg, secret, "•••"))
}
func (d *destDB) Exec(context.Context, string) error            { panic("only the check may run") }
func (d *destDB) Query(context.Context, string) (string, error) { panic("only the check may run") }
func (d *destDB) LoadSchema(context.Context, io.Reader) error   { panic("only the check may run") }
func (d *destDB) Session(context.Context, io.Reader, io.Writer) error {
	panic("only the check may run")
}

func TestCheckLink(t *testing.T) {
	const at = `psql:<stdin>:1: ERROR:  could not connect to the publisher: connection to server at "192.0.2.1", port 5432 failed: `
	l := Link{Mode: TLSFull, CA: "/etc/ca.crt"}
	cases := []struct{ name, msg, want string }{
		{"let in as far as the password", at + `FATAL:  password authentication failed for user "komolos_repl"`, ""},
		{"trust", at + `FATAL:  role "komolos_repl" does not exist`, ""},
		{"accepted", "", ""},
		{"wrong name", at + `server certificate for "db1.shop" does not match host name "192.0.2.1"`, "is for db1.shop, not 192.0.2.1"},
		{"another authority", at + "SSL error: certificate verify failed", "did not pass the check"},
		{"no file", at + "root certificate file \"/etc/ca.crt\" does not exist\nEither provide the file, use the system's trusted roots with sslrootcert=system, or change sslmode to disable server certificate verification.", "no CA certificate at /etc/ca.crt on dest"},
		{"file it cannot read", at + `could not read root certificate file "/etc/ca.crt": Permission denied`, "the database on dest cannot read /etc/ca.crt"},
		{"no encryption offered", at + "server does not support SSL, but SSL was required", "does not offer encryption"},
		{"not let in", at + `FATAL:  no pg_hba.conf entry for replication connection from host "10.8.0.2", user "komolos_repl", SSL encryption`, "does not let komolos_repl in from 10.8.0.2"},
		{"closed", at + "Connection refused", "nothing is listening on port 5432"},
		{"new", "psql:<stdin>:1: ERROR:  permission denied to create subscription", "permission denied to create subscription"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := &destDB{msg: c.msg}
			err := CheckLink(context.Background(), d, "dest", "192.0.2.1", 5432, "shop", l)
			if c.want == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else {
				var le LinkError
				if !errors.As(err, &le) || !strings.Contains(le.What, c.want) || len(le.Fix) == 0 {
					t.Fatalf("got %v, want %q", err, c.want)
				}
				if strings.Contains(err.Error(), d.pw) {
					t.Error("the made-up password is shown")
				}
			}
			// Whatever the answer, the statement cannot leave anything.
			for _, want := range []string{"BEGIN;", "create_slot = false", "enabled = false", "copy_data = false", "slot_name = NONE", "; ROLLBACK", "sslmode=verify-full", "sslrootcert="} {
				if !strings.Contains(d.stmt, want) {
					t.Errorf("missing %q in %s", want, d.stmt)
				}
			}
			if !strings.HasSuffix(d.stmt, "ROLLBACK") {
				t.Error("the check must end by rolling back")
			}
		})
	}
}
