// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package acphub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"op-ai-gateway/internal/acp"
	"op-ai-gateway/internal/routing"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const testWait = 5 * time.Second

// recv reads one value or fails the test after testWait.
func recv[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(testWait):
		t.Fatalf("timed out waiting for %s", what)
		var zero T
		return zero
	}
}

// ---- fake clock ----

type clockWaiter struct {
	at  time.Time
	dur time.Duration
	ch  chan time.Time
}

// fakeClock drives every hub timer: Now, After and Advance. Waiters are visible so a test
// can wait until the hub armed a timer before advancing.
type fakeClock struct {
	mu      sync.Mutex
	now     time.Time
	waiters []*clockWaiter
	changed chan struct{}
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC), changed: make(chan struct{})}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) After(d time.Duration) <-chan time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	w := &clockWaiter{at: c.now.Add(d), dur: d, ch: make(chan time.Time, 1)}
	c.waiters = append(c.waiters, w)
	close(c.changed)
	c.changed = make(chan struct{})
	return w.ch
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	keep := c.waiters[:0]
	for _, w := range c.waiters {
		if !w.at.After(c.now) {
			w.ch <- c.now
			continue
		}
		keep = append(keep, w)
	}
	c.waiters = keep
}

// WaitWaiter blocks until a timer of exactly d is armed.
func (c *fakeClock) WaitWaiter(t *testing.T, d time.Duration) {
	t.Helper()
	c.WaitWaiters(t, d, 1)
}

// WaitWaiters blocks until n timers of exactly d are armed.
func (c *fakeClock) WaitWaiters(t *testing.T, d time.Duration, n int) {
	t.Helper()
	deadline := time.After(testWait)
	for {
		c.mu.Lock()
		got := 0
		for _, w := range c.waiters {
			if w.dur == d {
				got++
			}
		}
		if got >= n {
			c.mu.Unlock()
			return
		}
		ch := c.changed
		c.mu.Unlock()
		select {
		case <-ch:
		case <-deadline:
			t.Fatalf("no %v timer armed", d)
		}
	}
}

// ---- fake agent ----

type recorded struct {
	method string
	params json.RawMessage
}

// agentScript configures one fake agent process.
type agentScript struct {
	noMCPHTTP  bool
	noLoad     bool
	resume     bool
	refuseLoad bool
	// refuseSetConfig makes session/set_config_option fail.
	refuseSetConfig bool
	refuseAuth      bool
	badNewResult    bool // session/new answers a result that does not decode
	badLoadResult   bool // session/load answers a result that does not decode
	replay          int  // session/update notifications sent before answering session/load
	// crashLoad makes the agent process end when session/load arrives (a state it cannot read).
	crashLoad bool
	// loadGate, when set, is waited on before session/load replays and answers.
	loadGate      chan struct{}
	hangInit      bool // initialize is never answered
	configOptions string
	startupFail   string
	prompt        func(ctx context.Context, a *fakeAgent, req acp.PromptRequest) (any, *acp.RPCError)
}

// teeConn records every line the hub writes to the agent.
type teeConn struct {
	net.Conn
	mu  sync.Mutex
	buf bytes.Buffer
}

func (c *teeConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.mu.Lock()
	c.buf.Write(p[:n])
	c.mu.Unlock()
	return n, err
}

func (c *teeConn) lines() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return strings.Split(strings.TrimSpace(c.buf.String()), "\n")
}

// fakeAgent is an in-process ACP agent on the far end of a net.Pipe.
type fakeAgent struct {
	script agentScript
	raw    *teeConn
	conn   *acp.Conn

	mu      sync.Mutex
	calls   []recorded
	arrived chan recorded
}

func startFakeAgent(t *testing.T, side net.Conn, script agentScript) *fakeAgent {
	t.Helper()
	a := &fakeAgent{script: script, raw: &teeConn{Conn: side}, arrived: make(chan recorded, 256)}
	if script.startupFail != "" {
		go func() {
			line := fmt.Sprintf(`{"jsonrpc":"2.0","method":"_op/startup","params":{"phase":"clone","ok":false,"reason":%q}}`+"\n", script.startupFail)
			_, _ = io.WriteString(side, line)
			_ = side.Close()
		}()
		return a
	}
	a.conn = acp.NewConn(a.raw, a, acp.Options{})
	return a
}

