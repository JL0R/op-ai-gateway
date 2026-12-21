// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"op-ai-gateway/internal/routing"
	"testing"
	"time"
)

// A ServerAgent counts as lost since a time when it has no stream connection now, or
// its newest connection was opened after that time (it reconnected; a restart
// force-removes every instance at adoption). A connection older than the time, still
// open, is a healthy ServerAgent.
func TestAgentStreamRegistryReconnectedSince(t *testing.T) {
	r := NewAgentStreamRegistry()
	now := time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)
	r.now = func() time.Time { return now }
	if !r.reconnectedSince("srv_a", now) {
		t.Fatal("no connection: want lost")
	}
	old := &agentStreamConn{}
	r.add("srv_a", old)
	since := now.Add(time.Minute)
	now = now.Add(2 * time.Minute)
	if r.reconnectedSince("srv_a", since) {
		t.Fatal("the connection predates since and is open: want healthy")
	}
	if !r.reconnectedSince("srv_b", since) {
		t.Fatal("another server without a connection: want lost")
	}
	r.remove("srv_a", old)
	if !r.reconnectedSince("srv_a", since) {
		t.Fatal("the stream dropped: want lost")
	}
	r.add("srv_a", old)
	fresh := &agentStreamConn{}
	now = now.Add(time.Minute)
	r.add("srv_a", fresh)
	if !r.reconnectedSince("srv_a", since) {
		t.Fatal("a connection opened after since (the agent reconnected): want lost")
	}
	var nilReg *AgentStreamRegistry
	if nilReg.reconnectedSince("srv_a", since) {
		t.Fatal("a nil registry cannot tell: want healthy")
	}
}

// The hub's ServerAgentLost resolves the container to its server first; a container
// it cannot resolve is undecidable and reads as not lost (instance_crashed).
func TestAgentServerLostResolvesTheContainer(t *testing.T) {
	now := time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)
	reg := NewAgentStreamRegistry()
	reg.now = func() time.Time { return now }
	s := &Server{
		AgentStreams: reg,
		Routes: fakeMcpRoutes{containers: map[string]routing.WorkloadContainer{
			"ctr_agent": {ID: "ctr_agent", ServerID: "srv_wl", WorkloadType: routing.WorkloadTypeAgent},
		}},
	}
	ctx := context.Background()
	since := now.Add(time.Minute)
	if !s.agentServerLost(ctx, "ctr_agent", since) {
		t.Fatal("no stream for srv_wl: want lost")
	}
	reg.add("srv_wl", &agentStreamConn{})
	if s.agentServerLost(ctx, "ctr_agent", since) {
		t.Fatal("srv_wl connected before since: want healthy")
	}
	if s.agentServerLost(ctx, "ctr_unknown", since) {
		t.Fatal("an unknown container: want not lost")
	}
}

// The portal's drop hook reaches the hub; without a hub it is a no-op.
func TestEndAgentSessionsInstanceLostWithoutHub(t *testing.T) {
	(&Server{}).EndAgentSessionsInstanceLost("ctr_agent")
}
