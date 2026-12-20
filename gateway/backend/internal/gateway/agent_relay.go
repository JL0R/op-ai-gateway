// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"errors"
	"io"
	"op-ai-gateway/internal/mcpgw"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
)

// ErrAgentUnsupported: the agent of the container's server does not declare
// workload_agent, so its router knows neither per-session instances nor the
// instance stop.
var ErrAgentUnsupported = errors.New("agent: the server's agent does not support agent workloads")

// ErrAgentUnavailable is an agent container the gateway cannot reach: the
// router's own 503 reason (start_timeout, instance_stopping, ...) or one the
// gateway can tell before asking (module_disabled, not_found, agent_offline,
// docker_not_usable, force_stopped, not_permitted). Reason is a short lowercase
// code, never raw text.
type ErrAgentUnavailable struct {
	Reason string
}

func (e *ErrAgentUnavailable) Error() string { return "agent unavailable: " + e.Reason }

// agentRelay opens and stops the per-session instances of agent containers
// through the container's agent router (spec §3): the same transport, router
// token and instance-environment dance as a container MCP server's stdio
// relay, but the caller keeps the raw connection and speaks ACP over it.
type agentRelay struct{ s *Server }

// AgentInstanceKey is the router instance key of one agent session.
func AgentInstanceKey(containerID, userID, sessionID string) string {
	return mcpgw.SessionInstanceKey(containerID, userID, sessionID)
}

// target resolves containerID to its router, refusing a definition that is not
// of type agent.
func (a agentRelay) target(ctx context.Context, containerID string) (mcpgw.RouterTarget, error) {
	s := a.s
	if s.Portal == nil || s.Routes == nil {
		return mcpgw.RouterTarget{}, errors.New("agent: agent containers need the portal and the routing store")
	}
	if err := s.Portal.RequireWorkloadModule(ctx); err != nil {
		if errors.Is(err, portal.ErrWorkloadModuleDisabled) {
			return mcpgw.RouterTarget{}, &ErrAgentUnavailable{Reason: "module_disabled"}
		}
		return mcpgw.RouterTarget{}, err
	}
	c, err := s.Routes.WorkloadContainer(ctx, containerID)
	if errors.Is(err, store.ErrNotFound) {
		return mcpgw.RouterTarget{}, &ErrAgentUnavailable{Reason: "not_found"}
	}
	if err != nil {
		return mcpgw.RouterTarget{}, err
	}
	if routing.NormalizeWorkloadType(c.WorkloadType) != routing.WorkloadTypeAgent {
		return mcpgw.RouterTarget{}, errors.New("agent: the container definition is not of type agent")
	}
	target, err := s.workloadRouterTarget(ctx, c)
	var unavailable *portal.ContainerUnavailableError
	switch {
	case errors.As(err, &unavailable) && unavailable.Reason == portal.ContainerUnavailableAgentUnsupported:
		return mcpgw.RouterTarget{}, ErrAgentUnsupported
	case errors.As(err, &unavailable):
		return mcpgw.RouterTarget{}, &ErrAgentUnavailable{Reason: unavailable.Reason}
	case err != nil:
		return mcpgw.RouterTarget{}, err
	}
	return target, nil
}

// asAgentError turns the router client's 503 into ErrAgentUnavailable.
func asAgentError(err error) error {
	var un *mcpgw.UnavailableError
	if errors.As(err, &un) {
		return &ErrAgentUnavailable{Reason: un.Reason}
	}
	return err
}

// Dial opens GET <router>/c/<id>/u/<key>/stdio with the op-mcp-stdio upgrade
// and returns the raw connection after the 101: newline-delimited traffic
// both ways. A new relay to an instance restarts its process. The router's
// 409 instance_env_required is answered once with env (X-OP-Instance-Env), so
// the instance is created with it. Errors: *ErrAgentUnavailable (a 503, its
// reason passed through, or a reason the gateway could tell) and
// ErrAgentUnsupported (the agent lacks workload_agent).
func (a agentRelay) Dial(ctx context.Context, containerID, instanceKey string, env map[string]string) (io.ReadWriteCloser, error) {
	target, err := a.target(ctx, containerID)
	if err != nil {
		return nil, err
	}
	conn, err := mcpgw.DialInstanceRelay(ctx, target, instanceKey, env)
	if err != nil {
		return nil, asAgentError(err)
	}
	return conn, nil
}

// StopInstance sends DELETE <router>/c/<id>/u/<key>: the router closes the
// open relay, stops and removes the instance, and answers 204 once it is
// gone. An instance the router does not know (404) is stopped already and
// counts as success.
func (a agentRelay) StopInstance(ctx context.Context, containerID, instanceKey string) error {
	target, err := a.target(ctx, containerID)
	if err != nil {
		return err
	}
	return asAgentError(mcpgw.StopInstance(ctx, target, instanceKey))
}