func (a *fakeAgent) record(method string, params json.RawMessage) {
	r := recorded{method: method, params: append(json.RawMessage(nil), params...)}
	a.mu.Lock()
	a.calls = append(a.calls, r)
	a.mu.Unlock()
	select {
	case a.arrived <- r:
	default:
	}
}

// call returns the params of the first recorded message with that method.
func (a *fakeAgent) call(t *testing.T, method string) json.RawMessage {
	t.Helper()
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, c := range a.calls {
		if c.method == method {
			return c.params
		}
	}
	t.Fatalf("the agent never received %s", method)
	return nil
}

func (a *fakeAgent) count(method string) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	n := 0
	for _, c := range a.calls {
		if c.method == method {
			n++
		}
	}
	return n
}

// callsOf returns the params of every recorded message with that method, in arrival order.
func (a *fakeAgent) callsOf(method string) []json.RawMessage {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []json.RawMessage
	for _, c := range a.calls {
		if c.method == method {
			out = append(out, c.params)
		}
	}
	return out
}

// waitFor blocks until a message with that method arrived.
func (a *fakeAgent) waitFor(t *testing.T, method string) json.RawMessage {
	t.Helper()
	deadline := time.After(testWait)
	for {
		a.mu.Lock()
		for _, c := range a.calls {
			if c.method == method {
				a.mu.Unlock()
				return c.params
			}
		}
		a.mu.Unlock()
		select {
		case <-a.arrived:
		case <-deadline:
			t.Fatalf("the agent never received %s", method)
		}
	}
}

// kill ends the agent process: the relay reaches EOF.
func (a *fakeAgent) kill() { _ = a.raw.Close() }

func (a *fakeAgent) update(ctx context.Context, upd string) {
	_ = a.conn.Notify(ctx, acp.MethodSessionUpdate, acp.SessionNotification{SessionID: "acp-1", Update: json.RawMessage(upd)})
}

func (a *fakeAgent) HandleNotification(_ context.Context, method string, params json.RawMessage) {
	a.record(method, params)
}

func (a *fakeAgent) HandleRequest(ctx context.Context, method string, params json.RawMessage) (any, *acp.RPCError) {
	a.record(method, params)
	switch method {
	case acp.MethodInitialize:
		if a.script.hangInit {
			<-ctx.Done()
			return nil, &acp.RPCError{Code: acp.CodeInternal, Message: "gone"}
		}
		caps := acp.AgentCapabilities{LoadSession: !a.script.noLoad, MCPCapabilities: acp.MCPCapabilities{HTTP: !a.script.noMCPHTTP}}
		if a.script.resume {
			empty := json.RawMessage(`{}`)
			caps.SessionCapabilities.Resume = &empty
		}
		return acp.InitializeResponse{
			ProtocolVersion: acp.ProtocolVersion, AgentCapabilities: caps,
			AuthMethods: []acp.AuthMethod{{ID: "gateway", Name: "Gateway"}},
		}, nil
	case acp.MethodAuthenticate:
		if a.script.refuseAuth {
			return nil, &acp.RPCError{Code: -32000, Message: "auth required"}
		}
		return struct{}{}, nil
	case acp.MethodSessionNew:
		if a.script.badNewResult {
			return "not an object", nil
		}
		res := acp.NewSessionResponse{SessionID: "acp-1"}
		if a.script.configOptions != "" {
			res.ConfigOptions = json.RawMessage(a.script.configOptions)
		}
		return res, nil
	case acp.MethodSessionLoad, acp.MethodSessionResume:
		if a.script.refuseLoad {
			return nil, &acp.RPCError{Code: acp.CodeSessionNotFound, Message: "session not found"}
		}
		if a.script.badLoadResult {
			return []int{1, 2}, nil
		}
		if a.script.crashLoad {
			a.kill()
			return nil, &acp.RPCError{Code: acp.CodeInternal, Message: "gone"}
		}
		if a.script.loadGate != nil {
			<-a.script.loadGate
		}
		for i := range a.script.replay {
			a.update(ctx, fmt.Sprintf(`{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"old %d"}}`, i))
		}
		return struct{}{}, nil
	case acp.MethodSessionSetConfig:
		if a.script.refuseSetConfig {
			return nil, &acp.RPCError{Code: -32602, Message: "model not available"}
		}
		return map[string]any{"configOptions": []any{}}, nil
	case acp.MethodSessionPrompt:
		var req acp.PromptRequest
		_ = json.Unmarshal(params, &req)
		if a.script.prompt != nil {
			return a.script.prompt(ctx, a, req)
		}
		return acp.PromptResponse{StopReason: acp.StopEndTurn}, nil
	}
	return nil, &acp.RPCError{Code: acp.CodeMethodNotFound, Message: "method not found"}
}

