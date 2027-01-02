// Package pgwire is a small, read-only PostgreSQL client: enough of the
// wire protocol to sign in (trust, password, MD5 and SCRAM-SHA-256), run
// simple queries and read their rows as text. It lets komolos-agent read a
// database's numbers on a machine that has no psql.
//
// Every session it opens asks the server for read-only transactions
// (default_transaction_read_only=on), so no statement it sends can write.
// The password is used to sign in and is never returned, logged or kept in
// an error.
package pgwire

import (
	"bufio"
	"context"
	"crypto/md5"
	"crypto/tls"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"time"
)

// Config is where and how to sign in.
type Config struct {
	Host     string
	Port     int
	User     string
	Database string
	// Password is used to sign in only. It is never returned or shown.
	Password string
	// SSLMode is disable, prefer (the default), require or verify-full, as
	// in libpq. prefer and require encrypt without checking the
	// certificate; verify-full checks it and the host name.
	SSLMode string
	// Dial opens the TCP connection. Nil dials directly.
	Dial func(ctx context.Context, address string) (net.Conn, error)
	// Timeout bounds signing in. Zero is 10 seconds.
	Timeout time.Duration
}

// Address is host:port.
func (c Config) Address() string {
	port := c.Port
	if port == 0 {
		port = 5432
	}
	return net.JoinHostPort(c.Host, strconv.Itoa(port))
}

// Error is what the server said went wrong.
type Error struct {
	Severity, Code, Message, Detail, Hint string
}

func (e *Error) Error() string {
	s := e.Message
	if e.Code != "" {
		s += " (" + e.Code + ")"
	}
	return s
}

// Result is the rows of one statement, every value as text. A NULL is
// the empty string and its place in Null is true.
type Result struct {
	Columns []string
	Rows    [][]string
	Null    [][]bool
	Tag     string
}

// Conn is one signed-in session.
type Conn struct {
	c      net.Conn
	r      *bufio.Reader
	params map[string]string
	tls    bool
}

// maxMessage guards against a server that sends a length that cannot be
// right: nothing this client asks for comes near it.
const maxMessage = 32 << 20

// Connect signs in. The error says what happened without repeating the
// password.
func Connect(ctx context.Context, cfg Config) (*Conn, error) {
	if cfg.Timeout == 0 {
		cfg.Timeout = 10 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, cfg.Timeout)
	defer cancel()
	dial := cfg.Dial
	if dial == nil {
		dial = func(ctx context.Context, address string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "tcp", address)
		}
	}
	raw, err := dial(ctx, cfg.Address())
	if err != nil {
		return nil, err
	}
	c := &Conn{c: raw, params: map[string]string{}}
	stop := context.AfterFunc(ctx, func() { raw.SetDeadline(time.Unix(1, 0)) })
	defer stop()
	if err := c.start(cfg); err != nil {
		raw.Close()
		if ctx.Err() != nil {
			return nil, fmt.Errorf("no answer in %s: %w", cfg.Timeout, ctx.Err())
		}
		return nil, err
	}
	return c, nil
}

func (c *Conn) start(cfg Config) error {
	mode := cfg.SSLMode
	if mode == "" {
		mode = "prefer"
	}
	switch mode {
	case "disable", "allow":
	case "prefer", "require", "verify-ca", "verify-full":
		if err := c.upgrade(cfg, mode); err != nil {
			return err
		}
	default:
		return fmt.Errorf("sslmode %q is not one of disable, prefer, require, verify-full", mode)
	}
	c.r = bufio.NewReader(c.c)
	// Startup: protocol 3.0, then name and value pairs, then an empty name.
	var b []byte
	b = binary.BigEndian.AppendUint32(b, 196608)
	for _, kv := range [][2]string{
		{"user", cfg.User}, {"database", cfg.Database},
		{"application_name", "komolos-agent"},
		{"default_transaction_read_only", "on"},
		{"client_encoding", "UTF8"},
	} {
		if kv[1] != "" {
			b = append(append(append(append(b, kv[0]...), 0), kv[1]...), 0)
		}
	}
	b = append(b, 0)
	if err := c.send(0, b); err != nil {
		return err
	}
	if err := c.auth(cfg); err != nil {
		return err
	}
	for {
		t, body, err := c.recv()
		if err != nil {
			return err
		}
		switch t {
		case 'Z':
			return nil
		case 'S':
			k, v := cstring(body)
			c.params[k], _ = cstring(v)
		case 'E':
			return parseError(body)
		}
	}
}

