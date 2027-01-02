// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package acphub owns every live agent session (spec §3): it starts the per-session agent
// instance over the stdio relay and speaks ACP to it as the client, fans the agent's updates
// out to every attached frontend (the portal and external ACP clients), arbitrates the
// agent's permission requests (the first answer wins), ends sessions on stop, idle, max
// duration, a locked parent token or a crash, and re-establishes the sessions after a gateway
// restart.
//
// Each session runs one goroutine that owns all of its state; everything else (ACP handlers,
// API calls, timers) hands it closures over a channel. That goroutine never waits on the ACP
// connection: calls to the agent run in their own goroutines and post their results back, so
// the connection's ordered inbound queue can always drain.
package acphub

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"op-ai-gateway/internal/acp"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/storeerr"
	"sync"
	"sync/atomic"
	"time"
)

// Errors of the hub's API.
var (
	ErrMaxSessions        = errors.New("acphub: the template's max_sessions is reached")
	ErrBusy               = errors.New("acphub: the session is running a turn")
	ErrNotReady           = errors.New("acphub: the session is not ready yet")
	ErrSessionEnded       = errors.New("acphub: the session has ended")
	ErrSessionNotFound    = errors.New("acphub: session not found")
	ErrPermissionResolved = errors.New("acphub: the request was already answered")
	ErrPermissionNotFound = errors.New("acphub: no such pending request")
	ErrInvalidOption      = errors.New("acphub: the option is not offered")
	ErrInvalidEndReason   = errors.New("acphub: not an end reason a caller may give")
	ErrInvalidAnswer      = errors.New("acphub: the answer is not a JSON object")
	ErrParentUnknown      = errors.New("acphub: the parent token could not be checked")
	// ErrDocumentFull is returned by a ChatSink when the chat document cannot take the
	// message; the hub then ends the session document_full.
	ErrDocumentFull = errors.New("acphub: the chat document is full")
)

// StartError is the error of a Start whose session failed before it became ready.
// EndReason is one of the session end reasons; Detail is a short reason (for clone_failed,
// the entrypoint's own reason).
type StartError struct {
	EndReason string
	Detail    string
}

func (e *StartError) Error() string {
	if e.Detail == "" {
		return "acphub: session start failed: " + e.EndReason
	}
	return "acphub: session start failed: " + e.EndReason + ": " + e.Detail
}

// InstanceSpec is what a session's agent instance is created with: its environment and
// its areas, the X-OP-Instance-Areas value (base64 of the JSON array of
// portal.InstanceAreaDTO; "" = none). Both carry secrets: they travel to the router only
// and are never logged.
//
// A recovery redial sets Build instead: the relay calls it only if the router has to
// create the instance (it is gone), so redialing a live instance neither builds the
// environment nor touches the areas, and a transient failure to build them is just a
// failed dial that the recovery retries.
type InstanceSpec struct {
	Env   map[string]string
	Areas string
	Build func(ctx context.Context) (InstanceSpec, error)
}

// StopResult says what a confirmed StopInstance did.
type StopResult int

const (
	// StopUnknown: no confirmed stop says what happened (the zero value, answered with
	// an error); it counts as not clean, like StopNotFound.
	StopUnknown StopResult = iota
	// StopRemoved: the router stopped the instance, its final push is done and the
	// instance is removed; the agent's state area is saved.
	StopRemoved
	// StopNotFound: the router had no such instance (stopped already); whether its state
	// area was saved is unknown.
	StopNotFound
)

// Relay opens and stops the per-session agent instance (the gateway's agent relay).
type Relay interface {
	// Dial opens the relay and returns the agent process's boot id with it ("" when the
	// router sent none). spec is sent only when the router has to create the instance.
	Dial(ctx context.Context, containerID, instanceKey string, spec InstanceSpec) (io.ReadWriteCloser, string, error)
	// StopInstance stops the instance; a nil error is a confirmed stop, and the result
	// says whether the router removed the instance (StopRemoved) or no longer knew it.
	StopInstance(ctx context.Context, containerID, instanceKey string) (StopResult, error)
	// LastStderr is the masked stderr tail of the instance and the boot id of the
	// answering agent process. Errors: ErrInstanceGone (the router does not know the
	// instance; the Tail still carries the boot id of the 404), ErrRouterUnreachable and
	// ErrRelayUnsupported, matched with errors.Is.
	LastStderr(ctx context.Context, containerID, instanceKey string) (Tail, error)
}

