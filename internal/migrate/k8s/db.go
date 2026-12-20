package k8s

// Live database migration for PostgreSQL.
//
// Copying a running database's files gives a broken copy, so a PostgreSQL
// volume is not tar-streamed. Instead:
//
//  1. the schema is copied (pg_dump --schema-only into psql),
//  2. the source publishes every table and the destination subscribes
//     (PostgreSQL's built-in logical replication): existing rows are copied
//     while the application keeps writing, and every change made during the
//     copy is streamed after it,
//  3. at cutover the source's workloads are scaled to zero, the last changes
//     drain, sequences are moved, the subscription is dropped, and the
//     destination's workloads are started. Writes pause only for that window,
//     and the pause is measured.
//  4. row counts are compared table by table: the source is quiet, and the
//     destination is read in a snapshot taken before its workloads start.
//
// This is the one place the source is changed, and only for the database:
// a replication role that can read the tables and nothing else, a
// publication, the replication slot the subscription creates, and a
// temporary NodePort Service so the destination can reach the source. All
// four are removed when the migration ends. The destination signs in as the
// replication role with a password made for the run, never printed or saved;
// the source's own administrator password is never read. At cutover the source's other
// workloads are scaled to zero; the report prints the command to undo that.

import (
	"bufio"
	"context"
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/komolos-io/komolos-agent/internal/dbdetect"
	"github.com/komolos-io/komolos-agent/internal/ui"
)

const (
	pubName       = "komolos_pub"
	subName       = "komolos_sub"
	replSvcPrefix = "komolos-replication-"
	replRole      = "komolos_repl"
	replicasAnno  = "komolos.io/replicas-at-cutover"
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
	WalLevel  string `json:"source_wal_level,omitempty"`
	// replPassword is made for the run when replication starts. It goes to
	// the source only as a SCRAM verifier and to the destination only on
	// stdin, inside the subscription's connection string.
	replPassword string
	podLabels    map[string]string
	srcNS        string
	dstNS        string

	Endpoint      string       `json:"replication_endpoint,omitempty"`
	SourceBytes   int64        `json:"source_bytes"`
	CopySeconds   float64      `json:"initial_copy_seconds"`
	ChangesDuring int64        `json:"changes_during_copy"`
	PauseSeconds  float64      `json:"writes_paused_seconds"`
	Sequences     int          `json:"sequences_moved"`
	Tables        []TableCheck `json:"tables"`
	Verified      string       `json:"verified"` // "match", "mismatch", "not-checked"
	CutoverDone   bool         `json:"cutover"`
	ScaledDown    []Scaled     `json:"source_scaled_down,omitempty"`
	Error         string       `json:"error,omitempty"`
}

// TableCheck compares one table's row count after cutover.
type TableCheck struct {
	Table      string `json:"table"`
	SourceRows int64  `json:"source_rows"`
	DestRows   int64  `json:"dest_rows"`
}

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

/* ---------- running SQL ---------- */

// readOnlySet makes every query sent to the source run in a read-only
// transaction, so a SELECT cannot write.
const readOnlySet = "SET default_transaction_read_only = on"

func (db *Database) psqlArgs(pod, container, ns string) []string {
	a := []string{"exec", pod, "-n", ns}
	if container != "" {
		a = append(a, "-c", container)
	}
	return append(a, "--", "psql", "-X", "-q", "-v", "ON_ERROR_STOP=1", "-U", db.User, "-d", db.Name, "-At", "-F", "\t")
}

// sourceQuery runs a read-only query on the source database.
func (db *Database) sourceQuery(ctx context.Context, src Kubectl, sql string) (string, error) {
	args := append(db.psqlArgs(db.SourcePod, db.Container, db.srcNS), "-c", readOnlySet, "-c", sql)
	out, err := src.Output(ctx, args...)
	return strings.TrimSpace(string(out)), err
}

// sourceExec runs one of the statements that change the source: the
// replication role and the publication, created and dropped. Anything else
// is refused before it reaches the pod.
func (db *Database) sourceExec(ctx context.Context, src Kubectl, stmt string) error {
	if !sourceStatementAllowed(stmt) {
		return fmt.Errorf("%w: statement on the source database", errNotAllowed)
	}
	args := append(db.psqlArgs(db.SourcePod, db.Container, db.srcNS), "-c", stmt)
	_, err := src.Output(ctx, args...)
	return err
}

