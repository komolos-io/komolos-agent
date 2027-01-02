package pgwire

import (
	"bufio"
	"context"
	"crypto/hmac"
	"crypto/md5"
	"crypto/pbkdf2"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

// The example exchange in RFC 7677, section 3.
func TestScramRFC7677(t *testing.T) {
	s := &scram{user: "user", password: "pencil", nonce: "rOprNGfwEbeRWgbNEkqO"}
	if got := s.first(); got != "n,,n=user,r=rOprNGfwEbeRWgbNEkqO" {
		t.Fatalf("first = %q", got)
	}
	final, err := s.final("r=rOprNGfwEbeRWgbNEkqO%hvYDpWUa2RaTCAfuxFIlj)hNlF$k0,s=W22ZaJ0SNY7soEsUEjb6gQ==,i=4096")
	if err != nil {
		t.Fatal(err)
	}
	want := "c=biws,r=rOprNGfwEbeRWgbNEkqO%hvYDpWUa2RaTCAfuxFIlj)hNlF$k0,p=dHzbZapWIk4jUhN+Ute9ytag9zjfMHgsqmmiz7AndVQ="
	if final != want {
		t.Fatalf("final =\n %s\nwant\n %s", final, want)
	}
	if err := s.verify("v=6rriTRBi23WpRR/wtup+mMhUZUn/dB5nLTJRsjl95G4="); err != nil {
		t.Fatal(err)
	}
	if err := s.verify("v=AAAATRBi23WpRR/wtup+mMhUZUn/dB5nLTJRsjl95G4="); err == nil {
		t.Fatal("a wrong server signature was accepted")
	}
}

func TestScramRefusesAForeignNonce(t *testing.T) {
	s := &scram{password: "x", nonce: "abc"}
	s.first()
	if _, err := s.final("r=zzz123,s=W22ZaJ0SNY7soEsUEjb6gQ==,i=4096"); err == nil {
		t.Fatal("a nonce that does not start with ours was accepted")
	}
}

// server is a stand-in PostgreSQL that checks a password as the real one
// does, then answers queries from a table.
type server struct {
	method   string // trust, password, md5, scram
	user     string
	password string
	tls      byte // the answer to an SSL request: 'N' here
	answers  map[string][]Result
	failing  map[string]string
	gotStart map[string]string
}

func (s *server) serve(t *testing.T, c net.Conn) {
	defer c.Close()
	r := bufio.NewReader(c)
	readN := func() []byte {
		var l [4]byte
		if _, err := io.ReadFull(r, l[:]); err != nil {
			return nil
		}
		b := make([]byte, binary.BigEndian.Uint32(l[:])-4)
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
	fail := func(msg string) {
		send('E', []byte("SFATAL\x00C28P01\x00M"+msg+"\x00\x00"))
	}
	start := readN()
	if len(start) >= 4 && binary.BigEndian.Uint32(start) == 80877103 {
		c.Write([]byte{s.tls})
		start = readN()
	}
	if len(start) < 4 {
		return
	}
	s.gotStart = map[string]string{}
	kv := strings.Split(string(start[4:]), "\x00")
	for i := 0; i+1 < len(kv); i += 2 {
		s.gotStart[kv[i]] = kv[i+1]
	}
	switch s.method {
	case "password":
		auth(3, nil)
		if _, b := readMsg(); strings.TrimSuffix(string(b), "\x00") != s.password {
			fail("password authentication failed for user \"" + s.user + "\"")
			return
		}
	case "md5":
		salt := []byte{1, 2, 3, 4}
		auth(5, salt)
		a := md5.Sum([]byte(s.password + s.user))
		h := md5.Sum(append([]byte(hex.EncodeToString(a[:])), salt...))
		if _, b := readMsg(); strings.TrimSuffix(string(b), "\x00") != "md5"+hex.EncodeToString(h[:]) {
			fail("password authentication failed for user \"" + s.user + "\"")
			return
		}
	case "scram":
		auth(10, []byte("SCRAM-SHA-256-PLUS\x00SCRAM-SHA-256\x00\x00"))
		_, b := readMsg()
		mech, rest, _ := strings.Cut(string(b), "\x00")
		if mech != "SCRAM-SHA-256" {
			fail("wrong mechanism " + mech)
			return
		}
		clientFirst := rest[4:]
		bare := strings.TrimPrefix(clientFirst, "n,,")
		cnonce := bare[strings.Index(bare, "r=")+2:]
		salt := []byte("saltsaltsalt")
		serverFirst := "r=" + cnonce + "SERVERNONCE,s=" + base64.StdEncoding.EncodeToString(salt) + ",i=4096"
		auth(11, []byte(serverFirst))
		_, fin := readMsg()
		clientFinal := string(fin)
		i := strings.LastIndex(clientFinal, ",p=")
		noProof, proofB64 := clientFinal[:i], clientFinal[i+3:]
		proof, _ := base64.StdEncoding.DecodeString(proofB64)
		salted, _ := pbkdf2.Key(sha256.New, s.password, salt, 4096, 32)
		hm := func(k []byte, m string) []byte { h := hmac.New(sha256.New, k); h.Write([]byte(m)); return h.Sum(nil) }
		stored := sha256.Sum256(hm(salted, "Client Key"))
		authMsg := bare + "," + serverFirst + "," + noProof
		sig := hm(stored[:], authMsg)
		key := make([]byte, len(proof))
		for i := range proof {
			key[i] = proof[i] ^ sig[i]
		}
		if got := sha256.Sum256(key); len(proof) != 32 || got != stored {
			fail("password authentication failed for user \"" + s.user + "\"")
			return
		}
		auth(12, []byte("v="+base64.StdEncoding.EncodeToString(hm(hm(salted, "Server Key"), authMsg))))
	}
	auth(0, nil)
	send('S', []byte("server_version\x0016.4\x00"))
	send('K', make([]byte, 8))
	send('Z', []byte{'I'})
	for {
		typ, b := readMsg()
		switch typ {
		case 'X', 0:
			return
		case 'Q':
			q := strings.TrimSuffix(string(b), "\x00")
			if msg, ok := s.failing[q]; ok {
				send('E', []byte("SERROR\x00C42501\x00M"+msg+"\x00\x00"))
				send('Z', []byte{'I'})
				continue
			}
			for _, res := range s.answers[q] {
				var d []byte
				d = binary.BigEndian.AppendUint16(d, uint16(len(res.Columns)))
				for _, col := range res.Columns {
					d = append(append(d, col...), 0)
					d = append(d, make([]byte, 18)...)
				}
				send('T', d)
				for ri, row := range res.Rows {
					var rb []byte
					rb = binary.BigEndian.AppendUint16(rb, uint16(len(row)))
					for ci, v := range row {
						if res.Null != nil && res.Null[ri][ci] {
							rb = binary.BigEndian.AppendUint32(rb, 0xffffffff)
							continue
						}
						rb = binary.BigEndian.AppendUint32(rb, uint32(len(v)))
						rb = append(rb, v...)
					}
					send('D', rb)
				}
				send('C', []byte("SELECT 1\x00"))
			}
			send('Z', []byte{'I'})
		}
	}
}

func (s *server) dial(t *testing.T) func(context.Context, string) (net.Conn, error) {
	return func(context.Context, string) (net.Conn, error) {
		a, b := net.Pipe()
		go s.serve(t, b)
		return a, nil
	}
}

func TestSignInEachWay(t *testing.T) {
	for _, method := range []string{"trust", "password", "md5", "scram"} {
		t.Run(method, func(t *testing.T) {
			s := &server{method: method, user: "app", password: "s3cret!", tls: 'N',
				answers: map[string][]Result{"select 1": {{Columns: []string{"?column?"}, Rows: [][]string{{"1"}}}}}}
			c, err := Connect(context.Background(), Config{Host: "db", User: "app", Database: "shop", Password: "s3cret!", Dial: s.dial(t)})
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			if s.gotStart["default_transaction_read_only"] != "on" {
				t.Fatalf("the session was not asked to be read-only: %v", s.gotStart)
			}
			if s.gotStart["database"] != "shop" || s.gotStart["user"] != "app" {
				t.Fatalf("startup = %v", s.gotStart)
			}
			if c.Param("server_version") != "16.4" {
				t.Fatalf("server_version = %q", c.Param("server_version"))
			}
			res, err := c.Query(context.Background(), "select 1")
			if err != nil || len(res) != 1 || res[0].Rows[0][0] != "1" {
				t.Fatalf("query = %+v, %v", res, err)
			}
		})
	}
}

func TestAWrongPasswordIsRefusedAndNotRepeated(t *testing.T) {
	for _, method := range []string{"password", "md5", "scram"} {
		s := &server{method: method, user: "app", password: "right", tls: 'N'}
		_, err := Connect(context.Background(), Config{Host: "db", User: "app", Password: "wrong-pw", Dial: s.dial(t)})
		var pe *Error
		if !errors.As(err, &pe) || pe.Code != "28P01" {
			t.Fatalf("%s: err = %v", method, err)
		}
		if strings.Contains(err.Error(), "wrong-pw") {
			t.Fatalf("%s: the error repeats the password: %v", method, err)
		}
	}
}

func TestRequireRefusesAServerWithoutTLS(t *testing.T) {
	s := &server{method: "trust", tls: 'N'}
	_, err := Connect(context.Background(), Config{Host: "db", User: "app", SSLMode: "require", Dial: s.dial(t)})
	if err == nil || !strings.Contains(err.Error(), "does not offer TLS") {
		t.Fatalf("err = %v", err)
	}
}

func TestQueryReadsNullsAndServerErrors(t *testing.T) {
	s := &server{method: "trust", tls: 'N',
		answers: map[string][]Result{"q": {
			{Columns: []string{"a", "b"}, Rows: [][]string{{"x", ""}}, Null: [][]bool{{false, true}}},
			{Columns: []string{"c"}, Rows: [][]string{{"3"}, {"4"}}},
		}},
		failing: map[string]string{"bad": "permission denied for table secrets"}}
	c, err := Connect(context.Background(), Config{Host: "db", User: "app", Dial: s.dial(t)})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	res, err := c.Query(context.Background(), "q")
	if err != nil || len(res) != 2 || !res[0].Null[0][1] || len(res[1].Rows) != 2 {
		t.Fatalf("res = %+v, %v", res, err)
	}
	_, err = c.Query(context.Background(), "bad")
	var pe *Error
	if !errors.As(err, &pe) || pe.Code != "42501" {
		t.Fatalf("err = %v", err)
	}
	// The session goes on after an error.
	if _, err := c.Query(context.Background(), "q"); err != nil {
		t.Fatal(err)
	}
}

func TestConnectGivesUpOnASilentServer(t *testing.T) {
	dial := func(context.Context, string) (net.Conn, error) {
		a, b := net.Pipe()
		go func() { io.Copy(io.Discard, b) }()
		return a, nil
	}
	start := time.Now()
	_, err := Connect(context.Background(), Config{Host: "db", SSLMode: "disable", Dial: dial, Timeout: 200 * time.Millisecond})
	if err == nil || time.Since(start) > 3*time.Second {
		t.Fatalf("err = %v after %s", err, time.Since(start))
	}
}
