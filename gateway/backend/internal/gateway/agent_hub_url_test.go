// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/routing"
	"testing"
)

// TestAgentGatewayURLIsTheOrigin: the URL an agent workload gets is the origin of the
// public URL. OP_AI_GATEWAY_PUBLIC_URL carries the portal's base path for the mail links,
// but /v1, /mcp, /git, /vault/v1 and /broker are served at the origin (#585).
func TestAgentGatewayURLIsTheOrigin(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"https://gw.example/portal", "https://gw.example"},
		{"https://gw.example/portal/", "https://gw.example"},
		{"https://gw.example/a/b", "https://gw.example"},
		{"https://gw.example", "https://gw.example"},
		{"https://gw.example/", "https://gw.example"},
		{"https://gw.example:8443/portal", "https://gw.example:8443"},
		{"https://gw.example/portal?x=1#f", "https://gw.example"},
		{" https://gw.example/portal ", "https://gw.example"},
		// A LAN deployment over plain HTTP and the unconfigured default stay usable.
		{"http://gw.example:8080/portal", "http://gw.example:8080"},
		{defaultPublicURL, defaultPublicURL},
		{"http://127.0.0.1:8080/portal", "http://127.0.0.1:8080"},
		// Nothing to reduce: the value is handed on trimmed, as before.
		{"", ""},
		{"gw.example/portal/", "gw.example/portal"},
	} {
		if got := agentGatewayURL(tc.in); got != tc.want {
			t.Errorf("agentGatewayURL(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// urlHubPortal records the public base the hub's Env hands to AgentInstanceEnv.
type urlHubPortal struct {
	portal.API
	publicBase string
}

func (p *urlHubPortal) AgentSessionAreas(context.Context, routing.AgentSession) ([]portal.InstanceAreaDTO, error) {
	return nil, nil
}

func (p *urlHubPortal) AgentInstanceEnv(_ context.Context, _ routing.AgentSession, _, publicBase string, _ []portal.InstanceAreaDTO) (map[string]string, error) {
	p.publicBase = publicBase
	return map[string]string{}, nil
}

// TestAgentHubGetsTheGatewayOrigin: with a public URL below the portal path, the hub (its
// authenticate baseUrl and session/new MCP server) and the instance environment
// (OP_GATEWAY_URL, OP_GIT_URL, CODEX_CONFIG) are built on the origin.
func TestAgentHubGetsTheGatewayOrigin(t *testing.T) {
	p := &urlHubPortal{}
	s := &Server{Portal: p, PublicURL: "https://gw.example/portal/"}

	if got := s.newAgentHubDeps().PublicURL; got != "https://gw.example" {
		t.Fatalf("hub PublicURL = %q, want the origin", got)
	}
	if _, err := (agentHubEnv{s: s}).InstanceEnv(context.Background(), routing.AgentSession{ID: "ags_1"}, "tok"); err != nil {
		t.Fatal(err)
	}
	if p.publicBase != "https://gw.example" {
		t.Fatalf("AgentInstanceEnv public base = %q, want the origin", p.publicBase)
	}
}
