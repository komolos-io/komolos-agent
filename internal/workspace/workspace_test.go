package workspace

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/komolos-io/komolos-agent/internal/dbcheck"
)

func TestWriteYAML(t *testing.T) {
	now := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	s := sample(now)
	var b bytes.Buffer
	if err := Write(&b, s); err != nil {
		t.Fatal(err)
	}
	got := b.String()
	if strings.Contains(got, "SENTINEL-PW") {
		t.Fatal("password in komolos.yaml")
	}
	for _, want := range []string{
		"schema_version: \"0.3\"\n",
		"parts:\n  - id: \"a1b2c3\"\n",
		"    stage: \"plan\"\n",
		"    source:\n      kind: \"database\"\n      hosts:\n        - \"db1\"\n      database: \"postgresql://app@db1:5432/shop\"\n",
		"    scope:\n      kind: \"database\"\n      items:\n        - \"shop\"\n",
		"    checks:\n      - name: \"Change streaming\"\n        status: \"fail\"\n        detail: \"wal_level is \\\"replica\\\": a: b\"\n",
		"        source_change: true\n",
		"    plan:\n      - where: \"source\"\n        text: \"Publish: x\"\n",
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
	p := NewPart(time.Now())
	p.Source = Source{Kind: "kubernetes", Name: "eks-prod"}
	if err := Update(dir, "dev", p, time.Now()); err != nil {
		t.Fatal(err)
	}
	if !Exists(dir) || Describe(dir) != "1 source: kubernetes eks-prod" {
		t.Errorf("describe %q", Describe(dir))
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Errorf("leftover files: %v", entries)
	}
}

func sample(now time.Time) *State {
	s := New("v0.4.0-dev", now)
	p := Part{ID: "a1b2c3", Updated: now, Stage: StagePlan}
	src, _ := dbcheck.Parse("postgresql://app:SENTINEL-PW@db1:5432/shop")
	p.Source = Source{Kind: "database", Database: src.String(), Engine: "postgresql", Version: "16.4", Hosts: []string{"db1"}}
	p.Scope = &Scope{Kind: "database", Items: []string{"shop"}}
	p.Destination = &Destination{Kind: "database", Database: "postgresql://lagos-db:5432/shop"}
	p.Checks = []dbcheck.Check{{Name: "Change streaming", Status: dbcheck.Fail, Detail: `wal_level is "replica": a: b`, Fix: "set it", SourceChange: true}}
	p.Plan = []dbcheck.Step{{Where: "source", Text: "Publish: x"}}
	p.Next = "Copy is not in this build yet.\nSecond line"
	s.Parts = append(s.Parts, p, Part{ID: "d4e5f6", Updated: now, Stage: StageSource, Source: Source{Kind: "kubernetes", Name: "eks-prod"}})
	return s
}

func TestReadRoundTrip(t *testing.T) {
	now := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	s := sample(now)
	var b bytes.Buffer
	if err := Write(&b, s); err != nil {
		t.Fatal(err)
	}
	got, err := Read(bytes.NewReader(b.Bytes()))
	if err != nil {
		t.Fatalf("%v\n%s", err, b.String())
	}
	var again bytes.Buffer
	if err := Write(&again, got); err != nil {
		t.Fatal(err)
	}
	if again.String() != b.String() {
		t.Errorf("round trip changed the file:\n%s\n---\n%s", b.String(), again.String())
	}
	if len(got.Parts) != 2 || got.Parts[0].Checks[0].Detail != `wal_level is "replica": a: b` || !got.Parts[0].Checks[0].SourceChange {
		t.Errorf("parts %+v", got.Parts)
	}
}

func TestReadVersion01(t *testing.T) {
	old := `# komolos.yaml
schema_version: "0.1"
agent: "dev"
created: "2026-12-20T09:00:00Z"
updated: "2026-12-20T09:01:00Z"
stage: "scope"
source:
  kind: "kubernetes"
  name: "eks-prod"
scope:
  kind: "namespace"
  items:
    - "shop"
`
	s, err := Read(strings.NewReader(old))
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Parts) != 1 || s.Parts[0].Source.Name != "eks-prod" || s.Parts[0].Scope.Items[0] != "shop" || s.Parts[0].Stage != StageScope {
		t.Errorf("%+v", s)
	}
}