// ---- fake relay ----

var errDialRefused = errors.New("relay: agent offline")

type fakeRelay struct {
	t *testing.T

	mu        sync.Mutex
	script    func(n int) agentScript
	failDials int
	// leasedDials is how many dials (after failDials) are refused with ErrStateAreaLeased.
	leasedDials int
	dials       int
	envs        []map[string]string
	keys        []string
	stops       []string
	agents      []*fakeAgent
	byKey       map[string][]*fakeAgent
	dialed      chan *fakeAgent
	dialTries   chan struct{}

	// dialErr, when set, is every Dial's answer.
	dialErr error

	// boot is the boot id every Dial returns ("" as from a router before 0.39.0), unless
	// bootFor names one for dial n (1-based).
	boot    string
	bootFor func(n int) string
	// tails are the scripted LastStderr answers, used in order; the last one repeats.
	// None: ErrRelayUnsupported, as from a server without instance_last_stderr. A
	// tailAnswer with wait blocks until the call's context ends and returns its error.
	tails      []tailAnswer
	tailCalls  int
	tailProbes chan struct{}

	// stopErr, when set, is every StopInstance's answer (after recording it); stopHang
	// makes StopInstance wait for its context instead and return its error.
	stopErr    error
	stopHang   bool
	stopResult StopResult
}

// tailAnswer is one scripted LastStderr answer.
type tailAnswer struct {
	tail Tail
	err  error
	wait bool
}

func newFakeRelay(t *testing.T) *fakeRelay {
	return &fakeRelay{
		t: t, script: func(int) agentScript { return agentScript{} }, byKey: map[string][]*fakeAgent{},
		dialed: make(chan *fakeAgent, 16), dialTries: make(chan struct{}, 64), tailProbes: make(chan struct{}, 64),
		stopResult: StopRemoved,
	}
}

func (r *fakeRelay) Dial(ctx context.Context, containerID, instanceKey string, spec InstanceSpec) (io.ReadWriteCloser, string, error) {
	r.mu.Lock()
	r.dialTries <- struct{}{}
	if r.failDials > 0 {
		r.failDials--
		r.mu.Unlock()
		return nil, "", errDialRefused
	}
	if r.leasedDials > 0 {
		r.leasedDials--
		r.mu.Unlock()
		return nil, "", fmt.Errorf("%w: area_leased", ErrStateAreaLeased)
	}
	if r.dialErr != nil {
		err := r.dialErr
		r.mu.Unlock()
		return nil, "", err
	}
	if spec.Build != nil {
		// Like the router: a lazy spec is built only for an instance that is not
		// there (never dialed, or stopped).
		key := containerID + "/" + instanceKey
		if len(r.byKey[key]) == 0 || slices.Contains(r.stops, key) {
			r.mu.Unlock()
			built, err := spec.Build(ctx)
			if err != nil {
				return nil, "", err
			}
			r.mu.Lock()
			spec = built
		}
	}
	r.dials++
	n := r.dials
	r.envs = append(r.envs, spec.Env)
	r.keys = append(r.keys, containerID+"/"+instanceKey)
	script := r.script(n)
	boot := r.boot
	if r.bootFor != nil {
		boot = r.bootFor(n)
	}
	r.mu.Unlock()

	hubSide, agentSide := net.Pipe()
	a := startFakeAgent(r.t, agentSide, script)
	r.mu.Lock()
	r.agents = append(r.agents, a)
	key := containerID + "/" + instanceKey
	r.byKey[key] = append(r.byKey[key], a)
	r.mu.Unlock()
	r.dialed <- a
	return hubSide, boot, nil
}

