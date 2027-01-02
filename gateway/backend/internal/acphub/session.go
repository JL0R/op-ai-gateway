// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package acphub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"op-ai-gateway/internal/acp"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/storeerr"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

// ACP values the hub sends (Global Constraints).
const (
	clientName     = "op-ai-gateway"
	authMethod     = "gateway"
	providerName   = "op-ai-gateway"
	workspaceCWD   = "/workspace/repo"
	mcpServerName  = "gateway"
	methodStartup  = "_op/startup"
	methodElicit   = "elicitation/create"
	configOptModel = "model"
	maxDetailBytes = 256
)

// pendingReq is an agent request waiting for a frontend's answer.
type pendingReq struct {
	id      string
	kind    string
	raw     json.RawMessage
	options []acp.PermissionOption
	reply   func(any, *acp.RPCError)
}

// session is one live agent session. Every field below the channel block is owned by the
// session goroutine (loop) and touched only from closures it runs.
type session struct {
	h           *Hub
	id          string
	templateID  string
	tpl         routing.AgentTemplate
	containerID string
	// droppedAt: when a definition change was about to drop the session's instance
	// (DropContainerInstances), as UnixNano of Deps.Now, 0 for none; a relay EOF
	// within instanceDropWindow re-creates the instance when the session has a state
	// area (instanceDropped). Cleared once a recovery made the session ready again.
	droppedAt atomic.Int64

	// The mailbox is unbounded, so posting never blocks: the ACP consumer hands work over
	// without waiting even while the session goroutine is busy with slow storage. Its size
	// is bounded in practice by the agent's output rate and the acp line cap.
	mbMu     sync.Mutex
	mbItems  []func()
	mbClosed bool
	mbSignal chan struct{} // capacity 1: there is work
	done     chan struct{} // closed when the loop has exited
	ctx      context.Context
	cancel   context.CancelFunc
	started  chan struct{} // closed once the session is ready or has ended
	// startRow and startErr are written before started closes.
	startRow routing.AgentSession
	startErr error

	row           routing.AgentSession
	conn          *acp.Conn
	ready         bool // the handshake (or recovery) finished
	recovering    bool
	replaying     bool // session/load in flight: its replayed updates are not new
	ending        bool
	finished      bool
	startedOnce   bool
	endDetail     string
	configOptions json.RawMessage
	// startModelName is the model the start named (StartRequest.Model); only a
	// fresh start applies it, recovery re-applies no model.
	startModelName string
	// pendingContext is the chat text of a resume (ResumeSpec.Transcript). When the start
	// ends in resume_mode transcript it goes, as one text block, before the user's blocks
	// of each prompt sent to the agent until the agent took a turn carrying it
	// (turnEnded); any other outcome clears it at ready.
	pendingContext string
	// resumeLoading: a state resume's session/load is in flight, so a connection end is
	// a load the agent could not do (loadFailed).
	resumeLoading bool
	// dialed: a dial was attempted for this session (setup or recovery) that the router
	// did not refuse as leased, so the agent instance may have touched its state area.
	dialed       bool
	lastActivity time.Time

	// relayGone: the relay ended on its own and the end reason is being decided
	// (instanceLossSettle); no new turn starts meanwhile (ErrNotReady).
	relayGone bool
	// relayBootID is the boot id of the agent process the open relay was dialed to ("" from
	// a router before 0.39.0).
	relayBootID string
	// relayGen counts the relay ends; a probe or recovery result for an older one is stale.
	relayGen int
	// liveRecovery: the recovery is a live session's (the router was unreachable at a relay
	// EOF), not one after a gateway restart; recoverUntil ends its window.
	liveRecovery bool
	recoverUntil time.Time

	turn     *ChatMessage // the live assistant message while a turn runs
	turnGen  int
	turnFrom FrontendID // the frontend that prompted the live turn
	cpArmed  bool
	cpDirty  bool
	pending  map[string]*pendingReq
	order    []string
	resolved map[string]bool
	nextReq  int
	// alwaysAllowed holds the (server, tool) pairs the user allowed for the rest of the
	// session (allow_always on a gateway permission); nextGwCall numbers gateway tool calls.
	alwaysAllowed map[string]bool
	nextGwCall    int
	sinks         map[FrontendID]*sink

	// taskWaitGen identifies the armed task permission wait; attaching a frontend or a
	// newer wait makes an older one stale.
	taskWaitGen int
}

func newSession(h *Hub, tpl routing.AgentTemplate, containerID string, row routing.AgentSession) *session {
	ctx, cancel := context.WithCancel(context.Background())
	return &session{
		h: h, id: row.ID, templateID: row.TemplateID, tpl: tpl, containerID: containerID,
		mbSignal: make(chan struct{}, 1), done: make(chan struct{}), ctx: ctx, cancel: cancel,
		started: make(chan struct{}), row: row, lastActivity: h.d.Now(),
		pending: map[string]*pendingReq{}, resolved: map[string]bool{}, sinks: map[FrontendID]*sink{},
	}
}

// loop runs the session's closures in posting order until the session has ended. What is
// still queued then is dropped: its callers see done.
func (s *session) loop() {
	defer func() {
		s.mbMu.Lock()
		s.mbClosed, s.mbItems = true, nil
		s.mbMu.Unlock()
		close(s.done)
	}()
	for !s.finished {
		<-s.mbSignal
		s.mbMu.Lock()
		batch := s.mbItems
		s.mbItems = nil
		s.mbMu.Unlock()
		for _, f := range batch {
			f()
			if s.finished {
				return
			}
		}
	}
}

// post hands f to the session goroutine without blocking; false once the session is gone.
func (s *session) post(f func()) bool {
	s.mbMu.Lock()
	if s.mbClosed {
		s.mbMu.Unlock()
		return false
	}
	s.mbItems = append(s.mbItems, f)
	s.mbMu.Unlock()
	select {
	case s.mbSignal <- struct{}{}:
	default:
	}
	return true
}

// call runs f on the session goroutine and returns its error. ErrSessionEnded when the
// session is gone before f ran.
func (s *session) call(ctx context.Context, f func() error) error {
	res := make(chan error, 1)
	if !s.post(func() { res <- f() }) {
		return ErrSessionEnded
	}
	select {
	case err := <-res:
		return err
	case <-s.done:
		select {
		case err := <-res:
			return err
		default:
			return ErrSessionEnded
		}
	case <-ctx.Done():
		return ctx.Err()
	}
}

// waitStarted waits until the session is ready or has ended.
func (s *session) waitStarted(ctx context.Context) (routing.AgentSession, error) {
	select {
	case <-s.started:
		return s.startRow, s.startErr
	case <-ctx.Done():
		return routing.AgentSession{ID: s.id}, ctx.Err()
	}
}

func (s *session) finishStart(err error) {
	if s.startedOnce {
		return
	}
	s.startedOnce = true
	s.startRow, s.startErr = s.row, err
	close(s.started)
}

// ---- ACP connection ----

// connHandler serves the agent's notifications and requests by posting them to the session
// goroutine in wire order; it never blocks on the connection.
type connHandler struct{ s *session }

func (c connHandler) HandleRequest(context.Context, string, json.RawMessage) (any, *acp.RPCError) {
	return nil, methodNotFound()
}

func (c connHandler) HandleNotification(_ context.Context, method string, params json.RawMessage) {
	s := c.s
	switch method {
	case acp.MethodSessionUpdate:
		s.post(func() { s.onUpdate(params) })
	case methodStartup:
		s.post(func() { s.onStartup(params) })
	}
}

