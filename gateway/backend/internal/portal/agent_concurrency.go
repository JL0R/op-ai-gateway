// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import "time"

// AgentProcess is one ServerAgent process that reported telemetry for a
// server: its agent version and its boot id (32 hex characters drawn at
// process start; "" for an agent older than 0.43.1, which sends none).
type AgentProcess struct {
	AgentVersion string `json:"agent_version"`
	BootID       string `json:"boot_id"`
}

// ConcurrentAgents describes an episode in which two or more agent processes
// report telemetry with one server's token at the same time (#603): Since is
// when the gateway noticed, Processes every process seen in the detection
// window, sorted by version and boot id. Each sample replaces the server's
// feature set, clock offset and reports, so everything that depends on them
// flickers with the other process's samples while this lasts.
type ConcurrentAgents struct {
	Since     time.Time      `json:"since"`
	Processes []AgentProcess `json:"processes"`
}

// AgentConcurrencyReader reports whether two or more agent processes are
// reporting for serverID right now (ok=false: no such episode, or no reader).
// Satisfied by *gateway.AgentPresenceRegistry.
type AgentConcurrencyReader interface {
	ConcurrentAgents(serverID string) (ConcurrentAgents, bool)
}

// concurrentAgents returns serverID's current episode for the server DTO,
// nil when there is none or no reader is wired.
func (s *Service) concurrentAgents(serverID string) *ConcurrentAgents {
	if s.agentConcurrency == nil {
		return nil
	}
	c, ok := s.agentConcurrency.ConcurrentAgents(serverID)
	if !ok {
		return nil
	}
	return &c
}
