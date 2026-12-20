package dbcheck

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net"
	"strings"
	"time"
)

// Dial opens a TCP connection. Tests replace it.
type Dial func(ctx context.Context, address string) (net.Conn, error)

// NetDial is the real Dial, with a 5-second timeout.
func NetDial(ctx context.Context, address string) (net.Conn, error) {
	d := net.Dialer{Timeout: 5 * time.Second}
	return d.DialContext(ctx, "tcp", address)
}

// Probe is what answered at an address, learned without signing in.
type Probe struct {
	Reachable bool   `json:"reachable"`
	Engine    Engine `json:"engine,omitempty"`
	Version   string `json:"version,omitempty"`
	TLS       string `json:"tls,omitempty"` // "offered", "not offered", or empty when unknown
	// How names how the engine was recognised.
	How   string `json:"how,omitempty"`
	Error string `json:"error,omitempty"`
}

// Identify works out which engine listens at t, without credentials:
// PostgreSQL answers an SSL request with one byte, MySQL and MariaDB send a
// greeting with their version. For other engines only the open port is
// known. When t names no port, each engine's default port is tried in turn.
func Identify(ctx context.Context, dial Dial, t *Target) Probe {
	if t.Port != 0 {
		p := probe(ctx, dial, *t)
		if p.Engine != "" && (t.Engine == "" || t.Engine == MySQL && p.Engine == MariaDB) {
			t.Engine = p.Engine
		}
		return p
	}
	var last Probe
	for _, e := range probeOrder {
		c := *t
		c.Engine, c.Port = e, e.DefaultPort()
		p := probe(ctx, dial, c)
		if p.Reachable {
			t.Port = c.Port
			t.Engine = p.Engine
			if t.Engine == "" {
				t.Engine = e
			}
			return p
		}
		last = p
	}
	return last
}

func probe(ctx context.Context, dial Dial, t Target) Probe {
	conn, err := dial(ctx, t.Address())
	if err != nil {
		return Probe{Error: shortNetError(err)}
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	p := Probe{Reachable: true}
	switch t.Engine {
	case PostgreSQL, "":
		// SSLRequest: length 8, code 80877103. A PostgreSQL server answers
		// 'S' or 'N' and nothing else.
		if t.Engine == "" {
			if mysqlGreeting(conn, &p) {
				return p
			}
		}
		req := make([]byte, 8)
		binary.BigEndian.PutUint32(req[0:4], 8)
		binary.BigEndian.PutUint32(req[4:8], 80877103)
		if _, err := conn.Write(req); err == nil {
			b := make([]byte, 1)
			if _, err := io.ReadFull(conn, b); err == nil && (b[0] == 'S' || b[0] == 'N') {
				p.Engine, p.How = PostgreSQL, "answered a PostgreSQL SSL request"
				p.TLS = map[byte]string{'S': "offered", 'N': "not offered"}[b[0]]
			}
		}
	case MySQL, MariaDB:
		mysqlGreeting(conn, &p)
	default:
		p.How = "port open; the engine is taken from the address"
	}
	return p
}

// mysqlGreeting reads the handshake a MySQL or MariaDB server sends first.
func mysqlGreeting(conn net.Conn, p *Probe) bool {
	conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	defer conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	head := make([]byte, 4)
	if _, err := io.ReadFull(conn, head); err != nil {
		return false
	}
	n := int(head[0]) | int(head[1])<<8 | int(head[2])<<16
	if n < 2 || n > 1<<16 {
		return false
	}
	body := make([]byte, n)
	if _, err := io.ReadFull(conn, body); err != nil {
		return false
	}
	switch body[0] {
	case 10: // protocol 10 handshake
		v, _, _ := bytes.Cut(body[1:], []byte{0})
		p.Version = string(v)
		p.Engine, p.How = MySQL, "sent a MySQL greeting"
		if strings.Contains(strings.ToLower(p.Version), "mariadb") {
			p.Engine, p.How = MariaDB, "sent a MariaDB greeting"
			p.Version = strings.TrimPrefix(p.Version, "5.5.5-")
		}
		return true
	case 0xff: // error packet, e.g. this host is not allowed to connect
		p.Engine, p.How = MySQL, "sent a MySQL error packet"
		if len(body) > 3 {
			p.Error = firstLine(string(body[3:]))
		}
		return true
	}
	return false
}

func shortNetError(err error) string {
	s := err.Error()
	for _, k := range []string{"connection refused", "no such host", "i/o timeout", "network is unreachable", "no route to host"} {
		if strings.Contains(s, k) {
			return k
		}
	}
	return firstLine(s)
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	if len(s) > 160 {
		s = s[:160] + "…"
	}
	return s
}