func (c connHandler) HandleRequestDeferred(_ context.Context, method string, params json.RawMessage, reply func(any, *acp.RPCError)) {
	s := c.s
	switch {
	case method == acp.MethodRequestPermission:
		if !s.post(func() { s.onPermission(params, reply) }) {
			go reply(cancelledOutcome(), nil)
		}
	case method == methodElicit && elicitationMode(params) == "form":
		if !s.post(func() { s.onElicitation(params, reply) }) {
			go reply(map[string]string{"action": "cancel"}, nil)
		}
	default:
		// fs/*, terminal/*, other elicitation modes and anything unknown.
		go reply(nil, methodNotFound())
	}
}

func methodNotFound() *acp.RPCError {
	return &acp.RPCError{Code: acp.CodeMethodNotFound, Message: "method not found"}
}

func elicitationMode(params json.RawMessage) string {
	var p struct {
		Mode string `json:"mode"`
	}
	_ = json.Unmarshal(params, &p)
	return p.Mode
}

// openConn wraps the relay in an ACP connection owned by the session and records the boot
// id of the agent process it was dialed to. It returns nil when the session ended meanwhile
// (the connection is then closed).
func (s *session) openConn(rwc io.ReadWriteCloser, bootID string) *acp.Conn {
	conn := acp.NewConn(rwc, connHandler{s}, acp.Options{Logger: s.h.log})
	if !s.post(func() {
		if s.ending {
			_ = conn.Close()
			return
		}
		s.conn, s.relayBootID, s.dialed = conn, bootID, true
	}) {
		_ = conn.Close()
		return nil
	}
	go func() {
		<-conn.Done()
		s.post(func() { s.onConnDone(conn) })
	}()
	return conn
}

// onConnDone ends the session when the relay ended while the session was not ending. Done
// closes only after every line read was handled, so an _op/startup failure was seen first.
func (s *session) onConnDone(conn *acp.Conn) {
	if s.ending || conn != s.conn {
		return
	}
	err := conn.Err()
	switch {
	case s.resumeLoading:
		s.loadFailed()
	case errors.Is(err, acp.ErrLineTooLong), errors.Is(err, acp.ErrQueueOverflow):
		s.end(routing.AgentEndAgentError, "the agent broke the protocol")
	case s.recovering && !s.liveRecovery:
		s.end(routing.AgentEndGatewayRestartUnrecoverable, "the agent process ended during recovery")
	default:
		s.onRelayEnded()
	}
}

// onRelayEnded decides how a session whose relay ended on its own goes on (ADR-179). No
// new turn starts meanwhile (relayGone). With the boot id of the relay's agent process the
// hub asks the router (classifyEOF); without one (a ServerAgent before 0.39.0) the
// stream rule decides (legacyRelayEnded). Session goroutine only.
func (s *session) onRelayEnded() {
	s.relayGone = true
	s.relayGen++
	gen, key := s.relayGen, s.row.InstanceKey
	if s.relayBootID == "" {
		s.legacyRelayEnded(gen, key)
		return
	}
	go s.classifyEOF(gen, s.relayBootID, key)
}

// legacyRelayEnded ends the session instance_lost when its ServerAgent went down with the
// relay (a restart force-removes every instance at adoption, spec §7), else
// instance_crashed. The ServerAgent's stream drops with the same process exit, but not
// necessarily before the relay, so ServerAgentLost is asked only after instanceLossSettle,
// once the stream registry has seen that drop, and about the time just before the EOF
// (lossReconnectMargin earlier): a stream that reconnected long before the EOF (a network
// blip, or the reconnect after a gateway restart) and stayed up is a healthy ServerAgent.
// A crash takes the last line of the instance's stderr tail as its detail when the router
// has one (best effort). A stop meanwhile wins. Session goroutine only.
func (s *session) legacyRelayEnded(gen int, key string) {
	probe := s.h.d.ServerAgentLost
	containerID, since := s.containerID, s.h.d.Now().Add(-lossReconnectMargin)
	var settle <-chan time.Time
	if probe != nil {
		settle = s.h.d.After(instanceLossSettle)
	}
	go func() {
		if probe != nil {
			select {
			case <-settle:
			case <-s.ctx.Done():
				return
			}
			if s.ctx.Err() != nil {
				return
			}
			ctx, cancel := context.WithTimeout(s.ctx, lossProbeTimeout)
			lost := probe(ctx, containerID, since)
			cancel()
			if lost {
				s.postRelayEnd(gen, routing.AgentEndInstanceLost, "")
				return
			}
		}
		detail := ""
		if tail, err := s.probeTail(s.ctx, key); err == nil {
			detail = lastLine(tail.Text)
		}
		s.postRelayEnd(gen, routing.AgentEndInstanceCrashed, detail)
	}()
}

// probeVerdict is what a router's last-stderr answer says about the relay's process.
type probeVerdict int

const (
	probeNone      probeVerdict = iota // no answer: unreachable, a deadline, no boot id
	probeRestarted                     // another agent process answered
	probeLive                          // the same process, and the instance runs
	probeCrashed                       // the same process, and the instance was removed
)

// classifyProbe reads a probe answer against the relay's boot id. Any answer with another
// boot id, even a refusal, comes from a restarted ServerAgent; the same boot id with a
// refusal other than the 404 is no answer.
func classifyProbe(relayBoot string, t Tail, err error) probeVerdict {
	switch {
	case t.BootID == "":
		return probeNone
	case t.BootID != relayBoot:
		return probeRestarted
	case err == nil && t.Live:
		return probeLive
	case err == nil, errors.Is(err, ErrInstanceGone):
		return probeCrashed
	default:
		return probeNone
	}
}

// crashDetail is the end detail of a crash from a probe answer: the tail's last line, ""
// for a 404.
func crashDetail(t Tail, err error) string {
	if err != nil {
		return ""
	}
	return lastLine(t.Text)
}

// probeTail asks the router for the instance's stderr tail, bounded by relayProbeTimeout.
func (s *session) probeTail(ctx context.Context, key string) (Tail, error) {
	ctx, cancel := context.WithTimeout(ctx, relayProbeTimeout)
	defer cancel()
	return s.h.d.Relay.LastStderr(ctx, s.containerID, key)
}

// classifyEOF probes the router after the relay to the process boot ended (ADR-179):
//   - another process answered: the ServerAgent restarted and its adoption removed the
//     instance, instance_lost -- unless the session keeps its state in a state area, then
//     the instance is re-created and the session reloaded (instanceLost);
//   - the same process, the instance removed (its retained tail or a 404):
//     instance_crashed with the tail's last line -- or, for an instance a definition
//     change dropped, like a lost one (instanceRemoved);
//   - the same process, the instance still running: the router may not have removed a
//     crashing instance yet, so it is probed once more after relayReprobeDelay. Removed by
//     then, it is instance_crashed with that answer's line; another process's answer is
//     instance_lost. Still running (or no answer), the relay was lost and not the process
//     (a router token rotation or listener rebind closes every relay, as does a short
//     network drop): the session recovers (stillLive);
//   - no answer: the ServerAgent is unreachable, the session recovers
//     (enterLiveRecovery).
func (s *session) classifyEOF(gen int, boot, key string) {
	t, err := s.probeTail(s.ctx, key)
	if s.ctx.Err() != nil {
		return
	}
	switch classifyProbe(boot, t, err) {
	case probeNone:
		s.post(func() { s.enterLiveRecovery(gen, boot) })
	case probeRestarted:
		s.instanceLost(gen)
	case probeCrashed:
		s.instanceRemoved(gen, t, err)
	case probeLive:
		select {
		case <-s.h.d.After(relayReprobeDelay):
		case <-s.ctx.Done():
			return
		}
		t2, err2 := s.probeTail(s.ctx, key)
		if s.ctx.Err() != nil {
			return
		}
		switch classifyProbe(boot, t2, err2) {
		case probeRestarted:
			// The ServerAgent restarted meanwhile, and its adoption removed the instance.
			s.instanceLost(gen)
		case probeCrashed:
			s.instanceRemoved(gen, t2, err2)
		case probeLive:
			s.stillLive(gen, boot, crashDetail(t2, err2))
		case probeNone: // the first answer's line
			s.stillLive(gen, boot, crashDetail(t, err))
		}
	}
}

