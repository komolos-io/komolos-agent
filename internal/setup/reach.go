package setup

import (
	"context"
	"time"
)

type silentWatch struct{}

func (silentWatch) Start(string, string) func() { return func() {} }
func (silentWatch) Result(Check)                {}

// Reach signs in once over c from p. It returns psql's version there, or the
// check that failed.
func Reach(ctx context.Context, p Place, c Conn) (client string, failed *Check, err error) {
	t := &Test{Conn: c, Place: p, Watch: silentWatch{}, Connect: 25 * time.Second, rep: &Report{}}
	if t.machine(ctx) && t.connect(ctx) {
		return t.facts.Client, nil, nil
	}
	if ctx.Err() != nil {
		return "", nil, ctx.Err()
	}
	f, _ := t.rep.Failed()
	return "", &f, nil
}

// Query runs sql over c from p, for a connection Reach signed in to.
func Query(ctx context.Context, p Place, c Conn, client, sql string, limit time.Duration) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	return p.PSQL(ctx, c.connString(client), c.password, sql)
}

// Major is the major version in "16.4".
func Major(v string) int { return major(v) }
