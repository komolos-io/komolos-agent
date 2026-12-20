package workspace

import (
	"bytes"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/komolos-io/komolos-agent/internal/dbcheck"
)

func TestWriteYAML(t *testing.T) {
	now := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	s := New("v0.4.0-dev", now)
	s.Stage = StagePlan
	src, _ := dbcheck.Parse("postgresql://app:SENTINEL-PW@db1:5432/shop")
	s.Source = Source{Kind: "database", Database: src.String(), Engine: "postgresql", Version: "16.4"}
	s.Scope = &Scope{Kind: "database", Items: []string{"shop"}}
	s.Destination = &Destination{Kind: "database", Database: "postgresql://lagos-db:5432/shop"}
	s.Checks = []dbcheck.Check{{Name: "Change streaming", Status: dbcheck.Fail, Detail: `wal_level is "replica"`, Fix: "set it", SourceChange: true}}
	s.Plan = []dbcheck.Step{{Where: "source", Text: "Publish: x"}}
	var b bytes.Buffer
	if err := Write(&b, s); err != nil {
		t.Fatal(err)
	}
	got := b.String()
	if strings.Contains(got, "SENTINEL-PW") {
		t.Fatal("password in komolos.yaml")
	}
	for _, want := range []string{
		"schema_version: \"0.1\"\n",
		"stage: \"plan\"\n",
		"source:\n  kind: \"database\"\n  database: \"postgresql://app@db1:5432/shop\"\n",
		"scope:\n  kind: \"database\"\n  items:\n    - \"shop\"\n",
		"checks:\n  - name: \"Change streaming\"\n    status: \"fail\"\n    detail: \"wal_level is \\\"replica\\\"\"\n",
		"    source_change: true\n",
		"plan:\n  - where: \"source\"\n    text: \"Publish: x\"\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
}

func TestSaveAndDescribe(t *testing.T) {
	dir := t.TempDir() + "/move"
	if Exists(dir) || Describe(dir) != "" {
		t.Fatal("empty dir")
	}
	s := New("dev", time.Now())
	s.Source = Source{Kind: "kubernetes", Name: "eks-prod"}
	if err := Save(dir, s, time.Now()); err != nil {
		t.Fatal(err)
	}
	if !Exists(dir) || Describe(dir) != "kubernetes eks-prod" {
		t.Errorf("describe %q", Describe(dir))
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Errorf("leftover files: %v", entries)
	}
}
