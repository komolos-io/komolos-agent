package main

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"strings"
	"testing"

	"github.com/komolos-io/komolos-agent/internal/sessions"
	"github.com/komolos-io/komolos-agent/internal/ui"
)

type fakeStages struct {
	migrated  [][]string
	collected [][]string
	answer    error
	files     map[string]bool
}

func (f *fakeStages) stages() stages {
	return stages{
		migrate: func(_ context.Context, args []string, in io.Reader) error {
			if _, ok := in.(*bufio.Reader); !ok {
				panic("migration must read from the shared reader")
			}
			f.migrated = append(f.migrated, args)
			return f.answer
		},
		collect: func(_ context.Context, args []string) error {
			f.collected = append(f.collected, args)
			return nil
		},
		exists: func(p string) bool { return f.files[p] },
	}
}

func kube(name string, st sessions.Status) sessions.Session {
	return sessions.Session{Provider: sessions.Kubernetes, Name: name, Status: st, Detail: "server " + name + ".example:6443"}
}

func kubeChoice() *sessions.Choice {
	r := &sessions.Report{Sessions: []sessions.Session{
		{Provider: sessions.AWS, Name: "prod", Status: sessions.Active},
		kube("eks-prod", sessions.Unverified), kube("lagos", sessions.Unverified), kube("old", sessions.Expired),
	}}
	return &sessions.Choice{Kind: "session", Session: r.Sessions[1], Report: r}
}

func runNext(t *testing.T, f *fakeStages, c *sessions.Choice, input, kubeconfig string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	err := f.stages().next(context.Background(), ui.Plain(&out), bufio.NewReader(strings.NewReader(input)), c, kubeconfig)
	return out.String(), err
}

func TestNextKubernetesHandsOverToMigrate(t *testing.T) {
	f := &fakeStages{}
	out, err := runNext(t, f, kubeChoice(), "1\nshop\n", "k.yaml")
	if err != nil {
		t.Fatal(err)
	}
	want := "--from eks-prod --to lagos -n shop --kubeconfig k.yaml"
	if len(f.migrated) != 1 || strings.Join(f.migrated[0], " ") != want {
		t.Fatalf("migrate args %v, want %q\n%s", f.migrated, want, out)
	}
	// The source and the AWS account are not offered as destinations.
	if strings.Contains(out, "eks-prod.example") || strings.Contains(out, " prod ") || !strings.Contains(out, "old") {
		t.Errorf("destinations:\n%s", out)
	}
}

func TestNextKubernetesByNameAndDeclined(t *testing.T) {
	f := &fakeStages{answer: errReported{errNotApplied}}
	out, err := runNext(t, f, kubeChoice(), "lagos\nshop\n", "")
	if err != nil {
		t.Fatalf("declining the plan is not an error: %v", err)
	}
	if strings.Join(f.migrated[0], " ") != "--from eks-prod --to lagos -n shop" {
		t.Errorf("args %v", f.migrated)
	}
	if !strings.Contains(out, "Nothing was written") || !strings.Contains(out, "--migrate k8s --from eks-prod --to lagos -n shop") {
		t.Errorf("output:\n%s", out)
	}
}

func TestNextKubernetesStopsWithoutAnswers(t *testing.T) {
	for _, input := range []string{"", "9\n", "1\n\n"} {
		f := &fakeStages{}
		if _, err := runNext(t, f, kubeChoice(), input, ""); err != nil || len(f.migrated) != 0 {
			t.Errorf("input %q: migrated %v, err %v", input, f.migrated, err)
		}
	}
	// Only one context: nowhere to move to.
	c := kubeChoice()
	c.Report.Sessions = c.Report.Sessions[:2]
	f := &fakeStages{}
	out, _ := runNext(t, f, c, "1\nshop\n", "")
	if len(f.migrated) != 0 || !strings.Contains(out, "only Kubernetes context") {
		t.Errorf("single context: %v\n%s", f.migrated, out)
	}
}

func TestNextServers(t *testing.T) {
	f := &fakeStages{files: map[string]bool{"hosts.txt": true}}
	if _, err := runNext(t, f, &sessions.Choice{Kind: "ssh"}, "hosts.txt\n", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := runNext(t, f, &sessions.Choice{Kind: "ssh"}, "web1 root@db1:2222\n", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := runNext(t, f, &sessions.Choice{Kind: "ssh"}, "\n", ""); err != nil {
		t.Fatal(err)
	}
	got := []string{}
	for _, a := range f.collected {
		got = append(got, strings.Join(a, " "))
	}
	if strings.Join(got, " | ") != "--targets hosts.txt | --host web1 --host root@db1:2222" {
		t.Errorf("collect args: %v", got)
	}
}

func TestNextCloudAccountSaysWhatIsMissing(t *testing.T) {
	f := &fakeStages{}
	c := &sessions.Choice{Kind: "session", Session: sessions.Session{Provider: sessions.Azure, Name: "Contoso"}}
	out, err := runNext(t, f, c, "", "")
	if err != nil || len(f.migrated)+len(f.collected) != 0 || !strings.Contains(out, "not in this build yet for Azure") {
		t.Errorf("err %v\n%s", err, out)
	}
}