// LastStderr answers from tails; without any, the fake has no stderr tail.
func (r *fakeRelay) LastStderr(ctx context.Context, _, _ string) (Tail, error) {
	r.mu.Lock()
	r.tailCalls++
	var ans tailAnswer
	switch n := len(r.tails); {
	case n == 0:
		ans = tailAnswer{err: ErrRelayUnsupported}
	case r.tailCalls <= n:
		ans = r.tails[r.tailCalls-1]
	default:
		ans = r.tails[n-1]
	}
	r.mu.Unlock()
	select {
	case r.tailProbes <- struct{}{}:
	default:
	}
	if ans.wait {
		<-ctx.Done()
		return Tail{}, ctx.Err()
	}
	return ans.tail, ans.err
}

func (r *fakeRelay) setTails(answers ...tailAnswer) {
	r.mu.Lock()
	r.tails, r.tailCalls = answers, 0
	r.mu.Unlock()
}

func (r *fakeRelay) probeCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.tailCalls
}

// StopInstance records the stop and, like the router, closes the instance's open relay.
func (r *fakeRelay) StopInstance(ctx context.Context, containerID, instanceKey string) (StopResult, error) {
	key := containerID + "/" + instanceKey
	r.mu.Lock()
	r.stops = append(r.stops, key)
	agents := append([]*fakeAgent(nil), r.byKey[key]...)
	stopErr, hang, result := r.stopErr, r.stopHang, r.stopResult
	r.mu.Unlock()
	for _, a := range agents {
		a.kill()
	}
	if hang {
		<-ctx.Done()
		return StopUnknown, ctx.Err()
	}
	return result, stopErr
}

// setStop scripts the StopInstance answers from now on.
func (r *fakeRelay) setStop(err error, hang bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stopErr, r.stopHang = err, hang
}

// setStopResult scripts the result of a successful StopInstance (default StopRemoved).
func (r *fakeRelay) setStopResult(res StopResult) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stopResult = res
}

func (r *fakeRelay) stopped() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.stops...)
}

func (r *fakeRelay) killAll() {
	r.mu.Lock()
	agents := append([]*fakeAgent(nil), r.agents...)
	r.mu.Unlock()
	for _, a := range agents {
		a.kill()
	}
}

// ---- tokens, env, chat ----

type fakeTokens struct {
	mu      sync.Mutex
	minted  map[string]string
	revoked map[string]bool
	usable  atomic.Bool
	err     error         // ParentUsable fails with it
	gate    chan struct{} // ParentUsable waits on it when set
	calls   chan struct{} // one entry per ParentUsable call (best effort)
}

func newFakeTokens() *fakeTokens {
	t := &fakeTokens{minted: map[string]string{}, revoked: map[string]bool{}, calls: make(chan struct{}, 256)}
	t.usable.Store(true)
	return t
}

func (f *fakeTokens) Mint(_ context.Context, s routing.AgentSession) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	tok := "opagt_test_" + s.ID
	f.minted[s.ID] = tok
	return tok, nil
}

func (f *fakeTokens) Plain(_ context.Context, sessionID string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	tok, ok := f.minted[sessionID]
	if !ok {
		return "", errors.New("no token")
	}
	return tok, nil
}

func (f *fakeTokens) Revoke(_ context.Context, sessionID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.revoked[sessionID] = true
	return nil
}

// ParentUsable fails closed on a dead context, as a real lookup would.
func (f *fakeTokens) ParentUsable(ctx context.Context, _ routing.AgentSession) (bool, error) {
	f.mu.Lock()
	gate, err := f.gate, f.err
	f.mu.Unlock()
	select {
	case f.calls <- struct{}{}:
	default:
	}
	if gate != nil {
		<-gate
	}
	if err != nil {
		return false, err
	}
	return f.usable.Load() && ctx.Err() == nil, nil
}

func (f *fakeTokens) set(err error, gate chan struct{}) {
	f.mu.Lock()
	f.err, f.gate = err, gate
	f.mu.Unlock()
}

func (f *fakeTokens) isRevoked(id string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.revoked[id]
}

type fakeEnv struct{}

