// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"op-ai-gateway/internal/portal"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/coder/websocket"
)

// Two agent processes reporting with one server's token (#603: a diagnostic
// `op-ai-server-agent version` started a complete second agent) each replace
// the server's feature set, clock offset and reports with every sample, so
// everything gated on them flickers. The gateway cannot tell them apart by
// connection (a reconnect overlap legitimately holds two streams, and the POST
// transport holds none), but it can by the process identity each sample
// carries: the agent's boot id (agent_boot_id, agent 0.43.1 and later), or,
// for an older agent that sends none, its version.
//
// One process's identity only changes at a restart, and then never goes back.
// Two interleaved processes make the identity RETURN to one that another had
// just replaced, with nearly every sample. So an episode starts once
// agentConcurrencyReturns returns fall within agentConcurrencyWindow, and ends
// once a whole window passes without a return. The threshold leaves room for
// a restart whose old process still had a sample in flight (one late sample
// makes two returns: the old id, then the new one again). Two processes of
// one older version without a boot id look like one and stay undetected.
const (
	agentConcurrencyWindow  = 3 * time.Minute
	agentConcurrencyReturns = 4
)

// agentIdentity is one process identity, when a sample first carried it in
// an unbroken run within the window, and when a sample last did.
type agentIdentity struct {
	process   portal.AgentProcess
	firstSeen time.Time
	lastSeen  time.Time
	// gap is the time between this identity's last two samples (0 after
	// one), its own cadence for fresh.
	gap time.Duration
}

// agentFreshFloor is the least time after its last sample an identity still
// counts as reporting (fresh): at least three of its own gaps, never less
// than this, so one slow sample does not hand the episode to another process.
const agentFreshFloor = 3 * time.Second

// fresh reports whether the identity still reports at now: its last sample
// is no older than three of its own gaps (at least agentFreshFloor).
func (id agentIdentity) fresh(now time.Time) bool {
	return now.Sub(id.lastSeen) <= max(agentFreshFloor, 3*id.gap)
}

// agentIdentityTrack is one server's detection state.
type agentIdentityTrack struct {
	last    string                   // key of the latest sample
	seen    map[string]agentIdentity // keys seen within the window
	returns []time.Time              // returns within the window, oldest first
	since   time.Time                // episode start; zero = no episode
}

// AgentConcurrencyEvent is what one observed sample changed: Started is the
// new episode when this sample began one, Ended is true when this sample is
// the first after an episode lapsed. The caller logs both. NotKept is true
// while an episode lasts and this sample's process is not the kept one (see
// keptIndex); in refuse mode the caller refuses the sample then.
type AgentConcurrencyEvent struct {
	Started *portal.ConcurrentAgents
	Ended   bool
	NotKept bool
}

// agentIdentityKey is the identity a sample carries: its boot id when that is
// 1..64 lowercase hex characters, else its version. A malformed boot id is
// ignored rather than trusted, so a sample cannot grow the registry with
// arbitrary strings; the returned process carries the boot id only when used.
func agentIdentityKey(bootID, version string) (string, portal.AgentProcess) {
	version = clampHardwareString(version)
	if validAgentBootID(bootID) {
		return "boot:" + bootID, portal.AgentProcess{AgentVersion: version, BootID: bootID}
	}
	return "version:" + version, portal.AgentProcess{AgentVersion: version}
}

