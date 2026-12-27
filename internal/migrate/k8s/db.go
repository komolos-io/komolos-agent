package k8s

// Live database migration for PostgreSQL inside Kubernetes.
//
// Copying a running database's files gives a broken copy, so a PostgreSQL
// volume is not tar-streamed. It is copied live by internal/pglive, the same
// copy that runs between servers: schema first, then PostgreSQL's own
// logical replication while the application keeps writing, then a short,
// measured pause at cutover and row counts compared table by table.
//
// What is particular to Kubernetes is here: each side is reached with
// kubectl exec into the database pod; the destination reaches the source
// through a temporary NodePort Service (or --db-endpoint); writes are paused
// by scaling the source's other workloads to zero, and the destination is
// opened by scaling them up there. The report prints the command to undo the
// scale-down.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/komolos-io/komolos-agent/internal/dbdetect"
	"github.com/komolos-io/komolos-agent/internal/pglive"
	"github.com/komolos-io/komolos-agent/internal/setup"
	"github.com/komolos-io/komolos-agent/internal/ui"
)

const (
	pubName       = pglive.PubName
	subName       = pglive.SubName
	replSvcPrefix = "komolos-replication-"
	replRole      = pglive.ReplRole
	replicasAnno  = "komolos.io/replicas-at-cutover"
	// readOnlySet is the first statement of every psql run on the source
	// pod; the source guard accepts no psql run without it.
	readOnlySet = pglive.ReadOnlySet
)

// Database is one PostgreSQL instance found in the namespace.
type Database struct {
	Engine    string `json:"engine"`
	Workload  string `json:"workload"` // e.g. StatefulSet/postgres
	PVC       string `json:"pvc"`
	SourcePod string `json:"source_pod"`
	Container string `json:"container"`
	DestPod   string `json:"dest_pod,omitempty"`
	User      string `json:"user"`
	Name      string `json:"database"`
	Port      int    `json:"port"`
	podLabels map[string]string
	srcNS     string
	dstNS     string

	pglive.Result
	ScaledDown []Scaled `json:"source_scaled_down,omitempty"`
	Error      string   `json:"error,omitempty"`
	// Encryption is what the run asked of the copy's connection (Config.DBLink).
	Encryption string `json:"encryption,omitempty"`

	copy *pglive.Copy
}

// TableCheck compares one table's row count after cutover.
type TableCheck = pglive.TableCheck

// Scaled records a source workload scaled to zero at cutover, to undo it.
type Scaled struct {
	Kind     string `json:"kind"`
	Name     string `json:"name"`
	Replicas int    `json:"replicas"`
}

// detectDatabases finds running PostgreSQL pods that keep their data on a PVC.
func detectDatabases(ctx context.Context, src Kubectl, ns string, pods []Object) ([]Database, error) {
	var dbs []Database
	for _, pod := range pods {
		if str(pod, "status", "phase") != "Running" {
			continue
		}
		for _, c := range list(pod, "spec", "containers") {
			cm, _ := c.(map[string]any)
			image, _ := cm["image"].(string)
			if !isPostgresImage(image) {
				continue
			}
			db := Database{Engine: "postgresql", SourcePod: nameOf(pod), Container: cm["name"].(string), Port: 5432, User: "postgres", srcNS: ns}
			db.podLabels = map[string]string{}
			for k, v := range m(pod, "metadata", "labels") {
				if s, ok := v.(string); ok && k != "pod-template-hash" && k != "controller-revision-hash" && k != "statefulset.kubernetes.io/pod-name" && k != "apps.kubernetes.io/pod-index" {
					db.podLabels[k] = s
				}
			}
			// The data volume: the PVC mounted at PGDATA or /var/lib/postgresql/data.
			pgdata := "/var/lib/postgresql/data"
			for _, e := range list(cm, "env") {
				em, _ := e.(map[string]any)
				name, _ := em["name"].(string)
				val, hasVal := em["value"].(string)
				switch name {
				case "PGDATA":
					if hasVal {
						pgdata = val
					}
				case "POSTGRES_USER":
					if hasVal && val != "" {
						db.User = val
					}
				case "POSTGRES_DB":
					if hasVal && val != "" {
						db.Name = val
					}
				}
			}
			if db.Name == "" {
				db.Name = db.User
			}
			volByName := map[string]string{}
			for _, v := range list(pod, "spec", "volumes") {
				vm, _ := v.(map[string]any)
				if claim := str(vm, "persistentVolumeClaim", "claimName"); claim != "" {
					volByName[vm["name"].(string)] = claim
				}
			}
			for _, mt := range list(cm, "volumeMounts") {
				mm, _ := mt.(map[string]any)
				mp, _ := mm["mountPath"].(string)
				if claim := volByName[fmt.Sprint(mm["name"])]; claim != "" && (mp == pgdata || strings.HasPrefix(pgdata, strings.TrimRight(mp, "/")+"/")) {
					db.PVC = claim
				}
			}
			if db.PVC == "" {
				continue // no persistent data: nothing to migrate
			}
			db.Workload = ownerWorkload(ctx, src, ns, pod)
			dbs = append(dbs, db)
		}
	}
	return dbs, nil
}

