// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"cmp"
	"log/slog"
	"op-ai-gateway/internal/portal"
	"slices"
	"strings"
	"time"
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

// agentIdentity is one process identity and when a sample last carried it.
type agentIdentity struct {
	process  portal.AgentProcess
	lastSeen time.Time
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
// the first after an episode lapsed. The caller logs both.
type AgentConcurrencyEvent struct {
	Started *portal.ConcurrentAgents
	Ended   bool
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
	tr.seen[key] = agentIdentity{process: process, lastSeen: now}
	if tr.since.IsZero() && len(tr.returns) >= agentConcurrencyReturns {
		tr.since = now
		c := tr.snapshot()
		ev.Started = &c
	}
	return ev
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
	if tr == nil || tr.since.IsZero() || len(tr.returns) == 0 {
		return portal.ConcurrentAgents{}, false
	}
	now := r.now()
	if now.Sub(tr.returns[len(tr.returns)-1]) > agentConcurrencyWindow {
		return portal.ConcurrentAgents{}, false
	}
	return tr.snapshotAt(now), true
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

// snapshot is the episode as of the latest prune (see snapshotAt).
func (tr *agentIdentityTrack) snapshot() portal.ConcurrentAgents {
	return tr.snapshotAt(time.Time{})
}

// snapshotAt is the episode with the processes that take part in the
// alternation: the identities seen since the oldest of the last
// agentConcurrencyReturns returns (so a process that merely restarted earlier
// in the window is not named), and, for a non-zero now, within the window
// before now.
func (tr *agentIdentityTrack) snapshotAt(now time.Time) portal.ConcurrentAgents {
	var cutoff time.Time
	if n := len(tr.returns); n > 0 {
		cutoff = tr.returns[max(0, n-agentConcurrencyReturns)]
	}
	out := portal.ConcurrentAgents{Since: tr.since, Processes: make([]portal.AgentProcess, 0, len(tr.seen))}
	for _, id := range tr.seen {
		if id.lastSeen.Before(cutoff) || (!now.IsZero() && now.Sub(id.lastSeen) > agentConcurrencyWindow) {
			continue
		}
		out.Processes = append(out.Processes, id.process)
	}
	slices.SortFunc(out.Processes, func(a, b portal.AgentProcess) int {
		return cmp.Or(cmp.Compare(a.AgentVersion, b.AgentVersion), cmp.Compare(a.BootID, b.BootID))
	})
	return out
}

// noteAgentConcurrency feeds one sample's process identity to the presence
// registry and logs an episode's start (a warning naming every process) and
// its end.
func (s *Server) noteAgentConcurrency(serverID, bootID, version string) {
	ev := s.AgentPresence.ObserveAgentIdentity(serverID, strings.TrimSpace(bootID), strings.TrimSpace(version))
	if ev.Started != nil {
		procs := make([]string, 0, len(ev.Started.Processes))
		for _, p := range ev.Started.Processes {
			if p.BootID == "" {
				procs = append(procs, p.AgentVersion+" (no boot id)")
				continue
			}
			procs = append(procs, p.AgentVersion+" (boot "+p.BootID+")")
		}
		slog.Warn("agent telemetry: two or more agent processes report with this server's token; "+
			"each sample replaces the other's feature set and reports -- stop the stray process on the host",
			"server_id", serverID, "processes", strings.Join(procs, ", "))
	}
	if ev.Ended {
		slog.Info("agent telemetry: only one agent process reports again", "server_id", serverID)
	}
}
