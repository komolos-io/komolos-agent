// Package dbcheck reads a database you point at, read-only: which engine and
// version answers at an address, and the catalog facts a live move depends
// on (replication settings, size, tables without a primary key).
//
// It never stores or prints a password. A password given in a connection
// string is kept in memory for this run and handed to the engine's own client
// through its environment variable (PGPASSWORD, MYSQL_PWD), never on a
// command line. Without one, the client's own files (~/.pgpass, ~/.my.cnf)
// are used, as with the cloud sessions.
package dbcheck

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
)

// Engine names, as in the inventory.
type Engine string

const (
	PostgreSQL Engine = "postgresql"
	MySQL      Engine = "mysql"
	MariaDB    Engine = "mariadb"
	Oracle     Engine = "oracle"
	SQLServer  Engine = "sqlserver"
	MongoDB    Engine = "mongodb"
)

// Name is the engine's display name.
func (e Engine) Name() string {
	switch e {
	case PostgreSQL:
		return "PostgreSQL"
	case MySQL:
		return "MySQL"
	case MariaDB:
		return "MariaDB"
	case Oracle:
		return "Oracle"
	case SQLServer:
		return "SQL Server"
	case MongoDB:
		return "MongoDB"
	}
	return "unknown engine"
}

// DefaultPort is the engine's usual port.
func (e Engine) DefaultPort() int {
	switch e {
	case PostgreSQL:
		return 5432
	case MySQL, MariaDB:
		return 3306
	case Oracle:
		return 1521
	case SQLServer:
		return 1433
	case MongoDB:
		return 27017
	}
	return 0
}

// probeOrder is the order ports are tried when the address names no engine
// and no port.
var probeOrder = []Engine{PostgreSQL, MySQL, SQLServer, Oracle, MongoDB}

func engineForPort(port int) Engine {
	for _, e := range probeOrder {
		if e.DefaultPort() == port {
			return e
		}
	}
	return ""
}

var schemes = map[string]Engine{
	"postgres": PostgreSQL, "postgresql": PostgreSQL, "mysql": MySQL, "mariadb": MariaDB,
	"sqlserver": SQLServer, "mssql": SQLServer, "oracle": Oracle, "mongodb": MongoDB, "mongodb+srv": MongoDB,
}

// Target is a database to read. Its password is unexported so it never
// reaches JSON, YAML or the screen.
type Target struct {
	Engine   Engine `json:"engine,omitempty"`
	Host     string `json:"host"`
	Port     int    `json:"port,omitempty"`
	Database string `json:"database,omitempty"`
	User     string `json:"user,omitempty"`
	// Params are the connection options kept from the string (sslmode and
	// the like); anything that looks like a secret is dropped.
	Params   map[string]string `json:"params,omitempty"`
	password string
}

// HasPassword reports whether the string held a password (used for this run
// only).
func (t Target) HasPassword() bool { return t.password != "" }

func secretKey(k string) bool {
	k = strings.ToLower(k)
	for _, w := range []string{"pass", "secret", "token", "key", "cred"} {
		if strings.Contains(k, w) {
			return true
		}
	}
	return false
}

