// Package estate finds the databases a customer runs, without being told
// where to look, and says for each one where it was found and how: which
// Kubernetes context, namespace and workload; which AWS account, region and
// instance; which server or container. It reads the numbers the platform
// already keeps (replicas, storage, CPU, connections) and, once signed in to
// a PostgreSQL database, the database's own.
//
// Everything is read with the logins already on this machine and the
// platforms' own tools, read-only. Nothing is sent to Komolos. No password
// or token is kept in what this package returns: a password found in a pod
// spec or typed in is held only by the connection that uses it.
package estate

import (
	"context"
	"fmt"
	"net"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/komolos-io/komolos-agent/internal/sessions"
)

// Kinds of place a database is found in.
const (
	Kubernetes = "kubernetes"
	AWS        = "aws"
	Machine    = "machine"
	Server     = "server"
)

// Source states.
const (
	Waiting    = "waiting"     // not started yet
	Scanning   = "scanning"    // being read now
	Read       = "read"        // read through
	Partial    = "partial"     // read, with parts that could not be
	Failed     = "failed"      // could not be read
	SignIn     = "sign in"     // the login has expired
	NotScanned = "not scanned" // found, read when asked (servers over SSH)
)

// Source is one place the scan looked: a kubeconfig context, an AWS
// account, this machine, a server.
type Source struct {
	ID   string `json:"id"`
	Kind string `json:"kind"`
	// Name is the login's own name: the context, the profile, the host.
	Name string `json:"name"`
	// Detail names what it reaches: the cluster, the account, the address.
	Detail string `json:"detail,omitempty"`
	State  string `json:"state"`
	// Note says what went wrong, or what to do.
	Note string `json:"note,omitempty"`
	// Fix is a command that fixes it, ready to paste.
	Fix   string        `json:"fix,omitempty"`
	Found int           `json:"found"`
	Took  time.Duration `json:"took,omitempty"`
	// Ran is every command the scan ran for this source, without secrets.
	Ran []string `json:"ran,omitempty"`
	// Also names other logins that reach the same place.
	Also []string `json:"also,omitempty"`
	// Regions is, for AWS, how many regions were read and in which any
	// database was found.
	Regions int       `json:"regions,omitempty"`
	At      time.Time `json:"at"`
}

// Place is where a database lives, as precisely as the scan could tell.
type Place struct {
	Kind string `json:"kind"`
	// Source is the ID of the Source it was found through.
	Source string `json:"source"`
	// Login is the context, profile or host name used to find it.
	Login     string   `json:"login"`
	Cluster   string   `json:"cluster,omitempty"`
	Server    string   `json:"server,omitempty"` // the API server or host address
	Namespace string   `json:"namespace,omitempty"`
	Account   string   `json:"account,omitempty"`
	Region    string   `json:"region,omitempty"`
	Zone      string   `json:"zone,omitempty"`
	Network   string   `json:"network,omitempty"` // a VPC
	Host      string   `json:"host,omitempty"`
	Nodes     []string `json:"nodes,omitempty"`
	// Workload is kind/name: statefulset/orders-db, rds/orders, container/pg.
	Workload string `json:"workload"`
}

// Path is the place as a trail, outermost first.
func (p Place) Path() []string {
	switch p.Kind {
	case Kubernetes:
		return nonEmpty(p.Login, p.Namespace, p.Workload)
	case AWS:
		return nonEmpty(p.Login, p.Region, p.Workload)
	case Machine:
		return nonEmpty("this machine", p.Workload)
	}
	return nonEmpty(p.Login, p.Workload)
}

// Fact is a named value, shown in the order found.
type Fact struct {
	Name  string `json:"name"`
	Value string `json:"value"`
	// Use is how full, 0 to 1, when the fact is an amount of something
	// with a limit; -1 when there is none.
	Use float64 `json:"use"`
}

// Series is a measure over time, oldest first.
type Series struct {
	Name   string    `json:"name"`
	Unit   string    `json:"unit"`
	Points []float64 `json:"points"`
	// Step is the time between points.
	Step time.Duration `json:"step"`
	// Max is the ceiling, when there is one (100 for a percentage).
	Max float64 `json:"max,omitempty"`
	// From says where it was read: "CloudWatch", "kubectl top".
	From string `json:"from"`
}

// Last is the newest point, or false when there is none.
func (s Series) Last() (float64, bool) {
	if len(s.Points) == 0 {
		return 0, false
	}
	return s.Points[len(s.Points)-1], true
}

