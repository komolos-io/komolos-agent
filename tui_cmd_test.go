package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/komolos-io/komolos-agent/internal/sessions"
	"github.com/komolos-io/komolos-agent/internal/tui"
	"github.com/komolos-io/komolos-agent/internal/workspace"
)

// The full-screen interface runs the same flow, through a job.
var _ term = (*tui.Job)(nil)
var _ saver = (*tui.Job)(nil)

// answerJob answers each question the job asks, in order, by its text:
// "#2" picks the second option, anything else is typed.
func answerJob(t *testing.T, j *tui.Job, done <-chan error, answers ...string) error {
	t.Helper()
	last := 0
	for _, a := range answers {
		deadline := time.Now().Add(3 * time.Second)
		for {
			if q, opts, n := j.Question(); n > last {
				k := 0
				if strings.HasPrefix(a, "#") {
					k = int(a[1] - '0')
					if k > len(opts) {
						t.Fatalf("%q has %d options", q, len(opts))
					}
				}
				if j.Answer(k, a) {
					last = n
					break
				}
			}
			select {
			case err := <-done:
				t.Fatalf("flow ended before %q: %v", a, err)
			default:
			}
			if time.Now().After(deadline) {
				t.Fatalf("no question for %q", a)
			}
			time.Sleep(2 * time.Millisecond)
		}
	}
	select {
	case err := <-done:
		return err
	case <-time.After(3 * time.Second):
		t.Fatal("flow did not end")
	}
	return nil
}

func TestDatabaseFlowInAJob(t *testing.T) {
	f := &fakes{listening: func(string) bool { return true }, dbReply: map[string]string{"psql": pgOut}}
	ctx := context.Background()
	j := tui.NewJob(ctx, "A database")
	done := make(chan error, 1)
	go func() {
		done <- jobFlow(ctx, j, &sessions.Choice{Kind: "database", Report: report()}, f.st(), "/no/such/komolos-agent", tuiConfig{dir: "move"})
	}()
	err := answerJob(t, j, done, "postgresql://app:"+secret+"@db1:5432/shop", "#1", "#1", "postgresql://lagos-db:5432/shop", "#2")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(f.stages, " "); got != "choose-source scope destination checks" {
		t.Errorf("stages %s", got)
	}
	if strings.Contains(f.yaml, secret) || !strings.Contains(f.yaml, "lagos-db") {
		t.Errorf("komolos.yaml:\n%s", f.yaml)
	}
}

func TestKubernetesCopyWaitsForTheEngineer(t *testing.T) {
	f := &fakes{}
	ctx := context.Background()
	j := tui.NewJob(ctx, "k8s eks-prod")
	done := make(chan error, 1)
	go func() {
		done <- jobFlow(ctx, j, kubeChoice(), f.st(), "/no/such/komolos-agent", tuiConfig{dir: "move", kubeconfig: "k.yaml"})
	}()
	// Namespace, destination cluster, then "Not now" for the copy step.
	if err := answerJob(t, j, done, "shop", "#1", "#2"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(f.yaml, "Not applied. To apply later: komolos-agent --migrate k8s --from eks-prod --to lagos -n shop") {
		t.Errorf("komolos.yaml:\n%s", f.yaml)
	}
	if f.stages[len(f.stages)-1] != workspace.StagePlan {
		t.Errorf("stages %v", f.stages)
	}
}