func (fakeEnv) InstanceEnv(_ context.Context, s routing.AgentSession, runToken string) (InstanceSpec, error) {
	return InstanceSpec{Env: map[string]string{"OP_RUN_TOKEN": runToken, "OP_SESSION_ID": s.ID}}, nil
}

type chatEntry struct {
	op     string // append | checkpoint | commit
	chatID string
	msg    ChatMessage
}

type memChat struct {
	mu          sync.Mutex
	entries     []chatEntry
	commits     chan ChatMessage
	checkpoints chan ChatMessage

	// When blockOp is set, that op for blockChat ("" = any chat) signals blocked and hangs
	// on gate, ignoring its context.
	blockOp   string
	blockChat string
	gate      chan struct{}
	blocked   chan struct{}
}

func (c *memChat) block(op, chatID string) {
	c.mu.Lock()
	c.blockOp, c.blockChat, c.gate, c.blocked = op, chatID, make(chan struct{}), make(chan struct{}, 16)
	c.mu.Unlock()
}

func (c *memChat) wait(op, chatID string) {
	c.mu.Lock()
	hit := c.blockOp == op && (c.blockChat == "" || c.blockChat == chatID)
	gate, blocked := c.gate, c.blocked
	c.mu.Unlock()
	if !hit {
		return
	}
	blocked <- struct{}{}
	<-gate
}

func newMemChat() *memChat {
	return &memChat{commits: make(chan ChatMessage, 64), checkpoints: make(chan ChatMessage, 64)}
}

func (c *memChat) add(op, chatID string, m ChatMessage) {
	c.mu.Lock()
	c.entries = append(c.entries, chatEntry{op, chatID, m})
	c.mu.Unlock()
}

func (c *memChat) AppendTurn(_ context.Context, chatID string, m ChatMessage) error {
	c.wait("append", chatID)
	c.add("append", chatID, m)
	return nil
}

func (c *memChat) Checkpoint(_ context.Context, chatID string, m ChatMessage) error {
	c.wait("checkpoint", chatID)
	c.add("checkpoint", chatID, m)
	c.checkpoints <- m
	return nil
}

func (c *memChat) Commit(_ context.Context, chatID string, m ChatMessage) error {
	c.add("commit", chatID, m)
	c.commits <- m
	return nil
}

func (c *memChat) ops() []chatEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]chatEntry(nil), c.entries...)
}

// ---- frontends ----

type testFrontend struct {
	id      FrontendID
	events  chan Event
	dropped chan struct{}
	block   chan struct{} // when set, Deliver waits on it
}

func newFrontend(id string) *testFrontend {
	return &testFrontend{id: FrontendID(id), events: make(chan Event, 4096), dropped: make(chan struct{})}
}

func (f *testFrontend) ID() FrontendID { return f.id }

func (f *testFrontend) Deliver(e Event) {
	if f.block != nil {
		<-f.block
	}
	f.events <- e
}

func (f *testFrontend) Dropped() { close(f.dropped) }

// next waits for the next event that matches keep, skipping the others.
func (f *testFrontend) next(t *testing.T, keep func(Event) bool) Event {
	t.Helper()
	deadline := time.After(testWait)
	for {
		select {
		case e := <-f.events:
			if keep(e) {
				return e
			}
		case <-deadline:
			t.Fatalf("frontend %s: no matching event", f.id)
			return Event{}
		}
	}
}

func kind(k string) func(Event) bool { return func(e Event) bool { return e.Kind == k } }

func endedEvent(e Event) bool {
	return e.Kind == EventState && (e.State == routing.AgentStateEnded || e.State == routing.AgentStateFailed)
}

// ---- fixture ----

type fixture struct {
	t      *testing.T
	ctx    context.Context
	store  *routing.MemoryStore
	tpl    routing.AgentTemplate
	clock  *fakeClock
	relay  *fakeRelay
	tokens *fakeTokens
	chat   *memChat
	hub    *Hub
	mcp    atomic.Bool
	states chan stateChange
}

type stateChange struct{ id, state string }

