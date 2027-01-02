package estate

import (
	"context"
	"net"
	"sync"
	"time"

	"github.com/komolos-io/komolos-agent/internal/sessions"
)

// SystemEnv is the real machine.
func SystemEnv(s sessions.Env) Env {
	return Env{Env: s, Forward: Forwarder, Dial: func(ctx context.Context, a string) (net.Conn, error) {
		d := net.Dialer{Timeout: 5 * time.Second}
		return d.DialContext(ctx, "tcp", a)
	}}
}

// Scan reads every place there is a login for, all at once, and returns
// when all of them have answered. Servers from the SSH config are listed
// and wait for ScanServer.
func Scan(ctx context.Context, e Env, es *Estate, r *sessions.Report) {
	es.mu.Lock()
	es.started, es.done = time.Now(), false
	es.mu.Unlock()
	es.Changed()
	limit := make(chan struct{}, max(e.Parallel, 6))
	var wg sync.WaitGroup
	do := func(f func()) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			limit <- struct{}{}
			defer func() { <-limit }()
			f()
		}()
	}
	var awsLogins []sessions.Session
	if r != nil {
		for _, s := range r.Sessions {
			switch s.Provider {
			case sessions.Kubernetes:
				do(func() { scanKube(ctx, e, es, s) })
			case sessions.AWS:
				awsLogins = append(awsLogins, s)
			default:
				es.setSource(Source{ID: s.Provider + ":" + s.Name, Kind: s.Provider, Name: s.Name, Detail: s.Account,
					State: NotScanned, Note: sessions.Info(s.Provider).Name + " is listed, not read, by this version"})
			}
		}
	}
	if len(awsLogins) > 0 {
		wg.Add(1)
		go func() { defer wg.Done(); scanAWS(ctx, e, es, awsLogins) }()
	}
	do(func() { scanLocal(ctx, e, es) })
	listServers(e, es)
	wg.Wait()
	es.mu.Lock()
	es.done = true
	es.mu.Unlock()
	es.Changed()
}

// Tick reads again what changes by the minute: what the pods use now.
func Tick(ctx context.Context, e Env, es *Estate, r *sessions.Report) {
	if r == nil {
		return
	}
	v := es.View()
	found := map[string]Source{}
	for _, s := range v.Sources {
		found[s.ID] = s
	}
	var wg sync.WaitGroup
	for _, s := range r.Sessions {
		src, ok := found["k8s:"+s.Name]
		if s.Provider != sessions.Kubernetes || !ok || src.Found == 0 {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			topKube(ctx, e, es, s, src.State != Partial)
		}()
	}
	wg.Wait()
}