// isPostgresImage uses the same image rules as the volume guard and the
// server inventory, so the three never disagree about what a database is.
func isPostgresImage(image string) bool {
	return dbdetect.MatchImage(image) == dbdetect.PostgreSQL
}

// SourceChange is one change a run makes on the source: what, why, and how
// it is undone. The v0.4 rule: the source is read-only unless the engineer
// sees the change first.
type SourceChange struct {
	What string `json:"what"`
	Why  string `json:"why"`
	Undo string `json:"undo"`
}

// sourceChanges lists what the live database copy will change on the source,
// in the order it happens.
func (c *Config) sourceChanges(dbs []Database, writers []Object) []SourceChange {
	var out []SourceChange
	for _, d := range dbs {
		out = append(out,
			SourceChange{What: "Role " + replRole + " in " + d.Workload + " (LOGIN, REPLICATION, SELECT on your tables)",
				Why:  "the destination signs in as it to replicate; it can read your tables and change nothing. Its password is made for this run and never shown or saved",
				Undo: "dropped when the run ends (DROP OWNED BY " + replRole + "; DROP ROLE " + replRole + ")"},
			SourceChange{What: "Publication " + pubName + " in " + d.Workload,
				Why:  "lets the destination subscribe to every table and receive each change",
				Undo: "dropped when the run ends (DROP PUBLICATION " + pubName + ")"},
			SourceChange{What: "Replication slot " + subName + " in " + d.Workload,
				Why:  "created by the destination's subscription; keeps changes until the destination has them",
				Undo: "removed when the destination drops its subscription at cutover"})
		if c.DBEndpoint == "" {
			out = append(out, SourceChange{What: "Service " + replSvcPrefix + shortHash(d.Workload) + " (NodePort)",
				Why:  "lets the destination reach " + d.Workload + "; pass --db-endpoint to use an address you already have",
				Undo: "deleted when the run ends"})
		}
	}
	if len(dbs) > 0 && len(writers) > 0 {
		var names []string
		for _, o := range writers {
			names = append(names, kindOf(o)+"/"+nameOf(o))
		}
		out = append(out, SourceChange{What: "Scale " + strings.Join(names, ", ") + " to 0 at cutover",
			Why:  "pauses writes so the last changes drain; asked again before it happens",
			Undo: "the report prints the kubectl scale command to restore each one"})
	}
	return out
}

// ownerWorkload names the StatefulSet or Deployment that owns a pod.
func ownerWorkload(ctx context.Context, k Kubectl, ns string, pod Object) string {
	for _, o := range list(pod, "metadata", "ownerReferences") {
		om, _ := o.(map[string]any)
		kind, _ := om["kind"].(string)
		name, _ := om["name"].(string)
		if kind == "ReplicaSet" {
			if out, err := k.Output(ctx, "get", "replicaset", name, "-n", ns, "-o", "json"); err == nil {
				var rs Object
				if json.Unmarshal(out, &rs) == nil {
					for _, ro := range list(rs, "metadata", "ownerReferences") {
						rm, _ := ro.(map[string]any)
						if rm["kind"] == "Deployment" {
							return "Deployment/" + fmt.Sprint(rm["name"])
						}
					}
				}
			}
		}
		if kind != "" {
			return kind + "/" + name
		}
	}
	return "Pod/" + nameOf(pod)
}

