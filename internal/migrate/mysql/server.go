package mysql

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"

	"github.com/komolos-io/komolos-agent/internal/dbcheck"
	"github.com/komolos-io/komolos-agent/internal/redact"
)

// Exec runs one program. Tests replace it. Nothing secret may be in args:
// passwords travel in env or on stdin.
type Exec func(ctx context.Context, name string, args, env []string, stdin io.Reader, stdout io.Writer) error

// SystemExec runs the real program and returns its error text.
func SystemExec(ctx context.Context, name string, args, env []string, stdin io.Reader, stdout io.Writer) error {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdin, cmd.Stdout = stdin, stdout
	var errb bytes.Buffer
	cmd.Stderr = &errb
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if s := strings.TrimSpace(errb.String()); s != "" {
			return errors.New(s)
		}
		return err
	}
	return nil
}

// Server is one MySQL or MariaDB server, reached with its own client.
type Server struct {
	Target dbcheck.Target
	Client string // "mysql" or "mariadb"
	Exec   Exec
	Vars   map[string]string // global variables, read once by Load
}

func (s *Server) args() []string {
	a := []string{"--batch", "--skip-column-names", "--raw", "--unbuffered", "--protocol=TCP", "--connect-timeout=10",
		"-h", s.Target.Host, "-P", strconv.Itoa(s.Target.Port)}
	if s.Target.User != "" {
		a = append(a, "-u", s.Target.User)
	}
	return a
}

func (s *Server) env() []string {
	if p := s.Target.Password(); p != "" {
		return []string{"MYSQL_PWD=" + p}
	}
	return nil
}

// run sends sql on stdin, so nothing in it reaches a process list.
func (s *Server) run(ctx context.Context, sql string, extra ...string) (string, error) {
	var out bytes.Buffer
	err := s.Exec(ctx, s.Client, append(s.args(), extra...), s.env(), strings.NewReader(sql+"\n"), &out)
	if err != nil {
		return "", errors.New(s.clean(err.Error()))
	}
	return strings.TrimRight(out.String(), "\n"), nil
}

// Query runs a read in a read-only session: the server refuses any write.
func (s *Server) Query(ctx context.Context, sql string) (string, error) {
	return s.run(ctx, "SET SESSION TRANSACTION READ ONLY;\n"+sql+";")
}

// clean takes the password and anything secret-looking out of error text.
func (s *Server) clean(e string) string {
	if p := s.Target.Password(); p != "" {
		e = strings.ReplaceAll(e, p, "•••")
	}
	return redact.String(e)
}

// Load reads the server's global variables.
func (s *Server) Load(ctx context.Context) error {
	out, err := s.Query(ctx, "SHOW GLOBAL VARIABLES")
	if err != nil {
		return err
	}
	s.Vars = map[string]string{}
	for _, l := range lines(out) {
		k, v, _ := strings.Cut(l, "\t")
		s.Vars[strings.ToLower(k)] = v
	}
	if s.Vars["version"] == "" {
		return errors.New("the server did not report its version")
	}
	return nil
}

func (s *Server) on(k string) bool {
	v := strings.ToUpper(s.Vars[k])
	return v == "ON" || v == "1" || v == "YES"
}

// MariaDB reports whether the server is MariaDB; the two engines' replication
// statements differ.
func (s *Server) MariaDB() bool {
	return strings.Contains(strings.ToLower(s.Vars["version"]+s.Vars["version_comment"]), "mariadb")
}

func (s *Server) engine() string {
	if s.MariaDB() {
		return "MariaDB"
	}
	return "MySQL"
}

var versionRE = regexp.MustCompile(`^(\d+)\.(\d+)\.(\d+)`)

// version is the version as one comparable number: 8.0.36 is 80036.
func (s *Server) version() int {
	m := versionRE.FindStringSubmatch(strings.TrimPrefix(s.Vars["version"], "5.5.5-"))
	if m == nil {
		return 0
	}
	a, _ := strconv.Atoi(m[1])
	b, _ := strconv.Atoi(m[2])
	c, _ := strconv.Atoi(m[3])
	return a*10000 + b*100 + c
}

func (s *Server) versionText() string {
	if m := versionRE.FindString(strings.TrimPrefix(s.Vars["version"], "5.5.5-")); m != "" {
		return m
	}
	return s.Vars["version"]
}

// tls reports whether the server offers encrypted connections.
func (s *Server) tls() bool { return s.on("have_ssl") || s.Vars["ssl_cert"] != "" }

// modern reports whether the server takes the SOURCE/REPLICA statements,
// which MySQL added in 8.0.23 and requires from 8.4. MariaDB keeps the older
// words.
func (s *Server) modern() bool { return !s.MariaDB() && s.version() >= 80023 }

/* ---------- replication statements, per engine and version ---------- */

func (s *Server) startReplica() string {
	if s.modern() {
		return "START REPLICA"
	}
	return "START SLAVE"
}

func (s *Server) stopReplica() string {
	if s.modern() {
		return "STOP REPLICA"
	}
	return "STOP SLAVE"
}

func (s *Server) resetReplica() string {
	if s.modern() {
		return "RESET REPLICA ALL"
	}
	return "RESET SLAVE ALL"
}

