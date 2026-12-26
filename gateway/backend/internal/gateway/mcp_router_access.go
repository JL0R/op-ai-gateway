// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/mcpconf"
	"op-ai-gateway/internal/mcpgw"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"strings"
)

// mcpRouterAccess is the MCP core's mcpgw.RouterAccess: it resolves a
// container MCP server's definition to its agent's workload router exactly as
// the container URL does (portal.ContainerRoute: the runnable checks, the
// router address and the opened router token) and over the same transport
// (containerRouterClient: the agent's leaf verified, plaintext only where the
// portal allows it, HTTP/1.1 only, which the stdio relay's upgrade needs).
// The workload module must be on, and the definition must be of type mcp. The
// header budget is the container URL's (startup timeout + 600 s), and a
// pinned or force-running container that is not per_user is always on, so
// listing it cannot cold-start it.
type mcpRouterAccess struct{ s *Server }

func (a mcpRouterAccess) Route(ctx context.Context, containerID string) (mcpgw.RouterTarget, error) {
	s := a.s
	if s.Portal == nil || s.Routes == nil {
		return mcpgw.RouterTarget{}, errors.New("mcp: container servers need the portal and the routing store")
	}
	if err := s.Portal.RequireWorkloadModule(ctx); err != nil {
		if errors.Is(err, portal.ErrWorkloadModuleDisabled) {
			return mcpgw.RouterTarget{}, &mcpgw.UnavailableError{Reason: "module_disabled"}
		}
		return mcpgw.RouterTarget{}, err
	}
	c, err := s.Routes.WorkloadContainer(ctx, containerID)
	if errors.Is(err, store.ErrNotFound) {
		return mcpgw.RouterTarget{}, &mcpgw.UnavailableError{Reason: "not_found"}
	}
	if err != nil {
		return mcpgw.RouterTarget{}, err
	}
	if routing.NormalizeWorkloadType(c.WorkloadType) != routing.WorkloadTypeMcp {
		return mcpgw.RouterTarget{}, errors.New("mcp: the server's container definition is not of type mcp")
	}
	target, err := s.workloadRouterTarget(ctx, c)
	var unavailable *portal.ContainerUnavailableError
	if errors.As(err, &unavailable) {
		return mcpgw.RouterTarget{}, &mcpgw.UnavailableError{Reason: unavailable.Reason}
	}
	if err != nil {
		return mcpgw.RouterTarget{}, err
	}
	target.AlwaysOn = a.alwaysOn(ctx, c)
	return target, nil
}

// workloadRouterTarget resolves c to its agent's workload router exactly as
// the container URL does (portal.ContainerRoute: the runnable checks, the
// router address and the opened router token) over the container router
// transport. A container that cannot be reached for a reason the gateway can
// tell is a *portal.ContainerUnavailableError.
func (s *Server) workloadRouterTarget(ctx context.Context, c routing.WorkloadContainer) (mcpgw.RouterTarget, error) {
	route, err := s.Portal.ContainerRoute(ctx, c)
	if err != nil {
		return mcpgw.RouterTarget{}, err
	}
	base, err := url.Parse(route.BaseURL)
	if err != nil || base.Host == "" {
		return mcpgw.RouterTarget{}, &portal.ContainerUnavailableError{Reason: portal.ContainerUnavailableAgentOffline}
	}
	tr, err := s.containerRouterClient().transport(ctx, portal.StorageListenerTarget{TLS: route.TLS, ServerName: route.ServerName})
	if err != nil {
		return mcpgw.RouterTarget{}, &portal.ContainerUnavailableError{Reason: portal.ContainerUnavailableAgentOffline}
	}
	return mcpgw.RouterTarget{
		BaseURL:     strings.TrimSuffix(route.BaseURL, "/") + "/c/" + c.ID,
		Token:       route.Token,
		Client:      &http.Client{Transport: tr},
		StartBudget: s.containerHeaderBudget(c),
	}, nil
}

// alwaysOn mirrors the agent's protected(): a pinned or force-running
// definition runs regardless of requests, except a per_user one, which runs
// no container of its own (only instances, each on demand). A per_user
// server cannot be pinned (the server and the definition writes both refuse
// it), so only force_running needs the server's settings; when they cannot
// be read the answer is false, the on-demand cadence, which costs at most a
// slower list refresh.
func (a mcpRouterAccess) alwaysOn(ctx context.Context, c routing.WorkloadContainer) bool {
	if c.Mode == routing.WorkloadModePinned {
		return true
	}
	if c.AdminState != routing.WorkloadAdminForceRunning {
		return false
	}
	srv, err := a.s.Routes.McpServerByContainer(ctx, c.ID)
	if err != nil {
		return false
	}
	parsed, err := mcpconf.ParseSettings(mcpconf.KindContainer, srv.Settings)
	if err != nil {
		return false
	}
	cs, ok := parsed.(mcpconf.ContainerSettings)
	return ok && cs.Identity != mcpconf.IdentityPerUser
}

// mcpInstanceEnv is the MCP core's mcpgw.InstanceEnv over the portal: the
// portal's missing-credential error becomes mcpgw.ErrCredentialsMissing.
type mcpInstanceEnv struct{ p portal.API }

func (e mcpInstanceEnv) McpInstanceEnv(ctx context.Context, user auth.Token, srv routing.McpServer) (map[string]string, int, string, error) {
	env, version, identityHash, err := e.p.McpInstanceEnv(ctx, user, srv)
	if errors.Is(err, portal.ErrMcpCredentialsMissing) {
		return nil, 0, "", mcpgw.ErrCredentialsMissing
	}
	return env, version, identityHash, err
}

// mcpRemoteOptions turns on container MCP servers in the MCP core: the router
// access above, the per-server JWT minter, the users' instance environments
// and volumes, and the server lookup for the list made when a server changes.
func (s *Server) mcpRemoteOptions(routes routing.Store, minter *mcpMinter) *mcpgw.RemoteOptions {
	return &mcpgw.RemoteOptions{
		Router:  mcpRouterAccess{s: s},
		Minter:  minter,
		Env:     mcpInstanceEnv{p: s.Portal},
		Volumes: s.Portal,
		Lookup:  routes.McpServer,
	}
}