// Tail is a router's answer about an instance's stderr: the masked tail, the boot id of
// the answering agent process ("" when it sent none), and whether the tail was read from
// the running instance (Live) or is the one the router kept after the instance was
// removed.
type Tail struct {
	Text   string
	BootID string
	Live   bool
}

var (
	// ErrInstanceGone: the router answered 404, it has no such instance.
	ErrInstanceGone = errors.New("acphub: the router does not know the instance")
	// ErrRouterUnreachable: the router gave no answer (503, no connection, a deadline, the
	// agent not connected).
	ErrRouterUnreachable = errors.New("acphub: the agent's router is unreachable")
	// ErrRelayUnsupported: the server's agent lacks the feature the call needs.
	ErrRelayUnsupported = errors.New("acphub: the server's agent does not support the call")
	// ErrStateAreaLeased: the router refused to create the instance because its state
	// area is leased by another live run of the session.
	ErrStateAreaLeased = errors.New("acphub: the session's state area is leased by another run")
)

// Tokens manages the run token of a session. ParentUsable reports whether the session's
// parent token is still usable; a lookup that could not decide (store error, timeout) must
// return an error, never false, because false ends the session parent_locked for good.
type Tokens interface {
	Mint(ctx context.Context, s routing.AgentSession) (string, error)
	Plain(ctx context.Context, sessionID string) (string, error)
	Revoke(ctx context.Context, sessionID string) error
	ParentUsable(ctx context.Context, s routing.AgentSession) (bool, error)
}

// Env builds the instance environment (and areas) of a session.
type Env interface {
	InstanceEnv(ctx context.Context, s routing.AgentSession, runToken string) (InstanceSpec, error)
}

// ChatMessage is the hub's view of one chat message. A user message carries the prompt and
// the frontend that sent it; an assistant message carries the agent's session updates of the
// turn in order (verbatim, _meta stripped), the stop reason once the turn ended, and Error
// when the agent refused the turn. Pending lists the permission requests a live assistant
// message waits for (the chat's pending_approval flag); it is empty at the commit.
type ChatMessage struct {
	Role       string // "user" or "assistant"
	From       FrontendID
	Prompt     []acp.ContentBlock
	Updates    []json.RawMessage
	StopReason string
	Error      string
	Pending    []string
}

// Chat message roles.
const (
	RoleUser      = "user"
	RoleAssistant = "assistant"
)

// ChatSink writes a session's turns into its chat document. AppendTurn adds the user's
// message, Checkpoint saves the live assistant message (every 3 s while it grows), Commit
// saves it at turn end. A sink returns ErrDocumentFull when the document cannot take more.
type ChatSink interface {
	AppendTurn(ctx context.Context, chatID string, msg ChatMessage) error
	Checkpoint(ctx context.Context, chatID string, live ChatMessage) error
	Commit(ctx context.Context, chatID string, final ChatMessage) error
}

// GatewayPermission is a permission the gateway itself asks for in a session (an MCP tool
// call that needs approval, spec §5.1).
type GatewayPermission struct {
	ServerSlug string
	Tool       string
	Arguments  json.RawMessage
	// Saves marks a call that saves into the file area (mcpgw.SavesFile). Its
	// allow_always is remembered apart from the tool's plain calls: an allow
	// of the plain calls never covers a save, nor the other way round. The
	// card's title says so.
	Saves bool
}

// Decision is the answer to a GatewayPermission. The zero value is no decision.
type Decision int

// Decisions.
const (
	DecisionAllow Decision = iota + 1
	DecisionDeny
	DecisionCanceled
	// DecisionTimedOut: nobody answered within the template's approval_wait_seconds. The
	// request has been withdrawn in every frontend.
	DecisionTimedOut
)

