package setup

import (
	"context"
	"errors"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/komolos-io/komolos-agent/internal/pglive"
)

// Link is how a live copy protects the destination's connection to the
// source. The zero Link adds nothing: the copy connects as it always has.
type Link struct {
	// Mode is TLSFull, TLSCA or TLSRequire.
	Mode string
	// CA is the certificate file as the destination's database reads it, or
	// SystemCA. Empty leaves libpq's default, root.crt in the postgres user's
	// home.
	CA string
}

// On reports whether the copy's connection is asked for anything.
func (l Link) On() bool { return l.Mode != "" }

// Checks reports whether the source's certificate is checked.
func (l Link) Checks() bool { return l.Mode == TLSFull || l.Mode == TLSCA }

// Validate refuses combinations libpq would refuse, or quietly weaken.
func (l Link) Validate() error {
	switch l.Mode {
	case "":
		if l.CA != "" {
			return errors.New("a CA certificate needs verify-full or verify-ca")
		}
	case TLSRequire:
		if l.CA != "" {
			return errors.New("require does not check the server; use verify-full or verify-ca with a CA certificate")
		}
	case TLSCA:
		if l.CA == SystemCA {
			return errors.New("the system's certificates only work with verify-full")
		}
	case TLSFull:
	default:
		return errors.New("unknown encryption setting " + strconv.Quote(l.Mode) + ": use verify-full, verify-ca or require")
	}
	if strings.ContainsAny(l.CA, "\r\n\x00") {
		return errors.New("that is not a file path")
	}
	return nil
}

// Options are the link as pglive.Copy.ConnOptions takes it: values ready for
// a libpq connection string.
func (l Link) Options() map[string]string {
	if !l.On() {
		return nil
	}
	o := map[string]string{"sslmode": l.Mode}
	if l.CA != "" {
		o["sslrootcert"] = libpqValue(l.CA)
	}
	return o
}

func (l Link) String() string {
	switch l.Mode {
	case TLSFull:
		return "encrypted · the source's certificate and name are checked"
	case TLSCA:
		return "encrypted · the source's certificate is checked, its name is not"
	case TLSRequire:
		return "encrypted · the source's identity is not checked"
	}
	return ""
}

func libpqValue(s string) string {
	return "'" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(s) + "'"
}

// LinkError is why the destination's database would not trust or reach the
// source: what it saw, what to change and on which side.
type LinkError struct {
	What string
	Fix  []string
	Side Side
	Raw  string
}

func (e LinkError) Error() string {
	s := e.What
	for i, f := range e.Fix {
		f = strings.TrimSpace(f)
		if i == 0 {
			s += ". " + f
		} else {
			s += " " + f
		}
	}
	return s
}

const probeSub = "komolos_check"

// linkSQL has the destination's database open the connection the copy will
// use, in its own process, with its own user's right to read the CA file. It
// signs in as the copy's login with a made-up password, so the usual answer
// is a refused password, which comes only after the certificate was accepted.
// No slot is asked for and the transaction is always rolled back, so nothing
// is made on either side whatever the answer.
func linkSQL(conn string) string {
	return "BEGIN; SELECT set_config('lc_messages', 'C', true) WHERE (SELECT rolsuper FROM pg_roles WHERE rolname = current_user); " +
		"CREATE SUBSCRIPTION " + probeSub + " CONNECTION " + pglive.Quote(conn) + " PUBLICATION " + pglive.PubName +
		" WITH (connect = true, create_slot = false, enabled = false, copy_data = false, slot_name = NONE); ROLLBACK"
}

// CheckLink asks dest's database to connect to the source over l, before the
// copy changes anything. place names the destination in messages. nil means
// the source's certificate was accepted and its pg_hba.conf lets the copy's
// login in.
func CheckLink(ctx context.Context, dest pglive.Conn, place, host string, port int, database string, l Link) error {
	c := Conn{Host: host, Port: port, Database: database, User: pglive.ReplRole, TLS: l.Mode, CA: l.CA}
	pw := pglive.NewPassword()
	conn := "host=" + libpqValue(host) + " port=" + strconv.Itoa(port) + " user=" + pglive.ReplRole + " password=" + pw +
		" dbname=" + libpqValue(database) + " connect_timeout=10"
	o := l.Options()
	for _, k := range []string{"sslmode", "sslrootcert"} {
		if v := o[k]; v != "" {
			conn += " " + k + "=" + v
		}
	}
	qctx, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()
	err := dest.ExecSecret(qctx, linkSQL(conn), pw)
	switch {
	case err == nil, linkAccepted(err.Error()):
		return nil
	case ctx.Err() != nil:
		return ctx.Err()
	case qctx.Err() != nil:
		return LinkError{What: "the destination's database did not answer in time", Side: SideDest, Fix: []string{"Check that it is up, then test again."}}
	}
	msg := err.Error()
	f := read(c, Facts{}, place, clientText(msg))
	if strings.Contains(msg, "certificate verify failed") {
		// psql says only that the check failed. When this machine reaches the
		// source too, the certificate itself says why.
		cctx, cancel := context.WithTimeout(ctx, 4*time.Second)
		defer cancel()
		cert, _ := Local{}.Certificate(cctx, net.JoinHostPort(host, strconv.Itoa(port)), "")
		f = certFault(c, place, cert)
	}
	return LinkError{What: f.what, Fix: f.fix, Side: f.side, Raw: msg}
}

// linkAccepted reports whether the source answered the login itself, which
// it does only once the encryption was agreed as asked. A role that does not
// exist is a server that asks for no password (trust).
func linkAccepted(msg string) bool {
	return strings.Contains(msg, "password authentication failed") ||
		strings.Contains(msg, `role "`+pglive.ReplRole+`" does not exist`)
}