/* ---------- reaching the database pods ---------- */

func (db *Database) psqlArgs(pod, container, ns string) []string {
	a := []string{"exec", pod, "-n", ns}
	if container != "" {
		a = append(a, "-c", container)
	}
	return append(a, "--", "psql", "-X", "-q", "-v", "ON_ERROR_STOP=1", "-U", db.User, "-d", db.Name, "-At", "-F", "\t")
}

// podConn is one side of the copy: psql and pg_dump run in the database pod
// through kubectl exec. On the source, queries go through the read-only
// client (the source guard checks each one) and changes through the writer,
// which pglive limits to its fixed statements.
type podConn struct {
	db             *Database
	read, write    Kubectl
	pod, container string
	ns             string
	source         bool
}

func (p podConn) Query(ctx context.Context, sql string) (string, error) {
	args := p.db.psqlArgs(p.pod, p.container, p.ns)
	if p.source {
		args = append(args, "-c", readOnlySet)
	}
	out, err := p.read.Output(ctx, append(args, "-c", sql)...)
	return strings.TrimSpace(string(out)), err
}

func (p podConn) Exec(ctx context.Context, stmt string) error {
	if p.source && !pglive.StatementAllowed(stmt) {
		return fmt.Errorf("%w: statement on the source database", errNotAllowed)
	}
	_, err := p.write.Output(ctx, append(p.db.psqlArgs(p.pod, p.container, p.ns), "-c", stmt)...)
	return err
}

func (p podConn) stdinPsql(extra ...string) []string {
	a := []string{"exec", "-i", p.pod, "-n", p.ns, "--", "psql", "-X", "-q", "-v", "ON_ERROR_STOP=1", "-U", p.db.User, "-d", p.db.Name}
	return append(a, extra...)
}

func (p podConn) ExecSecret(ctx context.Context, stmt, secret string) error {
	if p.source {
		return fmt.Errorf("%w: nothing is sent into a source pod", errNotAllowed)
	}
	err := p.write.Run(ctx, strings.NewReader(stmt+";\n"), io.Discard, p.stdinPsql()...)
	if err != nil && secret != "" {
		return errors.New(strings.ReplaceAll(err.Error(), secret, "•••"))
	}
	return err
}

func (p podConn) Session(ctx context.Context, in io.Reader, out io.Writer) error {
	if p.source {
		return fmt.Errorf("%w: nothing is sent into a source pod", errNotAllowed)
	}
	return p.write.Run(ctx, in, out, "exec", "-i", p.pod, "-n", p.ns, "--", "psql", "-X", "-v", "ON_ERROR_STOP=1", "-U", p.db.User, "-d", p.db.Name, "-At")
}

func (p podConn) DumpSchema(ctx context.Context, w io.Writer) error {
	return p.read.Run(ctx, nil, w, "exec", p.pod, "-n", p.ns, "-c", p.container, "--",
		"pg_dump", "-U", p.db.User, "-d", p.db.Name, "--schema-only", "--no-owner", "--no-privileges", "--no-publications", "--no-subscriptions")
}

func (p podConn) LoadSchema(ctx context.Context, r io.Reader) error {
	if p.source {
		return fmt.Errorf("%w: nothing is sent into a source pod", errNotAllowed)
	}
	return p.write.Run(ctx, r, io.Discard, p.stdinPsql()...)
}