// Deps are the hub's collaborators.
type Deps struct {
	Store  routing.AgentStore
	Relay  Relay
	Tokens Tokens
	Env    Env
	Chat   ChatSink // nil: turns are not written anywhere
	// PublicURL is the gateway URL agents reach it by (the origin of the public URL, without
	// the portal path); the agent gets <PublicURL>/v1 and <PublicURL>/mcp.
	PublicURL string
	// MCPForSession reports whether the session's parent token has MCP access.
	MCPForSession func(ctx context.Context, s routing.AgentSession) bool
	// InstanceKey is the router instance key of a session (gateway.AgentInstanceKey).
	InstanceKey func(containerID, userID, sessionID string) string
	// ServerAgentLost reports whether the ServerAgent that runs containerID is
	// disconnected now, or connected anew after the given time (just before the relay
	// ended, see onRelayEnded). A ServerAgent restart force-removes every instance at
	// adoption, so a relay that ends while it is true ends the session instance_lost
	// instead of instance_crashed. nil, or an undecidable lookup answered false:
	// instance_crashed.
	ServerAgentLost func(ctx context.Context, containerID string, since time.Time) bool
	// StateArea reports whether the session, started with state directory stateDir,
	// can be re-created from its state area (portal.AgentSessionHasStateArea: the
	// template still has that state_dir, file areas are on, the workload server's agent
	// has area_sync, and the session has a live state area). Such a session survives
	// the loss of its instance (a ServerAgent restart, a dropped definition): the
	// instance is created again with the same environment and areas and the agent
	// session reloaded, instead of ending instance_lost. nil, or a lookup that fails:
	// no state area.
	StateArea func(ctx context.Context, sessionID, stateDir string) (bool, error)
	// RevokeAreas is the end-of-session hook of the session's area working copies
	// (portal.RevokeAgentSessionAreas): it runs once the router confirmed the session's
	// instance stop, that is after the instance's copies made their final push. An
	// unconfirmed stop (an error, a timeout, an unknown container, final_push_failed)
	// keeps the keys: the area-key sweep retries the stop and revokes after a confirmed
	// one, or at the latest areaRevokeDeadline after the end. nil: no areas.
	RevokeAreas func(ctx context.Context, sessionID string) error
	// AreaKeySessions lists the ids of the sessions that still hold area keys
	// (portal.AgentSessionsWithAreaKeys), for the area-key sweep. nil: no sweep.
	AreaKeySessions func(ctx context.Context) ([]string, error)
	// ProjectAccessLost lists, by session id with the end reason, the active sessions
	// bound to a project chat whose user lost the access the session's area keys were
	// minted with (portal.ProjectAccessLostAgentSessions): member_removed for a user who
	// is no member of the live project any more, role_changed for a reader whose session
	// still holds a writable key. The sweep ends the live ones with that reason: it
	// catches a member change whose hook (Portal.SetFileProjectMemberHook) did not end the
	// session, for example a failed lookup or a gateway restart in between. A non-nil error
	// may come with the map of the rows that were decided; the sweep ends those and logs it.
	// nil: no sweep.
	ProjectAccessLost func(ctx context.Context) (map[string]string, error)
	Now               func() time.Time
	// After is time.After; tests replace it to drive the timers.
	After  func(d time.Duration) <-chan time.Time
	Logger *slog.Logger
}

// Timings.
const (
	sweepInterval       = 60 * time.Second
	sweepCallTimeout    = 15 * time.Second
	checkpointInterval  = 3 * time.Second
	startTimeout        = 10 * time.Minute
	connEndGrace        = 5 * time.Second
	instanceLossSettle  = 2 * time.Second // see onRelayEnded
	lossProbeTimeout    = 10 * time.Second
	lossReconnectMargin = 5 * time.Second // see onRelayEnded
	relayProbeTimeout   = 2 * time.Second // each router probe after a relay EOF
	relayReprobeDelay   = 250 * time.Millisecond
	dialAttemptTimeout  = 30 * time.Second
	parentCheckTimeout  = 10 * time.Second
	chatTimeout         = 10 * time.Second
	teardownTimeout     = 30 * time.Second
	recoverWindowMax    = 10 * time.Minute
	recoverBackoffFirst = 2 * time.Second
	recoverBackoffCap   = 60 * time.Second
	recoverConcurrency  = 4
	// stateLeaseWindow is how long a state resume's start retries a dial refused as
	// leased: the previous run's lease TTL (30 s) plus margin.
	stateLeaseWindow = 45 * time.Second
)

