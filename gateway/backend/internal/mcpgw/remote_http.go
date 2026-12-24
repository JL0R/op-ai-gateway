// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mcpgw

import (
	"bytes"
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

// maxInstanceEnvBytes is the largest decoded instance environment (JSON) the
// agent's router accepts (server-agent wlrt maxInstanceEnvBytes); a larger one
// is refused before it is sent.
const maxInstanceEnvBytes = 128 << 10

// routerError is an answer the router wrote itself (marked with
// routerErrorHeader): its status, code and reason.
type routerError struct {
	status       int
	code, reason string
	// bootID is the answering process's boot id (see headerBootID), "" when
	// the answer carried none or an invalid one.
	bootID string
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
// 503 instance_stopping (an eviction in progress, a container stop) is retried
// up to stoppingRetries times with doubling pauses. An environment over the
// agent's limit, or a 431 the agent's HTTP server answered for it, ends as
// instance_env_too_large. Any other router answer
// becomes a *routerError; the container's own answers pass through untouched.
// headerBudget bounds the wait for each answer's headers (a cold start
// included), like the container URL's header budget; a miss is the router's
// start_timeout.
type routerTransport struct {
	base         http.RoundTripper
	token        string
	pause        time.Duration
	headerBudget time.Duration
}

// stoppingRetries is how often a request refused with instance_stopping is
// retried: pauses of 1, 2 and 4 times routerTransport.pause (7 s by default),
// enough for a container stop with Docker's usual grace.
const stoppingRetries = 3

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
	st := &attemptState{pause: t.pause}
	for attempt := 0; ; attempt++ {
		out, err := t.prepare(req, auth, st.withEnv, attempt > 0)
		if err != nil {
			return nil, err
		}
		res, err := t.send(out)
		if err != nil {
			return nil, err
		}
		res, retry, err := st.answer(req, auth, res)
		if !retry {
			return res, err
		}
	}
}

// attemptState is what RoundTrip carries from one attempt to the next: whether
// the environment is sent, how often instance_stopping was retried, and the
// next pause.
type attemptState struct {
	withEnv       bool
	stoppingTries int
	pause         time.Duration
}

// answer handles one answer of the router: the container's own answer (or an
// upgrade) passes through, a 431 that net/http answered for the environment
// ends as instance_env_too_large, and a router answer is retried (retry) or
// becomes a *routerError.
func (st *attemptState) answer(req *http.Request, auth *requestAuth, res *http.Response) (out *http.Response, retry bool, err error) {
	fromRouter := res.Header.Get(routerErrorHeader) != ""
	if res.StatusCode == http.StatusRequestHeaderFieldsTooLarge && st.withEnv && !fromRouter {
		// net/http refused the headers itself before the router saw them:
		// the environment made them too large.
		_ = res.Body.Close()
		return nil, false, errInstanceEnvTooLarge()
	}
	if res.StatusCode == http.StatusSwitchingProtocols || !fromRouter {
		return res, false, nil
	}
	retry, err = st.retry(req, auth, readRouterError(res))
	return nil, retry, err
}

// retry decides whether the router answer rerr is retried: an
// instance_env_required once with the environment (not for a DELETE), an
// instance_stopping up to stoppingRetries times after a doubling pause.
// Anything else is rerr.
func (st *attemptState) retry(req *http.Request, auth *requestAuth, rerr *routerError) (bool, error) {
	if rerr.code == codeInstanceEnvRequired && !st.withEnv && auth.hasEnv() && req.Method != http.MethodDelete {
		// The instance does not exist (first use, an idle stop, an
		// eviction or an agent restart): create it with the environment.
		st.withEnv = true
		return true, nil
	}
	if rerr.code == routerCodeUnavailable && rerr.reason == reasonInstanceStopping && st.stoppingTries < stoppingRetries {
		st.stoppingTries++
		if err := sleepContext(req.Context(), st.pause); err != nil {
			return false, err
		}
		st.pause *= 2
		return true, nil
	}
	return false, rerr
}

// errHeaderBudget ends a request whose answer missed the header budget.
var errHeaderBudget = errors.New("mcpgw: the router's answer missed the header budget")

// send runs one attempt under the header budget. Once the headers arrived the
// request lives as long as its body (an upgraded connection belongs to the
// caller and is not affected).
func (t *routerTransport) send(out *http.Request) (*http.Response, error) {
	if t.headerBudget <= 0 {
		return t.base.RoundTrip(out)
	}
	ctx, cancel := context.WithCancelCause(out.Context())
	timer := time.AfterFunc(t.headerBudget, func() { cancel(errHeaderBudget) })
	res, err := t.base.RoundTrip(out.WithContext(ctx))
	if !timer.Stop() {
		if err == nil {
			_ = res.Body.Close()
		}
		cancel(nil)
		return nil, &routerError{status: http.StatusServiceUnavailable, code: routerCodeUnavailable, reason: "start_timeout"}
	}
	if err != nil || res.StatusCode == http.StatusSwitchingProtocols {
		cancel(nil)
		return res, err
	}
	res.Body = &cancelOnClose{ReadCloser: res.Body, cancel: func() { cancel(nil) }}
	return res, nil
}

// cancelOnClose releases a request's context when its body is closed.
type cancelOnClose struct {
	io.ReadCloser
	cancel func()
}

func (b *cancelOnClose) Close() error {
	err := b.ReadCloser.Close()
	b.cancel()
	return err
}

// prepare builds one attempt of req: a replay gets a fresh body, every X-OP-*
// header, cookie and credential of the original is dropped, and the router
// token, the JWT and (only when asked) the environment and the areas are set.
func (t *routerTransport) prepare(req *http.Request, auth *requestAuth, withEnv, replay bool) (*http.Request, error) {
	out := req.Clone(req.Context())
	if replay {
		body, err := replayBody(req)
		if err != nil {
			return nil, err
		}
		out.Body = body
	}
	dropCredentials(out.Header)
	out.Header.Set("Authorization", "Bearer "+t.token)
	if auth != nil && auth.jwt != "" {
		out.Header.Set(mcpAuthHeader, "Bearer "+auth.jwt)
	}
	if withEnv {
		if err := auth.resolve(req.Context()); err != nil {
			return nil, fmt.Errorf("mcpgw: building the instance environment: %w", err)
		}
		env, err := encodeInstanceEnv(auth.env)
		if err != nil {
			return nil, err
		}
		out.Header.Set(instanceEnvHeader, env)
		if auth.areas != "" {
			if base64.StdEncoding.DecodedLen(len(auth.areas)) > maxInstanceAreasBytes+3 {
				return nil, errInstanceEnvTooLarge()
			}
			out.Header.Set(instanceAreasHeader, auth.areas)
		}
	}
	return out, nil
}

// dropCredentials removes every X-OP-* header, cookie and proxy credential.
func dropCredentials(h http.Header) {
	for name := range h {
		if strings.HasPrefix(strings.ToLower(name), "x-op-") {
			delete(h, name)
		}
	}
	h.Del("Cookie")
	h.Del("Proxy-Authorization")
}

// replayBody is a fresh copy of req's body for a replay; a request without a
// body keeps its own.
func replayBody(req *http.Request) (io.ReadCloser, error) {
	if req.Body == nil || req.Body == http.NoBody {
		return req.Body, nil
	}
	if req.GetBody == nil {
		return nil, errors.New("mcpgw: the request body cannot be replayed")
	}
	return req.GetBody()
}

// encodeInstanceEnv is the instance environment header value: the JSON of env
// in base64, refused when the JSON is over maxInstanceEnvBytes.
func encodeInstanceEnv(env map[string]string) (string, error) {
	// Without HTML escaping <, > and & stay one byte instead of six.
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(env); err != nil {
		return "", errors.New("mcpgw: encoding the instance environment failed")
	}
	raw := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	if len(raw) > maxInstanceEnvBytes {
		return "", errInstanceEnvTooLarge()
	}
	return base64.StdEncoding.EncodeToString(raw), nil
}

// errInstanceEnvTooLarge is an instance environment the router cannot take:
// over maxInstanceEnvBytes before sending, or refused with 431. It ends as the
// tool error container_unavailable: instance_env_too_large.
func errInstanceEnvTooLarge() *routerError {
	return &routerError{status: http.StatusRequestHeaderFieldsTooLarge, code: routerCodeUnavailable, reason: reasonInstanceEnvTooLarge}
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
	return &routerError{status: res.StatusCode, code: body.Code, reason: body.Reason, bootID: bootIDFrom(res.Header)}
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

// errPoolClosed is the answer of a pool after Close.
var errPoolClosed = errors.New("mcpgw: the container client is closed")

// pooledSession is one open client session: what it was opened for, done
// (closed once the session ended: a broken relay, a failed HTTP session), and
// its use. inFlight counts the calls running on it; a session that is
// draining (replaced, dropped or idle) takes no new call and is closed when
// its last call ends, so neither the idle sweep nor a target change ever cuts
// a call short.
type pooledSession struct {
	cs   *mcp.ClientSession
	spec sessionSpec
	done chan struct{}
	// Guarded by sessionPool.mu.
	lastUsed time.Time
	inFlight int
	draining bool
	closed   bool
}

func (s *pooledSession) alive() bool {
	select {
	case <-s.done:
		return false
	default:
		return true
	}
}

// poolSlot holds the session of one pool key. lock (a one-slot semaphore, so
// a waiter can give up with its context) is held while a session is opened,
// so one key never opens two sessions at once (for stdio that would restart
// the process twice).
type poolSlot struct {
	lock chan struct{}
	cur  *pooledSession
}

func (sl *poolSlot) tryLock() bool {
	select {
	case sl.lock <- struct{}{}:
		return true
	default:
		return false
	}
}

func (sl *poolSlot) unlock() { <-sl.lock }

// sessionPool keeps one client session per pool key: per stdio instance one
// long-lived session over its relay, per HTTP instance (and, for identity jwt,
// per principal) one Streamable HTTP session. A session unused for idle with
// no call in flight is closed by a janitor that runs while the pool holds any.
type sessionPool struct {
	now     func() time.Time
	idle    time.Duration
	mu      sync.Mutex
	slots   map[string]*poolSlot
	janitor bool
	closed  bool
	stop    chan struct{}
}

func newSessionPool(now func() time.Time, idle time.Duration) *sessionPool {
	return &sessionPool{now: now, idle: idle, slots: map[string]*poolSlot{}, stop: make(chan struct{})}
}

// lockSlot returns the slot of key, locked and still current in the map, or
// the context's error once the caller gave up waiting.
func (p *sessionPool) lockSlot(ctx context.Context, key string) (*poolSlot, error) {
	for {
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			return nil, errPoolClosed
		}
		sl := p.slots[key]
		if sl == nil {
			sl = &poolSlot{lock: make(chan struct{}, 1)}
			p.slots[key] = sl
		}
		p.mu.Unlock()
		select {
		case sl.lock <- struct{}{}:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		p.mu.Lock()
		current := p.slots[key] == sl
		p.mu.Unlock()
		if current {
			return sl, nil
		}
		sl.unlock()
	}
}

// get returns the live session of key opened for spec with one call counted
// on it, opening one when there is none (or the one there is ended or was
// opened for another target; that one drains). Every successful get is
// paired with release.
func (p *sessionPool) get(ctx context.Context, key string, spec sessionSpec, open func(context.Context) (*mcp.ClientSession, error)) (*pooledSession, error) {
	p.sweep()
	sl, err := p.lockSlot(ctx, key)
	if err != nil {
		return nil, err
	}
	defer sl.unlock()
	if cur := sl.cur; cur != nil {
		p.mu.Lock()
		if cur.alive() && !cur.draining && cur.spec.equal(spec) {
			cur.inFlight++
			cur.lastUsed = p.now()
			p.mu.Unlock()
			return cur, nil
		}
		p.retireLocked(cur)
		sl.cur = nil
		p.mu.Unlock()
	}
	cs, err := open(ctx)
	if err != nil {
		return nil, err
	}
	s := &pooledSession{cs: cs, spec: spec, done: make(chan struct{}), inFlight: 1}
	go func() {
		_ = cs.Wait()
		close(s.done)
	}()
	p.mu.Lock()
	defer p.mu.Unlock()
	s.lastUsed = p.now()
	if p.closed {
		s.closed = true
		go func() { _ = cs.Close() }()
		return nil, errPoolClosed
	}
	sl.cur = s
	p.startJanitorLocked()
	return s, nil
}

// release ends one call on s; a draining session is closed with its last call.
func (p *sessionPool) release(s *pooledSession) {
	p.mu.Lock()
	defer p.mu.Unlock()
	s.inFlight--
	s.lastUsed = p.now()
	if s.draining && s.inFlight == 0 {
		p.closeLocked(s)
	}
}

// retireLocked takes s out of service: closed at once when idle, else when its
// last call ends. The caller holds p.mu.
func (p *sessionPool) retireLocked(s *pooledSession) {
	s.draining = true
	if s.inFlight == 0 {
		p.closeLocked(s)
	}
}

func (p *sessionPool) closeLocked(s *pooledSession) {
	if s.closed {
		return
	}
	s.closed = true
	go func() { _ = s.cs.Close() }()
}

// drop retires s if it is still key's session (a broken or forgotten
// session); the next call opens a new one.
func (p *sessionPool) drop(key string, s *pooledSession) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if sl := p.slots[key]; sl != nil && sl.tryLock() {
		if sl.cur == s {
			sl.cur = nil
		}
		sl.unlock()
	}
	p.retireLocked(s)
}

// sweep retires sessions that ended and those unused for idle with no call in
// flight, and forgets the empty slots. A slot being opened (its lock held) is
// left alone.
func (p *sessionPool) sweep() {
	now := p.now()
	p.mu.Lock()
	defer p.mu.Unlock()
	for key, sl := range p.slots {
		if !sl.tryLock() {
			continue
		}
		if cur := sl.cur; cur != nil && (!cur.alive() || (cur.inFlight == 0 && now.Sub(cur.lastUsed) >= p.idle)) {
			p.retireLocked(cur)
			sl.cur = nil
		}
		if sl.cur == nil {
			delete(p.slots, key)
		}
		sl.unlock()
	}
}

// startJanitorLocked starts the idle sweep unless it runs; it ends once the
// pool is empty or closed. The caller holds p.mu.
func (p *sessionPool) startJanitorLocked() {
	if p.janitor || p.closed {
		return
	}
	p.janitor = true
	go func() {
		t := time.NewTicker(p.idle / 2)
		defer t.Stop()
		for {
			select {
			case <-p.stop:
				return
			case <-t.C:
			}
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

// close stops the janitor and closes every session, calls in flight included
// (shutdown). Later gets fail.
func (p *sessionPool) close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return
	}
	p.closed = true
	close(p.stop)
	for key, sl := range p.slots {
		if cur := sl.cur; cur != nil {
			cur.draining = true
			p.closeLocked(cur)
		}
		delete(p.slots, key)
	}
}

// aliveCount is the number of live pooled sessions (tests).
func (p *sessionPool) aliveCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for _, sl := range p.slots {
		if sl.tryLock() {
			if sl.cur != nil && sl.cur.alive() {
				n++
			}
			sl.unlock()
		}
	}
	return n
}
