package setup

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/komolos-io/komolos-agent/internal/pglive"
	"github.com/komolos-io/komolos-agent/internal/ui"
)

// TLS modes, as libpq names them.
const (
	TLSFull    = "verify-full" // encrypted; certificate and name checked
	TLSCA      = "verify-ca"   // encrypted; certificate checked, name not
	TLSRequire = "require"     // encrypted; server not checked
	TLSOff     = "disable"
)

// SystemCA asks libpq (16 or later) to use the machine's own certificates.
const SystemCA = "system"

// Conn is a PostgreSQL connection as filled in. Its password is unexported
// so it never reaches a report or the screen.
type Conn struct {
	Host     string
	Port     int
	Database string
	User     string
	TLS      string
	// CA is the certificate file's path on the machine that connects.
	CA       string
	password string
}

// SetPassword keeps a password in memory for this run.
func (c *Conn) SetPassword(p string) { c.password = p }

// HasPassword reports whether one was given.
func (c Conn) HasPassword() bool { return c.password != "" }

// Address is host:port.
func (c Conn) Address() string { return net.JoinHostPort(c.Host, strconv.Itoa(c.Port)) }

// Validate finds a value that cannot work before anything runs. The field
// it returns is the one to ask for again.
func (c Conn) Validate() (field string, err error) {
	bad := func(s string) bool { return strings.ContainsAny(s, "\r\n\x00") }
	switch {
	case c.Host == "":
		return "address", errors.New("the server's address is missing")
	case strings.HasPrefix(c.Host, "-") || strings.HasPrefix(c.Host, "/") || strings.ContainsAny(c.Host, " \t,'\"`$;&|<>\\\r\n\x00"):
		return "address", fmt.Errorf("%q is not a server name or IP address", c.Host)
	case c.Port < 1 || c.Port > 65535:
		return "port", errors.New("the port must be between 1 and 65535")
	case c.Database == "" || bad(c.Database):
		return "database", errors.New("the database name is missing")
	case c.User == "" || bad(c.User):
		return "user", errors.New("the user name is missing")
	case bad(c.password):
		return "password", errors.New("a password cannot hold a line break")
	case bad(c.CA):
		return "certificate", errors.New("that is not a file path")
	}
	switch c.TLS {
	case TLSFull, TLSCA:
		if c.CA == "" {
			return "certificate", errors.New("checking the server's certificate needs the CA certificate that signed it")
		}
		if c.CA == SystemCA && c.TLS != TLSFull {
			return "encryption", errors.New("the system's certificates only work with the name check on")
		}
	case TLSRequire, TLSOff:
	default:
		return "encryption", fmt.Errorf("unknown encryption setting %q", c.TLS)
	}
	return "", nil
}