// instanceStopTimeout bounds the wait for an instance stop: the router answers once the
// instance is gone. The ServerAgent's usual worst case before any network time is 120 s:
// the Docker stop (10 s grace plus 10 s slack), a kill (10 s), the working copies' final
// push (bounded at 60 s), the removal (10 s) and the leftover sweep (listing and network
// removal, 10 s each). A sweep that finds a leftover container removes it too (10 s
// more), so the rare worst case is 130 s; 150 s leaves at least 20 s for the network and
// the router.
// areaRevokeDeadline is how long after a session's end its area keys outlive an
// unconfirmed stop: the ServerAgent's default grace period (workload_area_grace_seconds,
// 3600), after which it deletes the working copies anyway, plus a margin. Variables so
// tests can shorten them.
var (
	instanceStopTimeout = 150 * time.Second
	areaRevokeDeadline  = 3600*time.Second + 15*time.Minute
)

// Template defaults (Global Constraints) for zero values.
const (
	defaultMaxSessions       = 10
	defaultIdleTimeoutSecs   = 1800
	defaultMaxSessionSeconds = 86400
	defaultTaskPermWaitSecs  = 600
	defaultApprovalWaitSecs  = 3300
)

// Hub owns the live sessions.
type Hub struct {
	d   Deps
	log *slog.Logger

	mu       sync.Mutex
	sessions map[string]*session
	// promptCaps is the last reported prompt capabilities per template (guarded by mu).
	promptCaps map[string]acp.PromptCapabilities
	// switching marks the containers whose image switch is being applied
	// (SwitchWhenIdle, guarded by mu); the channel closes when it is done.
	switching map[string]chan struct{}

	recoverSem chan struct{}

	// areaHolds are the ended sessions whose area keys are kept because their instance
	// stop was not confirmed (guarded by mu); areaSweeping guards against overlapping
	// area-key sweeps.
	areaHolds    map[string]areaHold
	areaSweeping atomic.Bool
	// accessSweeping guards against overlapping project access sweeps.
	accessSweeping atomic.Bool
	// life ends when Run returns: the live sessions' recovery loops stop with it.
	life    context.Context
	endLife context.CancelFunc

	// stateHook, when set (tests), is called on the session goroutine at every state change.
	stateHook func(sessionID, state string)
	// recoverExitHook, when set (tests), is called when a live session's recovery loop
	// returns.
	recoverExitHook func(sessionID string)
	// reserveWaitHook, when set (tests), is called when a session start begins to wait
	// for a switch of its container.
	reserveWaitHook func(containerID string)
}

// New builds a hub. Call Run to start its timers and the recovery of persisted sessions.
func New(d Deps) *Hub {
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.After == nil {
		d.After = time.After
	}
	if d.Logger == nil {
		d.Logger = slog.New(slog.DiscardHandler)
	}
	life, endLife := context.WithCancel(context.Background())
	return &Hub{
		d: d, log: d.Logger, sessions: map[string]*session{}, promptCaps: map[string]acp.PromptCapabilities{}, areaHolds: map[string]areaHold{},
		switching: map[string]chan struct{}{}, recoverSem: make(chan struct{}, recoverConcurrency), life: life, endLife: endLife,
	}
}

// Run re-establishes the persisted sessions and then checks every 60 s each session's idle
// timeout, max duration and parent token, until ctx ends. Ending Run does not end sessions:
// they are recovered by the next gateway process. It stops the recovery loops of live
// sessions whose relay was lost.
func (h *Hub) Run(ctx context.Context) {
	defer h.endLife()
	go h.recoverAll(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-h.d.After(sweepInterval):
			h.sweep(ctx)
			h.goSweepAreaKeys(ctx)
			h.goSweepProjectAccess(ctx)
		}
	}
}

// sweep runs every session's timer check in parallel and waits for them, but at most
// sweepCallTimeout per session, so one stuck session cannot hold back the next sweep. A
// check that timed out still runs once its session gets to it.
func (h *Hub) sweep(ctx context.Context) {
	now := h.d.Now()
	var wg sync.WaitGroup
	for _, s := range h.live() {
		timeout := h.d.After(sweepCallTimeout)
		wg.Go(func() {
			cctx, cancel := context.WithCancel(ctx)
			defer cancel()
			go func() {
				select {
				case <-timeout:
					cancel()
				case <-cctx.Done():
				}
			}()
			_ = s.call(cctx, func() error {
				s.check(cctx, now)
				return nil
			})
		})
	}
	wg.Wait()
}

