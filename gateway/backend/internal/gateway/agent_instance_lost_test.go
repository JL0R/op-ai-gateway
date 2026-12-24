// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"op-ai-gateway/internal/routing"
	"testing"
	"time"
)

// reconnectMargin mirrors the hub's lossReconnectMargin: the hub asks about the time
// this long before the relay's EOF.
const reconnectMargin = 5 * time.Second

// A ServerAgent counts as lost since a time when it has no stream connection now, or
// its newest connection was opened after that time. The hub passes a time just before
// the relay's EOF, so only a drop or reconnect that came with the EOF counts: a restart
// takes the relay and the stream down together. A reconnect long before the EOF (a
// blip, or the reconnect after a gateway restart that follows a recovered relay) with
// the stream still up is a healthy ServerAgent, and the crash stays instance_crashed.
func TestAgentStreamRegistryReconnectedSince(t *testing.T) {
	base := time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)
	type step struct {
		at     time.Duration // after the relay opened (base)
		add    string        // a connection name to add, or "" for none
		remove string        // a connection name to remove
	}
	for _, tc := range []struct {
		name  string
		steps []step
		eofAt time.Duration
		want  bool
	}{
		{name: "never connected", eofAt: time.Hour, want: true},
		{name: "connected before the relay, still up", steps: []step{{at: -time.Minute, add: "a"}}, eofAt: time.Hour},
		{
			name:  "a blip during the session, reconnected long before the EOF",
			steps: []step{{at: -time.Minute, add: "a"}, {at: 30 * time.Minute, remove: "a"}, {at: 30*time.Minute + time.Second, add: "b"}},
			eofAt: time.Hour,
		},
		{
			name:  "recovery: the relay reopened before the stream reconnected",
			steps: []step{{at: 5 * time.Second, add: "a"}},
			eofAt: time.Hour,
		},
		{
			name:  "restart: the stream dropped with the EOF and is not back",
			steps: []step{{at: -time.Minute, add: "a"}, {at: time.Hour, remove: "a"}},
			eofAt: time.Hour, want: true,
		},
		{
			name:  "restart: the stream dropped with the EOF and reconnected",
			steps: []step{{at: -time.Minute, add: "a"}, {at: time.Hour, remove: "a"}, {at: time.Hour + time.Second, add: "b"}},
			eofAt: time.Hour, want: true,
		},
		{
			name:  "restart: the new stream is in while the old one is not reaped yet",
			steps: []step{{at: -time.Minute, add: "a"}, {at: time.Hour + time.Second, add: "b"}},
			eofAt: time.Hour, want: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := NewAgentStreamRegistry()
			now := base
			r.now = func() time.Time { return now }
			conns := map[string]*agentStreamConn{}
			for _, st := range tc.steps {
				now = base.Add(st.at)
				if st.add != "" {
					conns[st.add] = &agentStreamConn{}
					r.add("srv_a", conns[st.add])
				}
				if st.remove != "" {
					r.remove("srv_a", conns[st.remove])
				}
			}
			since := base.Add(tc.eofAt).Add(-reconnectMargin)
			if got := r.reconnectedSince("srv_a", since); got != tc.want {
				t.Fatalf("reconnectedSince = %v, want %v", got, tc.want)
			}
		})
	}
	var nilReg *AgentStreamRegistry
	if nilReg.reconnectedSince("srv_a", base) {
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

// stopRecorder is the hub as EndAgentSessionsInstanceLost sees it.
type stopRecorder struct {
	containerID, reason string
	calls, drops        int
}

func (r *stopRecorder) StopContainer(containerID, reason string) (int, error) {
	r.calls++
	r.containerID, r.reason = containerID, reason
	return 1, nil
}

func (r *stopRecorder) DropContainerInstances(containerID string) int {
	r.drops++
	r.containerID = containerID
	return 1
}

// The portal's drop hook reaches the hub: a deleted definition with the container and
// instance_lost, a changed one as a drop (sessions with a state area recover); without
// a hub it is a no-op.
func TestEndAgentSessionsInstanceLostReachesTheHub(t *testing.T) {
	rec := &stopRecorder{}
	endAgentSessionsInstanceLost(rec, "ctr_agent", true)
	if rec.calls != 1 || rec.drops != 0 || rec.containerID != "ctr_agent" || rec.reason != routing.AgentEndInstanceLost {
		t.Fatalf("hub got %+v, want one StopContainer(ctr_agent, instance_lost)", *rec)
	}
	rec = &stopRecorder{}
	endAgentSessionsInstanceLost(rec, "ctr_agent", false)
	if rec.calls != 0 || rec.drops != 1 || rec.containerID != "ctr_agent" {
		t.Fatalf("hub got %+v, want one DropContainerInstances(ctr_agent)", *rec)
	}
	(&Server{}).EndAgentSessionsInstanceLost("ctr_agent", true)
}