// liveCopy is the pglive copy for db, made once.
func (c *Config) liveCopy(db *Database) *pglive.Copy {
	if db.copy != nil {
		return db.copy
	}
	db.copy = &pglive.Copy{
		Source:   podConn{db: db, read: c.Source, write: c.sourceWriter(), pod: db.SourcePod, container: db.Container, ns: db.srcNS, source: true},
		Dest:     podConn{db: db, read: c.Dest, write: c.Dest, pod: db.DestPod, ns: db.dstNS},
		Name:     db.Workload,
		Database: db.Name,
		Endpoint: func(ctx context.Context) (string, int, error) { return c.replicationEndpoint(ctx, db) },
		Poll:     c.PollInterval,
		Out:      pglive.ToUI(c.ui()),
	}
	if c.DBLink.On() {
		c.addLink(db)
	}
	return db.copy
}

// result copies what the copy found and did into the report.
func (db *Database) result() {
	if db.copy != nil {
		db.Result = db.copy.Result
	}
}

/* ---------- planning ---------- */

// check reads what the live copy needs from the source, read-only.
func (db *Database) check(ctx context.Context, src Kubectl) (warns []Warning, err error) {
	cp := &pglive.Copy{
		Source: podConn{db: db, read: src, pod: db.SourcePod, container: db.Container, ns: db.srcNS, source: true},
		Name:   db.Workload, Database: db.Name,
	}
	w, err := cp.Check(ctx)
	db.Result = cp.Result
	var wl pglive.WalLevelError
	switch {
	case errors.Is(err, pglive.ErrNoSession):
		return nil, fmt.Errorf("%s: cannot run psql in pod %s: %w", db.Workload, db.SourcePod, errors.Unwrap(err))
	case errors.As(err, &wl):
		return nil, fmt.Errorf("%s runs with wal_level=%s; live copy needs wal_level=logical. Set it (for example args: [\"-c\",\"wal_level=logical\"]) and restart the database once, then run again",
			db.Workload, wl.Level)
	case err != nil:
		return nil, err
	}
	for _, m := range w {
		warns = append(warns, Warning{Kind: "Database", Name: db.Workload, Message: m})
	}
	return warns, nil
}

/* ---------- running ---------- */

// replicationEndpoint makes the source database reachable from the
// destination: a temporary NodePort Service on the source, addressed by a
// source node's internal IP. An explicit host:port from --db-endpoint skips it.
func (c *Config) replicationEndpoint(ctx context.Context, db *Database) (host string, port int, err error) {
	if c.DBEndpoint != "" {
		h, p, ok := strings.Cut(c.DBEndpoint, ":")
		if !ok {
			return "", 0, fmt.Errorf("--db-endpoint must be host:port")
		}
		n, err := strconv.Atoi(p)
		return h, n, err
	}
	svc := Object{
		"apiVersion": "v1", "kind": "Service",
		"metadata": Object{"name": replSvcPrefix + shortHash(db.Workload), "namespace": c.Options.Namespace,
			"labels": Object{"app.kubernetes.io/managed-by": "komolos-agent"}},
		"spec": Object{"type": "NodePort", "selector": db.podLabels,
			"ports": []any{Object{"name": "postgres", "port": db.Port, "targetPort": db.Port, "protocol": "TCP"}}},
	}
	b, _ := json.Marshal(svc)
	w := c.sourceWriter()
	if err := w.Run(ctx, strings.NewReader(string(b)), io.Discard, "apply", "-f", "-"); err != nil {
		return "", 0, fmt.Errorf("create replication service on source: %w", err)
	}
	out, err := c.Source.Output(ctx, "get", "service", nameOf(svc), "-n", c.Options.Namespace, "-o", "json")
	if err != nil {
		return "", 0, err
	}
	var got Object
	_ = json.Unmarshal(out, &got)
	for _, p := range list(got, "spec", "ports") {
		pm, _ := p.(map[string]any)
		if f, ok := pm["nodePort"].(float64); ok {
			port = int(f)
		}
	}
	out, err = c.Source.Output(ctx, "get", "nodes", "-o", "json")
	if err != nil {
		return "", 0, err
	}
	var nodes struct{ Items []Object }
	_ = json.Unmarshal(out, &nodes)
	for _, n := range nodes.Items {
		for _, a := range list(n, "status", "addresses") {
			am, _ := a.(map[string]any)
			if am["type"] == "InternalIP" && host == "" {
				host, _ = am["address"].(string)
			}
		}
	}
	if host == "" || port == 0 {
		return "", 0, errors.New("could not find a source node address for the replication service; pass --db-endpoint host:port")
	}
	return host, port, nil
}