// live lists the sessions in memory.
func (h *Hub) live() []*session {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]*session, 0, len(h.sessions))
	for _, s := range h.sessions {
		out = append(out, s)
	}
	return out
}

func (h *Hub) sessionIDs() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]string, 0, len(h.sessions))
	for id := range h.sessions {
		out = append(out, id)
	}
	return out
}

// remove drops s from the live set (its max_sessions slot frees).
func (h *Hub) remove(s *session) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.sessions[s.id] == s {
		delete(h.sessions, s.id)
	}
}

// lookup finds a live session. A session that is not live is ErrSessionEnded when its row
// is terminal, ErrNotReady while it is active but not (yet) live here (recovery pending),
// and ErrSessionNotFound otherwise.
func (h *Hub) lookup(id string) (*session, error) {
	h.mu.Lock()
	s := h.sessions[id]
	h.mu.Unlock()
	if s != nil {
		return s, nil
	}
	row, err := h.d.Store.AgentSessionByID(context.Background(), id)
	switch {
	case errors.Is(err, storeerr.ErrNotFound):
		return nil, ErrSessionNotFound
	case err != nil:
		return nil, err
	case row.State == routing.AgentStateEnded || row.State == routing.AgentStateFailed:
		return nil, ErrSessionEnded
	default:
		return nil, ErrNotReady
	}
}

// RepoSpec is the repository a session clones.
type RepoSpec struct {
	URL string
	Ref string
}

// StartRequest starts a session. The caller has checked the module, the template, the
// parent token and the repo, and created the chat document.
type StartRequest struct {
	UserID        string
	TemplateID    string
	ParentTokenID string
	Origin        string
	ChatID        string
	Repo          RepoSpec
	VaultEntryIDs []string
	// Model is the model the user chose at start; empty takes the template's
	// default_model (skipped when the agent does not offer it).
	Model       string
	Template    routing.AgentTemplate
	ContainerID string
	// Resume, when its Mode is set, starts the session as the resume of an ended one.
	Resume ResumeSpec
}

// ResumeSpec is how a start resumes an ended session. Mode is one of
// routing.AgentResumeState, AgentResumeTranscript and AgentResumeNone; "" means a fresh
// start. ResumedFrom is the ended session, ACPSessionID its agent session id (used by a
// state resume), WorktreeKey the worktree area the new session inherits, and Transcript
// the chat text rebuilt for a transcript resume.
type ResumeSpec struct {
	Mode         string
	ResumedFrom  string
	ACPSessionID string
	WorktreeKey  string
	Transcript   string
}

// Start creates the session row, mints the run token, opens the instance and runs the ACP
// handshake. It returns once the session is ready, or failed (then with a *StartError and
// the failed row). ErrMaxSessions when the template's max_sessions is reached. When ctx ends
// first, Start returns ctx.Err() and the start goes on.
func (h *Hub) Start(ctx context.Context, req StartRequest) (routing.AgentSession, error) {
	_, wait, err := h.Launch(ctx, req)
	if err != nil {
		return routing.AgentSession{}, err
	}
	return wait(ctx)
}

