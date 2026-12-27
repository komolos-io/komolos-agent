package k8s

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/komolos-io/komolos-agent/internal/dbdetect"
)

// App is what runs in one namespace of a cluster: enough to recognise it by.
type App struct {
	Name string
	// Programs counts deployments, stateful sets and daemon sets; Scheduled
	// counts cron jobs.
	Programs, Scheduled int
	// Databases names the engines recognised by their images.
	Databases []string
	// Storage is the disk its volumes ask for, in bytes.
	Storage int64
}

// appKinds is the one read ListApps makes.
const appKinds = "deployments,statefulsets,daemonsets,cronjobs,persistentvolumeclaims"

// systemNamespace reports a namespace that Kubernetes or a cloud provider
// runs for itself. Its contents belong to the cluster, not to an app.
func systemNamespace(ns string) bool {
	for _, p := range []string{"kube-", "gke-", "gmp-", "amazon-", "aws-", "azure-", "aks-", "calico-", "tigera-", "cattle-", "openshift-"} {
		if strings.HasPrefix(ns, p) {
			return true
		}
	}
	return false
}

// ListApps reads what runs on a cluster, one App for each namespace with
// something in it, the largest first. hidden counts the system namespaces
// left out. It is one read; nothing is changed.
func ListApps(ctx context.Context, k Kubectl) (apps []App, hidden int, err error) {
	k.readOnly = true
	var out bytes.Buffer
	if err := k.Run(ctx, nil, &out, "get", appKinds, "--all-namespaces", "-o", "json"); err != nil {
		return nil, 0, err
	}
	var l struct {
		Items []Object `json:"items"`
	}
	if err := json.Unmarshal(out.Bytes(), &l); err != nil {
		return nil, 0, fmt.Errorf("the cluster's answer could not be read: %w", err)
	}
	by, system := map[string]*App{}, map[string]bool{}
	for _, o := range l.Items {
		ns := str(o, "metadata", "namespace")
		if systemNamespace(ns) {
			system[ns] = true
			continue
		}
		a := by[ns]
		if a == nil {
			a = &App{Name: ns}
			by[ns] = a
		}
		switch str(o, "kind") {
		case "PersistentVolumeClaim":
			a.Storage += quantity(str(o, "spec", "resources", "requests", "storage"))
		case "CronJob":
			a.Scheduled++
		default:
			a.Programs++
			for _, c := range list(o, "spec", "template", "spec", "containers") {
				cm, _ := c.(map[string]any)
				image, _ := cm["image"].(string)
				if e := dbdetect.MatchImage(image); e != "" && !slices.Contains(a.Databases, e) {
					a.Databases = append(a.Databases, e)
				}
			}
		}
	}
	for _, a := range by {
		sort.Strings(a.Databases)
		apps = append(apps, *a)
	}
	sort.Slice(apps, func(i, j int) bool {
		if apps[i].Programs != apps[j].Programs {
			return apps[i].Programs > apps[j].Programs
		}
		return apps[i].Name < apps[j].Name
	})
	return apps, len(system), nil
}

// quantity reads a Kubernetes storage size ("20Gi", "1T", "500M") in bytes,
// 0 when it is not one.
func quantity(s string) int64 {
	units := []struct {
		suffix string
		n      float64
	}{{"Ki", 1 << 10}, {"Mi", 1 << 20}, {"Gi", 1 << 30}, {"Ti", 1 << 40}, {"Pi", 1 << 50}, {"k", 1e3}, {"M", 1e6}, {"G", 1e9}, {"T", 1e12}, {"P", 1e15}}
	mult := 1.0
	for _, u := range units {
		if strings.HasSuffix(s, u.suffix) {
			s, mult = strings.TrimSuffix(s, u.suffix), u.n
			break
		}
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || v < 0 {
		return 0
	}
	return int64(v * mult)
}
