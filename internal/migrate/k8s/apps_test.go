package k8s

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestListApps(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs sh")
	}
	const cluster = `{"items":[
{"kind":"Deployment","metadata":{"namespace":"shop","name":"web"},"spec":{"template":{"spec":{"containers":[{"image":"ghcr.io/shop/web:1"}]}}}},
{"kind":"StatefulSet","metadata":{"namespace":"shop","name":"db"},"spec":{"template":{"spec":{"containers":[{"image":"postgres:16"},{"image":"postgres:16"}]}}}},
{"kind":"PersistentVolumeClaim","metadata":{"namespace":"shop","name":"d"},"spec":{"resources":{"requests":{"storage":"20Gi"}}}},
{"kind":"CronJob","metadata":{"namespace":"blog","name":"c"}},
{"kind":"DaemonSet","metadata":{"namespace":"kube-system","name":"p"}},
{"kind":"Deployment","metadata":{"namespace":"amazon-cloudwatch","name":"p"}}]}`
	bin := filepath.Join(t.TempDir(), "kubectl")
	args := bin + ".args"
	if err := os.WriteFile(bin, []byte("#!/bin/sh\necho \"$@\" >> "+args+"\ncat <<'X'\n"+cluster+"\nX\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	apps, hidden, err := ListApps(context.Background(), Kubectl{Binary: bin, Context: "eks-prod"})
	if err != nil || hidden != 2 || len(apps) != 2 {
		t.Fatalf("%+v %d %v", apps, hidden, err)
	}
	s := apps[0]
	if s.Name != "shop" || s.Programs != 2 || len(s.Databases) != 1 || s.Databases[0] != "postgresql" || s.Storage != 20<<30 || apps[1].Scheduled != 1 {
		t.Errorf("%+v", apps)
	}
	if b, _ := os.ReadFile(args); string(b) != "--context eks-prod get "+appKinds+" --all-namespaces -o json\n" {
		t.Errorf("ran %q", b)
	}
}

func TestQuantity(t *testing.T) {
	for s, want := range map[string]int64{"20Gi": 20 << 30, "1.5T": 15e11, "500M": 5e8, "1024": 1024, "": 0, "x": 0, "-1Gi": 0} {
		if got := quantity(s); got != want {
			t.Errorf("%q: %d, want %d", s, got, want)
		}
	}
}