// sourceWriter is the source client for the few writes the database path
// needs. Everything else keeps using the read-only c.Source.
func (c *Config) sourceWriter() Kubectl {
	w := c.Source
	w.readOnly = false
	return w
}

func shortHash(s string) string {
	h := 0
	for _, r := range s {
		h = h*31 + int(r)
	}
	if h < 0 {
		h = -h
	}
	return strconv.Itoa(h % 100000)
}

// cleanupSource removes everything the database path created on the source.
func (c *Config) cleanupSource(db *Database) {
	if err := c.liveCopy(db).Cleanup(); err != nil {
		c.ui().Row(ui.Warn, "Source", err.Error())
	}
	if c.DBLink.On() {
		c.removeCA(db)
	}
	if c.DBEndpoint == "" {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		_ = c.sourceWriter().Run(ctx, nil, io.Discard, "delete", "service", replSvcPrefix+shortHash(db.Workload), "-n", c.Options.Namespace, "--ignore-not-found")
	}
}

// syncDatabase copies the schema, starts replication and waits until the
// destination has every row and is keeping up with new writes.
func (c *Config) syncDatabase(ctx context.Context, db *Database, u *ui.UI) error {
	cp := c.liveCopy(db)
	cp.Out = pglive.ToUI(u)
	defer db.result()
	err := cp.Sync(ctx)
	if err == nil && c.DBLink.On() {
		u.Row(ui.OK, "Encryption", setup.Link{Mode: c.DBLink.Mode}.String())
	}
	return err
}

// cutover pauses writes by scaling the source's other workloads to zero,
// lets pglive drain, move sequences and stop replicating, starts the
// destination's workloads and verifies row counts.
func (c *Config) cutover(ctx context.Context, db *Database, writers []Object, u *ui.UI) error {
	ns := c.Options.toNS()
	w := c.sourceWriter()
	cp := c.liveCopy(db)
	cp.Out = pglive.ToUI(u)
	defer db.result()

	pause := pglive.Step{Label: "Pause writes", Status: "scaling source workloads to zero",
		Run: func(ctx context.Context, _ ui.Progress) (string, error) {
			for _, obj := range writers {
				k, name := kindOf(obj), nameOf(obj)
				n := origReplicas(obj)
				if n == 0 {
					continue
				}
				if err := w.Run(ctx, nil, io.Discard, "scale", strings.ToLower(k)+"/"+name, "-n", c.Options.Namespace, "--replicas=0"); err != nil {
					return "", fmt.Errorf("scale %s/%s on source: %w", k, name, err)
				}
				db.ScaledDown = append(db.ScaledDown, Scaled{Kind: k, Name: name, Replicas: n})
			}
			for _, s := range db.ScaledDown {
				_ = c.Source.Run(ctx, nil, io.Discard, "wait", "--for=delete", "pod", "-l", selectorFor(writers, s.Name), "-n", c.Options.Namespace, "--timeout=90s")
			}
			return fmt.Sprintf("%s stopped on source", plural(len(db.ScaledDown), "workload")), nil
		}}
	open := pglive.Step{Label: "Switch", Status: "starting workloads on " + c.Dest.Context,
		Run: func(ctx context.Context, l ui.Progress) (string, error) {
			for _, obj := range writers {
				n := origReplicas(obj)
				if n == 0 {
					continue
				}
				if err := c.Dest.Run(ctx, nil, io.Discard, "scale", strings.ToLower(kindOf(obj))+"/"+nameOf(obj), "-n", ns, fmt.Sprintf("--replicas=%d", n)); err != nil {
					return "", err
				}
			}
			for _, obj := range writers {
				if origReplicas(obj) > 0 {
					_, _, _ = c.waitReady(ctx, kindOf(obj), nameOf(obj), ns, l)
				}
			}
			return "running on " + c.Dest.Context, nil
		}}
	err := cp.Cutover(ctx, pause, open)
	if err != nil && strings.Contains(err.Error(), "drain timed out") {
		err = errors.New("drain timed out; source workloads are scaled to zero, restore them with the command in the report")
	}
	return err
}

