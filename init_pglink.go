package main

import (
	"net"
	"strconv"

	"github.com/komolos-io/komolos-agent/internal/dbcheck"
	"github.com/komolos-io/komolos-agent/internal/setup"
	"github.com/komolos-io/komolos-agent/internal/ui"
)

// checkSource runs only when the source's address asks for its certificate
// to be checked (sslmode=verify-full or verify-ca). It asks where the CA
// certificate is on the destination server, has the destination's database
// try the connection, and goes on only when that passed. Nothing is changed
// on either side. ok is false when the engineer stopped.
func (f *flow) checkSource(src, dst dbcheck.Side, createDB bool, host string, port int, link setup.Link) (h string, p int, opts map[string]string, ok bool) {
	place := dst.Target.Address()
	db := dst.Target.Database
	if createDB {
		db = "postgres" // the new database does not exist yet
	}
	conn := newPGConn(dst.Target, db, false)
	askCA := true
	for {
		if askCA {
			link.CA = f.askLinkCA(place, link.CA)
			askCA = false
		}
		if f.linkClosed() {
			return "", 0, nil, false
		}
		var err error
		if err = link.Validate(); err != nil {
			f.t.Note(ui.Fail, err.Error())
		} else {
			live := f.t.Start("Certificate", "the destination's database checks "+net.JoinHostPort(host, strconv.Itoa(port)))
			err = setup.CheckLink(f.ctx, conn, place, host, port, src.Target.Database, link)
			if err == nil {
				live.Done(ui.OK, link.String())
				return host, port, link.Options(), true
			}
			f.showLinkError(live, err)
		}
		if f.ctx.Err() != nil {
			return "", 0, nil, false
		}
		f.t.Blank()
		k, _ := f.t.Pick("The copy starts only when this passes. What next?", "1 to 4", []ui.Option{
			{Label: "Test again", Detail: "after the fix is made"},
			{Label: "Other certificate", Detail: "give another CA file"},
			{Label: "Other address", Detail: "for example the name on the certificate"},
			{Label: "Stop", Detail: "nothing was changed on either side"}})
		switch k {
		case 2:
			askCA = true
		case 3:
			now := net.JoinHostPort(host, strconv.Itoa(port))
			if a := f.ask("Address the destination uses to reach the source?", "Enter for "+now); a != "" {
				nh, np, err := splitEndpoint(a, port)
				if err != nil {
					f.t.Note(ui.Fail, err.Error())
				} else {
					host, port = nh, np
				}
			}
		case 4:
			return "", 0, nil, false
		}
	}
}

func (f *flow) askLinkCA(place, now string) string {
	def := now
	if def == "" {
		def = "root.crt in the postgres user's own .postgresql folder"
	}
	if a := f.ask("CA certificate on the destination server?", "its path on "+place+", or system · Enter for "+def); a != "" {
		return a
	}
	return now
}

func (f *flow) linkClosed() bool {
	c, ok := f.t.(interface{ Closed() bool })
	return ok && c.Closed()
}

// showLinkError shows what the destination's database saw, and the fix.
func (f *flow) showLinkError(live ui.Progress, err error) {
	le, ok := err.(setup.LinkError)
	if !ok {
		live.Done(ui.Fail, firstLine(err.Error()))
		return
	}
	lines := wrap(le.What, wrapAt)
	live.Done(ui.Fail, lines[0])
	for _, l := range lines[1:] {
		f.t.Line("", l)
	}
	f.t.Line("To fix", fixedBy[le.Side])
	for _, x := range le.Fix {
		for _, l := range wrap(x, wrapAt) {
			f.t.Line("", l)
		}
	}
}
