// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"net/http"
	"op-ai-gateway/internal/portal"
	"testing"
)

type agentServerList struct {
	Data []portal.AgentServerRefDTO `json:"data"`
}

// grantOwnAgents gives usr_aimgr (a member and co-manager of the admin group)
// the own-agents right and returns its session.
func grantOwnAgents(t *testing.T, env agentEndpointEnv) *http.Cookie {
	t.Helper()
	doGroupReq(t, env.srv, env.owner, http.MethodPost, "/api/portal/groups/"+env.adminGroupID+"/managers",
		groupManagerRequest{UserID: "usr_aimgr", CanManageServers: true, CanCreateOwnAgents: true}, http.StatusOK, nil)
	return env.aiMgr
}

func TestPortalMyAgentServers(t *testing.T) {
	env := newAgentEndpointEnv(t)
	holder := grantOwnAgents(t, env)
	const path = "/api/portal/me/agent-servers"

	// The right without a server that opted in: an empty list.
	var got agentServerList
	doGroupReq(t, env.srv, holder, http.MethodGet, path, nil, http.StatusOK, &got)
	if len(got.Data) != 0 {
		t.Fatalf("no opt-in: %+v", got.Data)
	}
	if err := env.srv.Routes.SetServerUserAgentsAllowed(context.Background(), "srv_wl", true); err != nil {
		t.Fatal(err)
	}
	doGroupReq(t, env.srv, holder, http.MethodGet, path, nil, http.StatusOK, &got)
	if len(got.Data) != 1 || got.Data[0].ID != "srv_wl" || got.Data[0].Name != "srv_wl" || got.Data[0].IsolationPolicy != "container" {
		t.Fatalf("holder: %+v", got.Data)
	}
	// The server's isolation policy rides along, so the editor can lock to VM.
	if err := env.srv.Routes.SetServerWorkloadIsolation(context.Background(), "srv_wl", "vm"); err != nil {
		t.Fatal(err)
	}
	doGroupReq(t, env.srv, holder, http.MethodGet, path, nil, http.StatusOK, &got)
	if len(got.Data) != 1 || got.Data[0].IsolationPolicy != "vm" {
		t.Fatalf("vm-only server: %+v", got.Data)
	}
	// The probe reports the right; a caller without it sees none.
	var probe struct {
		Enabled  bool `json:"enabled"`
		OwnRight bool `json:"can_create_own_agents"`
	}
	doGroupReq(t, env.srv, holder, http.MethodGet, "/api/portal/agents/enabled", nil, http.StatusOK, &probe)
	if !probe.Enabled || !probe.OwnRight {
		t.Fatalf("holder probe: %+v", probe)
	}

	// Without the right: an empty list, not an error.
	doGroupReq(t, env.srv, env.stranger, http.MethodGet, path, nil, http.StatusOK, &got)
	if len(got.Data) != 0 {
		t.Fatalf("stranger: %+v", got.Data)
	}
	doGroupReq(t, env.srv, holder, http.MethodPost, path, nil, http.StatusMethodNotAllowed, nil)

	// Module off: the guard answers first.
	setAgentsSwitch(t, env.settings, false)
	rec := doJSON(t, env.srv, holder, http.MethodGet, path, "")
	if rec.Code != http.StatusConflict || errorCode(t, rec) != "agents.module_disabled" {
		t.Fatalf("module off = %d %s", rec.Code, rec.Body.String())
	}
}

func TestAgentsProbeReportsTemplateManagerWithMcpOff(t *testing.T) {
	env := newAgentEndpointEnv(t) // the MCP module is off
	type probe struct {
		Enabled bool `json:"enabled"`
		Manage  bool `json:"can_manage_agent_templates"`
	}
	get := func(c *http.Cookie) probe {
		var p probe
		doGroupReq(t, env.srv, c, http.MethodGet, "/api/portal/agents/enabled", nil, http.StatusOK, &p)
		return p
	}
	if p := get(env.stranger); !p.Enabled || p.Manage {
		t.Fatalf("stranger: %+v", p)
	}
	// Admins manage templates even while the MCP module is off.
	if p := get(env.aiMgr); !p.Manage {
		t.Fatalf("admin: %+v", p)
	}
	if p := get(env.owner); !p.Manage {
		t.Fatalf("owner: %+v", p)
	}
	var mcp struct {
		Enabled bool `json:"enabled"`
		Manage  bool `json:"can_manage_mcp_servers"`
	}
	doGroupReq(t, env.srv, env.aiMgr, http.MethodGet, "/api/portal/mcp/enabled", nil, http.StatusOK, &mcp)
	if mcp.Enabled || mcp.Manage {
		t.Fatalf("mcp probe must be off here: %+v", mcp)
	}
	// With the workload module off nobody manages templates.
	setWorkloadSwitch(t, env.settings, false)
	if p := get(env.aiMgr); p.Manage {
		t.Fatalf("workload off: %+v", p)
	}
}