// connString is the connection for libpq, without the password. psql older
// than 12 does not know gssencmode, which is off so that a server without
// Kerberos answers once, not twice.
func (c Conn) connString(client string, extra ...string) string {
	kv := []string{"host", c.Host, "port", strconv.Itoa(c.Port), "dbname", c.Database, "user", c.User,
		"sslmode", c.TLS, "connect_timeout", "8", "application_name", "komolos-connect",
		"passfile", "komolos-uses-no-password-file"}
	if c.CA != "" && (c.TLS == TLSFull || c.TLS == TLSCA) {
		kv = append(kv, "sslrootcert", c.CA)
	}
	if major(client) >= 12 {
		kv = append(kv, "gssencmode", "disable")
	}
	kv = append(kv, extra...)
	var b strings.Builder
	esc := strings.NewReplacer(`\`, `\\`, `'`, `\'`)
	for i := 0; i+1 < len(kv); i += 2 {
		if i > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(kv[i] + "='" + esc.Replace(kv[i+1]) + "'")
	}
	return b.String()
}

// factsSQL reads what the copy depends on, in one row. It reads settings and
// catalogs only.
const factsSQL = `SELECT current_setting('server_version_num'), split_part(current_setting('server_version'), ' ', 1),
 coalesce(host(inet_client_addr()), ''), coalesce(host(inet_server_addr()), ''),
 coalesce((SELECT version || ' ' || cipher FROM pg_stat_ssl WHERE pid = pg_backend_pid() AND ssl), ''),
 pg_is_in_recovery(), current_setting('wal_level'),
 current_setting('max_replication_slots'), (SELECT count(*) FROM pg_replication_slots),
 current_setting('max_wal_senders'), (SELECT count(*) FROM pg_stat_replication),
 (SELECT rolsuper FROM pg_roles WHERE rolname = current_user),
 coalesce((SELECT string_agg(rolname, ',') FROM pg_roles WHERE rolname IN ('rds_superuser', 'cloudsqlsuperuser', 'azure_pg_admin', 'alloydbsuperuser')), ''),
 pg_database_size(current_database());
`

type serverFacts struct {
	num                             int
	version, client, server, tls    string
	standby, super                  bool
	wal, managed                    string
	slots, slotsUsed, send, sendUse int
	size                            int64
}

func parseFacts(s string) (serverFacts, error) {
	f := strings.Split(strings.TrimRight(lastLine(s), "\r"), "\t")
	if len(f) != 14 {
		return serverFacts{}, errors.New("the server's answer could not be read")
	}
	n := func(i int) int { v, _ := strconv.Atoi(f[i]); return v }
	size, _ := strconv.ParseInt(f[13], 10, 64)
	return serverFacts{num: n(0), version: f[1], client: f[2], server: f[3], tls: f[4], standby: f[5] == "t", wal: f[6],
		slots: n(7), slotsUsed: n(8), send: n(9), sendUse: n(10), super: f[11] == "t", managed: f[12], size: size}, nil
}

// Test is one connection tested from one place.
type Test struct {
	Conn  Conn
	Place Place
	// Speed also measures how fast rows can move, by sending made-up ones.
	Speed bool
	Watch Watch
	// Timeouts, shortened by tests.
	Connect, Large time.Duration

	facts Facts
	srv   serverFacts
	rep   *Report
}

const largeReply = 4 << 20

// Run makes the checks in order and stops at the first failure. The error is
// only for a test that was interrupted; a failed check is in the report.
func (t *Test) Run(ctx context.Context) (*Report, error) {
	if t.Connect == 0 {
		t.Connect = 25 * time.Second
	}
	if t.Large == 0 {
		t.Large = 30 * time.Second
	}
	t.rep = &Report{Schema: Schema, Kind: "postgresql", Address: t.Conn.Address(), Database: t.Conn.Database, User: t.Conn.User,
		Encryption: t.Conn.TLS, CA: t.Conn.CA, TestedFrom: t.Place.Name(), TestedAt: time.Now().UTC().Truncate(time.Second)}
	steps := []func(context.Context) bool{t.machine, t.connect, t.server, t.copyLogin, t.rights, t.large, t.delay}
	if t.Speed {
		steps = append(steps, t.speed)
	}
	for _, s := range steps {
		ok := s(ctx)
		if ctx.Err() != nil {
			return t.rep, ctx.Err()
		}
		if !ok {
			return t.rep, nil
		}
	}
	t.rep.Passed = true
	return t.rep, nil
}

func (t *Test) add(m ui.Mark, id, name, value string) {
	t.result(Check{ID: id, Name: name, Value: value}.with(m))
}

func (t *Test) result(c Check) {
	t.rep.Checks = append(t.rep.Checks, c)
	t.Watch.Result(c)
}

func (t *Test) fail(id, name string, f fault) bool {
	t.result(Check{ID: id, Name: name, Value: f.what, Fix: f.fix, Side: f.side, Raw: f.raw}.with(ui.Fail))
	return false
}

var checkNames = map[string]string{
	CheckMachine: "Tested from", CheckName: "Name", CheckPort: "Port", CheckTLS: "Encryption", CheckLogin: "Login",
	CheckServer: "Server settings", CheckCopy: "Copy's own login", CheckRights: "Rights", CheckLarge: "Large replies",
	CheckDelay: "Delay", CheckSpeed: "Speed",
}

// checksCA reports whether the connection uses a certificate file.
func (t *Test) checksCA() bool {
	return t.Conn.CA != SystemCA && (t.Conn.TLS == TLSFull || t.Conn.TLS == TLSCA)
}

func (t *Test) machine(ctx context.Context) bool {
	name := checkNames[CheckMachine]
	stop := t.Watch.Start(name, "looking for psql on "+t.Place.Name())
	ca := ""
	if t.checksCA() {
		ca = t.Conn.CA
	}
	f, err := t.Place.Facts(ctx, t.Conn.Host, ca)
	stop()
	if err != nil {
		return t.fail(CheckMachine, name, placeFault(err))
	}
	t.facts = f
	if f.Client == "" {
		return t.fail(CheckMachine, name, noClientFault(t.Place.Name()))
	}
	v := t.Place.Name() + " · psql " + f.Client
	if f.From != "" {
		v += " · address " + f.From
	}
	t.add(ui.OK, CheckMachine, name, v)
	return true
}

func noClientFault(place string) fault {
	return fault{what: "psql is not installed on " + place, side: SideDest, fix: []string{
		"Install the PostgreSQL client there (postgresql-client on Debian and Ubuntu, postgresql on Red Hat),",
		"or test from the destination database's own server or pod, which has it."}}
}

func placeFault(err error) fault {
	var p PlaceError
	if errors.As(err, &p) {
		return fault{what: "could not run the test on " + p.Place, fix: p.Fix, side: SideDest, raw: p.Detail}
	}
	return fault{what: firstOf(err.Error()), side: SideDest}
}

// query runs sql over the connection as filled in.
func (t *Test) query(ctx context.Context, limit time.Duration, sql string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	return t.Place.PSQL(ctx, t.Conn.connString(t.facts.Client), t.Conn.password, sql)
}

// connect makes one connection with the same library the database uses, and
// reads how far it got.
func (t *Test) connect(ctx context.Context) bool {
	stop := t.Watch.Start("Connecting", "to "+t.Conn.Address())
	out, err := t.query(ctx, t.Connect, factsSQL)
	stop()
	if ctx.Err() != nil {
		return false
	}
	var ce ClientError
	switch {
	case err == nil:
	case errors.As(err, &ce):
		f := read(t.Conn, t.facts, t.Place.Name(), ce.Msg)
		at := reached(ce.Msg)
		if f.check == CheckPort && strings.Contains(ce.Msg, "timeout expired") {
			f = t.silent(ctx, f)
		}
		if strings.Contains(ce.Msg, "certificate verify failed") {
			if cert, ok := t.Place.Certificate(ctx, t.Conn.Address(), t.Conn.CA); ok {
				raw := f.raw
				f = certFault(t.Conn, t.Place.Name(), cert)
				f.raw = raw
			}
		}
		for _, id := range connectOrder[:max(depth(f.check), 0)] {
			t.passed(id, at)
		}
		return t.fail(f.check, checkNames[f.check], f)
	case errors.Is(err, errTimedOut):
		return t.fail(CheckPort, checkNames[CheckPort], fault{side: SideNetwork, fix: dropped(t.Conn, t.facts, t.Place.Name()),
			what: "no answer from " + t.Conn.Host + " port " + strconv.Itoa(t.Conn.Port) + " in " + ui.Duration(t.Connect)})
	default:
		return t.fail(CheckMachine, checkNames[CheckMachine], placeFault(err))
	}
	s, err := parseFacts(out)
	if err != nil {
		return t.fail(CheckLogin, checkNames[CheckLogin], fault{what: err.Error(), side: SideYou, fix: []string{"Point at the PostgreSQL server itself, not a proxy."}})
	}
	t.srv = s
	t.passed(CheckName, s.server)
	t.passed(CheckPort, s.server)
	if t.checksCA() && t.facts.DBReads == "no" {
		return t.fail(CheckTLS, checkNames[CheckTLS], fault{side: SideDest, what: "the certificate is right, but the database cannot read " + t.Conn.CA, fix: []string{
			"PostgreSQL runs as the postgres user on " + t.Place.Name() + ", and the copy connects as it.",
			"Put the file where that user can read it, for example /etc/ssl/certs, with chmod 644. A CA certificate is not a secret."}})
	}
	t.tls()
	v := t.Conn.User + " on " + t.Conn.Database
	if s.client != "" {
		v += " · the server sees " + s.client
		if t.facts.From != "" && t.facts.From != s.client && !loopback(s.client) {
			v += " (through NAT)"
		}
	}
	t.add(ui.OK, CheckLogin, checkNames[CheckLogin], v)
	return true
}

// silent tells apart the three ways a connection gets no answer: the port
// never opens, it opens and nobody speaks, or only full-size packets are
// lost, so the encryption handshake hangs.
func (t *Test) silent(ctx context.Context, f fault) fault {
	if t.smallPacketsPass(ctx) {
		f.check, f.what, f.fix = CheckTLS, "the port answers, but the encryption handshake never finishes", mtuFix
		return f
	}
	stop := t.Watch.Start("Connecting", "looking closer: does the port open")
	defer stop()
	if open, known := t.Place.Open(ctx, t.Conn.Host, t.Conn.Port); known && open {
		f.what = "port " + strconv.Itoa(t.Conn.Port) + " opens, but nothing answers behind it"
		f.side = SideSource
		f.fix = []string{"A load balancer or proxy whose database is down does this. Point at the database server itself, or check what the proxy sends to."}
	}
	return f
}

// smallPacketsPass tells a port nobody answers on from one where only
// full-size packets are lost: without encryption the first exchange fits in
// small ones, so any reply from the server means the port is open. It uses a
// made-up login, so nothing real crosses the network in the clear.
func (t *Test) smallPacketsPass(ctx context.Context) bool {
	if t.Conn.TLS == TLSOff {
		return false
	}
	stop := t.Watch.Start("Connecting", "looking closer: small packets only")
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, t.Connect)
	defer cancel()
	c := t.Conn
	c.TLS, c.User, c.password = TLSOff, pglive.ReplRole, pglive.NewPassword()
	_, err := t.Place.PSQL(ctx, c.connString(t.facts.Client), c.password, "SELECT 1;\n")
	var ce ClientError
	return err == nil || errors.As(err, &ce) && strings.Contains(ce.Msg, "FATAL:")
}

