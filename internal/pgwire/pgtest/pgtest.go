// Package pgtest is a stand-in PostgreSQL server for tests: it signs in
// with SCRAM-SHA-256 or trust, as the real one does, and answers each
// query from a function. It is not a database.
package pgtest

import (
	"bufio"
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"io"
	"net"
	"strings"
)

// Server answers on connections handed to Serve.
type Server struct {
	// Password, when set, is asked for with SCRAM-SHA-256; empty is trust.
	Password string
	// Params are sent on sign-in (server_version and the like).
	Params map[string]string
	// Answer returns the rows of a query, or an error message.
	Answer func(q string) (cols []string, rows [][]string, errMsg string)
	// Startup, when set, is given the startup message's settings.
	Startup func(map[string]string)
}

// Listen serves on a TCP address until the listener is closed.
func (s *Server) Listen(l net.Listener) {
	for {
		c, err := l.Accept()
		if err != nil {
			return
		}
		go s.Serve(c)
	}
}

// Serve talks to one client.
func (s *Server) Serve(c net.Conn) {
	defer c.Close()
	r := bufio.NewReader(c)
	readN := func() []byte {
		var l [4]byte
		if _, err := io.ReadFull(r, l[:]); err != nil {
			return nil
		}
		n := int(binary.BigEndian.Uint32(l[:])) - 4
		if n < 0 || n > 1<<20 {
			return nil
		}
		b := make([]byte, n)
		io.ReadFull(r, b)
		return b
	}
	readMsg := func() (byte, []byte) {
		t, err := r.ReadByte()
		if err != nil {
			return 0, nil
		}
		return t, readN()
	}
	send := func(t byte, body []byte) {
		b := []byte{t}
		b = binary.BigEndian.AppendUint32(b, uint32(len(body)+4))
		c.Write(append(b, body...))
	}
	auth := func(code uint32, rest []byte) {
		send('R', append(binary.BigEndian.AppendUint32(nil, code), rest...))
	}
	start := readN()
	if len(start) >= 4 && binary.BigEndian.Uint32(start) == 80877103 {
		c.Write([]byte{'N'})
		start = readN()
	}
	if len(start) < 4 {
		return
	}
	got := map[string]string{}
	kv := strings.Split(string(start[4:]), "\x00")
	for i := 0; i+1 < len(kv); i += 2 {
		got[kv[i]] = kv[i+1]
	}
	if s.Startup != nil {
		s.Startup(got)
	}
	if s.Password != "" {
		auth(10, []byte("SCRAM-SHA-256\x00\x00"))
		_, b := readMsg()
		_, rest, _ := strings.Cut(string(b), "\x00")
		if len(rest) < 4 {
			return
		}
		bare := strings.TrimPrefix(rest[4:], "n,,")
		cnonce := bare[strings.Index(bare, "r=")+2:]
		salt := []byte("pgtest-salt")
		first := "r=" + cnonce + "srv,s=" + base64.StdEncoding.EncodeToString(salt) + ",i=4096"
		auth(11, []byte(first))
		_, fin := readMsg()
		cf := string(fin)
		i := strings.LastIndex(cf, ",p=")
		if i < 0 {
			return
		}
		proof, _ := base64.StdEncoding.DecodeString(cf[i+3:])
		salted, _ := pbkdf2.Key(sha256.New, s.Password, salt, 4096, 32)
		hm := func(k []byte, m string) []byte { h := hmac.New(sha256.New, k); h.Write([]byte(m)); return h.Sum(nil) }
		stored := sha256.Sum256(hm(salted, "Client Key"))
		am := bare + "," + first + "," + cf[:i]
		sig := hm(stored[:], am)
		key := make([]byte, len(proof))
		for k := range proof {
			key[k] = proof[k] ^ sig[k]
		}
		if sum := sha256.Sum256(key); len(proof) != 32 || sum != stored {
			send('E', []byte("SFATAL\x00C28P01\x00Mpassword authentication failed for user \""+got["user"]+"\"\x00\x00"))
			return
		}
		auth(12, []byte("v="+base64.StdEncoding.EncodeToString(hm(hm(salted, "Server Key"), am))))
	}
	auth(0, nil)
	for k, v := range s.Params {
		send('S', []byte(k+"\x00"+v+"\x00"))
	}
	send('Z', []byte{'I'})
	for {
		t, b := readMsg()
		switch t {
		case 0, 'X':
			return
		case 'Q':
			q := strings.TrimSuffix(string(b), "\x00")
			cols, rows, msg := s.Answer(q)
			if msg != "" {
				send('E', []byte("SERROR\x00C42501\x00M"+msg+"\x00\x00"))
				send('Z', []byte{'I'})
				continue
			}
			var d []byte
			d = binary.BigEndian.AppendUint16(d, uint16(len(cols)))
			for _, col := range cols {
				d = append(append(d, col...), 0)
				d = append(d, make([]byte, 18)...)
			}
			send('T', d)
			for _, row := range rows {
				var rb []byte
				rb = binary.BigEndian.AppendUint16(rb, uint16(len(row)))
				for _, v := range row {
					rb = binary.BigEndian.AppendUint32(rb, uint32(len(v)))
					rb = append(rb, v...)
				}
				send('D', rb)
			}
			send('C', []byte("SELECT\x00"))
			send('Z', []byte{'I'})
		}
	}
}
