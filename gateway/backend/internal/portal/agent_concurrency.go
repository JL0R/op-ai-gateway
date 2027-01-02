// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import "time"

// AgentProcess is one ServerAgent process that reported telemetry for a
// server: its agent version and its boot id (32 hex characters drawn at
// process start; "" for an agent older than 0.43.1, which sends none). Kept
// marks the one process the gateway keeps in refuse mode: the highest agent
// version, and of equal versions the one reporting longest.
type AgentProcess struct {
	AgentVersion string `json:"agent_version"`
	BootID       string `json:"boot_id"`
	Kept         bool   `json:"kept"`
}

// ConcurrentAgents describes an episode in which two or more agent processes
// report telemetry with one server's token at the same time (#603): Since is
// when the gateway noticed, Processes every process seen in the detection
// window, sorted by version and boot id. Each sample replaces the server's
// feature set, clock offset and reports, so everything that depends on them
// flickers with the other process's samples while this lasts.
//
// Refusing is true when agent_concurrency_mode is "refuse": every process but
// the kept one is refused then (its telemetry, and every request that names
// its boot id).
type ConcurrentAgents struct {
	Since     time.Time      `json:"since"`
	Processes []AgentProcess `json:"processes"`
	Refusing  bool           `json:"refusing"`
}

// AgentConcurrencyReader reports whether two or more agent processes are
// reporting for serverID right now (ok=false: no such episode, or no reader).
// Satisfied by *gateway.AgentPresenceRegistry.
type AgentConcurrencyReader interface {
	ConcurrentAgents(serverID string) (ConcurrentAgents, bool)
}

// concurrentAgents returns serverID's current episode for the server DTO,
// nil when there is none or no reader is wired; mode is the effective
// agent_concurrency_mode.
func (s *Service) concurrentAgents(serverID, mode string) *ConcurrentAgents {
	if s.agentConcurrency == nil {
		return nil
	}
	c, ok := s.agentConcurrency.ConcurrentAgents(serverID)
	if !ok {
		return nil
	}
	c.Refusing = mode == AgentConcurrencyRefuse
	return &c
}
