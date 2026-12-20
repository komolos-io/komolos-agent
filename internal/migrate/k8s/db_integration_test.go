//go:build pgintegration

package k8s

// Run with two local PostgreSQL servers (the source with wal_level =
// logical, database shop with rows on it, an empty shop on the destination)
// and testdata/fake-kubectl, which maps the offshore and onshore contexts
// onto them:
//
//	KOMOLOS_FAKE_KUBECTL=$PWD/internal/migrate/k8s/testdata/fake-kubectl \
//	go test -tags pgintegration -run TestLiveDatabase -v ./internal/migrate/k8s

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/komolos-io/komolos-agent/internal/ui"
)

func TestLiveDatabase(t *testing.T) {
	bin := os.Getenv("KOMOLOS_FAKE_KUBECTL")
	if bin == "" {
		t.Skip("KOMOLOS_FAKE_KUBECTL not set")
	}
	c := &Config{
		Source:       Kubectl{Binary: bin, Context: "offshore", readOnly: true},
		Dest:         Kubectl{Binary: bin, Context: "onshore"},
		Options:      Options{Namespace: "shop"},
		Wait:         time.Minute,
		UI:           ui.New(os.Stdout),
		PollInterval: time.Second,
	}
	db := &Database{Engine: "postgresql", Workload: "StatefulSet/postgres", SourcePod: "postgres-0", Container: "postgres",
		DestPod: "postgres-0", User: "postgres", Name: "shop", Port: 5432,
		podLabels: map[string]string{"app": "postgres"}, srcNS: "shop", dstNS: "shop"}
	ctx := context.Background()
	if _, err := db.check(ctx, c.Source); err != nil {
		t.Fatal(err)
	}
	defer c.cleanupSource(db)
	if err := c.syncDatabase(ctx, db, c.UI); err != nil {
		t.Fatal(err)
	}
	time.Sleep(3 * time.Second) // keep writing while in sync
	writer := Object{"kind": "Deployment", "metadata": Object{"name": "shop-writer", "annotations": map[string]any{replicasAnno: "1"}},
		"spec": Object{"replicas": 0, "selector": Object{"matchLabels": Object{"app": "shop-writer"}}}}
	if err := c.cutover(ctx, db, []Object{writer}, c.UI); err != nil {
		t.Fatal(err)
	}
	if db.Verified != "match" {
		t.Fatalf("verify: %s %+v", db.Verified, db.Tables)
	}
	t.Logf("paused %.2fs, %d sequences, %d tables, changes during copy %d", db.PauseSeconds, db.Sequences, len(db.Tables), db.ChangesDuring)
}