func validAgentBootID(id string) bool {
	if id == "" || len(id) > 64 {
		return false
	}
	for _, c := range id {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// ObserveAgentIdentity records the process identity of one telemetry sample
// for serverID and reports whether it started or ended an episode of
// concurrently reporting agent processes. nil-safe; an empty id is ignored.
func (r *AgentPresenceRegistry) ObserveAgentIdentity(serverID, bootID, version string) AgentConcurrencyEvent {
	if r == nil || serverID == "" {
		return AgentConcurrencyEvent{}
	}
	key, process := agentIdentityKey(bootID, version)
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	if r.identities == nil {
		r.identities = make(map[string]*agentIdentityTrack)
	}
	tr := r.identities[serverID]
	if tr == nil {
		tr = &agentIdentityTrack{seen: make(map[string]agentIdentity)}
		r.identities[serverID] = tr
	}
	tr.prune(now)
	var ev AgentConcurrencyEvent
	if !tr.since.IsZero() && len(tr.returns) == 0 {
		// The previous episode lapsed: a whole window without a return.
		tr.since = time.Time{}
		ev.Ended = true
	}
	if tr.last != "" && key != tr.last {
		if _, back := tr.seen[key]; back {
			tr.returns = append(tr.returns, now)
		}
	}
	tr.last = key
	id, ok := tr.seen[key]
	if !ok {
		id = agentIdentity{process: process, firstSeen: now}
	} else {
		id.gap = now.Sub(id.lastSeen)
	}
	id.process, id.lastSeen = process, now
	tr.seen[key] = id
	if tr.since.IsZero() && len(tr.returns) >= agentConcurrencyReturns {
		tr.since = now
		c := tr.snapshotAt(now)
		ev.Started = &c
	}
	if !tr.since.IsZero() {
		ev.NotKept = tr.keptKey(now) != key
	}
	return ev
}

// RefusesBootID reports whether bootID belongs to a process that takes part
// in serverID's current episode and is not the kept one: the check every
// agent request carrying X-OP-Agent-Boot-Id goes through in refuse mode. A
// boot id the registry has not seen in the episode is never refused, so a
// process is refused by its telemetry first. nil-safe.
func (r *AgentPresenceRegistry) RefusesBootID(serverID, bootID string) bool {
	if r == nil || !validAgentBootID(bootID) {
		return false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	tr := r.identities[serverID]
	now := r.now()
	if !tr.active(now) {
		return false
	}
	key := "boot:" + bootID
	kept := tr.keptKey(now)
	for _, p := range tr.participants(now) {
		if p.key == key {
			return p.key != kept
		}
	}
	return false
}

// ConcurrentAgents reports serverID's current episode (see
// portal.AgentConcurrencyReader). An episode whose last return is older than
// the window reads as over at once, before the next sample logs its end.
func (r *AgentPresenceRegistry) ConcurrentAgents(serverID string) (portal.ConcurrentAgents, bool) {
	if r == nil {
		return portal.ConcurrentAgents{}, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	tr := r.identities[serverID]
	now := r.now()
	if !tr.active(now) {
		return portal.ConcurrentAgents{}, false
	}
	return tr.snapshotAt(now), true
}

// active reports whether tr has an episode whose last return is within the
// window before now. nil-safe.
func (tr *agentIdentityTrack) active(now time.Time) bool {
	return tr != nil && !tr.since.IsZero() && len(tr.returns) > 0 &&
		now.Sub(tr.returns[len(tr.returns)-1]) <= agentConcurrencyWindow
}

// prune drops the identities and returns older than the window.
func (tr *agentIdentityTrack) prune(now time.Time) {
	for k, id := range tr.seen {
		if now.Sub(id.lastSeen) > agentConcurrencyWindow {
			delete(tr.seen, k)
		}
	}
	i := 0
	for i < len(tr.returns) && now.Sub(tr.returns[i]) > agentConcurrencyWindow {
		i++
	}
	tr.returns = tr.returns[i:]
}

// keyedIdentity is a participant of an episode with its identity key.
type keyedIdentity struct {
	key string
	agentIdentity
}

// participants are the processes taking part in the alternation: the
// identities seen since the oldest of the last agentConcurrencyReturns
// returns (so a process that merely restarted earlier in the window is not
// one) and within the window before now, sorted by version and boot id.
func (tr *agentIdentityTrack) participants(now time.Time) []keyedIdentity {
	var cutoff time.Time
	if n := len(tr.returns); n > 0 {
		cutoff = tr.returns[max(0, n-agentConcurrencyReturns)]
	}
	out := make([]keyedIdentity, 0, len(tr.seen))
	for k, id := range tr.seen {
		if id.lastSeen.Before(cutoff) || now.Sub(id.lastSeen) > agentConcurrencyWindow {
			continue
		}
		out = append(out, keyedIdentity{key: k, agentIdentity: id})
	}
	slices.SortFunc(out, func(a, b keyedIdentity) int {
		return cmp.Or(cmp.Compare(a.process.AgentVersion, b.process.AgentVersion), cmp.Compare(a.process.BootID, b.process.BootID))
	})
	return out
}

// keptKey is the participant the gateway keeps in refuse mode: of those
// still reporting (fresh; all of them when none is), the highest agent
// version (a stray is most often an old binary left running after an update,
// as in #603), and of equal versions the one reporting longest (the service,
// not a process started later by hand); "" without participants. Only fresh
// participants compete, so a kept process that stopped (the service being
// restarted, or the stray exiting) does not get its successor refused for
// the rest of the episode.
func (tr *agentIdentityTrack) keptKey(now time.Time) string {
	var best *keyedIdentity
	all := tr.participants(now)
	ps := make([]keyedIdentity, 0, len(all))
	for _, p := range all {
		if p.fresh(now) {
			ps = append(ps, p)
		}
	}
	if len(ps) == 0 {
		ps = all
	}
	for i := range ps {
		p := &ps[i]
		if best == nil {
			best = p
			continue
		}
		c := compareAgentVersions(p.process.AgentVersion, best.process.AgentVersion)
		if c > 0 || (c == 0 && (p.firstSeen.Before(best.firstSeen) || (p.firstSeen.Equal(best.firstSeen) && p.key < best.key))) {
			best = p
		}
	}
	if best == nil {
		return ""
	}
	return best.key
}

// snapshotAt is the episode as of now: its start, its participants and which
// of them is kept.
func (tr *agentIdentityTrack) snapshotAt(now time.Time) portal.ConcurrentAgents {
	kept := tr.keptKey(now)
	ps := tr.participants(now)
	out := portal.ConcurrentAgents{Since: tr.since, Processes: make([]portal.AgentProcess, 0, len(ps))}
	for _, p := range ps {
		proc := p.process
		proc.Kept = p.key == kept
		out.Processes = append(out.Processes, proc)
	}
	return out
}

// compareAgentVersions orders two agent versions "MAJOR.MINOR.PATCH" with an
// optional "-pre" or "+build" suffix: numerically per part, a pre-release
// below its release. A version that does not parse orders below every one
// that does; two such compare equal.
func compareAgentVersions(a, b string) int {
	pa, oka := parseAgentVersion(a)
	pb, okb := parseAgentVersion(b)
	switch {
	case !oka && !okb:
		return 0
	case !oka:
		return -1
	case !okb:
		return 1
	}
	for i := range 3 {
		if c := cmp.Compare(pa.parts[i], pb.parts[i]); c != 0 {
			return c
		}
	}
	switch {
	case pa.pre == pb.pre:
		return 0
	case pa.pre == "":
		return 1
	case pb.pre == "":
		return -1
	}
	return cmp.Compare(pa.pre, pb.pre)
}

type agentVersion struct {
	parts [3]int
	pre   string
}

func parseAgentVersion(v string) (agentVersion, bool) {
	var out agentVersion
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	if i := strings.IndexByte(v, '+'); i >= 0 {
		v = v[:i]
	}
	if i := strings.IndexByte(v, '-'); i >= 0 {
		v, out.pre = v[:i], v[i+1:]
	}
	fields := strings.Split(v, ".")
	if len(fields) != 3 {
		return out, false
	}
	for i, f := range fields {
		n, err := strconv.Atoi(f)
		if err != nil || n < 0 {
			return out, false
		}
		out.parts[i] = n
	}
	return out, true
}

// The refusal contract with the agent (agent 0.43.1 and later exit on it).
const (
	// agentBootIDHeader names the requesting process on every agent request.
	agentBootIDHeader = "X-OP-Agent-Boot-Id"
	// agentRefusedHeader marks a refusal on any agent response, so the agent
	// recognises it in its shared transport without parsing the body.
	agentRefusedHeader            = "X-OP-Agent-Refused"
	agentRefusedConcurrentProcess = "concurrent_process"
	agentConcurrentProcessMessage = "another agent process reports with this server's token and is kept; stop this process"
	// agentConcurrentProcessCloseCode closes the stream of a refused process
	// (a private-use WebSocket close code).
	agentConcurrentProcessCloseCode websocket.StatusCode = 4409
)

// errAgentConcurrentProcess refuses a telemetry sample of a process that is
// not the kept one while agent_concurrency_mode is "refuse".
var errAgentConcurrentProcess = errors.New("agent.concurrent_process")

// activeAgentConcurrencyMode is agent_concurrency_mode, memoized for
// agentPresenceDefaultTTL like the presence default.
func (s *Server) activeAgentConcurrencyMode(ctx context.Context) string {
	return s.agentConcurrencyMode.Get(ctx, agentPresenceDefaultTTL, func(ctx context.Context) string {
		if p := s.agentIngestPortal(); p != nil {
			return p.ActiveAgentConcurrencyMode(ctx)
		}
		return portal.DefaultAgentConcurrencyMode
	})
}

// refusesAgentRequest reports whether an agent request of serverID that
// carries bootID must be refused: refuse mode, and bootID is a participant
// of the server's current episode that is not kept. Cheap when there is no
// boot id or no episode: the setting is read only then.
func (s *Server) refusesAgentRequest(ctx context.Context, serverID, bootID string) bool {
	bootID = strings.TrimSpace(bootID)
	if bootID == "" || !s.AgentPresence.RefusesBootID(serverID, bootID) {
		return false
	}
	return s.activeAgentConcurrencyMode(ctx) == portal.AgentConcurrencyRefuse
}

// noteAgentConcurrency feeds one sample's process identity to the presence
// registry and logs an episode's start (a warning naming every process and
// the kept one) and its end. In refuse mode it returns
// errAgentConcurrentProcess for a sample of any process but the kept one.
func (s *Server) noteAgentConcurrency(ctx context.Context, serverID, bootID, version string) error {
	ev := s.AgentPresence.ObserveAgentIdentity(serverID, strings.TrimSpace(bootID), strings.TrimSpace(version))
	if ev.Started == nil && !ev.Ended && !ev.NotKept {
		return nil
	}
	refuse := s.activeAgentConcurrencyMode(ctx) == portal.AgentConcurrencyRefuse
	if ev.Started != nil {
		procs, kept := agentProcessLabels(ev.Started.Processes)
		mode := portal.AgentConcurrencyShow
		if refuse {
			mode = portal.AgentConcurrencyRefuse
		}
		slog.Warn("agent telemetry: two or more agent processes report with this server's token; "+
			"each sample replaces the other's feature set and reports -- stop the stray process on the host",
			"server_id", serverID, "processes", procs, "kept", kept, "mode", mode)
	}
	if ev.Ended {
		slog.Info("agent telemetry: only one agent process reports again", "server_id", serverID)
	}
	if refuse && ev.NotKept {
		return errAgentConcurrentProcess
	}
	return nil
}

// agentProcessLabels renders an episode's processes for the log line, comma
// separated, and the label of the kept one.
func agentProcessLabels(ps []portal.AgentProcess) (all, kept string) {
	labels := make([]string, 0, len(ps))
	for _, p := range ps {
		label := p.AgentVersion + " (boot " + p.BootID + ")"
		if p.BootID == "" {
			label = p.AgentVersion + " (no boot id)"
		}
		if p.Kept {
			kept = label
		}
		labels = append(labels, label)
	}
	return strings.Join(labels, ", "), kept
}