var mtuFix = []string{
	"Full-size packets are lost on the way, which is usual on a VPN or tunnel with its packet size (MTU) too high.",
	"Lower the MTU on the tunnel at both ends (try 1380), or let ICMP \"fragmentation needed\" through the firewalls."}

// passed writes the OK row of a stage the connection got past.
func (t *Test) passed(id, at string) {
	switch id {
	case CheckName:
		if net.ParseIP(t.Conn.Host) != nil {
			return // nothing to look up
		}
		v := t.Conn.Host
		if len(t.facts.Addresses) > 0 {
			v += " is " + strings.Join(t.facts.Addresses[:min(3, len(t.facts.Addresses))], ", ")
		}
		if t.Conn.isLoopback() && !t.Place.Here() {
			t.result(Check{ID: id, Name: checkNames[id], Value: v + ": that is " + t.Place.Name() + " itself"}.with(ui.Warn))
			return
		}
		t.add(ui.OK, id, checkNames[id], v)
	case CheckPort:
		v := strconv.Itoa(t.Conn.Port) + " is open"
		if at != "" && at != t.Conn.Host {
			v += " · the server is " + at
		}
		t.add(ui.OK, id, checkNames[id], v)
	case CheckTLS:
		// A login error came after encryption was agreed as asked.
		switch t.Conn.TLS {
		case TLSOff:
			t.add(ui.Warn, id, checkNames[id], "off, as chosen")
		case TLSRequire:
			t.add(ui.Warn, id, checkNames[id], "on · the server's identity is not checked")
		default:
			t.add(ui.OK, id, checkNames[id], "on · certificate checked")
		}
	}
}

