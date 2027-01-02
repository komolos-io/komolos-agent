package estate

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/komolos-io/komolos-agent/internal/dbdetect"
	"github.com/komolos-io/komolos-agent/internal/sessions"
)

// Kubernetes: one read of every namespace's pods, StatefulSets,
// Deployments, Services and volume claims per context, then what
// metrics-server says each pod uses. Pods are grouped into the database
// they belong to (an operator's cluster, a StatefulSet, a Deployment),
// and each database is given the Service that reaches its primary and the
// Secret its password is kept in. Secrets are not read.

type kobj struct {
	Kind     string `json:"kind"`
	Metadata struct {
		Name            string            `json:"name"`
		Namespace       string            `json:"namespace"`
		Labels          map[string]string `json:"labels"`
		OwnerReferences []struct {
			Kind string `json:"kind"`
			Name string `json:"name"`
		} `json:"ownerReferences"`
		CreationTimestamp time.Time `json:"creationTimestamp"`
	} `json:"metadata"`
	Spec   json.RawMessage `json:"spec"`
	Status json.RawMessage `json:"status"`
}

type kenv struct {
	Name      string `json:"name"`
	Value     string `json:"value"`
	ValueFrom *struct {
		SecretKeyRef *struct {
			Name string `json:"name"`
			Key  string `json:"key"`
		} `json:"secretKeyRef"`
	} `json:"valueFrom"`
}

type kcontainer struct {
	Name  string `json:"name"`
	Image string `json:"image"`
	Ports []struct {
		ContainerPort int    `json:"containerPort"`
		Name          string `json:"name"`
	} `json:"ports"`
	Env       []kenv `json:"env"`
	Resources struct {
		Requests map[string]string `json:"requests"`
		Limits   map[string]string `json:"limits"`
	} `json:"resources"`
}

type kpod struct {
	kobj
	spec struct {
		NodeName   string       `json:"nodeName"`
		Containers []kcontainer `json:"containers"`
		Volumes    []struct {
			PersistentVolumeClaim *struct {
				ClaimName string `json:"claimName"`
			} `json:"persistentVolumeClaim"`
		} `json:"volumes"`
	}
	status struct {
		Phase             string `json:"phase"`
		ContainerStatuses []struct {
			Name         string `json:"name"`
			Ready        bool   `json:"ready"`
			RestartCount int    `json:"restartCount"`
			State        struct {
				Waiting *struct {
					Reason string `json:"reason"`
				} `json:"waiting"`
			} `json:"state"`
		} `json:"containerStatuses"`
	}
	db     *kcontainer
	engine string
}

type ksvc struct {
	kobj
	spec struct {
		Type     string            `json:"type"`
		Selector map[string]string `json:"selector"`
		Ports    []struct {
			Name       string          `json:"name"`
			Port       int             `json:"port"`
			TargetPort json.RawMessage `json:"targetPort"`
		} `json:"ports"`
	}
	status struct {
		LoadBalancer struct {
			Ingress []struct {
				IP       string `json:"ip"`
				Hostname string `json:"hostname"`
			} `json:"ingress"`
		} `json:"loadBalancer"`
	}
}

type kpvc struct {
	kobj
	spec struct {
		StorageClassName *string `json:"storageClassName"`
		Resources        struct {
			Requests map[string]string `json:"requests"`
		} `json:"resources"`
	}
	status struct {
		Capacity map[string]string `json:"capacity"`
	}
}

type kset struct {
	kobj
	status struct {
		Replicas      int `json:"replicas"`
		ReadyReplicas int `json:"readyReplicas"`
	}
}

// engineOfImage is the database an image runs, with the operators' own
// images, which are not named after the engine.
func engineOfImage(image string) string {
	if e := dbdetect.MatchImage(image); e != "" {
		return e
	}
	low := strings.ToLower(image)
	for _, s := range []string{"/spilo-", "crunchy-postgres", "cloudnative-pg/postgresql", "postgres-operator/postgres"} {
		if strings.Contains(low, s) {
			return "postgresql"
		}
	}
	return ""
}