// Login is what is known about signing in to a database, never a secret.
type Login struct {
	User     string `json:"user,omitempty"`
	Database string `json:"database,omitempty"`
	// PasswordIn says where a password is kept: "secret shop/orders-db
	// (password)", "AWS Secrets Manager", "the pod spec". Empty when not
	// known.
	PasswordIn string `json:"password_in,omitempty"`
	// Secret is how to read it, when the customer chooses to.
	Secret *SecretRef `json:"-"`
	// TLS is what the platform says about encryption, if anything.
	TLS string `json:"tls,omitempty"`
}

// SecretRef is a place a password may be read from, with the customer's
// own login, when they choose to. What it points at is never kept here.
type SecretRef struct {
	// Kind is "kubernetes" or "aws".
	Kind      string
	Context   string
	Namespace string
	Name      string
	Key       string
	// Profile, Region and ARN for AWS Secrets Manager.
	Profile, Region, ARN string
	// inline is a password that was in plain text in a pod spec. It is
	// used only to connect and never shown.
	inline string
}

// Route is how to reach a database from this machine.
type Route struct {
	// Host and Port to connect to directly. For Kubernetes this is the
	// service's name inside the cluster.
	Host string `json:"host,omitempty"`
	Port int    `json:"port,omitempty"`
	// Forward, when set, is what kubectl port-forward opens, because the
	// address is only reachable inside the cluster: svc/orders-db.
	Forward        string `json:"forward,omitempty"`
	ForwardContext string `json:"forward_context,omitempty"`
	ForwardNS      string `json:"forward_namespace,omitempty"`
	// Public says whether the platform says it is reachable from the
	// internet (RDS PubliclyAccessible), when it says.
	Public *bool `json:"public,omitempty"`
}

// Address is host:port.
func (r Route) Address() string {
	if r.Port == 0 {
		return r.Host
	}
	return fmt.Sprintf("%s:%d", r.Host, r.Port)
}

// Database is one database server found.
type Database struct {
	ID      string `json:"id"`
	Engine  string `json:"engine"` // postgresql, mysql, mariadb, oracle, sqlserver, mongodb, or the platform's name
	Version string `json:"version,omitempty"`
	Name    string `json:"name"`
	// Kind is what it runs as: StatefulSet, CloudNativePG cluster, RDS
	// instance, Aurora cluster, container, process.
	Kind   string `json:"kind"`
	Status string `json:"status"`
	// Healthy is false when the platform reports it is not serving.
	Healthy bool  `json:"healthy"`
	Place   Place `json:"place"`
	// How is the evidence it was recognised by, in plain words.
	How    []string `json:"how"`
	Facts  []Fact   `json:"facts"`
	Series []Series `json:"series,omitempty"`
	Route  Route    `json:"route"`
	Login  Login    `json:"login"`
	// SizeBytes is what the platform says the data takes, or the storage
	// it was given; SizeKind says which ("used", "allocated").
	SizeBytes int64  `json:"size_bytes,omitempty"`
	SizeKind  string `json:"size_kind,omitempty"`
	// Moves says whether this version moves the engine.
	Moves bool      `json:"moves"`
	Seen  time.Time `json:"seen"`
}

// Fact returns the value of a named fact.
func (d Database) Fact(name string) string {
	for _, f := range d.Facts {
		if f.Name == name {
			return f.Value
		}
	}
	return ""
}

// Metric returns the named series.
func (d Database) Metric(name string) (Series, bool) {
	for _, s := range d.Series {
		if s.Name == name {
			return s, true
		}
	}
	return Series{}, false
}

// EngineName is how an engine is written for people.
func EngineName(e string) string {
	switch e {
	case "postgresql":
		return "PostgreSQL"
	case "mysql":
		return "MySQL"
	case "mariadb":
		return "MariaDB"
	case "oracle":
		return "Oracle"
	case "sqlserver":
		return "SQL Server"
	case "mongodb":
		return "MongoDB"
	case "docdb":
		return "DocumentDB"
	case "neptune":
		return "Neptune"
	case "redis":
		return "Redis"
	}
	if e == "" {
		return "unknown"
	}
	return e
}

// moves reports whether this version moves the engine. PostgreSQL is
// copied live; the others are found and listed.
func moves(engine string) bool { return engine == "postgresql" }

// Estate is everything found so far. It is safe to use from many
// goroutines; Changed is called after every change, so a screen can redraw.
type Estate struct {
	mu      sync.Mutex
	sources []Source
	dbs     []Database
	live    map[string]*Live
	started time.Time
	done    bool
	Changed func()
}

// New makes an empty estate.
func New(changed func()) *Estate {
	if changed == nil {
		changed = func() {}
	}
	return &Estate{live: map[string]*Live{}, Changed: changed}
}

