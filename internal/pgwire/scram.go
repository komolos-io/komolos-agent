package pgwire

import (
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"strconv"
	"strings"
)

// scram is the client side of SCRAM-SHA-256 (RFC 5802, RFC 7677), without
// channel binding. PostgreSQL takes the user from the startup message, so
// the user sent here is empty.
type scram struct {
	user, password, nonce string
	clientFirstBare       string
	salted                []byte
	authMessage           string
}

func newScram(user, password string) *scram {
	var b [18]byte
	rand.Read(b[:])
	return &scram{user: user, password: password, nonce: base64.StdEncoding.EncodeToString(b[:])}
}

// first is the client-first-message: no channel binding ("n,,").
func (s *scram) first() string {
	s.clientFirstBare = "n=" + s.user + ",r=" + s.nonce
	return "n,," + s.clientFirstBare
}

// final answers the server-first-message with the proof.
func (s *scram) final(serverFirst string) (string, error) {
	var nonce, salt string
	iter := 0
	for _, f := range strings.Split(serverFirst, ",") {
		k, v, _ := strings.Cut(f, "=")
		switch k {
		case "r":
			nonce = v
		case "s":
			salt = v
		case "i":
			iter, _ = strconv.Atoi(v)
		}
	}
	if !strings.HasPrefix(nonce, s.nonce) || len(nonce) == len(s.nonce) {
		return "", errors.New("the server's sign-in answer does not match (nonce)")
	}
	saltB, err := base64.StdEncoding.DecodeString(salt)
	if err != nil || len(saltB) == 0 {
		return "", errors.New("the server sent a salt this client cannot read")
	}
	if iter < 1 || iter > 10_000_000 {
		return "", errors.New("the server asked for an iteration count out of range")
	}
	s.salted, err = pbkdf2.Key(sha256.New, s.password, saltB, iter, sha256.Size)
	if err != nil {
		return "", err
	}
	clientKey := mac(s.salted, "Client Key")
	stored := sha256.Sum256(clientKey)
	noProof := "c=biws,r=" + nonce
	s.authMessage = s.clientFirstBare + "," + serverFirst + "," + noProof
	sig := mac(stored[:], s.authMessage)
	proof := make([]byte, len(clientKey))
	for i := range clientKey {
		proof[i] = clientKey[i] ^ sig[i]
	}
	return noProof + ",p=" + base64.StdEncoding.EncodeToString(proof), nil
}

// verify checks the server's signature, so a server that does not know the
// password cannot pretend to.
func (s *scram) verify(serverFinal string) error {
	if e, ok := strings.CutPrefix(serverFinal, "e="); ok {
		return errors.New("sign-in refused: " + e)
	}
	v, ok := strings.CutPrefix(strings.TrimSpace(serverFinal), "v=")
	if !ok {
		return errors.New("the server's last sign-in message could not be read")
	}
	got, err := base64.StdEncoding.DecodeString(v)
	want := mac(mac(s.salted, "Server Key"), s.authMessage)
	if err != nil || subtle.ConstantTimeCompare(got, want) != 1 {
		return errors.New("the server could not prove it knows the password")
	}
	return nil
}

func mac(key []byte, msg string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(msg))
	return h.Sum(nil)
}