func TestReadRefusesOtherYAML(t *testing.T) {
	for _, in := range []string{"parts:\n  - id: \"a\"\n   stage: \"x\"\n", "a b: c\n"} {
		if _, err := Read(strings.NewReader(in)); err == nil {
			t.Errorf("read %q", in)
		}
	}
}

// Jobs in one run save their own parts at the same time; every save is kept.
func TestUpdateConcurrentJobs(t *testing.T) {
	dir := t.TempDir()
	var wg sync.WaitGroup
	for j := 0; j < 8; j++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p := NewPart(time.Now())
			p.Source = Source{Kind: "database", Database: fmt.Sprintf("db%d", j)}
			for _, st := range Stages {
				p.Stage = st
				if err := Update(dir, "dev", p, time.Now()); err != nil {
					t.Error(err)
				}
			}
		}()
	}
	wg.Wait()
	s, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Parts) != 8 {
		t.Fatalf("%d parts", len(s.Parts))
	}
	for _, p := range s.Parts {
		if p.Stage != Stages[len(Stages)-1] {
			t.Errorf("%s at %s", p.ID, p.Stage)
		}
	}
}

// Two terminals on the same move: separate processes, each saving its own
// part over and over, while the jobs panel reads. Neither loses the other's
// part, and no read or save fails.
func TestUpdateTwoProcesses(t *testing.T) {
	if dir := os.Getenv("KOMOLOS_TEST_WRITER_DIR"); dir != "" {
		p := &Part{ID: os.Getenv("KOMOLOS_TEST_WRITER_ID"), Source: Source{Kind: "servers"}}
		for i := 0; i < 40; i++ {
			p.Next = fmt.Sprint(i)
			if err := Update(dir, "dev", p, time.Now()); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
		}
		os.Exit(0)
	}
	dir := t.TempDir()
	var cmds []*exec.Cmd
	for _, id := range []string{"one", "two", "three"} {
		c := exec.Command(os.Args[0], "-test.run=^TestUpdateTwoProcesses$")
		c.Env = append(os.Environ(), "KOMOLOS_TEST_WRITER_DIR="+dir, "KOMOLOS_TEST_WRITER_ID="+id)
		c.Stderr = os.Stderr
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		cmds = append(cmds, c)
	}
	done, reads := make(chan struct{}), make(chan error, 1)
	go func() {
		for {
			select {
			case <-done:
				reads <- nil
				return
			default:
			}
			if _, err := Load(dir); err != nil {
				reads <- err
				return
			}
		}
	}()
	for _, c := range cmds {
		if err := c.Wait(); err != nil {
			t.Error(err)
		}
	}
	close(done)
	if err := <-reads; err != nil {
		t.Errorf("reading during saves: %v", err)
	}
	s, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, p := range s.Parts {
		got[p.ID] = p.Next
	}
	if len(got) != 3 || got["one"] != "39" || got["two"] != "39" || got["three"] != "39" {
		t.Errorf("parts %v", got)
	}
	if _, err := os.Stat(LockPath(dir)); !os.IsNotExist(err) {
		t.Errorf("lock left behind: %v", err)
	}
}

func TestLockWaitsThenGivesUp(t *testing.T) {
	dir := t.TempDir()
	old := LockWait
	LockWait = 150 * time.Millisecond
	defer func() { LockWait = old }()
	if err := os.WriteFile(LockPath(dir), []byte("komolos-agent pid 1 on other\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := Update(dir, "dev", NewPart(time.Now()), time.Now())
	if err == nil || !strings.Contains(err.Error(), "pid 1 on other") {
		t.Fatalf("got %v", err)
	}
	// A lock left by a run that died long ago is taken over.
	past := time.Now().Add(-time.Hour)
	os.Chtimes(LockPath(dir), past, past)
	if err := Update(dir, "dev", NewPart(time.Now()), time.Now()); err != nil {
		t.Fatal(err)
	}
}
