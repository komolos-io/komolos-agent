package setup

import (
	"fmt"
	"net"
	"regexp"
	"strings"
	"time"

	"github.com/komolos-io/komolos-agent/internal/pglive"
)

// Check IDs, in the order they run.
const (
	CheckMachine = "machine"
	CheckName    = "name"
	CheckPort    = "port"
	CheckTLS     = "encryption"
	CheckLogin   = "login"
	CheckServer  = "server"
	CheckCopy    = "copy-login"
	CheckRights  = "rights"
	CheckLarge   = "large-replies"
	CheckDelay   = "delay"
	CheckSpeed   = "speed"
)

// connectOrder is how far a connection attempt gets: a login error proves
// the name, the port and the encryption before it.
var connectOrder = []string{CheckName, CheckPort, CheckTLS, CheckLogin}

func depth(id string) int {
	for i, c := range connectOrder {
		if c == id {
			return i
		}
	}
	return -1
}

// fault is one connection error, read.
type fault struct {
	check string
	what  string
	fix   []string
	side  Side
	raw   string
}

var (
	reHBA      = regexp.MustCompile(`no pg_hba\.conf entry for (?:replication connection from )?host "([^"]*)", user "([^"]*)"(?:, database "([^"]*)")?(?:, (no encryption|SSL encryption|SSL on|SSL off|GSS encryption))?`)
	reHBARej   = regexp.MustCompile(`pg_hba\.conf rejects (?:replication )?connection for host "([^"]*)"`)
	reCertName = regexp.MustCompile(`server certificate for "([^"]*)"(?: \(and \d+ other names?\))? does not match host name`)
	reCAFile   = regexp.MustCompile(`root certificate file "([^"]*)" does not exist`)
	reCARead   = regexp.MustCompile(`could not read root certificate file "([^"]*)"`)
	reNoRole   = regexp.MustCompile(`role "([^"]*)" does not exist`)
	reNoDB     = regexp.MustCompile(`database "([^"]*)" does not exist`)
	reReached  = regexp.MustCompile(`at "[^"]*" \(([0-9a-fA-F.:]+)\)`)
	reParam    = regexp.MustCompile(`unsupported startup parameter`)
)

// read turns libpq's error text into what happened and what to change.
// libpq writes one line per address it tried; the line that got furthest is
// the one that matters.
func read(c Conn, f Facts, place string, msg string) fault {
	best := fault{check: ""}
	for _, l := range strings.Split(msg, "\n") {
		if g := readLine(c, f, place, l); g.check != "" && (best.check == "" || depth(g.check) > depth(best.check)) {
			best = g
		}
	}
	if best.check == "" {
		best = fault{check: CheckLogin, what: firstOf(msg), side: SideSource,
			fix: []string{"This is the server's own message. Fix what it names, then test again."}}
	}
	best.raw = msg
	return best
}

