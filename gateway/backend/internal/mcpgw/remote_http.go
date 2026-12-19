// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mcpgw

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// maxRouterErrorBody bounds the router's own JSON answer.
const maxRouterErrorBody = 4 << 10

// routerError is an answer the router wrote itself (marked with
// routerErrorHeader): its status, code and reason.
type routerError struct {
	status       int
	code, reason string
}

func (e *routerError) Error() string {
	msg := fmt.Sprintf("workload router answered %d %s", e.status, e.code)
	if e.reason != "" {
		msg += " (" + e.reason + ")"
	}
	return msg
}

// routerTransport is the RoundTripper of every request to the router. It
// replaces whatever credentials the request carries with the router token,
// adds the call's JWT, and handles two of the router's answers itself: 409
// instance_env_required is answered once with the instance environment, and
// 503 instance_stopping (an eviction in progress) is retried once after a
// short pause. Any other router answer becomes a *routerError; the
// container's own answers pass through untouched.
type routerTransport struct {
	base  http.RoundTripper
	token string
	pause time.Duration
}

// baseTransport is the transport of client, the default one when it has none.
func baseTransport(client *http.Client) http.RoundTripper {
	if client != nil && client.Transport != nil {
		return client.Transport
	}
	return http.DefaultTransport
}

// noRedirects keeps the router token on the router: a redirect is never
// followed.
func noRedirects(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

func (t *routerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	auth := requestAuthFrom(req.Context())
	withEnv, retriedStopping := false, false
	for attempt := 0; ; attempt++ {
		out, err := t.prepare(req, auth, withEnv, attempt > 0)
		if err != nil {
			return nil, err
		}
		res, err := t.base.RoundTrip(out)
		if err != nil {
			return nil, err
		}
		if res.StatusCode == http.StatusSwitchingProtocols || res.Header.Get(routerErrorHeader) == "" {
			return res, nil
		}
		rerr := readRouterError(res)
		switch {
		case rerr.code == codeInstanceEnvRequired && !withEnv && auth != nil && auth.env != nil && req.Method != http.MethodDelete:
			// The instance does not exist (first use, an idle stop, an
			// eviction or an agent restart): create it with the environment.
			withEnv = true
			continue
		case rerr.code == routerCodeUnavailable && rerr.reason == reasonInstanceStopping && !retriedStopping:
			retriedStopping = true
			if err := sleepContext(req.Context(), t.pause); err != nil {
				return nil, err
			}
			continue
		}
		return nil, rerr
	}
}

// prepare builds one attempt of req: a replay gets a fresh body, every X-OP-*
// header, cookie and credential of the original is dropped, and the router
// token, the JWT and (only when asked) the environment are set.
func (t *routerTransport) prepare(req *http.Request, auth *requestAuth, withEnv, replay bool) (*http.Request, error) {
	out := req.Clone(req.Context())
	if replay && req.Body != nil && req.Body != http.NoBody {
		if req.GetBody == nil {
			return nil, errors.New("mcpgw: the request body cannot be replayed")
		}
		body, err := req.GetBody()
		if err != nil {
			return nil, err
		}
		out.Body = body
	}
	for name := range out.Header {
		if strings.HasPrefix(strings.ToLower(name), "x-op-") {
			delete(out.Header, name)
		}
	}
	out.Header.Del("Cookie")
	out.Header.Del("Proxy-Authorization")
	out.Header.Set("Authorization", "Bearer "+t.token)
	if auth != nil && auth.jwt != "" {
		out.Header.Set(mcpAuthHeader, "Bearer "+auth.jwt)
	}
	if withEnv {
		raw, err := json.Marshal(auth.env)
		if err != nil {
			return nil, errors.New("mcpgw: encoding the instance environment failed")
		}
		out.Header.Set(instanceEnvHeader, base64.StdEncoding.EncodeToString(raw))
	}
	return out, nil
}

// readRouterError reads and closes a router answer.
func readRouterError(res *http.Response) *routerError {
	defer func() { _ = res.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, maxRouterErrorBody))
	var body struct {
		Code   string `json:"code"`
		Reason string `json:"reason"`
	}
	_ = json.Unmarshal(raw, &body)
	return &routerError{status: res.StatusCode, code: body.Code, reason: body.Reason}
}