// upgrade asks for TLS. prefer goes on without it when the server says no.
func (c *Conn) upgrade(cfg Config, mode string) error {
	req := binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint32(nil, 8), 80877103)
	if _, err := c.c.Write(req); err != nil {
		return err
	}
	var one [1]byte
	if _, err := io.ReadFull(c.c, one[:]); err != nil {
		return err
	}
	switch one[0] {
	case 'N':
		if mode == "prefer" {
			return nil
		}
		return errors.New("the server does not offer TLS, and sslmode is " + mode)
	case 'S':
	default:
		return errors.New("the server did not answer a TLS request as PostgreSQL does")
	}
	conf := &tls.Config{ServerName: cfg.Host, MinVersion: tls.VersionTLS12}
	if mode == "prefer" || mode == "require" {
		conf.InsecureSkipVerify = true // as libpq: encrypted, certificate not checked
	}
	t := tls.Client(c.c, conf)
	if err := t.Handshake(); err != nil {
		return fmt.Errorf("TLS: %w", err)
	}
	c.c, c.tls = t, true
	return nil
}

func (c *Conn) auth(cfg Config) error {
	var sc *scram
	for {
		t, body, err := c.recv()
		if err != nil {
			return err
		}
		if t == 'E' {
			return parseError(body)
		}
		if t != 'R' || len(body) < 4 {
			return fmt.Errorf("unexpected message %q while signing in", t)
		}
		code, rest := binary.BigEndian.Uint32(body), body[4:]
		switch code {
		case 0:
			return nil
		case 3:
			if cfg.Password == "" {
				return errors.New("the server asks for a password and none was given")
			}
			err = c.send('p', append([]byte(cfg.Password), 0))
		case 5:
			if cfg.Password == "" {
				return errors.New("the server asks for a password and none was given")
			}
			if len(rest) < 4 {
				return errors.New("the server sent a short MD5 request")
			}
			err = c.send('p', append([]byte(md5Password(cfg.User, cfg.Password, rest[:4])), 0))
		case 10:
			if cfg.Password == "" {
				return errors.New("the server asks for a password and none was given")
			}
			if !hasMechanism(rest, "SCRAM-SHA-256") {
				return errors.New("the server offers no sign-in this client knows")
			}
			sc = newScram("", cfg.Password)
			first := sc.first()
			m := append([]byte("SCRAM-SHA-256"), 0)
			m = binary.BigEndian.AppendUint32(m, uint32(len(first)))
			err = c.send('p', append(m, first...))
		case 11:
			if sc == nil {
				return errors.New("the server continued a sign-in that was not started")
			}
			final, ferr := sc.final(string(rest))
			if ferr != nil {
				return ferr
			}
			err = c.send('p', []byte(final))
		case 12:
			if sc == nil {
				return errors.New("the server finished a sign-in that was not started")
			}
			if err := sc.verify(string(rest)); err != nil {
				return err
			}
		case 2, 7, 8, 9:
			return errors.New("the server wants Kerberos, GSSAPI or SSPI, which this client does not do")
		default:
			return fmt.Errorf("the server wants sign-in method %d, which this client does not know", code)
		}
		if err != nil {
			return err
		}
	}
}

func hasMechanism(list []byte, want string) bool {
	for _, m := range strings.Split(string(list), "\x00") {
		if m == want {
			return true
		}
	}
	return false
}

func md5Password(user, password string, salt []byte) string {
	a := md5.Sum([]byte(password + user))
	h := md5.Sum(append([]byte(hex.EncodeToString(a[:])), salt...))
	return "md5" + hex.EncodeToString(h[:])
}

// Param is a setting the server reported on sign-in, such as
// server_version.
func (c *Conn) Param(k string) string { return c.params[k] }

// TLS reports whether the session is encrypted.
func (c *Conn) TLS() bool { return c.tls }