// kubeRead is what one context returned.
type kubeRead struct {
	pods  []*kpod
	svcs  []*ksvc
	pvcs  map[string]*kpvc // namespace/name
	sets  map[string]*kset // kind/namespace/name
	items int
}

func parseKube(b []byte) (*kubeRead, error) {
	var list struct {
		Items []json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal(b, &list); err != nil {
		return nil, fmt.Errorf("kubectl's answer could not be read: %w", err)
	}
	r := &kubeRead{pvcs: map[string]*kpvc{}, sets: map[string]*kset{}, items: len(list.Items)}
	for _, raw := range list.Items {
		var o kobj
		if json.Unmarshal(raw, &o) != nil {
			continue
		}
		key := o.Metadata.Namespace + "/" + o.Metadata.Name
		switch o.Kind {
		case "Pod":
			p := &kpod{kobj: o}
			json.Unmarshal(o.Spec, &p.spec)
			json.Unmarshal(o.Status, &p.status)
			for i := range p.spec.Containers {
				if e := engineOfImage(p.spec.Containers[i].Image); e != "" {
					p.db, p.engine = &p.spec.Containers[i], e
					break
				}
			}
			r.pods = append(r.pods, p)
		case "Service":
			s := &ksvc{kobj: o}
			json.Unmarshal(o.Spec, &s.spec)
			json.Unmarshal(o.Status, &s.status)
			r.svcs = append(r.svcs, s)
		case "PersistentVolumeClaim":
			c := &kpvc{kobj: o}
			json.Unmarshal(o.Spec, &c.spec)
			json.Unmarshal(o.Status, &c.status)
			r.pvcs[key] = c
		case "StatefulSet", "Deployment":
			s := &kset{kobj: o}
			json.Unmarshal(o.Status, &s.status)
			r.sets[o.Kind+"/"+key] = s
		}
	}
	return r, nil
}

// kgroup is the pods of one database.
type kgroup struct {
	kind, name, ns, operator string
	label                    string // the label that tied them together
	pods                     []*kpod
}

func groupOf(p *kpod) (kind, name, operator, label string) {
	l := p.Metadata.Labels
	switch {
	case l["cnpg.io/cluster"] != "":
		return "CloudNativePG cluster", l["cnpg.io/cluster"], "cnpg", "cnpg.io/cluster=" + l["cnpg.io/cluster"]
	case l["application"] == "spilo" && l["cluster-name"] != "":
		return "Zalando Postgres cluster", l["cluster-name"], "zalando", "cluster-name=" + l["cluster-name"]
	case l["postgres-operator.crunchydata.com/cluster"] != "":
		n := l["postgres-operator.crunchydata.com/cluster"]
		return "Crunchy Postgres cluster", n, "crunchy", "postgres-operator.crunchydata.com/cluster=" + n
	}
	for _, o := range p.Metadata.OwnerReferences {
		switch o.Kind {
		case "StatefulSet":
			return "StatefulSet", o.Name, "", ""
		case "ReplicaSet":
			if h := l["pod-template-hash"]; h != "" {
				return "Deployment", strings.TrimSuffix(o.Name, "-"+h), "", ""
			}
			return "ReplicaSet", o.Name, "", ""
		}
	}
	return "Pod", p.Metadata.Name, "", ""
}

func groups(r *kubeRead) []*kgroup {
	idx := map[string]*kgroup{}
	var out []*kgroup
	for _, p := range r.pods {
		if p.db == nil {
			continue
		}
		kind, name, op, label := groupOf(p)
		key := p.Metadata.Namespace + "/" + kind + "/" + name
		g := idx[key]
		if g == nil {
			g = &kgroup{kind: kind, name: name, ns: p.Metadata.Namespace, operator: op, label: label}
			idx[key] = g
			out = append(out, g)
		}
		g.pods = append(g.pods, p)
	}
	for _, g := range out {
		sort.Slice(g.pods, func(i, j int) bool { return g.pods[i].Metadata.Name < g.pods[j].Metadata.Name })
	}
	return out
}

// selects reports whether a service's selector picks pod p.
func (s *ksvc) selects(p *kpod) bool {
	if len(s.spec.Selector) == 0 || s.Metadata.Namespace != p.Metadata.Namespace {
		return false
	}
	for k, v := range s.spec.Selector {
		if p.Metadata.Labels[k] != v {
			return false
		}
	}
	return true
}

// port is the service port that reaches container port want, or 0.
func (s *ksvc) port(c *kcontainer, want int) int {
	for _, sp := range s.spec.Ports {
		var n int
		var name string
		if json.Unmarshal(sp.TargetPort, &n) != nil {
			json.Unmarshal(sp.TargetPort, &name)
		}
		if len(sp.TargetPort) == 0 {
			n = sp.Port
		}
		if n == want || sp.Port == want {
			return sp.Port
		}
		for _, cp := range c.Ports {
			if name != "" && cp.Name == name && cp.ContainerPort == want {
				return sp.Port
			}
		}
	}
	return 0
}

// service finds the Service in front of the group's primary. Operators
// name theirs: -rw (CloudNativePG), -primary (Crunchy), the cluster's own
// name (Zalando).
func service(r *kubeRead, g *kgroup, port int) (*ksvc, int) {
	type hit struct {
		s    *ksvc
		p    int
		rank int
	}
	var hits []hit
	for _, s := range r.svcs {
		p := 0
		for _, pod := range g.pods {
			if s.selects(pod) {
				p = s.port(pod.db, port)
				break
			}
		}
		if p == 0 {
			continue
		}
		rank := 5
		switch n := s.Metadata.Name; {
		case n == g.name+"-rw", n == g.name+"-primary", g.operator == "zalando" && n == g.name:
			rank = 0
		case n == g.name:
			rank = 1
		case strings.HasSuffix(n, "-headless"), strings.HasSuffix(n, "-ro"), strings.HasSuffix(n, "-r"),
			strings.HasSuffix(n, "-repl"), strings.HasSuffix(n, "-replica"), strings.HasSuffix(n, "-replicas"):
			rank = 8
		}
		hits = append(hits, hit{s, p, rank})
	}
	if len(hits) == 0 {
		return nil, 0
	}
	sort.SliceStable(hits, func(i, j int) bool { return hits[i].rank < hits[j].rank })
	return hits[0].s, hits[0].p
}

var (
	userVars = []string{"POSTGRES_USER", "POSTGRESQL_USERNAME", "POSTGRESQL_USER", "PGUSER", "MYSQL_USER", "MARIADB_USER", "MONGO_INITDB_ROOT_USERNAME"}
	dbVars   = []string{"POSTGRES_DB", "POSTGRESQL_DATABASE", "PGDATABASE", "MYSQL_DATABASE", "MARIADB_DATABASE"}
	passVars = []string{"POSTGRES_PASSWORD", "POSTGRESQL_PASSWORD", "PGPASSWORD", "MYSQL_PASSWORD", "MARIADB_PASSWORD",
		"MYSQL_ROOT_PASSWORD", "MARIADB_ROOT_PASSWORD", "MONGO_INITDB_ROOT_PASSWORD"}
)

// login reads who signs in and where the password is kept from the
// container's environment, or from the operator's own naming. A password
// written into the pod spec itself is kept only to connect with.
func login(ctx string, g *kgroup, c *kcontainer, engine string) Login {
	var l Login
	env := func(names []string) (kenv, bool) {
		for _, n := range names {
			for _, e := range c.Env {
				if e.Name == n {
					return e, true
				}
			}
		}
		return kenv{}, false
	}
	secret := func(name, key string) {
		l.Secret = &SecretRef{Kind: Kubernetes, Context: ctx, Namespace: g.ns, Name: name, Key: key}
		l.PasswordIn = "secret " + g.ns + "/" + name + " (" + key + ")"
	}
	switch g.operator {
	case "cnpg":
		l.User, l.Database = "app", "app"
		secret(g.name+"-app", "password")
		return l
	case "crunchy":
		l.User, l.Database = g.name, g.name
		secret(g.name+"-pguser-"+g.name, "password")
		return l
	case "zalando":
		l.User, l.Database = "postgres", "postgres"
		secret("postgres."+g.name+".credentials.postgresql.acid.zalan.do", "password")
		return l
	}
	if e, ok := env(userVars); ok && e.Value != "" {
		l.User = e.Value
	}
	if e, ok := env(dbVars); ok && e.Value != "" {
		l.Database = e.Value
	}
	if e, ok := env(passVars); ok {
		switch {
		case e.ValueFrom != nil && e.ValueFrom.SecretKeyRef != nil:
			secret(e.ValueFrom.SecretKeyRef.Name, e.ValueFrom.SecretKeyRef.Key)
		case e.Value != "":
			l.Secret = &SecretRef{Kind: Kubernetes, Context: ctx, Namespace: g.ns, inline: e.Value}
			l.PasswordIn = "the pod spec (" + e.Name + ", in plain text)"
		}
	}
	if engine == "postgresql" && l.User == "" {
		l.User = "postgres" // the image's default
	}
	if engine == "postgresql" && l.Database == "" {
		l.Database = l.User
	}
	return l
}

// kubeDatabases turns what a context returned into databases.
func kubeDatabases(r *kubeRead, s sessions.Session, now time.Time) []Database {
	var out []Database
	for _, g := range groups(r) {
		p0 := g.pods[0]
		c := p0.db
		port := 0
		for _, cp := range c.Ports {
			if cp.ContainerPort != 0 {
				port = cp.ContainerPort
				break
			}
		}
		if port == 0 {
			port = map[string]int{"postgresql": 5432, "mysql": 3306, "mariadb": 3306, "mongodb": 27017, "sqlserver": 1433, "oracle": 1521}[p0.engine]
		}
		d := Database{
			Engine: p0.engine, Version: imageVersion(c.Image), Name: g.name, Kind: g.kind, Seen: now,
			Place: Place{Kind: Kubernetes, Login: s.Name, Cluster: s.Account, Server: strings.TrimPrefix(s.Detail, "server "),
				Namespace: g.ns, Workload: workloadName(g)},
			Login: login(s.Name, g, c, p0.engine),
		}
		if g.label != "" {
			d.How = append(d.How, "pods labelled "+g.label)
		}
		d.How = append(d.How, "image "+shortImage(c.Image)+" in pod "+p0.Metadata.Name)

		// Pods, readiness and restarts.
		ready, restarts, reason := 0, 0, ""
		nodes := map[string]bool{}
		for _, p := range g.pods {
			ok := p.status.Phase == "Running"
			for _, cs := range p.status.ContainerStatuses {
				restarts += cs.RestartCount
				if cs.Name == p.db.Name {
					ok = ok && cs.Ready
					if cs.State.Waiting != nil && reason == "" {
						reason = cs.State.Waiting.Reason
					}
				}
			}
			if ok {
				ready++
			}
			if p.spec.NodeName != "" {
				nodes[p.spec.NodeName] = true
			}
		}
		total := len(g.pods)
		if set := r.sets[workloadKind(g.kind)+"/"+g.ns+"/"+g.name]; set != nil && set.status.Replicas > total {
			total = set.status.Replicas
		}
		d.Place.Nodes = sortedKeys(nodes)
		d.Healthy = ready == total && total > 0
		switch {
		case d.Healthy:
			d.Status = "running"
		case ready > 0:
			d.Status = "degraded"
		case reason != "":
			d.Status = reason
		default:
			d.Status = strings.ToLower(p0.status.Phase)
		}
		d.Facts = append(d.Facts, Fact{"Pods", fmt.Sprintf("%d of %d ready", ready, total), -1})
		if restarts > 0 {
			d.Facts = append(d.Facts, Fact{"Restarts", strconv.Itoa(restarts), -1})
		}
		if len(nodes) > 0 {
			d.Facts = append(d.Facts, Fact{"Nodes", strings.Join(d.Place.Nodes, ", "), -1})
		}
		d.Facts = append(d.Facts, Fact{"Image", shortImage(c.Image), -1})
		if v := resources(c.Resources.Requests["cpu"], c.Resources.Limits["cpu"], true); v != "" {
			d.Facts = append(d.Facts, Fact{"CPU", v, -1})
		}
		if v := resources(c.Resources.Requests["memory"], c.Resources.Limits["memory"], false); v != "" {
			d.Facts = append(d.Facts, Fact{"Memory", v, -1})
		}

		// Storage: the claim mounted by the first pod, and how many.
		var claims []*kpvc
		for _, p := range g.pods {
			for _, v := range p.spec.Volumes {
				if v.PersistentVolumeClaim != nil {
					if c := r.pvcs[p.Metadata.Namespace+"/"+v.PersistentVolumeClaim.ClaimName]; c != nil {
						claims = append(claims, c)
						break
					}
				}
			}
		}
		if len(claims) > 0 {
			c := claims[0]
			size := c.status.Capacity["storage"]
			if size == "" {
				size = c.spec.Resources.Requests["storage"]
			}
			if b, ok := quantity(size); ok {
				d.SizeBytes, d.SizeKind = int64(b), "allocated"
				v := Bytes(int64(b))
				if c.spec.StorageClassName != nil && *c.spec.StorageClassName != "" {
					v += " " + *c.spec.StorageClassName
				}
				if len(claims) > 1 {
					v += fmt.Sprintf(", %d claims", len(claims))
				}
				d.Facts = append(d.Facts, Fact{"Storage", v + " (" + c.Metadata.Name + ")", -1})
			}
		} else {
			d.Facts = append(d.Facts, Fact{"Storage", "no volume claim: data is lost when the pod goes", -1})
		}

		// The way in.
		if svc, sp := service(r, g, port); svc != nil {
			d.Route = Route{Host: svc.Metadata.Name + "." + g.ns + ".svc", Port: sp,
				Forward: "svc/" + svc.Metadata.Name, ForwardContext: s.Name, ForwardNS: g.ns}
			v := fmt.Sprintf("%s.%s:%d (%s)", svc.Metadata.Name, g.ns, sp, or(svc.spec.Type, "ClusterIP"))
			for _, in := range svc.status.LoadBalancer.Ingress {
				if h := or(in.Hostname, in.IP); h != "" {
					v += ", outside at " + h
					break
				}
			}
			d.Facts = append(d.Facts, Fact{"Service", v, -1})
		} else {
			d.Route = Route{Host: p0.Metadata.Name, Port: port, Forward: "pod/" + p0.Metadata.Name, ForwardContext: s.Name, ForwardNS: g.ns}
			d.Facts = append(d.Facts, Fact{"Service", "none found; reached through pod " + p0.Metadata.Name, -1})
		}
		if set := r.sets[workloadKind(g.kind)+"/"+g.ns+"/"+g.name]; set != nil {
			d.Facts = append(d.Facts, Fact{"Age", Age(now.Sub(set.Metadata.CreationTimestamp)), -1})
		} else if !p0.Metadata.CreationTimestamp.IsZero() {
			d.Facts = append(d.Facts, Fact{"Age", Age(now.Sub(p0.Metadata.CreationTimestamp)), -1})
		}
		d.ID = "k8s:" + s.Name + "/" + g.ns + "/" + d.Place.Workload
		out = append(out, d)
	}
	return out
}

func workloadKind(k string) string {
	switch k {
	case "StatefulSet", "Deployment":
		return k
	}
	return ""
}

func workloadName(g *kgroup) string {
	switch g.kind {
	case "StatefulSet":
		return "statefulset/" + g.name
	case "Deployment":
		return "deployment/" + g.name
	case "CloudNativePG cluster":
		return "cnpg/" + g.name
	case "Zalando Postgres cluster":
		return "zalando/" + g.name
	case "Crunchy Postgres cluster":
		return "crunchy/" + g.name
	}
	return strings.ToLower(g.kind) + "/" + g.name
}

func resources(req, lim string, cpu bool) string {
	show := func(s string) string {
		f, ok := quantity(s)
		if !ok {
			return s
		}
		if cpu {
			return Cores(f)
		}
		return Bytes(int64(f))
	}
	switch {
	case req != "" && lim != "":
		return "asks " + show(req) + ", up to " + show(lim)
	case req != "":
		return "asks " + show(req) + ", no limit"
	case lim != "":
		return "up to " + show(lim)
	}
	return ""
}

func shortImage(ref string) string {
	ref, _, _ = strings.Cut(ref, "@")
	for _, p := range []string{"docker.io/library/", "docker.io/", "registry-1.docker.io/"} {
		ref = strings.TrimPrefix(ref, p)
	}
	return ref
}

func sortedKeys(m map[string]bool) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func or(s, d string) string {
	if s == "" {
		return d
	}
	return s
}

// kubeFailure sorts a kubectl error into what the screen says.
func kubeFailure(msg string) (state, note string) {
	low := strings.ToLower(msg)
	switch {
	case strings.Contains(low, "unauthorized"), strings.Contains(low, "must be logged in"),
		strings.Contains(low, "token has expired"), strings.Contains(low, "expired"),
		strings.Contains(low, "getting credentials"), strings.Contains(low, "exec plugin"):
		return SignIn, "the login was refused: " + firstLine(msg)
	case strings.Contains(low, "unable to connect"), strings.Contains(low, "dial tcp"), strings.Contains(low, "i/o timeout"),
		strings.Contains(low, "no such host"), strings.Contains(low, "connection refused"), strings.Contains(low, "context deadline"),
		strings.Contains(low, "timeout"):
		return Failed, "the cluster did not answer from here: " + firstLine(msg)
	}
	return Failed, firstLine(msg)
}

// scanKube reads one context.
func scanKube(ctx context.Context, e Env, es *Estate, s sessions.Session) {
	id := "k8s:" + s.Name
	src := Source{ID: id, Kind: Kubernetes, Name: s.Name, Detail: kubeDetail(s), State: Scanning}
	if !s.Status.Usable() {
		src.State, src.Note = SignIn, or(s.Detail, "the login has expired")
		if len(s.SignIn) > 0 {
			src.Fix = strings.Join(s.SignIn, " ")
		}
		es.setSource(src)
		return
	}
	es.setSource(src)
	start := time.Now()
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	kinds := "pods,statefulsets,deployments,services,persistentvolumeclaims"
	args := []string{"--context", s.Name, "get", kinds, "--all-namespaces", "-o", "json", "--request-timeout=20s"}
	if e.Kubeconfig != "" {
		args = append([]string{"--kubeconfig", e.Kubeconfig}, args...)
	}
	b, line, err := e.run(ctx, id, "kubectl", args...)
	src.Ran = append(src.Ran, line)
	wide := true
	if err != nil && strings.Contains(err.Error(), "forbidden") {
		// No right to list every namespace: read the context's own.
		args = slices.DeleteFunc(args, func(a string) bool { return a == "--all-namespaces" })
		b, line, err = e.run(ctx, id, "kubectl", args...)
		src.Ran = append(src.Ran, line)
		wide = false
	}
	if err != nil {
		src.State, src.Note = kubeFailure(err.Error())
		if src.State == SignIn && len(s.SignIn) > 0 {
			src.Fix = strings.Join(s.SignIn, " ")
		}
		src.Took = time.Since(start)
		es.setSource(src)
		return
	}
	r, err := parseKube(b)
	if err != nil {
		src.State, src.Note, src.Took = Failed, err.Error(), time.Since(start)
		es.setSource(src)
		return
	}
	dbs := kubeDatabases(r, s, time.Now())
	src.State, src.Found = Read, len(dbs)
	if !wide {
		src.State, src.Note = Partial, "this login may not list every namespace; only its own was read"
	}
	src.Took = time.Since(start)
	es.found(id, dbs)
	es.setSource(src)
	if len(dbs) > 0 {
		topKube(ctx, e, es, s, wide)
	}
}

func kubeDetail(s sessions.Session) string {
	d := s.Account
	if h := strings.TrimPrefix(s.Detail, "server "); h != "" && h != s.Detail {
		d += " at " + h
	}
	return strings.TrimSpace(d)
}

// topKube adds what metrics-server says the pods use now, as one more
// point of each database's CPU and memory.
func topKube(ctx context.Context, e Env, es *Estate, s sessions.Session, wide bool) {
	id := "k8s:" + s.Name
	args := []string{"--context", s.Name, "top", "pods", "--no-headers", "--request-timeout=15s"}
	if wide {
		args = append(args, "--all-namespaces")
	}
	if e.Kubeconfig != "" {
		args = append([]string{"--kubeconfig", e.Kubeconfig}, args...)
	}
	b, line, err := e.run(ctx, id, "kubectl", args...)
	if src, ok := es.source(id); ok && !slices.Contains(src.Ran, line) {
		src.Ran = append(src.Ran, line)
		es.setSource(src)
	}
	type use struct{ cpu, mem float64 }
	pods := map[string]use{} // namespace/pod
	if err == nil {
		sc := bufio.NewScanner(bytes.NewReader(b))
		for sc.Scan() {
			f := strings.Fields(sc.Text())
			ns := ""
			if wide && len(f) >= 4 {
				ns, f = f[0], f[1:]
			}
			if len(f) < 3 {
				continue
			}
			c, _ := quantity(f[1])
			m, _ := quantity(f[2])
			pods[ns+"/"+f[0]] = use{c, m}
		}
	}
	v := es.View()
	for _, d := range v.Databases {
		if d.Place.Source != id {
			continue
		}
		if err != nil {
			es.update(d.ID, func(d *Database) {
				if d.Fact("CPU now") == "" {
					d.Facts = append(d.Facts, Fact{"CPU now", "not read: " + topFailure(err.Error()), -1})
				}
			})
			continue
		}
		var cpu, mem float64
		n := 0
		for k, u := range pods {
			ns, pod, _ := strings.Cut(k, "/")
			if (ns == d.Place.Namespace || ns == "") && belongs(pod, d) {
				cpu, mem, n = cpu+u.cpu, mem+u.mem, n+1
			}
		}
		if n == 0 {
			continue
		}
		es.update(d.ID, func(d *Database) {
			d.Series = appendPoint(d.Series, Series{Name: "cpu", Unit: "cores", Step: 15 * time.Second, From: "kubectl top"}, cpu)
			d.Series = appendPoint(d.Series, Series{Name: "memory", Unit: "bytes", Step: 15 * time.Second, From: "kubectl top"}, mem)
		})
	}
}

// belongs reports whether a pod name is one of the database's pods.
func belongs(pod string, d Database) bool {
	_, name, _ := strings.Cut(d.Place.Workload, "/")
	if !strings.HasPrefix(pod, name) {
		return false
	}
	rest := strings.TrimPrefix(pod, name)
	return rest == "" || rest[0] == '-'
}

func topFailure(msg string) string {
	if strings.Contains(msg, "Metrics API not available") || strings.Contains(msg, "metrics.k8s.io") {
		return "metrics-server is not installed in the cluster"
	}
	return firstLine(msg)
}

// appendPoint adds p to the series named like tmpl, keeping the last 60.
func appendPoint(ss []Series, tmpl Series, p float64) []Series {
	for i := range ss {
		if ss[i].Name == tmpl.Name {
			ss[i].Points = append(ss[i].Points, p)
			if len(ss[i].Points) > 60 {
				ss[i].Points = ss[i].Points[len(ss[i].Points)-60:]
			}
			return ss
		}
	}
	tmpl.Points = []float64{p}
	return append(ss, tmpl)
}