// instanceDropWindow bounds a definition change's drop mark: the old instance is
// stopped (its final push included) and its relay ends well within it. A mark no EOF
// followed does not turn a later genuine crash into a recovery.
const instanceDropWindow = 5 * time.Minute

// markDropped marks the session's instance as about to be dropped by a definition
// change (DropContainerInstances).
func (s *session) markDropped() { s.droppedAt.Store(s.h.d.Now().UnixNano()) }

// instanceDropped reports whether a definition change marked the session's instance
// as dropped within instanceDropWindow.
func (s *session) instanceDropped() bool {
	at := s.droppedAt.Load()
	return at != 0 && s.h.d.Now().Sub(time.Unix(0, at)) < instanceDropWindow
}

// hasStateArea reports whether the session survives the loss of its instance: its
// template had a state_dir at the start, and the session can be re-created from its
// state area (Deps.StateArea: the current template has the same state_dir, file areas
// are on, the server's agent has area_sync, the state area is live). A lookup that
// fails counts as none. Off the session goroutine.
func (s *session) hasStateArea(ctx context.Context) bool {
	if s.tpl.StateDir == "" || s.h.d.StateArea == nil {
		return false
	}
	ok, err := s.h.d.StateArea(ctx, s.id, s.tpl.StateDir)
	if err != nil {
		s.h.log.Warn("acphub: state area of a session whose instance is lost", "session", s.id, "err", err)
		return false
	}
	return ok
}

// instanceLost goes on with a session whose instance is gone with its agent process (a
// ServerAgent restart) or dropped by a definition change: with a state area the instance
// is re-created with the same environment and areas and the agent session reloaded
// (enterStateRecovery), else the session ends instance_lost. Off the session goroutine.
func (s *session) instanceLost(gen int) {
	if s.hasStateArea(s.ctx) {
		s.post(func() { s.enterStateRecovery(gen) })
		return
	}
	s.postRelayEnd(gen, routing.AgentEndInstanceLost, "")
}

// instanceRemoved goes on with a session whose instance the same agent process removed:
// one a definition change dropped (instanceDropped) counts as lost, any other crashed.
func (s *session) instanceRemoved(gen int, t Tail, err error) {
	if s.instanceDropped() {
		s.instanceLost(gen)
		return
	}
	s.postRelayEnd(gen, routing.AgentEndInstanceCrashed, crashDetail(t, err))
}

// stillLive goes on with a session whose relay ended while its instance kept running: a
// ready session (or one already recovering) enters the live recovery, whose probes
// redial a live instance or end a removed one instance_crashed. A session whose start
// never finished has no agent session to reload and fails instance_crashed with detail.
func (s *session) stillLive(gen int, boot, detail string) {
	s.post(func() {
		if s.ending || gen != s.relayGen {
			return
		}
		if !s.ready && !s.liveRecovery {
			s.end(routing.AgentEndInstanceCrashed, detail)
			return
		}
		s.enterLiveRecovery(gen, boot)
	})
}

// postRelayEnd ends the session with reason unless the session ended or its relay moved
// on (a later relay end, gen) meanwhile.
func (s *session) postRelayEnd(gen int, reason, detail string) {
	s.post(func() {
		if !s.ending && gen == s.relayGen {
			s.end(reason, detail)
		}
	})
}

// enterLiveRecovery starts the recovery of a live session whose relay ended while its
// ServerAgent was unreachable or its instance kept running (a session whose start never
// finished ends instead): the session is recovering (not ready; reported as starting, as
// after a gateway restart), the running turn is lost with the relay and ends interrupted,
// and recoverLive probes and redials within the recovery window. The window runs from the
// first EOF of a recovery: a relay that ends again during the reattach does not extend it.
// The frontends stay attached and the run token stays. Session goroutine only.
func (s *session) enterLiveRecovery(gen int, boot string) {
	s.enterRecovery(gen, boot, false, detailUnreachableAtStart)
}

// enterStateRecovery is enterLiveRecovery for a session with a state area whose instance
// is lost: recoverLive dials again without probing, accepting any agent process, so the
// router creates the instance anew with the session's environment and areas (the state
// area holds the agent's thread), and reattach reloads the agent session. A session whose
// start never finished has nothing to reload and ends instance_lost. Session goroutine
// only.
func (s *session) enterStateRecovery(gen int) {
	s.enterRecovery(gen, "", true, "")
}

// enterRecovery is the common part of enterLiveRecovery and enterStateRecovery: recreate
// makes the recovery create the instance anew; notReady is the instance_lost detail of a
// session whose start never finished.
func (s *session) enterRecovery(gen int, boot string, recreate bool, notReady string) {
	if s.ending || gen != s.relayGen {
		return
	}
	if !s.ready && !s.liveRecovery {
		// The start never finished: there is no agent session to reload.
		s.end(routing.AgentEndInstanceLost, notReady)
		return
	}
	if !s.liveRecovery {
		s.recoverUntil = s.h.d.Now().Add(recoverWindow(s.tpl))
	}
	s.ready, s.recovering, s.liveRecovery = false, true, true
	// The state moves first, so withdrawing a pending permission does not move it back to
	// prompting or ready; it is saved once the interruption set the last activity.
	s.row.State = routing.AgentStateStarting
	s.interruptTurn()
	if s.ending {
		return // the commit found the chat document full
	}
	s.save()
	s.notifyState()
	go s.recoverLive(gen, boot, recreate, s.row, s.recoverUntil)
}

// interruptTurn ends the running turn, lost with the relay: its pending requests are
// answered cancelled, it is committed with stop reason interrupted (the marker of a turn a
// gateway restart cut off), and every frontend gets its turn_end. Like any turn end it
// restarts the idle clock. Session goroutine only.
func (s *session) interruptTurn() {
	if s.turn == nil {
		s.cancelPending()
		return
	}
	final := *s.turn
	s.turn, s.cpArmed, s.cpDirty = nil, false, false
	s.cancelPending()
	final.StopReason = StopInterrupted
	s.turnEnded(final, true)
	if !s.chat(s.ctx, "commit", final) {
		return
	}
	raw, _ := json.Marshal(acp.PromptResponse{StopReason: StopInterrupted})
	s.fanout(Event{Kind: EventTurnEnd, Raw: raw, Turn: s.turnGen, From: s.turnFrom}, "")
	now := s.h.d.Now()
	s.lastActivity, s.row.LastActivityAt = now, now
}

// ---- start ----

