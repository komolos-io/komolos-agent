//go:build pgintegration

package main

import (
	"os"
	"strings"
	"testing"

	"github.com/komolos-io/komolos-agent/internal/workspace"
)

// A server move whose address asks for the source's certificate to be
// checked. Needs what TestServerCopy needs, with ssl = on at the source, a
// certificate for "localhost" only, and KOMOLOS_PG_CA and
// KOMOLOS_PG_OTHER_CA.
func TestServerCopyCertificate(t *testing.T) {
	src, dst := itServers(t)
	ca, other := os.Getenv("KOMOLOS_PG_CA"), os.Getenv("KOMOLOS_PG_OTHER_CA")
	if ca == "" || other == "" {
		t.Skip("KOMOLOS_PG_CA and KOMOLOS_PG_OTHER_CA not set")
	}
	itSetup(t, src, dst)
	named := strings.Replace(src, "127.0.0.1", "localhost", 1) + "/" + itDB + "?sslmode=verify-full&sslrootcert=" + ca

	// Refused, then stopped: the wrong authority, then the wrong name.
	out, part := itRun(t, src, dst, named+"\n1\n1\n"+dst+"\n\n"+other+"\n3\n127.0.0.1\n2\n"+ca+"\n4\n")
	for _, want := range []string{"not by the CA", "is for localhost, not 127.0.0.1", "Use localhost as the address", "Nothing was changed"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q", want)
		}
	}
	if part.Run != nil || part.Stage == workspace.StageSync {
		t.Error("the copy started although the certificate was refused")
	}
	if n := itPSQL(t, src, itDB, "SELECT (SELECT count(*) FROM pg_publication) + (SELECT count(*) FROM pg_replication_slots) + (SELECT count(*) FROM pg_roles WHERE rolname LIKE 'komolos%')"); n != "0" {
		t.Errorf("%s things made on the source", n)
	}
	if n := itPSQL(t, dst, "postgres", "SELECT (SELECT count(*) FROM pg_subscription) + (SELECT count(*) FROM pg_database WHERE datname = '"+itDB+"')"); n != "0" {
		t.Errorf("%s things made on the destination", n)
	}

	// The wrong file first, then the right one: moved.
	out, part = itRun(t, src, dst, named+"\n1\n1\n"+dst+"\n\n/nowhere/ca.crt\n2\n"+ca+"\n2\n"+itDB+"\ncutover "+itDB+"\n")
	if !strings.Contains(out, "there is no CA certificate at /nowhere/ca.crt") || !strings.Contains(out, "certificate and name are checked") {
		t.Error("the check is not shown")
	}
	if part.Run == nil || part.Run.Result != "moved" || part.Run.Verified != "match" {
		t.Fatalf("not moved: %+v", part.Run)
	}
	itLeftovers(t, src, dst)
}