func (db *Database) destQuery(ctx context.Context, dst Kubectl, sql string) (string, error) {
	args := append(db.psqlArgs(db.DestPod, "", db.dstNS), "-c", sql)
	out, err := dst.Output(ctx, args...)
	return strings.TrimSpace(string(out)), err
}

// allowedSourceStatements are the only fixed statements that change the
// source. The one other is createRoleSQL, checked by its shape.
var allowedSourceStatements = map[string]bool{
	"CREATE PUBLICATION " + pubName + " FOR ALL TABLES": true,
	"DROP PUBLICATION IF EXISTS " + pubName:             true,
	sqlDropRole:                                         true,
	sqlGrantRead:                                        true,
}

// sqlDropRole ends the replication role's sessions, revokes what it was
// granted in this database and drops it. It does nothing if there is no role.
const sqlDropRole = `DO $$ BEGIN IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = '` + replRole + `') THEN ` +
	`PERFORM pg_terminate_backend(pid) FROM pg_stat_activity WHERE usename = '` + replRole + `'; ` +
	`EXECUTE 'DROP OWNED BY ` + replRole + `'; EXECUTE 'DROP ROLE ` + replRole + `'; END IF; END $$`

// sqlGrantRead lets the replication role read every table in the user
// schemas, which the subscription's first copy needs. Nothing else.
const sqlGrantRead = `DO $$ DECLARE s text; BEGIN FOR s IN SELECT nspname FROM pg_namespace ` +
	`WHERE nspname NOT IN ('pg_catalog','information_schema') AND nspname NOT LIKE 'pg_toast%' AND nspname NOT LIKE 'pg_temp%' LOOP ` +
	`EXECUTE format('GRANT USAGE ON SCHEMA %I TO ` + replRole + `', s); ` +
	`EXECUTE format('GRANT SELECT ON ALL TABLES IN SCHEMA %I TO ` + replRole + `', s); END LOOP; END $$`

const createRolePrefix = "CREATE ROLE " + replRole + " LOGIN REPLICATION PASSWORD '"

// createRoleSQL creates the replication role. The password is given as a
// SCRAM-SHA-256 verifier, so the password itself never reaches the source,
// its process list or its logs.
func createRoleSQL(verifier string) string { return createRolePrefix + verifier + "'" }

func sourceStatementAllowed(stmt string) bool {
	if allowedSourceStatements[stmt] {
		return true
	}
	v, ok := strings.CutPrefix(stmt, createRolePrefix)
	if !ok || !strings.HasSuffix(v, "'") {
		return false
	}
	v = strings.TrimSuffix(v, "'")
	if !strings.HasPrefix(v, "SCRAM-SHA-256$4096:") {
		return false
	}
	for _, r := range v {
		if !(r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || strings.ContainsRune("+/=$:-", r)) {
			return false
		}
	}
	return true
}