// setup runs the start: run token, instance env, relay, ACP handshake, then the agent
// session (openAgentSession) and the start model. It runs on its own goroutine and
// reports to the session goroutine.
func (s *session) setup(row routing.AgentSession) {
	ctx, cancel := context.WithTimeout(s.ctx, startTimeout)
	defer cancel()
	d := s.h.d
	tok, err := d.Tokens.Mint(ctx, row)
	if err != nil {
		s.h.log.Error("acphub: mint run token", "session", s.id, "err", err)
		s.postEnd(routing.AgentEndAgentError, "the run token could not be created")
		return
	}
	spec, err := d.Env.InstanceEnv(ctx, row, tok)
	if err != nil {
		s.h.log.Error("acphub: instance env", "session", s.id, "err", err)
		s.postEnd(routing.AgentEndAgentError, "the instance environment could not be built")
		return
	}
	rwc, boot, err := s.dialStart(ctx, row, spec)
	if errors.Is(err, ErrSessionEnded) {
		return
	}
	if err != nil {
		s.h.log.Warn("acphub: open agent relay", "session", s.id, "err", err)
		if errors.Is(err, ErrStateAreaLeased) {
			s.postEnd(routing.AgentEndAgentError, detailStateAreaLeased)
			return
		}
		s.postEnd(routing.AgentEndInstanceCrashed, "the agent instance could not be reached")
		return
	}
	conn := s.openConn(rwc, boot)
	if conn == nil {
		return
	}
	init, step, err := s.handshake(ctx, conn, tok)
	if err != nil {
		s.setupFailed(conn, err, step)
		return
	}
	acpID, cfg, ok := s.openAgentSession(ctx, conn, row, s.mcpServers(ctx, row, init, tok), recoverMethod(init.AgentCapabilities))
	if !ok {
		return
	}
	if want := s.startModel(cfg); want != "" && !hasConfigOption(cfg, configOptModel) {
		s.h.log.Info("agents: model choice ignored; the agent has no model option",
			"template_id", s.templateID, "session_id", s.id, "model", want)
	} else if want != "" {
		val, _ := json.Marshal(want)
		var setRes struct {
			ConfigOptions json.RawMessage `json:"configOptions"`
		}
		err := conn.Call(ctx, acp.MethodSessionSetConfig, acp.SetConfigOptionRequest{SessionID: acpID, ConfigID: configOptModel, Value: val}, &setRes)
		if err != nil {
			s.setupFailed(conn, err, acp.MethodSessionSetConfig)
			return
		}
		if len(setRes.ConfigOptions) > 0 {
			cfg = setRes.ConfigOptions
		}
	}
	s.post(func() {
		if s.row.ResumeMode != routing.AgentResumeTranscript {
			s.pendingContext = ""
		}
		s.becomeReady(acpID, cfg)
	})
}

// dialStart opens the start's relay. Each attempt marks the session dialed on the session
// goroutine before it starts (the router may create the instance, and its entrypoint
// write into the state area, even when the dial then fails), so an end that runs first
// sees no dial and one that runs later sees it; once the session is ending no dial starts
// (ErrSessionEnded). A refusal as leased comes before the instance
// exists, so it clears the mark again; every earlier attempt was such a refusal too, as
// any other answer ends the loop. A state resume refused as leased (the previous run's
// final push not done, or its lease not run out yet) is retried with the recovery backoff
// until stateLeaseWindow after the first refusal; the last refusal is then the answer.
func (s *session) dialStart(ctx context.Context, row routing.AgentSession, spec InstanceSpec) (io.ReadWriteCloser, string, error) {
	var deadline time.Time
	backoff := recoverBackoffFirst
	for {
		if err := s.markDialed(ctx); err != nil {
			return nil, "", err
		}
		rwc, boot, err := s.h.d.Relay.Dial(ctx, s.containerID, row.InstanceKey, spec)
		if !errors.Is(err, ErrStateAreaLeased) {
			return rwc, boot, err
		}
		s.post(func() { s.dialed = false })
		if !s.waitLeaseRetry(ctx, row, err, &deadline, &backoff) {
			return nil, "", err
		}
	}
}

// markDialed marks the session dialed on the session goroutine, or returns
// ErrSessionEnded when it is already ending.
func (s *session) markDialed(ctx context.Context) error {
	return s.call(ctx, func() error {
		if s.ending {
			return ErrSessionEnded
		}
		s.dialed = true
		return nil
	})
}

// waitLeaseRetry decides whether a dial refused as leased is retried and, when
// it is, waits out the backoff. Only a state resume retries, until
// stateLeaseWindow after the first refusal (deadline, set on that refusal);
// the backoff doubles up to recoverBackoffCap. False when the refusal is the
// answer: another resume mode, the window spent, or the start ending during
// the wait.
func (s *session) waitLeaseRetry(ctx context.Context, row routing.AgentSession, err error, deadline *time.Time, backoff *time.Duration) bool {
	if row.ResumeMode != routing.AgentResumeState {
		return false
	}
	d := s.h.d
	now := d.Now()
	if deadline.IsZero() {
		*deadline = now.Add(stateLeaseWindow)
	}
	left := deadline.Sub(now)
	if left <= 0 {
		return false
	}
	s.h.log.Info("acphub: state area still leased; retrying", "session", s.id, "err", err)
	if !s.backoffWait(ctx, min(*backoff, left)) {
		return false
	}
	*backoff = min(*backoff*2, recoverBackoffCap)
	return true
}

// openAgentSession opens the start's agent session. A state resume loads the ended
// session's thread (resumeLoad); a fresh start, any other resume and a refused load
// (whose resume_mode resumeLoad already changed) create one with session/new. It returns
// the agent session id and its config options; ok false when the start ended or is
// ending.
func (s *session) openAgentSession(ctx context.Context, conn *acp.Conn, row routing.AgentSession, mcp []acp.McpServerHTTP, method string) (acpID string, cfg json.RawMessage, ok bool) {
	if row.ResumeMode == routing.AgentResumeState {
		loadCfg, loaded, alive := s.resumeLoad(ctx, conn, row, mcp, method)
		switch {
		case !alive:
			return "", nil, false
		case loaded:
			return row.ACPSessionID, loadCfg, true
		}
	}
	var res acp.NewSessionResponse
	if err := conn.Call(ctx, acp.MethodSessionNew, acp.NewSessionRequest{CWD: workspaceCWD, MCPServers: mcp}, &res); err != nil {
		s.setupFailed(conn, err, acp.MethodSessionNew)
		return "", nil, false
	}
	if res.SessionID == "" {
		s.postEnd(routing.AgentEndAgentError, "session/new returned no session id")
		return "", nil, false
	}
	return res.SessionID, res.ConfigOptions, true
}

// resumeLoad loads a state resume's thread: method (session/load or session/resume, as
// recoverMethod picked) with the ended session's agent session id, the replay suppressed
// as in a recovery. A refusal (an error answer, no load capability, no id to load) is
// logged, turns the row's resume_mode into transcript (none without chat text) before
// the fallback runs, so a fallback that fails too is no state resume source either, and
// returns loaded false: the caller falls back to session/new. Any other
// failure (the agent process or the relay ending during the load, no valid answer) ends
// the start through loadFailed, since a state the agent cannot read would likely break a
// new session on it too. ok false when the start ended or is ending.
func (s *session) resumeLoad(ctx context.Context, conn *acp.Conn, row routing.AgentSession, mcp []acp.McpServerHTTP, method string) (cfg json.RawMessage, loaded, ok bool) {
	var refusal error
	switch {
	case row.ACPSessionID == "":
		refusal = errors.New("no agent session to load")
	case method == "":
		refusal = errors.New("the agent can neither load nor resume a session")
	default:
		req := acp.LoadSessionRequest{SessionID: row.ACPSessionID, CWD: workspaceCWD, MCPServers: mcp}
		got, err := s.loadSession(ctx, conn, method, req, true)
		var re *acp.RPCError
		switch {
		case err == nil:
			return got, true, s.post(func() { s.resumeLoading = false })
		case errors.Is(err, ErrSessionEnded), s.ctx.Err() != nil:
			return nil, false, false
		case errors.As(err, &re):
			refusal = err
		default:
			s.post(s.loadFailed)
			return nil, false, false
		}
	}
	s.h.log.Warn("agents: resume load refused; resuming from the chat text",
		"session_id", s.id, "template_id", s.templateID, "error", refusal)
	return nil, false, s.post(func() {
		s.replaying, s.resumeLoading = false, false
		s.row.ResumeMode = routing.AgentResumeTranscript
		if s.pendingContext == "" {
			s.row.ResumeMode = routing.AgentResumeNone
		}
	})
}

