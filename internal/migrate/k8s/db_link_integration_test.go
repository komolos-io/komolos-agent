//go:build pgintegration

package k8s

// The live copy with the source's certificate checked. Needs what
// TestLiveDatabase needs, with ssl = on at the source, a certificate for
// "localhost" only, and:
//
//	KOMOLOS_PG_CA=ca.crt KOMOLOS_PG_OTHER_CA=other.crt

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/komolos-io/komolos-agent/internal/setup"
	"github.com/komolos-io/komolos-agent/internal/ui"
)

const tlsDB = "komolos_tls"

func tlsSQL(t *testing.T, port, db, sql string) string {
	t.Helper()
	out, err := exec.Command("psql", "-X", "-w", "-q", "-At", "-v", "ON_ERROR_STOP=1", "-h", "127.0.0.1", "-p", port, "-U", "postgres", "-d", db, "-c", sql).CombinedOutput()
	if err != nil {
		t.Fatalf("%s: %v: %s", sql, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestLiveDatabaseCertificate(t *testing.T) {
	bin, ca, other := os.Getenv("KOMOLOS_FAKE_KUBECTL"), os.Getenv("KOMOLOS_PG_CA"), os.Getenv("KOMOLOS_PG_OTHER_CA")
	if bin == "" || ca == "" || other == "" {
		t.Skip("KOMOLOS_FAKE_KUBECTL, KOMOLOS_PG_CA or KOMOLOS_PG_OTHER_CA not set")
	}
	const src, dst = "55432", "55433"
	made := "SELECT (SELECT count(*) FROM pg_publication) + (SELECT count(*) FROM pg_replication_slots) + (SELECT count(*) FROM pg_roles WHERE rolname LIKE 'komolos%')"
	caFile := tlsSQL(t, dst, "postgres", "SHOW data_directory") + "/" + caName

	cases := []struct {
		name, mode, ca, endpoint string
		fails                    string // "" when the copy should work
	}{
		{"certificate and name", setup.TLSFull, ca, "localhost:" + src, ""},
		{"certificate, node address", setup.TLSCA, ca, "", ""},
		{"encrypted only", setup.TLSRequire, "", "", ""},
		{"another server's certificate", setup.TLSFull, other, "localhost:" + src, "not by the CA certificate given"},
		{"another name", setup.TLSFull, ca, "127.0.0.1:" + src, "is for localhost, not 127.0.0.1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, p := range []string{src, dst} {
				tlsSQL(t, p, "postgres", "DROP DATABASE IF EXISTS "+tlsDB+" WITH (FORCE)")
				tlsSQL(t, p, "postgres", "CREATE DATABASE "+tlsDB)
				t.Cleanup(func() { tlsSQL(t, p, "postgres", "DROP DATABASE IF EXISTS "+tlsDB+" WITH (FORCE)") })
			}
			tlsSQL(t, src, tlsDB, "CREATE TABLE a (id serial PRIMARY KEY, v text); INSERT INTO a(v) SELECT md5(g::text) FROM generate_series(1,50000) g")
			link, err := NewDBLink(tc.mode, tc.ca, tc.endpoint)
			if err != nil {
				t.Fatal(err)
			}
			c := &Config{Source: Kubectl{Binary: bin, Context: "offshore", readOnly: true}, Dest: Kubectl{Binary: bin, Context: "onshore"},
				Options: Options{Namespace: "shop"}, Wait: time.Minute, UI: ui.New(os.Stdout), PollInterval: 300 * time.Millisecond,
				DBEndpoint: tc.endpoint, DBLink: link}
			db := &Database{Engine: "postgresql", Workload: "StatefulSet/postgres", SourcePod: "postgres-0", Container: "postgres",
				DestPod: "postgres-0", User: "postgres", Name: tlsDB, Port: 5432, podLabels: map[string]string{"app": "postgres"}, srcNS: "shop", dstNS: "shop"}
			ctx := context.Background()
			err = c.syncDatabase(ctx, db, c.UI)
			if tc.fails != "" {
				if err == nil || !strings.Contains(err.Error(), tc.fails) {
					t.Fatalf("got %v, want %q", err, tc.fails)
				}
				// Before any clean-up: nothing was made on the source.
				if n := tlsSQL(t, src, tlsDB, made); n != "0" {
					t.Errorf("%s things made on the source although the certificate was refused", n)
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				if on := tlsSQL(t, src, tlsDB, "SELECT bool_and(s.ssl) FROM pg_stat_replication JOIN pg_stat_ssl s USING (pid)"); on != "t" {
					t.Error("the copy's connection is not encrypted")
				}
				conn := tlsSQL(t, dst, tlsDB, "SELECT regexp_replace(subconninfo, 'password=\\S+', '') FROM pg_subscription")
				if !strings.Contains(conn, "sslmode="+tc.mode) {
					t.Error(conn)
				}
				if err := c.cutover(ctx, db, nil, c.UI); err != nil || db.Verified != "match" {
					t.Fatalf("%v %s", err, db.Verified)
				}
			}
			c.dropSubscription(db)
			c.cleanupSource(db)
			if n := tlsSQL(t, src, tlsDB, made); n != "0" {
				t.Errorf("%s things left on the source", n)
			}
			if n := tlsSQL(t, dst, tlsDB, "SELECT count(*) FROM pg_subscription"); n != "0" {
				t.Errorf("%s subscriptions left on the destination", n)
			}
			if _, err := os.Stat(caFile); !os.IsNotExist(err) {
				t.Errorf("%s was left on the destination", caFile)
			}
		})
	}
}