func (t *Test) tls() {
	name, v := checkNames[CheckTLS], t.srv.tls
	warn := func(value string, fix ...string) {
		t.result(Check{ID: CheckTLS, Name: name, Value: value, Fix: fix, Side: SideYou}.with(ui.Warn))
	}
	switch {
	case v == "" && t.Conn.isLoopback():
		t.add(ui.OK, CheckTLS, name, "off · the connection never leaves the machine")
	case v == "":
		warn("off: rows and logins cross the network readable", "Fine only inside a private network or a tunnel.")
	case t.Conn.TLS == TLSRequire:
		warn(v+" · the server's identity is not checked", "Choose the certificate check to be sure it is your server that answers.")
	case t.Conn.TLS == TLSCA:
		warn(v + " · certificate checked, name not checked")
	case t.Conn.CA != SystemCA && t.facts.DBReads == "" && t.facts.Hidden != "":
		warn(v+" · certificate and name checked", "Not every user on "+t.Place.Name()+" can read "+t.facts.Hidden+". If the database runs as another user, move the certificate somewhere it can read.")
	default:
		t.add(ui.OK, CheckTLS, name, v+" · certificate and name checked")
	}
}

func (c Conn) isLoopback() bool { return c.Host == "localhost" || loopback(c.Host) }