// changeSource points the server at a source. The log position is left out:
// the dump sets it, from the same snapshot as its rows.
func (s *Server) changeSource(host string, port int, user, password string, tls bool) string {
	word := "MASTER"
	stmt := "CHANGE MASTER TO "
	if s.modern() {
		word, stmt = "SOURCE", "CHANGE REPLICATION SOURCE TO "
	}
	p := []string{
		word + "_HOST=" + quote(host), word + "_PORT=" + strconv.Itoa(port),
		word + "_USER=" + quote(user), word + "_PASSWORD=" + quote(password),
		word + "_CONNECT_RETRY=5",
	}
	if s.MariaDB() {
		p = append(p, "MASTER_USE_GTID=no")
	} else {
		p = append(p, word+"_AUTO_POSITION=0")
	}
	switch {
	case tls:
		p = append(p, word+"_SSL=1")
	case !s.MariaDB() && s.version() >= 80000:
		p = append(p, word+"_SSL=0")
		if s.modern() {
			p = append(p, "GET_SOURCE_PUBLIC_KEY=1")
		} else {
			p = append(p, "GET_MASTER_PUBLIC_KEY=1")
		}
	default:
		p = append(p, word+"_SSL=0")
	}
	return stmt + strings.Join(p, ", ")
}

// filter limits replication to one database's tables; "" clears it.
func (s *Server) filter(db string) string {
	pat := ""
	if db != "" {
		pat = quote(likeEscape(db) + ".%")
	}
	if s.MariaDB() {
		if pat == "" {
			pat = "''"
		}
		return "SET GLOBAL replicate_wild_do_table = " + pat
	}
	return "CHANGE REPLICATION FILTER REPLICATE_WILD_DO_TABLE = (" + pat + ")"
}

/* ---------- positions ---------- */

// Position is a place in the source's binary log.
type Position struct {
	File string `json:"file"`
	Pos  int64  `json:"pos"`
}

func (p Position) seq() int64 {
	n, _ := strconv.ParseInt(p.File[strings.LastIndex(p.File, ".")+1:], 10, 64)
	return n
}

// Reached reports whether p is at or after q.
func (p Position) Reached(q Position) bool {
	if p.File == "" {
		return false
	}
	if p.seq() != q.seq() {
		return p.seq() > q.seq()
	}
	return p.Pos >= q.Pos
}

func (p Position) String() string { return p.File + ":" + strconv.FormatInt(p.Pos, 10) }

// Position is where the server's binary log is now.
func (s *Server) Position(ctx context.Context) (Position, error) {
	q := "SHOW MASTER STATUS"
	if !s.MariaDB() && s.version() >= 80200 {
		q = "SHOW BINARY LOG STATUS"
	}
	out, err := s.Query(ctx, q)
	if err != nil {
		return Position{}, err
	}
	f := strings.Split(out, "\t")
	if len(f) < 2 {
		return Position{}, errors.New("the source reports no binary log position")
	}
	n, err := strconv.ParseInt(f[1], 10, 64)
	return Position{File: f[0], Pos: n}, err
}

// Replica is the state of the destination's replication.
type Replica struct {
	Configured    bool
	IO, SQL       bool
	Applied       Position
	SecondsBehind string
	Error         string
}

// Replica reads the replication state.
func (s *Server) Replica(ctx context.Context) (Replica, error) {
	q := "SHOW SLAVE STATUS"
	if s.modern() {
		q = "SHOW REPLICA STATUS"
	}
	// \G ends the statement itself, so this does not go through Query. The
	// field names are needed: which fields exist depends on the version.
	out, err := s.run(ctx, "SET SESSION TRANSACTION READ ONLY;\n"+q+"\\G", "--column-names")
	if err != nil {
		return Replica{}, err
	}
	return parseReplica(out), nil
}

func parseReplica(out string) Replica {
	f := map[string]string{}
	for _, l := range lines(out) {
		k, v, ok := strings.Cut(l, ":")
		if ok {
			k = strings.ReplaceAll(strings.ReplaceAll(strings.TrimSpace(k), "Master", "Source"), "Slave", "Replica")
			if _, dup := f[k]; !dup {
				f[k] = strings.TrimSpace(v)
			}
		}
	}
	r := Replica{
		Configured: f["Source_Host"] != "", IO: f["Replica_IO_Running"] == "Yes", SQL: f["Replica_SQL_Running"] == "Yes",
		SecondsBehind: f["Seconds_Behind_Source"],
	}
	r.Applied.File = f["Relay_Source_Log_File"]
	r.Applied.Pos, _ = strconv.ParseInt(f["Exec_Source_Log_Pos"], 10, 64)
	for _, k := range []string{"Last_SQL_Error", "Last_IO_Error"} {
		if f[k] != "" {
			r.Error = redact.String(f[k])
			break
		}
	}
	return r
}

/* ---------- quoting ---------- */

func quote(s string) string {
	return "'" + strings.NewReplacer(`\`, `\\`, `'`, `\'`, "\n", `\n`, "\x00", `\0`).Replace(s) + "'"
}

func ident(s string) string { return "`" + strings.ReplaceAll(s, "`", "``") + "`" }

func likeEscape(s string) string {
	return strings.NewReplacer(`\`, `\\`, `_`, `\_`, `%`, `\%`).Replace(s)
}

func lines(s string) []string {
	var out []string
	for _, l := range strings.Split(s, "\n") {
		if l = strings.TrimRight(l, "\r"); strings.TrimSpace(l) != "" {
			out = append(out, l)
		}
	}
	return out
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	if len(s) > 240 {
		s = s[:240] + "…"
	}
	return s
}

func atoi(s string) int64 {
	n, _ := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	return n
}

func plural(n int, w string) string {
	if n == 1 {
		return "1 " + w
	}
	return fmt.Sprintf("%d %ss", n, w)
}