func sleepContext(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// pooledSession is one open client session: what it was opened for, and done,
// closed once the session ended (a broken relay, a failed HTTP session).
type pooledSession struct {
	cs       *mcp.ClientSession
	spec     sessionSpec
	done     chan struct{}
	lastUsed time.Time // guarded by sessionPool.mu
}

func (s *pooledSession) alive() bool {
	select {
	case <-s.done:
		return false
	default:
		return true
	}
}

// poolSlot holds the session of one pool key; mu is held while a session is
// opened, so one key never opens two sessions at once (for stdio that would
// restart the process twice).
type poolSlot struct {
	mu  sync.Mutex
	cur *pooledSession
}

// sessionPool keeps one client session per pool key: per stdio instance one
// long-lived session over its relay, per HTTP instance (and, for identity jwt,
// per principal) one Streamable HTTP session. A session unused for idle is
// closed by a janitor that runs while the pool holds any.
type sessionPool struct {
	now     func() time.Time
	idle    time.Duration
	mu      sync.Mutex
	slots   map[string]*poolSlot
	janitor bool
}

func newSessionPool(now func() time.Time, idle time.Duration) *sessionPool {
	return &sessionPool{now: now, idle: idle, slots: map[string]*poolSlot{}}
}

// lockSlot returns the slot of key, locked and still current in the map.
func (p *sessionPool) lockSlot(key string) *poolSlot {
	for {
		p.mu.Lock()
		sl := p.slots[key]
		if sl == nil {
			sl = &poolSlot{}
			p.slots[key] = sl
		}
		p.mu.Unlock()
		sl.mu.Lock()
		p.mu.Lock()
		current := p.slots[key] == sl
		p.mu.Unlock()
		if current {
			return sl
		}
		sl.mu.Unlock()
	}
}

// get returns the live session of key opened for spec, opening one when there
// is none (or the one there is ended or was opened for another target).
func (p *sessionPool) get(ctx context.Context, key string, spec sessionSpec, open func(context.Context) (*mcp.ClientSession, error)) (*pooledSession, error) {
	p.sweep()
	sl := p.lockSlot(key)
	defer sl.mu.Unlock()
	if cur := sl.cur; cur != nil {
		if cur.alive() && cur.spec == spec {
			p.mu.Lock()
			cur.lastUsed = p.now()
			p.mu.Unlock()
			return cur, nil
		}
		sl.cur = nil
		go func() { _ = cur.cs.Close() }()
	}
	cs, err := open(ctx)
	if err != nil {
		return nil, err
	}
	s := &pooledSession{cs: cs, spec: spec, done: make(chan struct{})}
	go func() {
		_ = cs.Wait()
		close(s.done)
	}()
	p.mu.Lock()
	s.lastUsed = p.now()
	sl.cur = s
	p.startJanitorLocked()
	p.mu.Unlock()
	return s, nil
}

// drop closes s if it is still key's session.
func (p *sessionPool) drop(key string, s *pooledSession) {
	sl := p.lockSlot(key)
	if sl.cur == s {
		sl.cur = nil
	}
	sl.mu.Unlock()
	go func() { _ = s.cs.Close() }()
}

// sweep closes sessions unused for idle and those that ended, and forgets the
// empty slots. A slot being opened (its lock held) is left alone.
func (p *sessionPool) sweep() {
	now := p.now()
	p.mu.Lock()
	defer p.mu.Unlock()
	for key, sl := range p.slots {
		if !sl.mu.TryLock() {
			continue
		}
		if cur := sl.cur; cur != nil && (!cur.alive() || now.Sub(cur.lastUsed) >= p.idle) {
			sl.cur = nil
			go func() { _ = cur.cs.Close() }()
		}
		if sl.cur == nil {
			delete(p.slots, key)
		}
		sl.mu.Unlock()
	}
}

// startJanitorLocked starts the idle sweep unless it runs; it ends once the
// pool is empty. The caller holds p.mu.
func (p *sessionPool) startJanitorLocked() {
	if p.janitor {
		return
	}
	p.janitor = true
	go func() {
		t := time.NewTicker(p.idle / 2)
		defer t.Stop()
		for range t.C {
			p.sweep()
			p.mu.Lock()
			if len(p.slots) == 0 {
				p.janitor = false
				p.mu.Unlock()
				return
			}
			p.mu.Unlock()
		}
	}()
}

// aliveCount is the number of live pooled sessions (tests).
func (p *sessionPool) aliveCount() int {
	p.mu.Lock()
	slots := make([]*poolSlot, 0, len(p.slots))
	for _, sl := range p.slots {
		slots = append(slots, sl)
	}
	p.mu.Unlock()
	n := 0
	for _, sl := range slots {
		sl.mu.Lock()
		if sl.cur != nil && sl.cur.alive() {
			n++
		}
		sl.mu.Unlock()
	}
	return n
}