// View is a copy of the estate at one moment.
type View struct {
	Sources   []Source   `json:"sources"`
	Databases []Database `json:"databases"`
	Started   time.Time  `json:"started"`
	// Done is true once every source that is read by itself has been.
	Done bool `json:"done"`
	// Live is what connected databases report, by database ID.
	Live map[string]LiveView `json:"-"`
}

// View copies the estate.
func (e *Estate) View() View {
	e.mu.Lock()
	defer e.mu.Unlock()
	v := View{Sources: slices.Clone(e.sources), Databases: make([]Database, len(e.dbs)), Started: e.started,
		Done: e.done, Live: map[string]LiveView{}}
	for i, d := range e.dbs {
		d.Facts = slices.Clone(d.Facts)
		d.How = slices.Clone(d.How)
		d.Series = slices.Clone(d.Series)
		v.Databases[i] = d
	}
	for id, l := range e.live {
		v.Live[id] = l.view()
	}
	return v
}

// setSource adds or replaces a source.
func (e *Estate) setSource(s Source) {
	e.mu.Lock()
	s.At = time.Now()
	i := slices.IndexFunc(e.sources, func(x Source) bool { return x.ID == s.ID })
	if i < 0 {
		e.sources = append(e.sources, s)
	} else {
		if s.Ran == nil {
			s.Ran = e.sources[i].Ran
		}
		e.sources[i] = s
	}
	e.mu.Unlock()
	e.Changed()
}

func (e *Estate) source(id string) (Source, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, s := range e.sources {
		if s.ID == id {
			return s, true
		}
	}
	return Source{}, false
}

// found replaces what a source found with dbs.
func (e *Estate) found(source string, dbs []Database) {
	e.mu.Lock()
	keep := e.dbs[:0:0]
	for _, d := range e.dbs {
		if d.Place.Source != source {
			keep = append(keep, d)
		}
	}
	for i := range dbs {
		dbs[i].Place.Source = source
		dbs[i].Moves = moves(dbs[i].Engine)
		if dbs[i].ID == "" {
			dbs[i].ID = source + "/" + dbs[i].Place.Namespace + "/" + dbs[i].Place.Region + "/" + dbs[i].Place.Workload
		}
	}
	e.dbs = append(keep, dbs...)
	sortDatabases(e.dbs)
	e.mu.Unlock()
	e.Changed()
}

// update changes one database in place, if it is still there.
func (e *Estate) update(id string, f func(d *Database)) {
	e.mu.Lock()
	for i := range e.dbs {
		if e.dbs[i].ID == id {
			f(&e.dbs[i])
		}
	}
	e.mu.Unlock()
	e.Changed()
}

// Database returns one database by ID.
func (e *Estate) Database(id string) (Database, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, d := range e.dbs {
		if d.ID == id {
			return d, true
		}
	}
	return Database{}, false
}

// secretOf returns the way to a database's password, with any inline
// password, for the connection form. It never leaves this package except
// into a connection.
func (e *Estate) secretOf(id string) *SecretRef {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, d := range e.dbs {
		if d.ID == id && d.Login.Secret != nil {
			c := *d.Login.Secret
			return &c
		}
	}
	return nil
}

// sortDatabases puts what this version moves first, then the largest.
func sortDatabases(dbs []Database) {
	sort.SliceStable(dbs, func(i, j int) bool {
		a, b := dbs[i], dbs[j]
		if a.Moves != b.Moves {
			return a.Moves
		}
		if a.SizeBytes != b.SizeBytes {
			return a.SizeBytes > b.SizeBytes
		}
		return a.Name < b.Name
	})
}

func nonEmpty(ss ...string) []string {
	var out []string
	for _, s := range ss {
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

// Env is everything the scan touches, so tests can fake it.
type Env struct {
	sessions.Env
	// Dial opens a connection's TCP connection.
	Dial func(ctx context.Context, address string) (net.Conn, error)
	// Probe opens the TCP connections that see what listens on this
	// machine. Nil is a dial with a short timeout.
	Probe func(ctx context.Context, address string) (net.Conn, error)
	// Forward starts kubectl port-forward with args and returns the local
	// address it listens on, and how to stop it.
	Forward func(ctx context.Context, args []string) (addr string, stop func(), err error)
	// Parallel bounds how many reads run at once. Zero is 6.
	Parallel int
}

func (e Env) run(ctx context.Context, _ string, name string, args ...string) ([]byte, string, error) {
	line := name + " " + strings.Join(args, " ")
	b, err := e.Run(ctx, sessions.Command{Name: name, Args: args})
	return b, line, err
}

// firstLine is the first line of an error, short.
func firstLine(s string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	s = strings.TrimPrefix(s, "error: ")
	if len(s) > 200 {
		s = s[:200] + "…"
	}
	return s
}