// loadFailed ends a state resume whose agent could not load the handed-over thread:
// resume_mode load_failed (no resume source, so the next resume starts from the chat
// text) and agent_error. Session goroutine only.
func (s *session) loadFailed() {
	if s.ending {
		return
	}
	s.row.ResumeMode = routing.AgentResumeLoadFailed
	s.end(routing.AgentEndAgentError, detailLoadFailed)
}

// handshake runs initialize and authenticate (method gateway with the run token). On
// failure it names the step that failed.
func (s *session) handshake(ctx context.Context, conn *acp.Conn, tok string) (acp.InitializeResponse, string, error) {
	var init acp.InitializeResponse
	req := acp.InitializeRequest{
		ProtocolVersion:    acp.ProtocolVersion,
		ClientCapabilities: acp.ClientCapabilities{Auth: &acp.AuthCaps{Meta: json.RawMessage(`{"gateway":true}`)}},
		ClientInfo:         &acp.Implementation{Name: clientName},
	}
	if err := conn.Call(ctx, acp.MethodInitialize, req, &init); err != nil {
		return init, acp.MethodInitialize, err
	}
	meta, err := json.Marshal(map[string]any{"gateway": map[string]any{
		"baseUrl":      s.h.publicURL() + "/v1",
		"headers":      map[string]string{"Authorization": "Bearer " + tok},
		"providerName": providerName,
	}})
	if err != nil {
		return init, acp.MethodAuthenticate, err
	}
	if err := conn.Call(ctx, acp.MethodAuthenticate, acp.AuthenticateRequest{MethodID: authMethod, Meta: meta}, nil); err != nil {
		return init, acp.MethodAuthenticate, err
	}
	s.h.rememberPromptCapabilities(s.templateID, init.AgentCapabilities.PromptCapabilities)
	return init, "", nil
}

func (h *Hub) publicURL() string { return strings.TrimRight(h.d.PublicURL, "/") }

// mcpServers is the gateway MCP server entry, when the agent speaks MCP over HTTP and the
// parent token has MCP access; otherwise empty.
func (s *session) mcpServers(ctx context.Context, row routing.AgentSession, init acp.InitializeResponse, tok string) []acp.McpServerHTTP {
	if !init.AgentCapabilities.MCPCapabilities.HTTP || s.h.d.MCPForSession == nil || !s.h.d.MCPForSession(ctx, row) {
		return []acp.McpServerHTTP{}
	}
	return []acp.McpServerHTTP{{
		Type: "http", Name: mcpServerName, URL: s.h.publicURL() + "/mcp",
		Headers: []acp.NameValue{{Name: "Authorization", Value: "Bearer " + tok}},
	}}
}

// setupFailed ends the start (or recovery) after a failed call to the agent. A refusal, an
// undecodable result or a timeout ends it at once as an agent error. Anything else is most
// likely the connection breaking: that is left to onConnDone, which runs after every line
// read was handled (so a startup failure the agent wrote first wins); should the connection
// stay up after all, the session ends once connEndGrace has passed.
func (s *session) setupFailed(conn *acp.Conn, err error, step string) {
	var re *acp.RPCError
	var detail string
	switch {
	case errors.As(err, &re):
		detail = fmt.Sprintf("%s refused (%d)", step, re.Code)
	case errors.Is(err, acp.ErrInvalidResult):
		detail = step + " returned an invalid result"
	case errors.Is(err, context.DeadlineExceeded):
		detail = step + " timed out"
	default:
		grace := s.h.d.After(connEndGrace)
		go func() {
			select {
			case <-conn.Done():
			case <-s.ctx.Done():
			case <-grace:
				s.post(func() { s.end(s.failReason(routing.AgentEndAgentError), step+" failed") })
			}
		}()
		return
	}
	s.post(func() { s.end(s.failReason(routing.AgentEndAgentError), detail) })
}

// failReason is reason, or gateway_restart_unrecoverable while recovering after a gateway
// restart. Session goroutine only.
func (s *session) failReason(reason string) string {
	if s.recovering && !s.liveRecovery {
		return routing.AgentEndGatewayRestartUnrecoverable
	}
	return reason
}

func (s *session) postEnd(reason, detail string) {
	s.post(func() { s.end(reason, detail) })
}

// becomeReady records the agent's session id and makes the session ready. A live
// session's recovery leaves the idle clock as it was: the outage was no activity.
func (s *session) becomeReady(acpID string, cfg json.RawMessage) {
	if s.ending {
		return
	}
	now := s.h.d.Now()
	if !s.liveRecovery {
		s.lastActivity = now
		s.row.LastActivityAt = now
	}
	s.ready, s.recovering, s.replaying, s.resumeLoading = true, false, false, false
	s.liveRecovery, s.relayGone, s.recoverUntil = false, false, time.Time{}
	if len(cfg) > 0 {
		s.configOptions = cfg
	}
	s.row.ACPSessionID = acpID
	if s.row.StartedAt == nil {
		s.row.StartedAt = &now
	}
	s.row.State = routing.AgentStateReady
	s.save()
	s.notifyState()
	s.finishStart(nil)
}

// startModel is the model to set on a fresh session: the one the start named
// (explicit or the stored one), else the template's default_model. A model the
// agent does not offer is skipped, not a failed start: the Codex image lists
// only what the gateway serves, so a bundled name can be missing, and codex-acp
// answers invalidParams for a name outside its availableModels (which would
// otherwise wedge a chat that reuses its stored model on every start). A skipped
// start model does not fall back to default_model: when the user picked
// something the agent cannot serve, the agent's own default is the honest
// outcome. A listed model the agent then refuses still fails the start. An
// agent with no model option at all is left to the caller, which ignores it.
func (s *session) startModel(cfg json.RawMessage) string {
	if s.startModelName != "" {
		if hasConfigOption(cfg, configOptModel) && !configOptionHasValue(cfg, configOptModel, s.startModelName) {
			s.h.log.Warn("agents: start model not offered by the agent; skipped",
				"template_id", s.templateID, "session_id", s.id, "model", s.startModelName)
			return ""
		}
		return s.startModelName
	}
	def := s.tpl.DefaultModel
	if def == "" || !hasConfigOption(cfg, configOptModel) {
		return ""
	}
	if !configOptionHasValue(cfg, configOptModel, def) {
		s.h.log.Info("agents: default_model not offered by the agent; skipped",
			"template_id", s.templateID, "session_id", s.id, "default_model", def)
		return ""
	}
	return def
}

// configOptionHasValue reports whether the select option id of the ACP config
// options offers value, in a flat list (options[].value) or in groups
// (options[].options[].value).
func configOptionHasValue(cfg json.RawMessage, id, value string) bool {
	type choice struct {
		Value   string   `json:"value"`
		Options []choice `json:"options"`
	}
	var opts []struct {
		ID      string   `json:"id"`
		Options []choice `json:"options"`
	}
	if json.Unmarshal(cfg, &opts) != nil {
		return false
	}
	var has func(cs []choice) bool
	has = func(cs []choice) bool {
		for _, c := range cs {
			if c.Value == value || has(c.Options) {
				return true
			}
		}
		return false
	}
	for _, o := range opts {
		if o.ID == id && has(o.Options) {
			return true
		}
	}
	return false
}

func hasConfigOption(cfg json.RawMessage, id string) bool {
	var opts []struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(cfg, &opts) != nil {
		return false
	}
	for _, o := range opts {
		if o.ID == id {
			return true
		}
	}
	return false
}

// ---- agent traffic ----

func (s *session) onStartup(params json.RawMessage) {
	var p struct {
		OK     *bool  `json:"ok"`
		Reason string `json:"reason"`
	}
	if json.Unmarshal(params, &p) != nil || p.OK == nil || *p.OK || s.ending {
		return
	}
	s.end(routing.AgentEndCloneFailed, truncate(p.Reason, maxDetailBytes))
}