// Launch is Start without the wait: it returns the created session row (state starting)
// as soon as it is stored, and wait, which blocks like Start until the session is ready or
// has failed. A caller that answers before the start finishes (the portal's first run, a
// task) learns the session id at once.
func (h *Hub) Launch(ctx context.Context, req StartRequest) (routing.AgentSession, func(context.Context) (routing.AgentSession, error), error) {
	if h.d.InstanceKey == nil {
		return routing.AgentSession{}, nil, errors.New("acphub: no instance key function configured")
	}
	tpl := req.Template
	if req.TemplateID == "" {
		req.TemplateID = tpl.ID
	}
	if req.ContainerID == "" {
		req.ContainerID = tpl.ContainerID
	}
	now := h.d.Now()
	row := routing.AgentSession{
		ID: newSessionID(), ChatID: req.ChatID, UserID: req.UserID, TemplateID: req.TemplateID,
		ParentTokenID: req.ParentTokenID, Origin: req.Origin, RepoURL: req.Repo.URL, RepoRef: req.Repo.Ref,
		State: routing.AgentStateStarting, CreatedAt: now, LastActivityAt: now,
		VaultEntryIDs: append([]string(nil), req.VaultEntryIDs...),
		ResumedFrom:   req.Resume.ResumedFrom, ResumeMode: req.Resume.Mode, WorktreeKey: req.Resume.WorktreeKey,
		StateDir: tpl.StateDir,
	}
	if req.Resume.Mode == routing.AgentResumeState {
		row.ACPSessionID = req.Resume.ACPSessionID
	}
	row.InstanceKey = h.d.InstanceKey(req.ContainerID, req.UserID, row.ID)

	s := newSession(h, tpl, req.ContainerID, row)
	s.startModelName = req.Model
	s.pendingContext = req.Resume.Transcript
	if err := h.reserve(ctx, s); err != nil {
		return routing.AgentSession{}, nil, err
	}
	created, err := h.d.Store.CreateAgentSession(ctx, row)
	if err != nil {
		h.remove(s)
		return routing.AgentSession{}, nil, err
	}
	s.row = created
	go s.loop()
	go s.setup(created)
	return created, s.waitStarted, nil
}

// reserve registers s as live unless its template's max_sessions is reached. While a
// switch of its container is applied (SwitchWhenIdle) it waits, so the session starts on
// the new instance; ctx ending meanwhile is its error.
func (h *Hub) reserve(ctx context.Context, s *session) error {
	limit := s.tpl.MaxSessions
	if limit <= 0 {
		limit = defaultMaxSessions
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if err := h.waitSwitchLocked(ctx, s.containerID); err != nil {
		return err
	}
	n := 0
	for _, o := range h.sessions {
		if o.templateID == s.templateID {
			n++
		}
	}
	if n >= limit {
		return ErrMaxSessions
	}
	h.sessions[s.id] = s
	return nil
}

// waitSwitchLocked waits, with h.mu held on entry and on return, until no switch of
// containerID is applied. ctx ending first is its error.
func (h *Hub) waitSwitchLocked(ctx context.Context, containerID string) error {
	for {
		done := h.switching[containerID]
		if done == nil {
			return nil
		}
		h.mu.Unlock()
		if h.reserveWaitHook != nil {
			h.reserveWaitHook(containerID)
		}
		select {
		case <-done:
			h.mu.Lock()
		case <-ctx.Done():
			h.mu.Lock()
			return ctx.Err()
		}
	}
}

// SwitchWhenIdle runs apply, the switch of the container definition containerID to a new
// image, only while no live session runs on it: with one, it returns (false, nil) and
// apply does not run. Otherwise the container is marked switching until apply returns, so
// a session start for it in between waits (reserve) and lands on the new instance. applied
// is true when apply ran and succeeded; its error is returned as it is.
func (h *Hub) SwitchWhenIdle(containerID string, apply func() error) (applied bool, err error) {
	h.mu.Lock()
	// A switch of the same container already applied finishes first.
	_ = h.waitSwitchLocked(context.Background(), containerID)
	for _, s := range h.sessions {
		if s.containerID == containerID {
			h.mu.Unlock()
			return false, nil
		}
	}
	done := make(chan struct{})
	h.switching[containerID] = done
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		delete(h.switching, containerID)
		h.mu.Unlock()
		close(done)
	}()
	if err := apply(); err != nil {
		return false, err
	}
	return true, nil
}

// Prompt starts a turn with the user's prompt from frontend from. It returns once the turn
// is accepted, not when it ends. A task session (origin task) ends task_done when the turn
// ends; while no frontend is attached, a permission request in it is rejected after the
// template's task_permission_wait_seconds and the session ends. ErrBusy while a turn runs, ErrNotReady while the session
// starts, ErrSessionEnded after the end (also when the parent token turned out unusable,
// which ends the session parent_locked).
func (h *Hub) Prompt(ctx context.Context, sessionID string, from FrontendID, blocks []acp.ContentBlock) error {
	_, err := h.PromptTurn(ctx, sessionID, from, blocks)
	return err
}