func readLine(c Conn, f Facts, place, l string) fault {
	has := func(ss ...string) bool {
		for _, s := range ss {
			if strings.Contains(l, s) {
				return true
			}
		}
		return false
	}
	port := fmt.Sprint(c.Port)
	switch {
	case has("could not translate host name", "Name or service not known", "Temporary failure in name resolution", "nodename nor servname", "No such host is known"):
		return fault{check: CheckName, what: place + " cannot find " + c.Host, side: SideDest, fix: []string{
			"Add " + c.Host + " to the DNS that machine uses (or its hosts file), or use the server's IP address.",
			"A name inside a private cloud network is often only known there."}}
	case has("Connection refused", "0x0000274D"):
		return fault{check: CheckPort, what: c.Host + " answered, but nothing is listening on port " + port, side: SideSource, fix: []string{
			"In postgresql.conf set listen_addresses = '*' (or that server's own address) and restart PostgreSQL.",
			"If it runs on another port, change the port here. A firewall that rejects instead of dropping looks the same."}}
	case has("No route to host", "Network is unreachable", "network is unreachable"):
		return fault{check: CheckPort, what: "there is no route from " + place + " to " + c.Host, side: SideNetwork, fix: noRoute(c, f)}
	case has("timeout expired", "Connection timed out", "Operation timed out", "0x0000274C"):
		return fault{check: CheckPort, what: "no answer from " + c.Host + " port " + port + ": something drops the packets", side: SideNetwork, fix: dropped(c, f, place)}
	case has("does not support SSL"):
		return fault{check: CheckTLS, what: "the server does not offer encryption", side: SideSource, fix: []string{
			"Turn it on: ssl = on in postgresql.conf with a certificate and key, then restart PostgreSQL.",
			"Or choose no encryption, only if the whole path is a private network or a tunnel you control."}}
	case reCAFile.MatchString(l):
		p := reCAFile.FindStringSubmatch(l)[1]
		if p == "system" {
			client := "psql " + f.Client
			if f.Client == "" {
				client = "PostgreSQL"
			}
			return fault{check: CheckTLS, what: client + " on " + place + " cannot use the system's certificates", side: SideDest, fix: []string{
				"That needs PostgreSQL client 16 or later. Give the path of the CA certificate file instead."}}
		}
		return fault{check: CheckTLS, what: "there is no CA certificate at " + p + " on " + place, side: SideDest, fix: []string{
			"Copy the CA certificate to that path on " + place + ", or give the path where it is.",
			"It has to be on the machine that connects, where the database's own user (postgres) can read it."}}
	case reCARead.MatchString(l):
		return fault{check: CheckTLS, what: "the database on " + place + " cannot read " + reCARead.FindStringSubmatch(l)[1], side: SideDest, fix: []string{
			"PostgreSQL runs as its own user there. Put the file where that user can read it, for example /etc/ssl/certs, with chmod 644. A CA certificate is not a secret."}}
	case reCertName.MatchString(l):
		n := reCertName.FindStringSubmatch(l)[1]
		return fault{check: CheckTLS, what: "the server's certificate is for " + n + ", not " + c.Host, side: SideYou, fix: []string{
			"Use " + n + " as the address, so the name matches; it has to resolve on " + place + ".",
			"Or give the server a certificate that includes " + c.Host + "."}}
	case has("certificate verify failed"):
		return certFault(c, place, Certificate{})
	case has("received invalid response to SSL negotiation", "received invalid response to GSSAPI negotiation", "SSL error: wrong version number"):
		return fault{check: CheckTLS, what: "what answers on port " + port + " is not PostgreSQL", side: SideYou, fix: []string{"Check the port. Something else is listening there."}}
	case has("server closed the connection unexpectedly", "Connection reset by peer", "SSL SYSCALL error"):
		return fault{check: CheckTLS, what: "the connection opened, then was cut before the login", side: SideNetwork, fix: []string{
			"A load balancer or proxy with nothing behind it does this, and so does a firewall that inspects traffic.",
			"Point at the database server itself, or check what sits in between."}}
	case reHBA.MatchString(l):
		return hbaFault(c, f, reHBA.FindStringSubmatch(l))
	case reHBARej.MatchString(l):
		from := reHBARej.FindStringSubmatch(l)[1]
		return fault{check: CheckLogin, what: "a reject line in pg_hba.conf turns away " + from, side: SideSource, fix: []string{
			"In pg_hba.conf move a line that allows " + from + " above the reject line, then run SELECT pg_reload_conf();"}}
	case has("password authentication failed", "authentication failed for user"):
		return fault{check: CheckLogin, what: "the server refused the user name or password for " + c.User, side: SideYou, fix: []string{
			"Type the password again. PostgreSQL gives the same answer when the user does not exist, so check the name too."}}
	case has("no password supplied"):
		return fault{check: CheckLogin, what: "the server wants a password for " + c.User, side: SideYou, fix: []string{"Fill in the password."}}
	case reNoDB.MatchString(l):
		return fault{check: CheckLogin, what: "the login works, but there is no database called " + reNoDB.FindStringSubmatch(l)[1], side: SideYou, fix: []string{"Check the database name. Names are case-sensitive."}}
	case has("is not permitted to log in"):
		return fault{check: CheckLogin, what: c.User + " exists but may not log in", side: SideSource, fix: []string{"On the source run ALTER ROLE " + quoteIdent(c.User) + " LOGIN; or use another user."}}
	case has("too many connections", "too many clients", "remaining connection slots are reserved"):
		return fault{check: CheckLogin, what: "the server has no free connections", side: SideSource, fix: []string{"Close idle connections or raise max_connections. The copy needs a handful of its own."}}
	case has("the database system is"):
		return fault{check: CheckLogin, what: firstOf(after(l, "FATAL:")), side: SideSource, fix: []string{"Wait until the server has finished starting, then test again."}}
	case reParam.MatchString(l):
		return poolerFault(c)
	case reNoRole.MatchString(l):
		return fault{check: CheckLogin, what: "there is no user called " + reNoRole.FindStringSubmatch(l)[1], side: SideYou, fix: []string{"Check the user name."}}
	}
	return fault{}
}

