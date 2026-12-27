package k8s

// The optional check of the source's certificate in a live PostgreSQL copy.
// Nothing here runs unless Config.DBLink is set.

import (
	"bytes"
	"context"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"crypto/x509"

	"github.com/komolos-io/komolos-agent/internal/setup"
	"github.com/komolos-io/komolos-agent/internal/ui"
)

// caName is the certificate's name in the destination database's data
// directory, which stays with the database if its pod restarts mid-copy.
const caName = "komolos-source-ca.crt"

// writeCAScript puts standard input at "$1", readable by every user in the
// pod: psql's user there is not always the database's.
const writeCAScript = `umask 022; cat > "$1"`

// DBLink asks for the copy's connection to the source to be encrypted, and
// for the source to prove who it is. The zero value changes nothing.
type DBLink struct {
	// Mode is verify-full, verify-ca or require.
	Mode string
	// CA holds the CA certificates (PEM), read by ReadCA. SystemCA uses the
	// destination image's own.
	CA       []byte
	SystemCA bool
}

// On reports whether the link was asked for.
func (l DBLink) On() bool { return l.Mode != "" }

// ReadCA reads the certificates in a PEM file on this machine. Anything else
// in the file, a private key above all, is left out, so it cannot be sent.
func ReadCA(path string) ([]byte, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	for {
		var block *pem.Block
		if block, b = pem.Decode(b); block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		if _, err := x509.ParseCertificate(block.Bytes); err != nil {
			return nil, fmt.Errorf("%s holds a certificate that cannot be read: %w", path, err)
		}
		if err := pem.Encode(&out, &pem.Block{Type: "CERTIFICATE", Bytes: block.Bytes}); err != nil {
			return nil, err
		}
	}
	if out.Len() == 0 {
		return nil, fmt.Errorf("%s holds no certificate (it should have a BEGIN CERTIFICATE line)", path)
	}
	return out.Bytes(), nil
}

// NewDBLink reads the options as typed: the encryption setting and the CA
// file on this machine, or "system". A CA alone means the full check. endpoint
// is --db-endpoint.
func NewDBLink(mode, ca, endpoint string) (DBLink, error) {
	if mode == "" && ca != "" {
		mode = setup.TLSFull
	}
	l := DBLink{Mode: mode}
	if err := (setup.Link{Mode: mode, CA: ca}).Validate(); err != nil {
		return DBLink{}, err
	}
	switch {
	case !l.On() || mode == setup.TLSRequire:
		return l, nil
	case ca == "":
		return DBLink{}, errors.New(mode + " needs --db-ca: the CA certificate that signed the source database's")
	case mode == setup.TLSFull && endpoint == "":
		return DBLink{}, errors.New("verify-full checks the source's name, so it needs --db-endpoint with the name on its certificate. Without one the destination connects to a node's address: use --db-encryption verify-ca for that")
	case ca == setup.SystemCA:
		l.SystemCA = true
		return l, nil
	}
	var err error
	l.CA, err = ReadCA(ca)
	return l, err
}

// addLink has the copy's connection made over c.DBLink. The copy asks for
// its endpoint once, before it changes the source's database, so the
// certificate goes in place and the destination's database tries the
// connection there: when that fails, the copy stops with no role,
// publication or slot made.
func (c *Config) addLink(db *Database) {
	endpoint := db.copy.Endpoint
	db.copy.Endpoint = func(ctx context.Context) (string, int, error) {
		host, port, err := endpoint(ctx)
		if err != nil {
			return "", 0, err
		}
		l := setup.Link{Mode: c.DBLink.Mode}
		switch {
		case c.DBLink.SystemCA:
			l.CA = setup.SystemCA
		case len(c.DBLink.CA) > 0:
			if l.CA, err = c.placeCA(ctx, db); err != nil {
				return "", 0, fmt.Errorf("the CA certificate could not be put in pod %s: %w", db.DestPod, err)
			}
		}
		if err := setup.CheckLink(ctx, db.copy.Dest, "pod "+db.dstNS+"/"+db.DestPod+" on "+c.Dest.Context, host, port, db.Name, l); err != nil {
			return "", 0, err
		}
		db.copy.ConnOptions = l.Options()
		return host, port, nil
	}
}

// placeCA writes the certificate into the destination database's data
// directory and returns its path there.
func (c *Config) placeCA(ctx context.Context, db *Database) (string, error) {
	dir, err := db.copy.Dest.Query(ctx, "SHOW data_directory")
	if err != nil {
		return "", err
	}
	if !strings.HasPrefix(dir, "/") {
		return "", fmt.Errorf("the data directory %q is not a path", dir)
	}
	path := strings.TrimRight(dir, "/") + "/" + caName
	return path, c.Dest.Run(ctx, bytes.NewReader(c.DBLink.CA), io.Discard,
		"exec", "-i", db.DestPod, "-n", db.dstNS, "--", "sh", "-c", writeCAScript, "sh", path)
}

// removeCA takes the certificate out again, once the subscription that read
// it is gone.
func (c *Config) removeCA(db *Database) {
	if len(c.DBLink.CA) == 0 || db.DestPod == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	dir, err := db.copy.Dest.Query(ctx, "SHOW data_directory")
	if err == nil {
		err = c.Dest.Run(ctx, nil, io.Discard, "exec", db.DestPod, "-n", db.dstNS, "--", "rm", "-f", strings.TrimRight(dir, "/")+"/"+caName)
	}
	if err != nil {
		c.ui().Row(ui.Warn, "Destination", "the CA certificate "+caName+" was left in the database's data directory; it is not a secret and nothing uses it now")
	}
}