func newFixture(t *testing.T, edit func(*routing.AgentTemplate)) *fixture {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	f := &fixture{
		t: t, ctx: ctx, store: routing.NewMemoryStore(), clock: newFakeClock(), relay: newFakeRelay(t),
		tokens: newFakeTokens(), chat: newMemChat(), states: make(chan stateChange, 1024),
	}
	f.mcp.Store(true)
	now := f.clock.Now()
	if err := f.store.CreateAIServer(ctx, routing.AIServer{
		ID: "srv_a", Name: "srv_a", Domain: "srv-a.example.test", Provider: routing.ProviderMock, Endpoint: "mock://srv_a",
		Status: routing.ServerStatusActive, HealthStatus: routing.HealthHealthy, Roles: []string{routing.ServerRoleWorkload},
		CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.store.CreateWorkloadContainer(ctx, routing.WorkloadContainer{
		ID: "wc_1", Slug: "agent-one", Name: "agent one", ServerID: "srv_a", Image: "agent:1",
		WorkloadType: routing.WorkloadTypeAgent, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	f.tpl = routing.AgentTemplate{
		ID: "agt_" + strings.Repeat("1", 32), Slug: "codex", Name: "Codex", ContainerID: "wc_1",
		MaxSessions: 10, IdleTimeoutSeconds: 1800, MaxSessionSeconds: 86400, Approval: routing.AgentApprovalAgent,
		ApprovalWaitSeconds: 3300, TaskPermissionWaitSeconds: 600, InitialMode: "agent", CreatedAt: now, UpdatedAt: now,
	}
	if edit != nil {
		edit(&f.tpl)
	}
	if _, err := f.store.CreateAgentTemplate(ctx, f.tpl); err != nil {
		t.Fatal(err)
	}
	f.hub = New(Deps{
		Store: f.store, Relay: f.relay, Tokens: f.tokens, Env: fakeEnv{}, Chat: f.chat,
		PublicURL:     "https://gw.example.test/",
		MCPForSession: func(context.Context, routing.AgentSession) bool { return f.mcp.Load() },
		InstanceKey:   func(containerID, userID, sessionID string) string { return "key-" + sessionID },
		Now:           f.clock.Now,
		After:         f.clock.After,
	})
	f.hub.stateHook = func(id, state string) { f.states <- stateChange{id, state} }
	t.Cleanup(f.cleanup)
	return f
}

// run starts the hub's timers and recovery.
func (f *fixture) run() {
	cancel, done := f.runCancelable()
	f.t.Cleanup(func() { cancel(); <-done })
}

// runCancelable starts Run and returns its cancel and a channel closed when Run returned.
func (f *fixture) runCancelable() (context.CancelFunc, <-chan struct{}) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { f.hub.Run(ctx); close(done) }()
	return cancel, done
}

func (f *fixture) cleanup() {
	ctx, cancel := context.WithTimeout(context.Background(), testWait)
	defer cancel()
	for _, id := range f.hub.sessionIDs() {
		_ = f.hub.Stop(ctx, id, routing.AgentEndUserStopped)
	}
	f.relay.killAll()
}

func (f *fixture) startReq() StartRequest {
	return StartRequest{
		UserID: "usr_1", TemplateID: f.tpl.ID, ParentTokenID: "tok_1", Origin: routing.AgentOriginPortal, ChatID: "chat_1",
		Repo: RepoSpec{URL: "https://git.example.test/org/repo", Ref: "main"}, Template: f.tpl, ContainerID: f.tpl.ContainerID,
	}
}

// start starts a session and waits until it is ready.
func (f *fixture) start() (routing.AgentSession, *fakeAgent) {
	f.t.Helper()
	s, err := f.hub.Start(f.ctx, f.startReq())
	if err != nil {
		f.t.Fatalf("start: %v", err)
	}
	if s.State != routing.AgentStateReady {
		f.t.Fatalf("state %q, want ready", s.State)
	}
	return s, recv(f.t, f.relay.dialed, "dial")
}

// waitState waits until the session reached state.
func (f *fixture) waitState(id, state string) {
	f.t.Helper()
	deadline := time.After(testWait)
	for {
		select {
		case c := <-f.states:
			if c.id == id && c.state == state {
				return
			}
		case <-deadline:
			f.t.Fatalf("session %s never reached %s", id, state)
		}
	}
}

func (f *fixture) row(id string) routing.AgentSession {
	f.t.Helper()
	s, err := f.store.AgentSessionByID(context.Background(), id)
	if err != nil {
		f.t.Fatal(err)
	}
	return s
}

func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