func loopback(h string) bool {
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// server checks the settings a live copy depends on.
func (t *Test) server(ctx context.Context) bool {
	s, name := t.srv, checkNames[CheckServer]
	bad := func(what string, fix ...string) bool {
		return t.fail(CheckServer, name, fault{what: what, fix: fix, side: SideSource})
	}
	switch {
	case s.num < 100000:
		return bad("PostgreSQL "+s.version+" is too old for a live copy", "A live copy needs PostgreSQL 10 or later. An older one moves with a dump and a longer pause.")
	case s.standby:
		return bad("this is a standby, which only reads", "Use the primary server's address.")
	case s.wal != "logical":
		fix := []string{"Run ALTER SYSTEM SET wal_level = logical; then restart PostgreSQL once. Plan the restart: it drops every connection."}
		if strings.Contains(s.managed, "rds") {
			fix = []string{"In the parameter group set rds.logical_replication = 1, then reboot the instance once."}
		}
		return bad("wal_level is "+s.wal+"; a live copy needs logical", fix...)
	case s.slots-s.slotsUsed < 1:
		return bad(fmt.Sprintf("all %d replication slots are in use", s.slots), "Raise max_replication_slots and restart, or drop a slot nobody uses (pg_replication_slots lists them).")
	case s.send-s.sendUse < 1:
		return bad(fmt.Sprintf("all %d replication connections are in use", s.send), "Raise max_wal_senders and restart PostgreSQL.")
	}
	v := fmt.Sprintf("PostgreSQL %s · wal_level logical · %d of %d slots free", s.version, s.slots-s.slotsUsed, s.slots)
	t.add(ui.OK, CheckServer, name, v)
	return true
}

// copyLogin finds out whether the server would let the copy's own login in.
// The login does not exist yet, so it tries one with a made-up password, over
// a replication connection as the copy will: "wrong password" means the door
// is open, "no pg_hba.conf entry" means it is not.
func (t *Test) copyLogin(ctx context.Context) bool {
	name := checkNames[CheckCopy]
	stop := t.Watch.Start(name, "asking whether the server lets "+pglive.ReplRole+" in")
	qctx, cancel := context.WithTimeout(ctx, t.Connect)
	defer cancel()
	c := t.Conn
	c.User, c.password = pglive.ReplRole, pglive.NewPassword()
	_, err := t.Place.PSQL(qctx, c.connString(t.facts.Client, "replication", "database"), c.password, "IDENTIFY_SYSTEM;\n")
	stop()
	var ce ClientError
	const ok = "the server lets " + pglive.ReplRole + " in from here · created when the copy starts"
	switch {
	case ctx.Err() != nil:
		return false
	case err == nil:
		t.result(Check{ID: CheckCopy, Name: name, Side: SideSource, Value: "the server lets " + pglive.ReplRole + " in without checking its password",
			Fix: []string{"A trust line in pg_hba.conf does this. Change it to scram-sha-256."}}.with(ui.Warn))
		return true
	case !errors.As(err, &ce):
		return t.fail(CheckCopy, name, fault{what: "no clear answer: " + firstOf(err.Error()), side: SideNetwork, fix: []string{"Test again."}})
	case strings.Contains(ce.Msg, "authentication failed"):
		t.add(ui.OK, CheckCopy, name, ok)
		return true
	case reNoRole.MatchString(ce.Msg):
		t.result(Check{ID: CheckCopy, Name: name, Side: SideSource, Value: "the server does not ask " + pglive.ReplRole + " for a password",
			Fix: []string{"A trust line in pg_hba.conf does this. Change it to scram-sha-256."}}.with(ui.Warn))
		return true
	}
	f := read(c, t.facts, t.Place.Name(), ce.Msg)
	if reParam.MatchString(ce.Msg) {
		f = poolerFault(c)
		f.raw = ce.Msg
	}
	return t.fail(CheckCopy, name, f)
}

// rights checks that this user can start the copy: it makes a login that may
// replicate and publishes every table, which PostgreSQL leaves to superusers.
func (t *Test) rights(context.Context) bool {
	name := checkNames[CheckRights]
	switch {
	case t.srv.super:
		t.add(ui.OK, CheckRights, name, t.Conn.User+" can start the copy")
	case t.srv.managed != "":
		t.result(Check{ID: CheckRights, Name: name, Side: SideSource, Value: t.Conn.User + " is not a superuser; this looks like a managed service",
			Fix: []string{"Managed services give an admin role in place of superuser. komolos has not been tried on this one yet: do a trial move first."}}.with(ui.Warn))
	default:
		return t.fail(CheckRights, name, fault{what: t.Conn.User + " cannot start the copy: it is not a superuser", side: SideYou, fix: []string{
			"The copy creates its own login and publishes every table, which only a superuser may do.",
			"Use a superuser here (often postgres). The copy removes what it created when it ends."}})
	}
	return true
}

// large asks for one big reply. Small packets can pass where full-size ones
// are lost (a tunnel with a packet size set too high), and then a copy
// connects, starts and hangs.
func (t *Test) large(ctx context.Context) bool {
	name := checkNames[CheckLarge]
	stop := t.Watch.Start(name, "asking for "+ui.Bytes(largeReply)+" of made-up rows")
	out, err := t.query(ctx, t.Large, `\timing on
\o `+t.Place.Null()+`
COPY (SELECT repeat('x', 8191) FROM generate_series(1, `+strconv.Itoa(largeReply/8192)+`)) TO STDOUT;
`)
	stop()
	if ctx.Err() != nil {
		return false
	}
	if err != nil {
		what := "small replies pass, a large one never finishes"
		if !errors.Is(err, errTimedOut) {
			what = "a large reply was cut off"
		}
		return t.fail(CheckLarge, name, fault{what: what, side: SideNetwork, raw: firstOf(err.Error()), fix: mtuFix})
	}
	ms := timings(out)
	v := ui.Bytes(largeReply) + " arrived whole"
	if len(ms) > 0 {
		v += " in " + millis(ms[0])
	}
	t.add(ui.OK, CheckLarge, name, v)
	return true
}

// delay measures the round trip on one open connection.
func (t *Test) delay(ctx context.Context) bool {
	name := checkNames[CheckDelay]
	stop := t.Watch.Start(name, "timing small queries")
	out, err := t.query(ctx, t.Connect, "SELECT 1 \\g "+t.Place.Null()+"\n\\timing on\n"+strings.Repeat("SELECT 1 \\g "+t.Place.Null()+"\n", 7))
	stop()
	ms := timings(out)
	if ctx.Err() != nil {
		return false
	}
	if err != nil || len(ms) == 0 {
		return t.fail(CheckDelay, name, fault{what: "the connection stopped answering", side: SideNetwork, raw: errText(err), fix: []string{"The link is not steady. Test again; if it keeps failing, check the tunnel or line between the two."}})
	}
	lo, hi := ms[0], ms[0]
	for _, m := range ms {
		lo, hi = min(lo, m), max(hi, m)
	}
	t.add(ui.OK, CheckDelay, name, millis(lo)+" there and back · slowest "+millis(hi))
	return true
}

// speedStreams is how many connections the second speed reading uses: a long
// line often carries more in several streams than in one.
const speedStreams = 4

// speed sends made-up rows, first on one connection, then on several. Reply
// sizes grow until one takes long enough to judge.
func (t *Test) speed(ctx context.Context) bool {
	name := checkNames[CheckSpeed]
	stop := t.Watch.Start(name, "one connection, made-up rows")
	defer func() { stop() }()
	var one float64
	size := int64(8 << 20)
	for {
		r, err := t.stream(ctx, size)
		if err != nil {
			return t.speedFailed(ctx, &stop, err)
		}
		one = r
		// Long enough to judge, or large enough to stop.
		if float64(size)/r > 1.5 || size >= 256<<20 {
			break
		}
		size = min(size*4, 256<<20)
	}
	stop()
	stop = t.Watch.Start(name, fmt.Sprintf("%d connections at once", speedStreams))
	var wg sync.WaitGroup
	rates, errs := make([]float64, speedStreams), make([]error, speedStreams)
	for i := range speedStreams {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rates[i], errs[i] = t.stream(ctx, size/2)
		}()
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return t.speedFailed(ctx, &stop, err)
	}
	stop()
	stop = func() {}
	var many float64
	for _, r := range rates {
		many += r
	}
	best := max(one, many)
	v := fmt.Sprintf("%s/s on one connection · %s/s on %d", ui.Bytes(int64(one)), ui.Bytes(int64(many)), speedStreams)
	t.add(ui.OK, CheckSpeed, name, v)
	if t.srv.size > 0 && best > 0 {
		took := time.Duration(float64(t.srv.size) / best * float64(time.Second))
		c := Check{ID: "estimate", Name: "First copy", Value: fmt.Sprintf("%s of database · %s on this line, plus indexes", ui.Bytes(t.srv.size), roundUp(took))}
		t.result(c.with(ui.Item))
	}
	return true
}