// PromptTurn is Prompt that also returns the number of the turn it started; the turn's
// turn_end event carries the same number in Event.Turn.
func (h *Hub) PromptTurn(ctx context.Context, sessionID string, from FrontendID, blocks []acp.ContentBlock) (int, error) {
	s, err := h.lookup(sessionID)
	if err != nil {
		return 0, err
	}
	var turn int
	err = s.call(ctx, func() error {
		var perr error
		turn, perr = s.prompt(ctx, from, blocks)
		return perr
	})
	if err != nil {
		return 0, err // the closure may still run later: never read turn here
	}
	return turn, nil
}

// SetMode forwards session/set_mode to the agent.
func (h *Hub) SetMode(ctx context.Context, sessionID, modeID string) error {
	s, err := h.lookup(sessionID)
	if err != nil {
		return err
	}
	var conn *acp.Conn
	var acpID string
	if err := s.call(ctx, func() error {
		if s.ending {
			return ErrSessionEnded
		}
		if !s.ready {
			return ErrNotReady
		}
		conn, acpID = s.conn, s.row.ACPSessionID
		return nil
	}); err != nil {
		return err
	}
	return conn.Call(ctx, acp.MethodSessionSetMode, acp.SetModeRequest{SessionID: acpID, ModeID: modeID}, nil)
}

// PromptCapabilities is what the template's agent last reported as prompt capabilities in a
// successful initialize (kept in memory); ok is false until one has.
func (h *Hub) PromptCapabilities(templateID string) (acp.PromptCapabilities, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	c, ok := h.promptCaps[templateID]
	return c, ok
}

func (h *Hub) rememberPromptCapabilities(templateID string, c acp.PromptCapabilities) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.promptCaps[templateID] = c
}

// Cancel asks the agent to stop the running turn; pending permission requests are answered
// cancelled. No turn running is not an error.
func (h *Hub) Cancel(sessionID string) error {
	s, err := h.lookup(sessionID)
	if err != nil {
		return err
	}
	return s.call(context.Background(), func() error { return s.cancelTurn() })
}

