// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"errors"
	"log/slog"
	"op-ai-gateway/internal/routing"
	"time"
)

// Agent sessions end instance_lost when their instance is dropped (spec §7), unless they
// keep their agent state in a state area (spec §6.5, survival: they are recovered onto a
// new instance): the portal reports a definition change or delete that drops the
// instances before the new workload document goes out (EndAgentSessionsInstanceLost),
// and the hub asks, when a relay ends on its own, whether the instance's ServerAgent was
// lost meanwhile (agentServerLost): a ServerAgent restart force-removes every instance
// at adoption. A ServerAgent before 0.39.0 carries no restart marker, so for it a stream
// that is gone, or connected anew just before or after the relay's EOF, is what counts
// as lost.

// EndAgentSessionsInstanceLost is the portal's agent-instances-dropped hook for the
// agent container definition containerID. A deleted definition queues the end of every
// live session on it with instance_lost; a changed one (a new spec hash, another
// server) ends those without a state_dir the same way and marks the others, which
// recover onto the new instance when they keep their state in a state area
// (acphub.Hub.DropContainerInstances). It does not block. nil-safe without a hub.
func (s *Server) EndAgentSessionsInstanceLost(containerID string, deleted bool) {
	if s.AgentHub == nil {
		return
	}
	endAgentSessionsInstanceLost(s.AgentHub, containerID, deleted)
}

// agentContainerStopper is the slice of the hub EndAgentSessionsInstanceLost uses.
type agentContainerStopper interface {
	StopContainer(containerID, reason string) (int, error)
	DropContainerInstances(containerID string) int
}

func endAgentSessionsInstanceLost(hub agentContainerStopper, containerID string, deleted bool) {
	if !deleted {
		if n := hub.DropContainerInstances(containerID); n > 0 {
			slog.Info("agents: the definition's instances are dropped, sessions end instance_lost or recover with their state area", "container", containerID, "sessions", n)
		}
		return
	}
	n, err := hub.StopContainer(containerID, routing.AgentEndInstanceLost)
	if err != nil {
		slog.Error("agents: end the sessions of a dropped definition", "container", containerID, "error", err)
		return
	}
	if n > 0 {
		slog.Info("agents: the definition's instances are dropped, sessions end instance_lost", "container", containerID, "sessions", n)
	}
}

// agentServerLost is the hub's ServerAgentLost: the ServerAgent of containerID's server
// has no stream connection, or connected anew after since (just before the relay's EOF). A container it cannot
// resolve is undecidable and answers false (the session ends instance_crashed).
func (s *Server) agentServerLost(ctx context.Context, containerID string, since time.Time) bool {
	if s.Routes == nil {
		return false
	}
	c, err := s.Routes.WorkloadContainer(ctx, containerID)
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			slog.Warn("agents: resolve the server of an agent container", "container", containerID, "error", err)
		}
		return false
	}
	return s.AgentStreams.reconnectedSince(c.ServerID, since)
}

// reconnectedSince reports whether serverID's ServerAgent has no open stream
// connection, or its newest one was opened after since. A nil registry cannot tell and
// answers false.
func (r *AgentStreamRegistry) reconnectedSince(serverID string, since time.Time) bool {
	if r == nil {
		return false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	conns := r.conns[serverID]
	if len(conns) == 0 {
		return true
	}
	for c := range conns {
		if c.connectedAt.After(since) {
			return true
		}
	}
	return false
}