// certFault says what is wrong with the server's certificate, from the
// certificate itself when it could be read.
func certFault(c Conn, place string, cert Certificate) fault {
	f := fault{check: CheckTLS, side: SideSource}
	switch {
	case strings.Contains(cert.Reason, "not yet valid"):
		f.what = "the server's certificate is not valid yet"
		f.fix = []string{"Check the clock on " + place + " and on the source."}
	case !cert.Until.IsZero() && time.Now().After(cert.Until):
		f.what = "the server's certificate expired on " + cert.Until.Format("2 January 2006")
		f.fix = []string{"Give the server a new certificate, then run SELECT pg_reload_conf();"}
	case cert.Issuer != "":
		f.side = SideYou
		f.what = "the server's certificate is signed by " + cert.Issuer + ", not by the CA certificate given"
		f.fix = []string{"Give the CA certificate of " + cert.Issuer + ". A managed service publishes its own; for a self-signed certificate, use that certificate itself."}
	default:
		f.what = "the server's certificate did not pass the check"
		f.fix = []string{"It is out of date, or signed by another authority than the CA certificate given (" + c.CA + "). Check both."}
	}
	return f
}

func poolerFault(c Conn) fault {
	return fault{check: CheckLogin, what: "this is a connection pooler, not the database itself", side: SideYou, fix: []string{
		"The copy needs a direct connection. Use the database server's own address and port (usually 5432, not 6432)."}}
}

// hbaFault writes the exact pg_hba.conf lines the server is missing, for
// this user and for the copy's own login, so its admin is asked once. The
// address in the message is the one the server saw, after any NAT.
func hbaFault(c Conn, facts Facts, m []string) fault {
	from, user, db := m[1], m[2], m[3]
	if db == "" {
		db = c.Database
	}
	kind := "hostssl"
	if c.TLS == TLSOff {
		kind = "hostnossl"
	}
	line := func(u string) string {
		return fmt.Sprintf("    %s  %s  %s  %s  scram-sha-256", kind, quoteHBA(db), quoteHBA(u), cidr(from))
	}
	what := "the server does not let " + user + " in from " + from
	if facts.From != "" && facts.From != from {
		what += ", which is " + facts.From + " after NAT"
	}
	f := fault{check: CheckLogin, what: what, side: SideSource, fix: []string{
		"Add this to pg_hba.conf on the source, then run SELECT pg_reload_conf();", line(user)}}
	if user != pglive.ReplRole {
		f.fix[0] = "Add these to pg_hba.conf on the source, then run SELECT pg_reload_conf(); The second is for the login the copy makes for itself."
		f.fix = append(f.fix, line(pglive.ReplRole))
	}
	if strings.Contains(m[0], "no encryption") || strings.Contains(m[0], "SSL off") {
		f.fix = append(f.fix, "If the file already has hostssl lines for that address, choose an encrypted connection here instead.")
	}
	return f
}

func cidr(ip string) string {
	p := net.ParseIP(ip)
	switch {
	case p == nil:
		return ip
	case p.To4() != nil:
		return ip + "/32"
	}
	return ip + "/128"
}

func noRoute(c Conn, f Facts) []string {
	s := []string{"The two networks are not joined. Join them (a VPN or WireGuard tunnel, network peering, or a private circuit)", "and add a route each way."}
	if private(c.Host, f) {
		s = append(s, "This is a private address, so it cannot be reached over the internet.")
	}
	return s
}

func dropped(c Conn, f Facts, place string) []string {
	from := "the address " + place + " comes out on"
	if f.From != "" {
		from = f.From + " (" + place + "), or its public address if it goes out through NAT"
	}
	s := []string{fmt.Sprintf("On the source's firewall or security group allow TCP %d in from", c.Port), "    " + from + ".",
		"Check the way out too: the destination's own firewall must allow it."}
	if private(c.Host, f) {
		s = append(s, "This is a private address: it only answers through a VPN, tunnel, peering or private circuit.")
	}
	return s
}

func private(host string, f Facts) bool {
	list := f.Addresses
	if net.ParseIP(host) != nil {
		list = []string{host}
	}
	for _, a := range list {
		if ip := net.ParseIP(a); ip != nil && ip.IsPrivate() {
			return true
		}
	}
	return false
}

// reached is the address a psql error says it was talking to.
func reached(msg string) string {
	m := reReached.FindAllStringSubmatch(msg, -1)
	if len(m) == 0 {
		return ""
	}
	return m[len(m)-1][1]
}

func firstOf(s string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	return strings.TrimSpace(s)
}

func after(s, mark string) string {
	if i := strings.LastIndex(s, mark); i >= 0 {
		return strings.TrimSpace(s[i+len(mark):])
	}
	return s
}

func quoteIdent(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }

var plainWord = regexp.MustCompile(`^[a-z_][a-z0-9_]*$`)

// quoteHBA quotes a name for pg_hba.conf where it needs it: anything but a
// plain word, and the file's own keywords.
func quoteHBA(s string) string {
	switch s {
	case "all", "sameuser", "samerole", "replication":
		return `"` + s + `"`
	}
	if plainWord.MatchString(s) {
		return s
	}
	return `"` + s + `"`
}
