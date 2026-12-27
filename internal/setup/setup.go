// Package setup fills in one connection a move needs and tests it from the
// machine that will use it, before the move starts.
//
// A test is a list of checks in the order the connection is made: the
// testing machine's tools, the name, the port, encryption, the login, what
// the copy needs on the server, and the link itself. It stops at the first
// failure, because later answers would be guesses, and says what was seen,
// what to change and on which side.
//
// It changes nothing on either side: the checks read settings and made-up
// rows, never a table. Passwords stay in memory; they reach a client through
// its environment or standard input, never a command line or a file.
package setup

import (
	"context"
	"time"

	"github.com/komolos-io/komolos-agent/internal/ui"
)

// Side is who has to make a fix.
type Side string

const (
	SideSource  Side = "source" // the database server being moved from
	SideDest    Side = "destination"
	SideNetwork Side = "network" // firewalls, routes, tunnels between the two
	SideYou     Side = "you"     // a value typed here
)

// Check is one result.
type Check struct {
	ID    string  `json:"id"`
	Name  string  `json:"name"`
	Mark  ui.Mark `json:"-"`
	State string  `json:"result"` // "pass", "warn", "fail"
	// Value is what was seen.
	Value string `json:"value"`
	// Fix and Side say what to change and who changes it; empty on a pass.
	Fix  []string `json:"fix,omitempty"`
	Side Side     `json:"side,omitempty"`
	// Raw is the client's own error text, with the password taken out.
	Raw string `json:"error,omitempty"`
}

func (c Check) with(m ui.Mark) Check {
	c.Mark = m
	switch m {
	case ui.Fail:
		c.State = "fail"
	case ui.Warn:
		c.State = "warn"
	default:
		c.State = "pass"
	}
	return c
}

// Watch shows a test as it runs. Start is called as a check begins; the
// returned function ends its status line, and Result follows with each
// finished check.
type Watch interface {
	Start(name, status string) (stop func())
	Result(c Check)
}

// Report is what a test leaves behind. It holds no password.
type Report struct {
	Schema     string    `json:"schema"`
	Kind       string    `json:"kind"`
	Address    string    `json:"address"`
	Database   string    `json:"database"`
	User       string    `json:"user"`
	Encryption string    `json:"encryption"`
	CA         string    `json:"ca_certificate,omitempty"`
	TestedFrom string    `json:"tested_from"`
	TestedAt   time.Time `json:"tested_at"`
	Passed     bool      `json:"passed"`
	Checks     []Check   `json:"checks"`
}

// Schema is the report's format version.
const Schema = "komolos.connection/0.1"

// Failed is the check that stopped the test, if one did.
func (r *Report) Failed() (Check, bool) {
	for _, c := range r.Checks {
		if c.Mark == ui.Fail {
			return c, true
		}
	}
	return Check{}, false
}

// Warnings counts the checks that passed with something to look at.
func (r *Report) Warnings() int {
	n := 0
	for _, c := range r.Checks {
		if c.Mark == ui.Warn {
			n++
		}
	}
	return n
}

// Place is a machine a test can run from: this one, a server over SSH, or a
// pod. SSH and kubectl carry only the test's commands and answers, never a
// customer's rows.
type Place interface {
	// Name is the place as the engineer knows it.
	Name() string
	// Here reports whether it is the machine komolos-agent runs on.
	Here() bool
	// Facts reads the tools and addresses there.
	Facts(ctx context.Context, host, ca string) (Facts, error)
	// PSQL runs sql through psql there. conn never holds the password.
	PSQL(ctx context.Context, conn, password, sql string) (string, error)
	// Open reports whether a plain TCP connection to host:port opens from
	// there; known is false when the place has nothing to try it with.
	Open(ctx context.Context, host string, port int) (open, known bool)
	// Certificate reads the certificate the server at address (host:port)
	// shows, checked against the CA file there. ok is false when it could not
	// be read.
	Certificate(ctx context.Context, address, ca string) (c Certificate, ok bool)
	// Null is where psql there can throw rows away.
	Null() string
}

// Facts are what a place says about itself and the address it was given.
type Facts struct {
	// Client is psql's version there ("16.4"), empty when not installed.
	Client string
	// Addresses are what the host name resolves to there; Looked reports
	// whether the place could look it up at all.
	Addresses []string
	Looked    bool
	// From is the address the place would connect from, before any NAT.
	From string
	// Hidden is the part of the certificate's path that other users on the
	// place cannot read or enter; DBReads is "yes" or "no" when it could be
	// tried as the postgres user there. The database runs as its own user, so
	// a certificate only the login can read fails once the copy starts.
	Hidden, DBReads string
}

// Certificate is what is wrong with a server's certificate, when psql says
// only that the check failed.
type Certificate struct {
	Issuer string
	Until  time.Time
	// Reason is the checker's own words ("certificate has expired").
	Reason string
}

// PlaceError means the test could not run at the place; it says nothing
// about the connection under test.
type PlaceError struct {
	Place, Detail string
	Fix           []string
}

func (e PlaceError) Error() string { return "cannot run anything on " + e.Place + ": " + e.Detail }