func (s *session) onUpdate(params json.RawMessage) {
	var n acp.SessionNotification
	if json.Unmarshal(params, &n) != nil || len(n.Update) == 0 || s.ending {
		return
	}
	upd := stripMeta(n.Update)
	if acp.UpdateKind(upd) == "config_option_update" {
		var c struct {
			ConfigOptions json.RawMessage `json:"configOptions"`
		}
		if json.Unmarshal(upd, &c) == nil && len(c.ConfigOptions) > 0 {
			s.configOptions = c.ConfigOptions
		}
	}
	if s.replaying {
		return
	}
	s.lastActivity = s.h.d.Now()
	if s.turn != nil {
		s.turn.Updates = append(s.turn.Updates, upd)
		s.cpDirty = true
		s.armCheckpoint()
	}
	s.fanout(Event{Kind: EventAgentUpdate, Raw: upd}, "")
}

func (s *session) onPermission(params json.RawMessage, reply func(any, *acp.RPCError)) {
	var req acp.RequestPermissionRequest
	if err := json.Unmarshal(params, &req); err != nil {
		go reply(nil, &acp.RPCError{Code: -32602, Message: "invalid params"})
		return
	}
	if s.ending {
		go reply(cancelledOutcome(), nil)
		return
	}
	if s.tpl.Approval == routing.AgentApprovalAutoReject {
		out := rejectOnce(req.Options)
		go reply(out, nil)
		return
	}
	s.raisePermission(stripMeta(params), req.Options, reply)
}

// raisePermission opens a permission request (an agent's or a gateway's): it is pending,
// the session awaits it, every frontend gets the card, and a task with no frontend arms its
// wait.
func (s *session) raisePermission(raw json.RawMessage, options []acp.PermissionOption, reply func(any, *acp.RPCError)) *pendingReq {
	p := s.addPending(PendingPermission, raw, reply)
	p.options = options
	s.setState(routing.AgentStateAwaitingPermission)
	s.fanout(Event{Kind: EventPermission, RequestID: p.id, Raw: p.raw}, "")
	s.pendingChanged()
	if s.isTask() && len(s.sinks) == 0 {
		s.armTaskWait()
	}
	return p
}

// pendingChanged schedules a checkpoint so the chat's pending_approval list follows the
// open permission requests.
func (s *session) pendingChanged() {
	if s.turn != nil {
		s.cpDirty = true
		s.armCheckpoint()
	}
}

func (s *session) pendingPermissionIDs() []string {
	var out []string
	for _, id := range s.order {
		if p := s.pending[id]; p != nil && p.kind == PendingPermission {
			out = append(out, id)
		}
	}
	return out
}

func (s *session) isTask() bool { return s.row.Origin == routing.AgentOriginTask }

// armTaskWait starts the task permission wait: when it runs out with no frontend attached
// and a permission request still open, the requests are rejected (reject_once) and the task
// ends with its turn, at the latest connEndGrace later.
func (s *session) armTaskWait() {
	s.taskWaitGen++
	gen := s.taskWaitGen
	tick := s.h.d.After(secondsOr(s.tpl.TaskPermissionWaitSeconds, defaultTaskPermWaitSecs))
	go func() {
		select {
		case <-tick:
			s.post(func() { s.onTaskWait(gen) })
		case <-s.ctx.Done():
		}
	}()
}

func (s *session) onTaskWait(gen int) {
	if s.ending || gen != s.taskWaitGen || len(s.sinks) > 0 || !s.hasPending(PendingPermission) {
		return
	}
	for _, id := range append([]string(nil), s.order...) {
		p := s.pending[id]
		if p == nil || p.kind != PendingPermission {
			continue
		}
		s.resolve(p, rejectOnce(p.options))
	}
	// The agent gets the rejection and normally ends its turn, which ends the task. One
	// that keeps going is ended once connEndGrace has passed.
	grace, turnGen := s.h.d.After(connEndGrace), s.turnGen
	go func() {
		select {
		case <-grace:
			s.post(func() {
				if !s.ending && s.turnGen == turnGen && s.turn != nil {
					s.end(routing.AgentEndTaskDone, "a permission request was not answered in time")
				}
			})
		case <-s.ctx.Done():
		}
	}()
}

// rejectOnce selects the reject_once option, or cancels when none is offered.
func rejectOnce(options []acp.PermissionOption) acp.RequestPermissionResponse {
	for _, o := range options {
		if o.Kind == acp.OptionRejectOnce {
			return acp.RequestPermissionResponse{Outcome: acp.PermissionOutcome{Outcome: acp.OutcomeSelected, OptionID: o.OptionID}}
		}
	}
	return cancelledOutcome()
}

func (s *session) onElicitation(params json.RawMessage, reply func(any, *acp.RPCError)) {
	if s.ending {
		go reply(map[string]string{"action": "cancel"}, nil)
		return
	}
	p := s.addPending(PendingElicitation, stripMeta(params), reply)
	s.fanout(Event{Kind: EventElicitation, RequestID: p.id, Raw: p.raw}, "")
}

func (s *session) addPending(kind string, raw json.RawMessage, reply func(any, *acp.RPCError)) *pendingReq {
	s.nextReq++
	p := &pendingReq{id: fmt.Sprintf("req_%d", s.nextReq), kind: kind, raw: raw, reply: reply}
	s.pending[p.id] = p
	s.order = append(s.order, p.id)
	return p
}

func cancelledOutcome() acp.RequestPermissionResponse {
	return acp.RequestPermissionResponse{Outcome: acp.PermissionOutcome{Outcome: acp.OutcomeCancelled}}
}

func (s *session) answerPermission(requestID, optionID string, _ FrontendID) error {
	if s.ending {
		return ErrSessionEnded
	}
	p, err := s.pendingOf(requestID, PendingPermission)
	if err != nil {
		return err
	}
	found := false
	for _, o := range p.options {
		if o.OptionID == optionID {
			found = true
			break
		}
	}
	if !found {
		return ErrInvalidOption
	}
	s.resolve(p, acp.RequestPermissionResponse{Outcome: acp.PermissionOutcome{Outcome: acp.OutcomeSelected, OptionID: optionID}})
	return nil
}

