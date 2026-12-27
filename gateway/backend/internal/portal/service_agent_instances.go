// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"log/slog"
	"op-ai-gateway/internal/routing"
)

// Agent instances live only as long as their container definition stays the same
// (spec §7, until #509): a write that changes an agent definition's spec hash makes the
// ServerAgent recreate the container and drop its live instances, and a move to
// another server or a delete takes them away too. The gateway is told before the new
// workload document goes out, so the sessions on those instances end instance_lost
// instead of meeting a relay EOF that reads as instance_crashed.

// SetAgentInstancesDroppedHook sets (or replaces) the callback run when a write is
// about to drop the live instances of the agent container definition containerID;
// deleted tells a deleted definition from a changed one (a new spec hash, another
// server), onto which a session with a state area can be recovered. It runs after the
// store write and before the workload document push. The hook must not block: the
// gateway's queues the end of every session on the definition (or, for a change, marks
// the sessions with a state area for recovery) and returns. A setter for the same
// construction-order reason as SetTransferDocumentChangedHook.
func (s *Service) SetAgentInstancesDroppedHook(fn func(containerID string, deleted bool)) {
	s.agentInstancesDropped = fn
}

// agentSpecHash is the spec hash of an agent definition's workload document entry
// (secrets included) under its server's stored isolation policy, "" for any other
// container. A hash that cannot be computed is an error.
func (s *Service) agentSpecHash(ctx context.Context, c routing.WorkloadContainer) (string, error) {
	if routing.NormalizeWorkloadType(c.WorkloadType) != routing.WorkloadTypeAgent {
		return "", nil
	}
	srvIsolation, err := s.serverWorkloadIsolation(ctx, c.ServerID)
	if err != nil {
		return "", err
	}
	entry, err := s.agentWorkloadContainerWith(ctx, c, nil, srvIsolation) // the hash does not cover the area list
	if err != nil {
		return "", err
	}
	return entry.SpecHash, nil
}

// agentDropCheck is an agent definition as it was before a write, for dropIfChanged.
type agentDropCheck struct {
	before routing.WorkloadContainer
	hash   string
	err    error
}

// agentDropCheckOf records c (the stored definition) before a write.
func (s *Service) agentDropCheckOf(ctx context.Context, c routing.WorkloadContainer) agentDropCheck {
	hash, err := s.agentSpecHash(ctx, c)
	return agentDropCheck{before: c, hash: hash, err: err}
}

// dropIfChanged runs the hook when the write that turned the definition into after
// drops its instances: the definition was an agent one and now runs on another server
// or under another spec hash. A hash that cannot be computed on either side counts as
// changed: the honest end reason is worth more than a session kept for a container the
// ServerAgent may recreate. Call it after the store write and before the push.
func (s *Service) dropIfChanged(ctx context.Context, chk agentDropCheck, after routing.WorkloadContainer) {
	if routing.NormalizeWorkloadType(chk.before.WorkloadType) != routing.WorkloadTypeAgent {
		return
	}
	hash, err := s.agentSpecHash(ctx, after)
	if chk.err != nil || err != nil {
		slog.Warn("agents: spec hash of an agent definition", "container", chk.before.ID, "before_err", chk.err, "after_err", err)
	}
	if chk.err == nil && err == nil && hash == chk.hash && after.ServerID == chk.before.ServerID {
		return
	}
	s.runAgentInstancesDropped(chk.before, false)
}

// agentDropChecksOn records every agent definition on serverID before a write that
// may change their spec hashes without touching the definitions (the server's
// isolation policy). A list that cannot be read is logged and reported as !ok:
// dropIfChangedAll then counts every agent definition on the server as changed,
// as dropIfChanged does for a hash that cannot be computed.
func (s *Service) agentDropChecksOn(ctx context.Context, serverID string) (checks []agentDropCheck, ok bool) {
	defs, err := s.routes.WorkloadContainersByServer(ctx, serverID)
	if err != nil {
		slog.Warn("agents: list the definitions of a server", "server", serverID, "error", err)
		return nil, false
	}
	for _, c := range defs {
		if routing.NormalizeWorkloadType(c.WorkloadType) == routing.WorkloadTypeAgent {
			checks = append(checks, s.agentDropCheckOf(ctx, c))
		}
	}
	return checks, true
}

// dropIfChangedAll is dropIfChanged for each of checks with the definition
// unchanged. With ok false (the list before the write could not be read) it reads
// the list of serverID again and drops the instances of every agent definition on
// it; a second failure is logged, nothing more can be named.
func (s *Service) dropIfChangedAll(ctx context.Context, serverID string, checks []agentDropCheck, ok bool) {
	if ok {
		for _, chk := range checks {
			s.dropIfChanged(ctx, chk, chk.before)
		}
		return
	}
	defs, err := s.routes.WorkloadContainersByServer(ctx, serverID)
	if err != nil {
		slog.Warn("agents: list the definitions of a server to drop their instances", "server", serverID, "error", err)
		return
	}
	for _, c := range defs {
		s.runAgentInstancesDropped(c, false)
	}
}

// dropAgentInstances runs the hook for c when it is an agent definition (a delete).
func (s *Service) dropAgentInstances(c routing.WorkloadContainer) {
	s.runAgentInstancesDropped(c, true)
}

func (s *Service) runAgentInstancesDropped(c routing.WorkloadContainer, deleted bool) {
	if s.agentInstancesDropped != nil && routing.NormalizeWorkloadType(c.WorkloadType) == routing.WorkloadTypeAgent {
		s.agentInstancesDropped(c.ID, deleted)
	}
}