// Parse reads an address the engineer typed: a URL
// (postgresql://user:pass@host:5432/db?sslmode=require), libpq key=value
// pairs (host=db1 port=5432 dbname=app user=app), or host[:port][/database].
func Parse(s string) (Target, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return Target{}, errors.New("no address given")
	}
	var t Target
	switch {
	case strings.Contains(s, "://"):
		u, err := url.Parse(s)
		if err != nil {
			// The error text can repeat the input, password included.
			return Target{}, errors.New("not a valid connection string")
		}
		e, ok := schemes[strings.ToLower(u.Scheme)]
		if !ok {
			return Target{}, fmt.Errorf("unknown database type %q", u.Scheme)
		}
		t.Engine = e
		if u.User != nil {
			t.User = u.User.Username()
			t.password, _ = u.User.Password()
		}
		t.Host = u.Hostname()
		if p := u.Port(); p != "" {
			n, err := strconv.Atoi(p)
			if err != nil {
				return Target{}, fmt.Errorf("bad port %q", p)
			}
			t.Port = n
		}
		t.Database = strings.TrimPrefix(u.Path, "/")
		for k, v := range u.Query() {
			t.setParam(k, v[len(v)-1])
		}
	case strings.Contains(s, "="):
		for _, f := range strings.Fields(s) {
			k, v, ok := strings.Cut(f, "=")
			if !ok {
				return Target{}, fmt.Errorf("expected key=value, got %q", f)
			}
			v = strings.Trim(v, "'")
			switch strings.ToLower(k) {
			case "host", "hostaddr":
				t.Host = v
			case "port":
				n, err := strconv.Atoi(v)
				if err != nil {
					return Target{}, fmt.Errorf("bad port %q", v)
				}
				t.Port = n
			case "dbname", "database":
				t.Database = v
			case "user":
				t.User = v
			default:
				t.setParam(k, v)
			}
		}
		if t.Engine == "" {
			t.Engine = PostgreSQL // key=value pairs are libpq's form
		}
	default:
		hostport, db, _ := strings.Cut(s, "/")
		t.Database = db
		if user, h, ok := strings.Cut(hostport, "@"); ok {
			t.User, hostport = user, h
		}
		host, port, err := net.SplitHostPort(hostport)
		if err != nil {
			host = strings.Trim(hostport, "[]")
		} else {
			n, err := strconv.Atoi(port)
			if err != nil {
				return Target{}, fmt.Errorf("bad port %q", port)
			}
			t.Port = n
		}
		t.Host = host
	}
	if t.Host == "" {
		return Target{}, errors.New("no host in the address")
	}
	if t.Engine == "" && t.Port != 0 {
		t.Engine = engineForPort(t.Port)
	}
	if t.Port == 0 && t.Engine != "" {
		t.Port = t.Engine.DefaultPort()
	}
	return t, nil
}

func (t *Target) setParam(k, v string) {
	switch {
	case strings.EqualFold(k, "password"):
		t.password = v
	case secretKey(k):
		// dropped: never kept, never shown
	default:
		if t.Params == nil {
			t.Params = map[string]string{}
		}
		t.Params[k] = v
	}
}

// Address is host:port, or the host alone while the port is not known.
func (t Target) Address() string {
	if t.Port == 0 {
		return t.Host
	}
	return net.JoinHostPort(t.Host, strconv.Itoa(t.Port))
}

// String is the target as it is shown and saved: no password, ever.
func (t Target) String() string {
	s := t.Address()
	if t.User != "" {
		s = t.User + "@" + s
	}
	if t.Database != "" {
		s += "/" + t.Database
	}
	if t.Engine != "" {
		s = string(t.Engine) + "://" + s
	}
	return s
}

// Loopback reports whether the host is this machine, which a destination
// elsewhere cannot reach.
func (t Target) Loopback() bool {
	if strings.EqualFold(t.Host, "localhost") {
		return true
	}
	ip := net.ParseIP(t.Host)
	return ip != nil && ip.IsLoopback()
}

// ClientConn is how PostgreSQL's own clients (psql, pg_dump) reach t: a
// connection URI with no password in it, and the environment that carries
// the password, if one was given, for this run only. The URI may be shown;
// the environment never is.
func (t Target) ClientConn(database string) (uri string, env []string) {
	if database == "" {
		database = t.Database
	}
	u := url.URL{Scheme: "postgresql", Host: t.Address(), Path: "/" + database}
	if t.User != "" {
		u.User = url.User(t.User)
	}
	q := url.Values{}
	for k, v := range t.Params {
		q.Set(k, v)
	}
	q.Set("connect_timeout", "10")
	q.Set("application_name", "komolos-agent")
	u.RawQuery = q.Encode()
	if t.password != "" {
		env = append(env, "PGPASSWORD="+t.password)
	}
	return u.String(), env
}

// Secret is the password given for this run, so a caller can take it out
// of a client's error text. It is never saved or shown.
func (t Target) Secret() string { return t.password }