func (t *Test) speedFailed(ctx context.Context, stop *func(), err error) bool {
	(*stop)()
	*stop = func() {}
	if ctx.Err() != nil {
		return false
	}
	return t.fail(CheckSpeed, checkNames[CheckSpeed], fault{what: "the line did not hold while rows were moving", side: SideNetwork, raw: errText(err), fix: []string{
		"Something cuts or stalls a busy connection. Check the tunnel, NAT gateway or firewall between the two, then test again."}})
}

// stream sends n bytes of made-up rows over a connection of its own and
// gives bytes a second.
func (t *Test) stream(ctx context.Context, n int64) (float64, error) {
	out, err := t.query(ctx, 90*time.Second, "\\timing on\n\\o "+t.Place.Null()+
		"\nCOPY (SELECT repeat('x', 8191) FROM generate_series(1, "+strconv.FormatInt(n/8192, 10)+")) TO STDOUT;\n")
	if err != nil {
		return 0, err
	}
	ms := timings(out)
	if len(ms) == 0 || ms[0] <= 0 {
		return 0, errors.New("no timing came back")
	}
	return float64(n) / (ms[0] / 1000), nil
}

// timings reads psql's "Time: 12.345 ms" lines.
func timings(out string) []float64 {
	var ms []float64
	for _, l := range strings.Split(out, "\n") {
		f := strings.Fields(l)
		if len(f) >= 3 && f[0] == "Time:" && f[2] == "ms" {
			if v, err := strconv.ParseFloat(strings.Replace(f[1], ",", ".", 1), 64); err == nil {
				ms = append(ms, v)
			}
		}
	}
	return ms
}

func millis(ms float64) string {
	switch {
	case ms < 1:
		return fmt.Sprintf("%.2f ms", ms)
	case ms < 10:
		return fmt.Sprintf("%.1f ms", ms)
	case ms < 1000:
		return fmt.Sprintf("%.0f ms", ms)
	}
	return fmt.Sprintf("%.1f s", ms/1000)
}

func roundUp(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "under a minute"
	case d < 2*time.Hour:
		return fmt.Sprintf("at least %d minutes", max(1, int(d.Minutes())))
	}
	return fmt.Sprintf("at least %d hours", int(d.Hours()))
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return firstOf(err.Error())
}

func major(v string) int {
	n, _ := strconv.Atoi(strings.SplitN(v, ".", 2)[0])
	return n
}