// newReplPassword makes the replication role's password for one run.
func newReplPassword() string {
	b := make([]byte, 24)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// scramVerifier is what PostgreSQL stores for a SCRAM-SHA-256 password
// (RFC 5802, RFC 7677), so CREATE ROLE can be given it in place of the
// password.
func scramVerifier(password string) (string, error) {
	const iter = 4096
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	salted, err := pbkdf2.Key(sha256.New, password, salt, iter, sha256.Size)
	if err != nil {
		return "", err
	}
	mac := func(key []byte, msg string) []byte {
		h := hmac.New(sha256.New, key)
		h.Write([]byte(msg))
		return h.Sum(nil)
	}
	stored := sha256.Sum256(mac(salted, "Client Key"))
	server := mac(salted, "Server Key")
	b64 := base64.StdEncoding.EncodeToString
	return fmt.Sprintf("SCRAM-SHA-256$%d:%s$%s:%s", iter, b64(salt), b64(stored[:]), b64(server)), nil
}

// destExecSecret runs a statement holding a secret on the destination. It
// goes on stdin, so it is not on any command line, and the secret is taken
// out of any error.
func (db *Database) destExecSecret(ctx context.Context, dst Kubectl, stmt, secret string) error {
	err := dst.Run(ctx, strings.NewReader(stmt+";\n"), io.Discard, "exec", "-i", db.DestPod, "-n", db.dstNS, "--",
		"psql", "-X", "-q", "-v", "ON_ERROR_STOP=1", "-U", db.User, "-d", db.Name)
	if err != nil && secret != "" {
		return errors.New(strings.ReplaceAll(err.Error(), secret, "•••"))
	}
	return err
}

const userTables = `FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
 WHERE c.relkind IN ('r','p') AND n.nspname NOT IN ('pg_catalog','information_schema') AND n.nspname NOT LIKE 'pg_toast%'`

const sqlUserBytes = `SELECT coalesce(sum(pg_total_relation_size(c.oid)),0) ` + userTables
const sqlTableList = `SELECT quote_ident(n.nspname) || '.' || quote_ident(c.relname) ` + userTables + ` AND c.relkind = 'r' ORDER BY 1`
const sqlChanges = `SELECT coalesce(sum(n_tup_ins + n_tup_upd + n_tup_del),0) FROM pg_stat_user_tables`
const sqlWalLevel = `SHOW wal_level`
const sqlNoPK = `SELECT quote_ident(n.nspname) || '.' || quote_ident(c.relname) ` + userTables + ` AND c.relkind = 'r'
 AND c.relreplident = 'd' AND NOT EXISTS (SELECT 1 FROM pg_index i WHERE i.indrelid = c.oid AND i.indisprimary) ORDER BY 1`
const sqlLag = `SELECT coalesce((SELECT pg_current_wal_lsn() - confirmed_flush_lsn FROM pg_replication_slots WHERE slot_name = '` + subName + `'), -1)`
const sqlCurrentLSN = `SELECT pg_current_wal_lsn()`
const sqlSlotFlushed = `SELECT coalesce((SELECT confirmed_flush_lsn >= '%s'::pg_lsn FROM pg_replication_slots WHERE slot_name = '` + subName + `'), false)`
const sqlSequences = `SELECT quote_ident(schemaname) || '.' || quote_ident(sequencename), last_value FROM pg_sequences WHERE last_value IS NOT NULL ORDER BY 1`
const sqlRLSTables = `SELECT quote_ident(n.nspname) || '.' || quote_ident(c.relname) ` + userTables + ` AND c.relrowsecurity ORDER BY 1`
const sqlSubStates = `SELECT srsubstate, count(*) FROM pg_subscription_rel GROUP BY 1`

/* ---------- planning ---------- */

// checkDatabase reads what the live copy needs from the source.
func (db *Database) check(ctx context.Context, src Kubectl) (warns []Warning, err error) {
	if db.WalLevel, err = db.sourceQuery(ctx, src, sqlWalLevel); err != nil {
		return nil, fmt.Errorf("%s: cannot run psql in pod %s: %w", db.Workload, db.SourcePod, err)
	}
	if db.WalLevel != "logical" {
		return nil, fmt.Errorf("%s runs with wal_level=%s; live copy needs wal_level=logical. Set it (for example args: [\"-c\",\"wal_level=logical\"]) and restart the database once, then run again",
			db.Workload, db.WalLevel)
	}
	size, err := db.sourceQuery(ctx, src, sqlUserBytes)
	if err != nil {
		return nil, err
	}
	db.SourceBytes, _ = strconv.ParseInt(size, 10, 64)
	if rls, err := db.sourceQuery(ctx, src, sqlRLSTables); err == nil && rls != "" {
		return nil, fmt.Errorf("%s: row-level security is on for %s, so the replication role (which reads only) cannot copy every row. Move these tables with a database tool, or turn row-level security off for the move",
			db.Workload, strings.ReplaceAll(rls, "\n", ", "))
	}
	if nopk, err := db.sourceQuery(ctx, src, sqlNoPK); err == nil && nopk != "" {
		warns = append(warns, Warning{Kind: "Database", Name: db.Workload,
			Message: "tables without a primary key replicate inserts only; updates and deletes to them fail during the copy: " + strings.ReplaceAll(nopk, "\n", ", ")})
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

func pqQuote(s string) string {
	return "'" + strings.ReplaceAll(strings.ReplaceAll(s, `\`, `\\`), "'", `\'`) + "'"
}

// cleanupSource removes everything the database path created on the source.
func (c *Config) cleanupSource(db *Database) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	_ = db.sourceExec(ctx, c.sourceWriter(), "DROP PUBLICATION IF EXISTS "+pubName)
	if err := db.sourceExec(ctx, c.sourceWriter(), sqlDropRole); err != nil {
		c.ui().Row(ui.Warn, "Source", "role "+replRole+" was not dropped ("+firstLine(err.Error())+"). Drop it yourself: DROP OWNED BY "+replRole+"; DROP ROLE "+replRole+";")
	}
	if c.DBEndpoint == "" {
		_ = c.sourceWriter().Run(ctx, nil, io.Discard, "delete", "service", replSvcPrefix+shortHash(db.Workload), "-n", c.Options.Namespace, "--ignore-not-found")
	}
}

// syncDatabase copies the schema, starts replication and waits until the
// destination has every row and is keeping up with new writes.
func (c *Config) syncDatabase(ctx context.Context, db *Database, u *ui.UI) error {
	ns := c.Options.toNS()
	src := c.Source

	// Schema.
	l := u.Start("Schema", "copying")
	pr, pw := io.Pipe()
	srcErr := make(chan error, 1)
	go func() {
		err := src.Run(ctx, nil, pw, "exec", db.SourcePod, "-n", c.Options.Namespace, "-c", db.Container, "--",
			"pg_dump", "-U", db.User, "-d", db.Name, "--schema-only", "--no-owner", "--no-privileges", "--no-publications", "--no-subscriptions")
		pw.CloseWithError(err)
		srcErr <- err
	}()
	dstErr := c.Dest.Run(ctx, pr, io.Discard, "exec", "-i", db.DestPod, "-n", ns, "--",
		"psql", "-X", "-q", "-v", "ON_ERROR_STOP=1", "-U", db.User, "-d", db.Name)
	pr.CloseWithError(io.ErrClosedPipe)
	if err := <-srcErr; err != nil {
		l.Done(ui.Fail, "could not read the schema")
		return fmt.Errorf("pg_dump on source: %w", err)
	}
	if dstErr != nil {
		l.Done(ui.Fail, "could not create the schema")
		return fmt.Errorf("schema on destination: %w", dstErr)
	}
	tables, err := db.sourceQuery(ctx, src, sqlTableList)
	if err != nil {
		l.Done(ui.Fail, firstLine(err.Error()))
		return err
	}
	tableList := splitLines(tables)
	l.Done(ui.OK, plural(len(tableList), "table"))

	// Replication.
	l = u.Start("Replication", "opening a path from destination to source")
	host, port, err := c.replicationEndpoint(ctx, db)
	if err != nil {
		l.Done(ui.Fail, firstLine(err.Error()))
		return err
	}
	db.Endpoint = fmt.Sprintf("%s:%d", host, port)
	// A role or publication left by an interrupted run is replaced.
	for _, stmt := range []string{"DROP PUBLICATION IF EXISTS " + pubName, sqlDropRole} {
		if err := db.sourceExec(ctx, c.sourceWriter(), stmt); err != nil {
			l.Done(ui.Fail, firstLine(err.Error()))
			return err
		}
	}
	db.replPassword = newReplPassword()
	verifier, err := scramVerifier(db.replPassword)
	if err != nil {
		l.Done(ui.Fail, "could not make the replication password")
		return err
	}
	for _, stmt := range []string{createRoleSQL(verifier), sqlGrantRead} {
		if err := db.sourceExec(ctx, c.sourceWriter(), stmt); err != nil {
			l.Done(ui.Fail, "could not create the replication role")
			return fmt.Errorf("replication role on source: %w", err)
		}
	}
	if err := db.sourceExec(ctx, c.sourceWriter(), "CREATE PUBLICATION "+pubName+" FOR ALL TABLES"); err != nil {
		l.Done(ui.Fail, firstLine(err.Error()))
		return fmt.Errorf("create publication on source: %w", err)
	}
	conn := fmt.Sprintf("host=%s port=%d user=%s password=%s dbname=%s connect_timeout=10", host, port, replRole, db.replPassword, db.Name)
	err = db.destExecSecret(ctx, c.Dest, "CREATE SUBSCRIPTION "+subName+" CONNECTION "+pqQuote(conn)+" PUBLICATION "+pubName+" WITH (copy_data = true, streaming = on)", db.replPassword)
	if err != nil {
		l.Done(ui.Fail, "destination could not connect to "+db.Endpoint)
		return fmt.Errorf("create subscription (destination must reach %s): %w", db.Endpoint, err)
	}
	l.Done(ui.OK, "streaming from "+db.Endpoint)

	// Initial copy, with the application still writing.
	l = u.Start("Copying rows", "starting")
	start := time.Now()
	changes0, _ := db.sourceQuery(ctx, src, sqlChanges)
	base, _ := strconv.ParseInt(changes0, 10, 64)
	lastChanges, lastAt := base, time.Now()
	rate := 0.0
	poll := c.PollInterval
	if poll == 0 {
		poll = 2 * time.Second
	}
	for {
		select {
		case <-ctx.Done():
			l.Done(ui.Fail, "interrupted")
			return ctx.Err()
		case <-time.After(poll):
		}
		states, err := db.destQuery(ctx, c.Dest, sqlSubStates)
		if err != nil {
			continue
		}
		ready, total := 0, 0
		for _, line := range splitLines(states) {
			st, n, _ := strings.Cut(line, "\t")
			k, _ := strconv.Atoi(n)
			total += k
			if st == "r" || st == "s" {
				ready += k
			}
		}
		srcBytes, _ := db.sourceQuery(ctx, src, sqlUserBytes)
		dstBytes, _ := db.destQuery(ctx, c.Dest, sqlUserBytes)
		sb, _ := strconv.ParseInt(srcBytes, 10, 64)
		dbb, _ := strconv.ParseInt(dstBytes, 10, 64)
		if sb > 0 {
			db.SourceBytes = sb
		}
		ch, _ := db.sourceQuery(ctx, src, sqlChanges)
		cn, _ := strconv.ParseInt(ch, 10, 64)
		if dt := time.Since(lastAt).Seconds(); dt > 0 && cn >= lastChanges {
			rate = float64(cn-lastChanges) / dt
		}
		lastChanges, lastAt = cn, time.Now()
		db.ChangesDuring = cn - base
		shown := dbb
		if shown > sb && sb > 0 {
			shown = sb
		}
		writing := ""
		if rate > 0.5 {
			writing = fmt.Sprintf("  ·  source still writing %s changes/s", humanInt(int64(rate+0.5)))
		}
		l.Set(fmt.Sprintf("%s of %s  ·  %d of %d tables done%s", ui.Bytes(shown), ui.Bytes(sb), ready, total, writing))
		if total > 0 && ready == total {
			break
		}
	}
	db.CopySeconds = time.Since(start).Seconds()
	l.Done(ui.OK, fmt.Sprintf("%s in %s  ·  %s changes made during the copy", ui.Bytes(db.SourceBytes), ui.Duration(time.Since(start)), humanInt(db.ChangesDuring)))

	// Catch up on the changes made during the copy.
	l = u.Start("Catching up", "applying changes made during the copy")
	for i := 0; ; i++ {
		lag, err := db.sourceQuery(ctx, src, sqlLag)
		if err == nil {
			n, _ := strconv.ParseInt(lag, 10, 64)
			if n >= 0 && n < 1<<20 {
				l.Done(ui.OK, "in sync  ·  behind by "+ui.Bytes(n))
				return nil
			}
			if n >= 0 {
				l.Set("behind by " + ui.Bytes(n))
			}
		}
		select {
		case <-ctx.Done():
			l.Done(ui.Fail, "interrupted")
			return ctx.Err()
		case <-time.After(poll):
		}
	}
}

// keepInSync shows the replication lag until the context ends.
func (c *Config) keepInSync(ctx context.Context, db *Database, l *ui.Live) {
	for {
		lag, err := db.sourceQuery(ctx, c.Source, sqlLag)
		if err == nil {
			n, _ := strconv.ParseInt(lag, 10, 64)
			l.Set("in sync  ·  behind by " + ui.Bytes(max(n, 0)))
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}

// cutover pauses writes on the source, drains, moves sequences, starts the
// destination's workloads and verifies row counts.
func (c *Config) cutover(ctx context.Context, db *Database, writers []Object, u *ui.UI) error {
	ns := c.Options.toNS()
	src := c.Source
	w := c.sourceWriter()

	tables, err := db.sourceQuery(ctx, src, sqlTableList)
	if err != nil {
		return err
	}
	tableList := splitLines(tables)

	// 1. Pause writes: scale the source's other workloads to zero.
	l := u.Start("Pause writes", "scaling source workloads to zero")
	pauseStart := time.Now()
	for _, obj := range writers {
		k, name := kindOf(obj), nameOf(obj)
		n := origReplicas(obj)
		if n == 0 {
			continue
		}
		if err := w.Run(ctx, nil, io.Discard, "scale", strings.ToLower(k)+"/"+name, "-n", c.Options.Namespace, "--replicas=0"); err != nil {
			l.Done(ui.Fail, firstLine(err.Error()))
			return fmt.Errorf("scale %s/%s on source: %w", k, name, err)
		}
		db.ScaledDown = append(db.ScaledDown, Scaled{Kind: k, Name: name, Replicas: n})
	}
	for _, s := range db.ScaledDown {
		_ = src.Run(ctx, nil, io.Discard, "wait", "--for=delete", "pod", "-l", selectorFor(writers, s.Name), "-n", c.Options.Namespace, "--timeout=90s")
	}
	l.Done(ui.OK, fmt.Sprintf("%s stopped on source", plural(len(db.ScaledDown), "workload")))

	// 2. Drain: wait until the destination has confirmed every change.
	l = u.Start("Drain", "applying the last changes")
	lsn, err := db.sourceQuery(ctx, src, sqlCurrentLSN)
	if err != nil {
		l.Done(ui.Fail, firstLine(err.Error()))
		return err
	}
	deadline := time.Now().Add(2 * time.Minute)
	for {
		ok, err := db.sourceQuery(ctx, src, fmt.Sprintf(sqlSlotFlushed, lsn))
		if err == nil && ok == "t" {
			break
		}
		if time.Now().After(deadline) {
			l.Done(ui.Fail, "destination did not catch up within 2 minutes")
			return errors.New("drain timed out; source workloads are scaled to zero, restore them with the command in the report")
		}
		time.Sleep(300 * time.Millisecond)
	}
	l.Done(ui.OK, "every change applied")

	// 3. Sequences, then stop replicating.
	l = u.Start("Sequences", "moving")
	seqs, err := db.sourceQuery(ctx, src, sqlSequences)
	if err != nil {
		l.Done(ui.Fail, firstLine(err.Error()))
		return err
	}
	var sets []string
	for _, line := range splitLines(seqs) {
		name, val, _ := strings.Cut(line, "\t")
		sets = append(sets, fmt.Sprintf("SELECT setval(%s, %s, true);", pqQuote(name), val))
	}
	if len(sets) > 0 {
		if _, err := db.destQuery(ctx, c.Dest, strings.Join(sets, " ")); err != nil {
			l.Done(ui.Fail, firstLine(err.Error()))
			return err
		}
	}
	db.Sequences = len(sets)
	if _, err := db.destQuery(ctx, c.Dest, "DROP SUBSCRIPTION IF EXISTS "+subName); err != nil {
		l.Done(ui.Fail, firstLine(err.Error()))
		return err
	}
	l.Done(ui.OK, plural(len(sets), "sequence")+" moved  ·  replication stopped")

	// 4. Snapshot the destination before anything writes to it, then start
	// its workloads. Counting happens after, so it does not add to the pause.
	snap, err := c.openSnapshot(ctx, db)
	if err != nil {
		return err
	}
	defer snap.close()

	l = u.Start("Switch", "starting workloads on "+c.Dest.Context)
	for _, obj := range writers {
		n := origReplicas(obj)
		if n == 0 {
			continue
		}
		if err := c.Dest.Run(ctx, nil, io.Discard, "scale", strings.ToLower(kindOf(obj))+"/"+nameOf(obj), "-n", ns, fmt.Sprintf("--replicas=%d", n)); err != nil {
			l.Done(ui.Fail, firstLine(err.Error()))
			return err
		}
	}
	for _, obj := range writers {
		if origReplicas(obj) > 0 {
			_, _, _ = c.waitReady(ctx, kindOf(obj), nameOf(obj), ns, l)
		}
	}
	db.PauseSeconds = time.Since(pauseStart).Seconds()
	db.CutoverDone = true
	l.Done(ui.OK, "running on "+c.Dest.Context)
	u.Row(ui.OK, "Writes paused", fmt.Sprintf("%.1f s", db.PauseSeconds))

	// 5. Verify: source is quiet; destination is read in the snapshot.
	l = u.Start("Verify", "counting rows on both sides")
	var mu sync.Mutex
	var wg sync.WaitGroup
	srcCounts := map[string]int64{}
	var srcErr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		for _, t := range tableList {
			out, err := db.sourceQuery(ctx, src, "SELECT count(*) FROM "+t)
			mu.Lock()
			if err != nil && srcErr == nil {
				srcErr = err
			}
			n, _ := strconv.ParseInt(out, 10, 64)
			srcCounts[t] = n
			mu.Unlock()
		}
	}()
	dstCounts := map[string]int64{}
	var dstErr error
	for i, t := range tableList {
		l.Set(fmt.Sprintf("%d of %d tables", i+1, len(tableList)))
		n, err := snap.count(t)
		if err != nil {
			dstErr = err
			break
		}
		dstCounts[t] = n
	}
	wg.Wait()
	if srcErr != nil || dstErr != nil {
		db.Verified = "not-checked"
		l.Done(ui.Warn, "could not count rows")
		return nil
	}
	db.Verified = "match"
	var rows int64
	for _, t := range tableList {
		db.Tables = append(db.Tables, TableCheck{Table: t, SourceRows: srcCounts[t], DestRows: dstCounts[t]})
		rows += srcCounts[t]
		if srcCounts[t] != dstCounts[t] {
			db.Verified = "mismatch"
		}
	}
	if db.Verified == "match" {
		l.Done(ui.OK, fmt.Sprintf("%s  ·  %s rows match", plural(len(tableList), "table"), humanInt(rows)))
	} else {
		var bad []string
		for _, t := range db.Tables {
			if t.SourceRows != t.DestRows {
				bad = append(bad, fmt.Sprintf("%s %d vs %d", t.Table, t.SourceRows, t.DestRows))
			}
		}
		l.Done(ui.Fail, "row counts differ: "+strings.Join(bad, ", "))
	}
	return nil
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

/* ---------- destination snapshot ---------- */

// snapshot is one psql session on the destination holding a REPEATABLE READ
// transaction opened before the destination's workloads start.
type snapshot struct {
	in     io.WriteCloser
	out    *bufio.Reader
	done   chan error
	cancel context.CancelFunc
}

func (c *Config) openSnapshot(ctx context.Context, db *Database) (*snapshot, error) {
	ctx, cancel := context.WithCancel(ctx)
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	s := &snapshot{in: inW, out: bufio.NewReader(outR), done: make(chan error, 1), cancel: cancel}
	go func() {
		err := c.Dest.Run(ctx, inR, outW, append([]string{"exec", "-i", db.DestPod, "-n", c.Options.toNS(), "--"},
			"psql", "-X", "-v", "ON_ERROR_STOP=1", "-U", db.User, "-d", db.Name, "-At")...)
		outW.CloseWithError(err)
		s.done <- err
	}()
	if _, err := io.WriteString(inW, "BEGIN ISOLATION LEVEL REPEATABLE READ;\nSELECT 'komolos-snapshot';\n"); err != nil {
		cancel()
		return nil, err
	}
	for {
		line, err := s.out.ReadString('\n')
		if err != nil {
			cancel()
			return nil, fmt.Errorf("open snapshot on destination: %w", err)
		}
		if strings.TrimSpace(line) == "komolos-snapshot" {
			return s, nil
		}
	}
}

func (s *snapshot) count(table string) (int64, error) {
	if _, err := io.WriteString(s.in, "SELECT 'n=' || count(*) FROM "+table+";\n"); err != nil {
		return 0, err
	}
	for {
		line, err := s.out.ReadString('\n')
		if err != nil {
			return 0, err
		}
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "n=") {
			return strconv.ParseInt(line[2:], 10, 64)
		}
	}
}

func (s *snapshot) close() {
	_, _ = io.WriteString(s.in, "COMMIT;\n\\q\n")
	_ = s.in.Close()
	select {
	case <-s.done:
	case <-time.After(5 * time.Second):
		s.cancel()
	}
}

func splitLines(s string) []string {
	var out []string
	for _, l := range strings.Split(strings.TrimSpace(s), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, l)
		}
	}
	return out
}

func humanInt(n int64) string {
	s := strconv.FormatInt(n, 10)
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	var b strings.Builder
	for i, r := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(r)
	}
	if neg {
		return "-" + b.String()
	}
	return b.String()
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
		if _, err = db.destQuery(ctx, c.Dest, "SELECT 1"); err == nil {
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
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	_, _ = db.destQuery(ctx, c.Dest, "DROP SUBSCRIPTION IF EXISTS "+subName)
}