func (s *session) answerElicitation(requestID string, result json.RawMessage, _ FrontendID) error {
	if s.ending {
		return ErrSessionEnded
	}
	p, err := s.pendingOf(requestID, PendingElicitation)
	if err != nil {
		return err
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(result, &obj) != nil || obj == nil {
		return ErrInvalidAnswer
	}
	s.resolve(p, append(json.RawMessage(nil), result...))
	return nil
}

func (s *session) pendingOf(requestID, kind string) (*pendingReq, error) {
	p, ok := s.pending[requestID]
	switch {
	case !ok && s.resolved[requestID]:
		return nil, ErrPermissionResolved
	case !ok || p.kind != kind:
		return nil, ErrPermissionNotFound
	}
	return p, nil
}

// resolve answers a pending request, tells every frontend, and leaves awaiting_permission
// when nothing is pending any more.
func (s *session) resolve(p *pendingReq, answer any) {
	delete(s.pending, p.id)
	s.resolved[p.id] = true
	for i, id := range s.order {
		if id == p.id {
			s.order = append(s.order[:i], s.order[i+1:]...)
			break
		}
	}
	go p.reply(answer, nil)
	var raw json.RawMessage
	if r, ok := answer.(acp.RequestPermissionResponse); ok {
		raw, _ = json.Marshal(r)
	}
	s.fanout(Event{Kind: EventPermissionResolved, RequestID: p.id, Raw: raw}, "")
	s.pendingChanged()
	if !s.ending && s.row.State == routing.AgentStateAwaitingPermission && !s.hasPending(PendingPermission) {
		if s.turn != nil {
			s.setState(routing.AgentStatePrompting)
		} else {
			s.setState(routing.AgentStateReady)
		}
	}
}

func (s *session) hasPending(kind string) bool {
	for _, p := range s.pending {
		if p.kind == kind {
			return true
		}
	}
	return false
}

// cancelPending answers every pending request cancelled.
func (s *session) cancelPending() {
	for _, id := range append([]string(nil), s.order...) {
		p := s.pending[id]
		if p == nil {
			continue
		}
		if p.kind == PendingPermission {
			s.resolve(p, cancelledOutcome())
		} else {
			s.resolve(p, json.RawMessage(`{"action":"cancel"}`))
		}
	}
}

// ---- turns ----

func (s *session) prompt(ctx context.Context, from FrontendID, blocks []acp.ContentBlock) (int, error) {
	switch {
	case s.ending:
		return 0, ErrSessionEnded
	case !s.ready, s.relayGone:
		return 0, ErrNotReady
	case s.row.State != routing.AgentStateReady:
		return 0, ErrBusy
	}
	if err := ctx.Err(); err != nil {
		return 0, err // the caller is gone: start nothing
	}
	locked, err := s.parentLocked(ctx)
	if err != nil {
		return 0, fmt.Errorf("%w: %w", ErrParentUnknown, err)
	}
	if locked {
		s.end(routing.AgentEndParentLocked, "")
		return 0, ErrSessionEnded
	}
	if blocks == nil {
		blocks = []acp.ContentBlock{}
	}
	if !s.chat(ctx, "append", ChatMessage{Role: RoleUser, From: from, Prompt: blocks}) {
		return 0, ErrSessionEnded
	}
	for _, b := range blocks {
		raw, err := json.Marshal(map[string]any{"sessionUpdate": "user_message_chunk", "content": b})
		if err == nil {
			s.fanout(Event{Kind: EventAgentUpdate, Raw: raw, From: from, Echo: true}, from)
		}
	}
	s.turn = &ChatMessage{Role: RoleAssistant}
	s.turnGen++
	gen := s.turnGen
	s.turnFrom = from
	now := s.h.d.Now()
	s.lastActivity, s.row.LastActivityAt = now, now
	s.setState(routing.AgentStatePrompting)

	// A transcript resume's chat text goes to the agent only, before the user's blocks,
	// until the agent took a turn carrying it (turnEnded).
	sent := blocks
	if s.pendingContext != "" {
		sent = append([]acp.ContentBlock{{Type: "text", Text: s.pendingContext}}, blocks...)
	}
	conn, req := s.conn, acp.PromptRequest{SessionID: s.row.ACPSessionID, Prompt: sent}
	go func() {
		var raw json.RawMessage
		err := conn.Call(s.ctx, acp.MethodSessionPrompt, req, &raw)
		s.post(func() { s.onPromptDone(gen, raw, err) })
	}()
	return gen, nil
}

func (s *session) onPromptDone(gen int, raw json.RawMessage, err error) {
	if s.ending || gen != s.turnGen || s.turn == nil {
		return
	}
	var re *acp.RPCError
	if err != nil && !errors.As(err, &re) {
		return // the connection broke: onConnDone ends the session
	}
	final := *s.turn
	s.turn, s.cpArmed, s.cpDirty = nil, false, false
	s.cancelPending()
	s.turnEnded(final, re != nil)
	if re != nil {
		final.Error = fmt.Sprintf("the agent refused the turn (%d)", re.Code)
		raw, _ = json.Marshal(map[string]any{"error": map[string]any{"code": re.Code, "message": "the agent refused the turn"}})
	} else {
		var pr acp.PromptResponse
		_ = json.Unmarshal(raw, &pr)
		final.StopReason = pr.StopReason
		raw = stripMeta(raw)
	}
	if !s.chat(s.ctx, "commit", final) {
		return
	}
	s.fanout(Event{Kind: EventTurnEnd, Raw: raw, Turn: gen, From: s.turnFrom}, "")
	now := s.h.d.Now()
	s.lastActivity, s.row.LastActivityAt = now, now
	if s.isTask() {
		s.end(routing.AgentEndTaskDone, "")
		return
	}
	s.setState(routing.AgentStateReady)
}

// turnEnded forgets a transcript resume's chat text once the agent took a turn that
// carried it into its thread: a turn that succeeded (a cancelled one included), or one
// that ended with an error or was interrupted after the agent sent an update for it. Only
// a turn that failed before any update (a refusal before the agent took the prompt)
// keeps it for the next prompt, so the thread never holds it twice. Session goroutine
// only.
func (s *session) turnEnded(turn ChatMessage, failed bool) {
	if !failed || len(turn.Updates) > 0 {
		s.pendingContext = ""
	}
}

func (s *session) cancelTurn() error {
	if s.ending {
		return ErrSessionEnded
	}
	if s.turn == nil {
		return nil
	}
	s.cancelPending()
	conn, acpID := s.conn, s.row.ACPSessionID
	go func() {
		_ = conn.Notify(s.ctx, acp.MethodSessionCancel, acp.CancelNotification{SessionID: acpID})
	}()
	return nil
}

// armCheckpoint schedules a checkpoint of the live turn checkpointInterval from now.
func (s *session) armCheckpoint() {
	if s.cpArmed || s.h.d.Chat == nil {
		return
	}
	s.cpArmed = true
	gen, tick := s.turnGen, s.h.d.After(checkpointInterval)
	go func() {
		select {
		case <-tick:
			s.post(func() { s.checkpoint(gen) })
		case <-s.ctx.Done():
		}
	}()
}

func (s *session) checkpoint(gen int) {
	if s.ending || gen != s.turnGen || s.turn == nil {
		return
	}
	s.cpArmed = false
	if !s.cpDirty {
		return
	}
	s.cpDirty = false
	live := copyMessage(*s.turn)
	live.Pending = s.pendingPermissionIDs()
	s.chat(s.ctx, "checkpoint", live)
}

// chat writes to the chat sink, detached from ctx's cancellation and bounded by
// chatTimeout; false when the document is full and the session ended.
func (s *session) chat(ctx context.Context, op string, m ChatMessage) bool {
	c := s.h.d.Chat
	if c == nil {
		return true
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), chatTimeout)
	defer cancel()
	var err error
	switch op {
	case "append":
		err = c.AppendTurn(ctx, s.row.ChatID, m)
	case "checkpoint":
		err = c.Checkpoint(ctx, s.row.ChatID, m)
	default:
		err = c.Commit(ctx, s.row.ChatID, m)
	}
	if errors.Is(err, ErrDocumentFull) {
		s.end(routing.AgentEndDocumentFull, "")
		return false
	}
	if err != nil {
		s.h.log.Error("acphub: chat write", "session", s.id, "op", op, "err", err)
	}
	return true
}

func copyMessage(m ChatMessage) ChatMessage {
	m.Prompt = append([]acp.ContentBlock(nil), m.Prompt...)
	m.Updates = append([]json.RawMessage(nil), m.Updates...)
	m.Pending = append([]string(nil), m.Pending...)
	return m
}

// ---- state, timers, end ----

// setState moves the session to st, saves the row and tells the frontends.
func (s *session) setState(st string) {
	if s.row.State == st {
		return
	}
	s.row.State = st
	s.save()
	s.notifyState()
}

func (s *session) notifyState() {
	ev := Event{Kind: EventState, State: s.row.State, EndReason: s.row.EndReason}
	if s.endDetail != "" {
		ev.Raw, _ = json.Marshal(map[string]string{"detail": s.endDetail})
	}
	s.fanout(ev, "")
	if s.h.stateHook != nil {
		s.h.stateHook(s.id, s.row.State)
	}
}