// selectorFor turns a workload's matchLabels into a label selector.
func selectorFor(objs []Object, name string) string {
	for _, o := range objs {
		if nameOf(o) != name {
			continue
		}
		var parts []string
		for k, v := range m(o, "spec", "selector", "matchLabels") {
			parts = append(parts, k+"="+fmt.Sprint(v))
		}
		sort.Strings(parts)
		return strings.Join(parts, ",")
	}
	return "komolos.io/none=none"
}

// origReplicas is a workload's replica count on the source, which the
// destination copy carries in an annotation while it is held at zero.
func origReplicas(obj Object) int {
	if v, ok := m(obj, "metadata", "annotations")[replicasAnno].(string); ok {
		n, _ := strconv.Atoi(v)
		return n
	}
	return replicasOf(obj)
}

func replicasOf(obj Object) int {
	if v, ok := m(obj, "spec")["replicas"].(float64); ok {
		return int(v)
	}
	if v, ok := m(obj, "spec")["replicas"].(int); ok {
		return v
	}
	return 1
}

// runDatabases waits for the destination database, copies it live, and cuts
// over. It runs after the workloads are applied (the database at full scale,
// everything else held at zero).
func (c *Config) runDatabases(ctx context.Context, p *Plan) error {
	u := c.ui()
	if len(p.Databases) > 1 {
		return fmt.Errorf("found %d databases in the namespace; this version moves one database per run", len(p.Databases))
	}
	db := &p.Databases[0]
	ns := c.Options.toNS()
	db.dstNS = ns
	kind, name, _ := strings.Cut(db.Workload, "/")

	l := u.Start("Database", "starting on "+c.Dest.Context)
	ready, note, err := c.waitReady(ctx, kind, name, ns, l)
	if err != nil || !ready {
		if err == nil {
			err = fmt.Errorf("%s not ready on the destination (%s)", db.Workload, note)
		}
		l.Done(ui.Fail, firstLine(err.Error()))
		db.Error = err.Error()
		return err
	}
	var sel []string
	for k, v := range db.podLabels {
		sel = append(sel, k+"="+v)
	}
	sort.Strings(sel)
	out, err := c.Dest.Output(ctx, "get", "pods", "-n", ns, "-l", strings.Join(sel, ","), "--field-selector=status.phase=Running", "-o", "jsonpath={.items[0].metadata.name}")
	if err != nil || strings.TrimSpace(string(out)) == "" {
		l.Done(ui.Fail, "no running database pod on the destination")
		return fmt.Errorf("find destination database pod: %v", err)
	}
	db.DestPod = strings.TrimSpace(string(out))
	// The image's entrypoint may still be initialising after the pod is Ready.
	for i := 0; i < 60; i++ {
		if _, err = c.liveCopy(db).Dest.Query(ctx, "SELECT 1"); err == nil {
			break
		}
		time.Sleep(2 * time.Second)
	}
	if err != nil {
		l.Done(ui.Fail, "database is not accepting connections")
		return err
	}
	l.Done(ui.OK, db.DestPod+" ready")

	defer c.cleanupSource(db)
	if err := c.syncDatabase(ctx, db, u); err != nil {
		db.Error = err.Error()
		c.dropSubscription(db)
		return err
	}

	if c.ConfirmCutover != nil && !c.ConfirmCutover(db) {
		c.dropSubscription(db)
		u.Row(ui.Warn, "Cutover", "not done; data copied, workloads on the destination left at zero")
		db.Verified = "not-checked"
		return nil
	}
	if err := c.cutover(ctx, db, p.writers(), u); err != nil {
		db.Error = err.Error()
		c.dropSubscription(db)
		return err
	}
	return nil
}

func (c *Config) dropSubscription(db *Database) {
	if db.DestPod == "" {
		return
	}
	c.liveCopy(db).DropSubscription()
}