// SetConfigOption forwards session/set_config_option to the agent.
func (h *Hub) SetConfigOption(ctx context.Context, sessionID, configID, value string) error {
	s, err := h.lookup(sessionID)
	if err != nil {
		return err
	}
	var conn *acp.Conn
	var acpID string
	if err := s.call(ctx, func() error {
		if s.ending {
			return ErrSessionEnded
		}
		if !s.ready {
			return ErrNotReady
		}
		conn, acpID = s.conn, s.row.ACPSessionID
		return nil
	}); err != nil {
		return err
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	var res struct {
		ConfigOptions json.RawMessage `json:"configOptions"`
	}
	if err := conn.Call(ctx, acp.MethodSessionSetConfig, acp.SetConfigOptionRequest{SessionID: acpID, ConfigID: configID, Value: raw}, &res); err != nil {
		return err
	}
	if len(res.ConfigOptions) > 0 {
		s.post(func() { s.configOptions = res.ConfigOptions })
	}
	return nil
}

// AnswerPermission answers a pending permission request with one of its options. The first
// answer wins; later answers get ErrPermissionResolved.
func (h *Hub) AnswerPermission(sessionID, requestID, optionID string, from FrontendID) error {
	s, err := h.lookup(sessionID)
	if err != nil {
		return err
	}
	return s.call(context.Background(), func() error { return s.answerPermission(requestID, optionID, from) })
}

// AnswerElicitation answers a pending form elicitation with the frontend's result object
// ({"action": "accept"|"decline"|"cancel", "content": {...}}). The first answer wins.
func (h *Hub) AnswerElicitation(sessionID, requestID string, result json.RawMessage, from FrontendID) error {
	s, err := h.lookup(sessionID)
	if err != nil {
		return err
	}
	return s.call(context.Background(), func() error { return s.answerElicitation(requestID, result, from) })
}

// stoppableReasons are the end reasons a caller may give to Stop.
var stoppableReasons = map[string]bool{
	routing.AgentEndUserStopped:    true,
	routing.AgentEndModuleDisabled: true,
	routing.AgentEndParentLocked:   true,
	routing.AgentEndInstanceLost:   true,
	routing.AgentEndDocumentFull:   true,
	routing.AgentEndTaskDone:       true,
	routing.AgentEndMemberRemoved:  true,
	routing.AgentEndRoleChanged:    true,
}

// Stop ends the session with reason: the turn is cancelled, the instance stopped, the run
// token revoked and the row set ended. It returns after all of that.
func (h *Hub) Stop(ctx context.Context, sessionID, reason string) error {
	if !stoppableReasons[reason] {
		return ErrInvalidEndReason
	}
	s, err := h.lookup(sessionID)
	if err != nil {
		return err
	}
	return s.call(ctx, func() error {
		if s.ending {
			return ErrSessionEnded
		}
		s.end(reason, "")
		return nil
	})
}

// StopContainer ends, with reason, every live session whose instance runs from the
// container definition containerID, and returns how many it ended. It does not wait for the
// ends to finish: each end is queued on its session's goroutine before StopContainer
// returns, so anything the caller does next (pushing a workload document that drops the
// instances) can only produce a relay EOF that the session sees after it began ending.
// The count includes a session that was ending already; it keeps its own end reason.
func (h *Hub) StopContainer(containerID, reason string) (int, error) {
	if !stoppableReasons[reason] {
		return 0, ErrInvalidEndReason
	}
	n := 0
	for _, s := range h.live() {
		if containerID == "" || s.containerID != containerID {
			continue
		}
		queued := s.post(func() {
			if !s.ending {
				s.end(reason, "")
			}
		})
		if queued {
			n++
		}
	}
	return n, nil
}

// DropContainerInstances is told that a definition change (a new spec hash, a move to
// another server) is about to drop the instances of the container definition
// containerID, and returns how many live sessions run on it. A session whose template
// has a state_dir is marked for instanceDropWindow: when its relay ends with the
// instance removed within it, it is recovered onto a new instance if it keeps its
// state in a state area (and ends instance_lost if not); a removal after the window is
// a crash again. Every other session ends instance_lost, queued before
// DropContainerInstances returns, so the relay EOF that follows the workload document is
// seen after the session began ending (see StopContainer). A deleted definition is
// StopContainer's: there is nothing to recover onto.
func (h *Hub) DropContainerInstances(containerID string) int {
	n := 0
	for _, s := range h.live() {
		if containerID == "" || s.containerID != containerID {
			continue
		}
		if s.tpl.StateDir != "" {
			s.markDropped()
			n++
			continue
		}
		if s.post(func() {
			if !s.ending {
				s.end(routing.AgentEndInstanceLost, "")
			}
		}) {
			n++
		}
	}
	return n
}

// Attach adds a frontend to the session. The snapshot is taken at the point the frontend
// starts receiving events, so it misses none. The returned function detaches it.
func (h *Hub) Attach(sessionID string, f Frontend) (Snapshot, func(), error) {
	s, err := h.lookup(sessionID)
	if err != nil {
		return Snapshot{}, nil, err
	}
	var snap Snapshot
	var sk *sink
	if err := s.call(context.Background(), func() error {
		if s.ending {
			return ErrSessionEnded
		}
		sk = s.attach(f)
		snap = s.snapshot()
		return nil
	}); err != nil {
		return Snapshot{}, nil, err
	}
	var once sync.Once
	detach := func() {
		once.Do(func() { s.post(func() { s.detach(sk) }) })
	}
	return snap, detach, nil
}

// Snapshot returns the session's current state.
func (h *Hub) Snapshot(sessionID string) (Snapshot, error) {
	s, err := h.lookup(sessionID)
	if err != nil {
		return Snapshot{}, err
	}
	var snap Snapshot
	err = s.call(context.Background(), func() error {
		if s.ending {
			return ErrSessionEnded
		}
		snap = s.snapshot()
		return nil
	})
	return snap, err
}

// Snapshot is a session's state for a frontend that attaches.
type Snapshot struct {
	SessionID     string
	State         string
	EndReason     string
	ConfigOptions json.RawMessage
	Pending       []PendingRequest
	Live          *ChatMessage
}

// Pending request kinds.
const (
	PendingPermission  = "permission"
	PendingElicitation = "elicitation"
)

// PendingRequest is an agent request waiting for a frontend's answer. Raw is the request's
// params (verbatim, _meta stripped).
type PendingRequest struct {
	RequestID string
	Kind      string
	Raw       json.RawMessage
}

func newSessionID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("acphub: read random id: " + err.Error())
	}
	return "ags_" + hex.EncodeToString(b[:])
}