func (s *session) save() {
	ctx, cancel := context.WithTimeout(context.Background(), teardownTimeout)
	defer cancel()
	err := s.h.d.Store.UpdateAgentSession(ctx, s.row)
	switch {
	case errors.Is(err, storeerr.ErrNotFound):
		// The row cascaded away with its template, chat, user or parent token: a
		// session ended by that delete has nothing left to record.
		s.h.log.Debug("acphub: session row gone", "session", s.id)
	case err != nil:
		s.h.log.Error("acphub: save session", "session", s.id, "err", err)
	}
}

// check ends the session when its max duration, idle timeout or parent token says so. A
// running turn is never idle, even without frontends or updates (one long tool call of a
// task): max_session_seconds caps a runaway turn, and the idle clock restarts at its end.
func (s *session) check(ctx context.Context, now time.Time) {
	if s.ending {
		return
	}
	maxDur := secondsOr(s.tpl.MaxSessionSeconds, defaultMaxSessionSeconds)
	idle := secondsOr(s.tpl.IdleTimeoutSeconds, defaultIdleTimeoutSecs)
	switch {
	case now.Sub(s.row.CreatedAt) >= maxDur:
		s.end(routing.AgentEndMaxDuration, "")
	case s.turn == nil && len(s.sinks) == 0 && now.Sub(s.lastActivity) >= idle:
		s.end(routing.AgentEndIdle, "")
	default:
		if locked, err := s.parentLocked(ctx); err == nil && locked {
			s.end(routing.AgentEndParentLocked, "")
		}
	}
}

// parentLocked asks whether the parent token is still usable, with a context detached from
// the caller's (a cancelled request or a stopping Run must not read as a locked parent) and
// bounded by parentCheckTimeout. Only a definite answer counts: on an error the caller skips
// the decision.
func (s *session) parentLocked(ctx context.Context) (bool, error) {
	pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), parentCheckTimeout)
	defer cancel()
	ok, err := s.h.d.Tokens.ParentUsable(pctx, s.row)
	if err != nil {
		s.h.log.Warn("acphub: parent token check failed", "session", s.id, "err", err)
		return false, err
	}
	return !ok, nil
}

func secondsOr(v, def int) time.Duration {
	if v <= 0 {
		v = def
	}
	return time.Duration(v) * time.Second
}

// end ends the session: pending requests are answered cancelled, the live turn committed,
// the relay closed, the instance stopped, the run token revoked and the row set ended (or
// failed for a start that never became ready). Then every frontend gets the terminal state
// and the session goroutine exits.
func (s *session) end(reason, detail string) {
	if s.ending {
		return
	}
	s.ending = true
	s.cancelPending()
	s.commitLiveTurn()
	s.cancel()
	if s.conn != nil {
		_ = s.conn.Close()
	}
	removed := s.stopInstanceAndRevoke()
	// The state is clean (resumable by hand-over) when the router saved and removed the
	// instance, or when a state resume never opened a relay: the state it was handed
	// stayed untouched.
	s.row.StateClean = removed || (s.row.ResumeMode == routing.AgentResumeState && !s.dialed)
	now := s.h.d.Now()
	s.row.State = routing.AgentStateEnded
	if s.row.StartedAt == nil {
		s.row.State = routing.AgentStateFailed
	}
	s.row.EndReason, s.row.EndedAt, s.endDetail = reason, &now, detail
	s.save()
	s.h.remove(s)
	s.notifyState()
	for id, sk := range s.sinks {
		delete(s.sinks, id)
		sk.finish()
	}
	s.finishStart(&StartError{EndReason: reason, Detail: detail})
	s.finished = true
	s.h.log.Info("acphub: session ended", "session", s.id, "reason", reason)
}

// commitLiveTurn commits the turn still in progress (stop reason cancelled unless it has
// one) when the session ends, and forgets it. It runs on the session goroutine, from end.
func (s *session) commitLiveTurn() {
	if s.turn == nil {
		return
	}
	final := *s.turn
	s.turn = nil
	if final.StopReason == "" {
		final.StopReason = acp.StopCancelled
	}
	c := s.h.d.Chat
	if c == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), chatTimeout)
	defer cancel()
	if err := c.Commit(ctx, s.row.ChatID, final); err != nil {
		s.h.log.Error("acphub: commit the last turn", "session", s.id, "err", err)
	}
}

// stopInstanceAndRevoke stops the agent instance (when one was started, within
// instanceStopTimeout) and revokes the run token. The session's area keys are revoked only
// after a confirmed stop -- the router answered once the instance's working copies made
// their final push -- each step with its own context. An unconfirmed stop keeps the keys
// for the area-key sweep (sweepAreaKeys). It reports whether the router stopped and removed
// the instance (StopRemoved), i.e. saved the agent's state. It runs on the session
// goroutine, from end.
func (s *session) stopInstanceAndRevoke() (removed bool) {
	d := s.h.d
	hold := areaHold{containerID: s.containerID, instanceKey: s.row.InstanceKey, since: d.Now(), stopped: true}
	if s.row.InstanceKey != "" && s.containerID != "" {
		ctx, cancel := context.WithTimeout(context.Background(), instanceStopTimeout)
		res, err := d.Relay.StopInstance(ctx, s.containerID, s.row.InstanceKey)
		cancel()
		if err != nil {
			hold.stopped = false
			s.h.log.Warn("acphub: stop instance", "session", s.id, "err", err)
		} else {
			removed = res == StopRemoved
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), teardownTimeout)
	defer cancel()
	if err := d.Tokens.Revoke(ctx, s.id); err != nil {
		s.h.log.Error("acphub: revoke run token", "session", s.id, "err", err)
	}
	if d.RevokeAreas == nil {
		return removed
	}
	if !hold.stopped {
		s.h.log.Warn("acphub: area keys kept until the instance stop is confirmed", "session", s.id)
		s.h.setAreaHold(s.id, hold)
		return removed
	}
	rctx, rcancel := context.WithTimeout(context.Background(), teardownTimeout)
	defer rcancel()
	if err := d.RevokeAreas(rctx, s.id); err != nil {
		s.h.log.Error("acphub: revoke area keys", "session", s.id, "err", err)
		s.h.setAreaHold(s.id, hold)
	}
	return removed
}

// snapshot is the session's state for an attaching frontend.
func (s *session) snapshot() Snapshot {
	snap := Snapshot{SessionID: s.id, State: s.row.State, EndReason: s.row.EndReason, ConfigOptions: s.configOptions}
	if !s.ready && !s.ending {
		snap.State = routing.AgentStateStarting
	}
	for _, id := range s.order {
		if p := s.pending[id]; p != nil {
			snap.Pending = append(snap.Pending, PendingRequest{RequestID: p.id, Kind: p.kind, Raw: p.raw})
		}
	}
	if s.turn != nil {
		live := copyMessage(*s.turn)
		snap.Live = &live
	}
	return snap
}

// stripMeta removes a top-level _meta member (the hub forwards updates without it).
func stripMeta(raw json.RawMessage) json.RawMessage {
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		return raw
	}
	if _, ok := m["_meta"]; !ok {
		return raw
	}
	delete(m, "_meta")
	out, err := json.Marshal(m)
	if err != nil {
		return raw
	}
	return out
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	// Cut at a rune boundary.
	for n > 0 && n < len(s) && s[n]&0xC0 == 0x80 {
		n--
	}
	return s[:n]
}

// maxLastLineRunes caps the crash detail taken from an instance's stderr.
const maxLastLineRunes = 300

// lastLine is the last non-empty line of tail, trimmed and cut to maxLastLineRunes
// characters (on a rune boundary).
func lastLine(tail string) string {
	lines := strings.Split(tail, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			continue
		}
		if utf8.RuneCountInString(line) > maxLastLineRunes {
			line = string([]rune(line)[:maxLastLineRunes])
		}
		return line
	}
	return ""
}
