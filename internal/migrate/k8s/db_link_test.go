package k8s

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testCA(t *testing.T) (path string, cert []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Test CA"}, NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	kb, _ := x509.MarshalECPrivateKey(key)
	cert = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	path = filepath.Join(t.TempDir(), "ca.pem")
	both := append(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb}), cert...)
	if err := os.WriteFile(path, both, 0o600); err != nil {
		t.Fatal(err)
	}
	return path, cert
}

func TestReadCALeavesPrivateKeysOut(t *testing.T) {
	path, cert := testCA(t)
	b, err := ReadCA(path)
	if err != nil || string(b) != string(cert) || strings.Contains(string(b), "PRIVATE") {
		t.Errorf("%v\n%s", err, b)
	}
	none := filepath.Join(t.TempDir(), "x")
	_ = os.WriteFile(none, []byte("hello"), 0o600)
	if _, err := ReadCA(none); err == nil {
		t.Error("a file without a certificate must be refused")
	}
}

func TestNewDBLink(t *testing.T) {
	ca, _ := testCA(t)
	for _, c := range []struct{ mode, ca, endpoint, want string }{
		{"", "", "", ""},
		{"", ca, "db1:5432", "verify-full"},
		{"verify-full", "system", "db1:5432", "verify-full"},
		{"verify-ca", ca, "", "verify-ca"},
		{"require", "", "", "require"},
	} {
		l, err := NewDBLink(c.mode, c.ca, c.endpoint)
		if err != nil || l.Mode != c.want || l.On() != (c.want != "") {
			t.Errorf("%+v: %+v %v", c, l, err)
		}
	}
	for _, c := range []struct{ mode, ca, endpoint, want string }{
		{"verify-full", "", "db1:5432", "needs --db-ca"},
		{"verify-full", ca, "", "needs --db-endpoint"},
		{"verify-ca", "system", "", "only work with verify-full"},
		{"require", ca, "", "does not check"},
		{"prefer", "", "", "unknown encryption"},
		{"verify-ca", "/nowhere", "", "nowhere"},
	} {
		if _, err := NewDBLink(c.mode, c.ca, c.endpoint); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%+v: %v", c, err)
		}
	}
}

// Without the option the copy is built exactly as before: no connection
// options, and nothing placed or removed on the destination.
func TestLinkOffChangesNothing(t *testing.T) {
	c := &Config{Options: Options{Namespace: "shop"}, DBEndpoint: "db1:5432", Dest: Kubectl{Binary: "/nonexistent"}}
	db := &Database{Workload: "StatefulSet/postgres", DestPod: "postgres-0", Name: "shop"}
	cp := c.liveCopy(db)
	host, port, err := cp.Endpoint(t.Context())
	if err != nil || host != "db1" || port != 5432 || cp.ConnOptions != nil {
		t.Errorf("%s %d %v %v", host, port, err, cp.ConnOptions)
	}
	if db.Encryption != "" {
		t.Error(db.Encryption)
	}
}