// Query runs sql, which may hold several statements, and returns each
// statement's rows. A server error ends it and is returned.
func (c *Conn) Query(ctx context.Context, sql string) ([]Result, error) {
	stop := context.AfterFunc(ctx, func() { c.c.SetDeadline(time.Unix(1, 0)) })
	defer stop()
	if dl, ok := ctx.Deadline(); ok {
		c.c.SetDeadline(dl)
		defer c.c.SetDeadline(time.Time{})
	}
	if err := c.send('Q', append([]byte(sql), 0)); err != nil {
		return nil, err
	}
	var out []Result
	var cur *Result
	var qerr error
	for {
		t, body, err := c.recv()
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, err
		}
		switch t {
		case 'T':
			cur = &Result{Columns: rowDescription(body)}
		case 'D':
			if cur == nil {
				cur = &Result{}
			}
			vals, nulls, err := dataRow(body)
			if err != nil {
				return nil, err
			}
			cur.Rows = append(cur.Rows, vals)
			cur.Null = append(cur.Null, nulls)
		case 'C':
			if cur == nil {
				cur = &Result{}
			}
			cur.Tag, _ = cstring(body)
			out = append(out, *cur)
			cur = nil
		case 'I':
			out = append(out, Result{})
		case 'E':
			if qerr == nil {
				qerr = parseError(body)
			}
		case 'Z':
			return out, qerr
		}
	}
}

// Close says goodbye and closes the connection.
func (c *Conn) Close() error {
	c.send('X', nil)
	return c.c.Close()
}

func (c *Conn) send(t byte, body []byte) error {
	var b []byte
	if t != 0 {
		b = append(b, t)
	}
	b = binary.BigEndian.AppendUint32(b, uint32(len(body)+4))
	_, err := c.c.Write(append(b, body...))
	return err
}

func (c *Conn) recv() (byte, []byte, error) {
	var head [5]byte
	if _, err := io.ReadFull(c.r, head[:]); err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return 0, nil, errors.New("the server closed the connection")
		}
		return 0, nil, err
	}
	n := int(binary.BigEndian.Uint32(head[1:])) - 4
	if n < 0 || n > maxMessage {
		return 0, nil, errors.New("the server sent a message this client cannot read")
	}
	body := make([]byte, n)
	if _, err := io.ReadFull(c.r, body); err != nil {
		return 0, nil, err
	}
	return head[0], body, nil
}

func cstring(b []byte) (string, []byte) {
	for i, x := range b {
		if x == 0 {
			return string(b[:i]), b[i+1:]
		}
	}
	return string(b), nil
}

func parseError(b []byte) error {
	e := &Error{}
	for len(b) > 0 && b[0] != 0 {
		f := b[0]
		var v string
		v, b = cstring(b[1:])
		switch f {
		case 'S':
			e.Severity = v
		case 'C':
			e.Code = v
		case 'M':
			e.Message = v
		case 'D':
			e.Detail = v
		case 'H':
			e.Hint = v
		}
	}
	return e
}

func rowDescription(b []byte) []string {
	if len(b) < 2 {
		return nil
	}
	n := int(binary.BigEndian.Uint16(b))
	b = b[2:]
	cols := make([]string, 0, n)
	for i := 0; i < n && len(b) > 0; i++ {
		var name string
		name, b = cstring(b)
		cols = append(cols, name)
		if len(b) < 18 {
			break
		}
		b = b[18:]
	}
	return cols
}

func dataRow(b []byte) ([]string, []bool, error) {
	if len(b) < 2 {
		return nil, nil, errors.New("short row")
	}
	n := int(binary.BigEndian.Uint16(b))
	b = b[2:]
	vals, nulls := make([]string, n), make([]bool, n)
	for i := 0; i < n; i++ {
		if len(b) < 4 {
			return nil, nil, errors.New("short row")
		}
		l := int(int32(binary.BigEndian.Uint32(b)))
		b = b[4:]
		if l < 0 {
			nulls[i] = true
			continue
		}
		if l > len(b) {
			return nil, nil, errors.New("short row")
		}
		vals[i], b = string(b[:l]), b[l:]
	}
	return vals, nulls, nil
}
