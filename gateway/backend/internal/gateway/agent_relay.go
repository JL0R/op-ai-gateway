// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"op-ai-gateway/internal/acphub"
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

// Feature names of the agent's router, declared by ServerAgent 0.39.0 and later.
const (
	agentFeatureInstanceLastStderr = "instance_last_stderr"
	agentFeatureInstanceMask       = "instance_mask"
)

// target resolves containerID to its router, refusing a definition that is not
// of type agent.
func (a agentRelay) target(ctx context.Context, containerID string) (mcpgw.RouterTarget, error) {
	t, _, err := a.targetOf(ctx, containerID)
	return t, err
}

// targetOf is target together with the definition it resolved.
func (a agentRelay) targetOf(ctx context.Context, containerID string) (mcpgw.RouterTarget, routing.WorkloadContainer, error) {
	s := a.s
	if s.Portal == nil || s.Routes == nil {
		return mcpgw.RouterTarget{}, routing.WorkloadContainer{}, errors.New("agent: agent containers need the portal and the routing store")
	}
	if err := s.Portal.RequireWorkloadModule(ctx); err != nil {
		if errors.Is(err, portal.ErrWorkloadModuleDisabled) {
			return mcpgw.RouterTarget{}, routing.WorkloadContainer{}, &ErrAgentUnavailable{Reason: "module_disabled"}
		}
		return mcpgw.RouterTarget{}, routing.WorkloadContainer{}, err
	}
	c, err := s.Routes.WorkloadContainer(ctx, containerID)
	if errors.Is(err, store.ErrNotFound) {
		return mcpgw.RouterTarget{}, routing.WorkloadContainer{}, &ErrAgentUnavailable{Reason: "not_found"}
	}
	if err != nil {
		return mcpgw.RouterTarget{}, routing.WorkloadContainer{}, err
	}
	if routing.NormalizeWorkloadType(c.WorkloadType) != routing.WorkloadTypeAgent {
		return mcpgw.RouterTarget{}, routing.WorkloadContainer{}, errors.New("agent: the container definition is not of type agent")
	}
	target, err := s.workloadRouterTarget(ctx, c)
	var unavailable *portal.ContainerUnavailableError
	switch {
	case errors.As(err, &unavailable) && unavailable.Reason == portal.ContainerUnavailableAgentUnsupported:
		return mcpgw.RouterTarget{}, routing.WorkloadContainer{}, ErrAgentUnsupported
	case errors.As(err, &unavailable):
		return mcpgw.RouterTarget{}, routing.WorkloadContainer{}, &ErrAgentUnavailable{Reason: unavailable.Reason}
	case err != nil:
		return mcpgw.RouterTarget{}, routing.WorkloadContainer{}, err
	}
	return target, c, nil
}

// agentReasonAreaLeased is the router's 503 reason for an instance whose state
// area another live run of the session holds (server-agent
// wlrt.ReasonAreaLeased).
const agentReasonAreaLeased = "area_leased"

// asAgentError turns the router client's 503 into ErrAgentUnavailable; a
// state area leased elsewhere also matches acphub.ErrStateAreaLeased.
func asAgentError(err error) error {
	var un *mcpgw.UnavailableError
	if errors.As(err, &un) {
		if un.Reason == agentReasonAreaLeased {
			return fmt.Errorf("%w: %w", acphub.ErrStateAreaLeased, &ErrAgentUnavailable{Reason: un.Reason})
		}
		return &ErrAgentUnavailable{Reason: un.Reason}
	}
	return err
}

// Dial opens GET <router>/c/<id>/u/<key>/stdio with the op-mcp-stdio upgrade
// and returns the raw connection after the 101, with the agent process's boot
// id: newline-delimited traffic both ways. A new relay to an instance restarts
// its process. The router's 409 instance_env_required is answered once with
// the spec's environment (X-OP-Instance-Env) and areas (X-OP-Instance-Areas,
// when there are any), so the instance is created with them; a lazy spec
// (spec.Build, a recovery redial) builds them only then. Errors:
// *ErrAgentUnavailable (a 503, its reason passed through, or a reason the
// gateway could tell) and ErrAgentUnsupported (the agent lacks
// workload_agent).
func (a agentRelay) Dial(ctx context.Context, containerID, instanceKey string, spec acphub.InstanceSpec) (io.ReadWriteCloser, string, error) {
	target, err := a.target(ctx, containerID)
	if err != nil {
		return nil, "", err
	}
	var conn io.ReadWriteCloser
	var boot string
	if spec.Build != nil {
		conn, boot, err = mcpgw.DialInstanceRelayLazy(ctx, target, instanceKey, func(ctx context.Context) (map[string]string, string, error) {
			built, err := spec.Build(ctx)
			return built.Env, built.Areas, err
		})
	} else {
		conn, boot, err = mcpgw.DialInstanceRelay(ctx, target, instanceKey, spec.Env, spec.Areas)
	}
	if err != nil {
		return nil, "", asAgentError(err)
	}
	return conn, boot, nil
}

// StopInstance sends DELETE <router>/c/<id>/u/<key>: the router closes the
// open relay, stops and removes the instance, and answers 204 once it is
// gone (acphub.StopRemoved). An instance the router does not know (404) is
// stopped already and counts as success (acphub.StopNotFound). An error comes
// with acphub.StopUnknown.
func (a agentRelay) StopInstance(ctx context.Context, containerID, instanceKey string) (acphub.StopResult, error) {
	target, err := a.target(ctx, containerID)
	if err != nil {
		return acphub.StopUnknown, err
	}
	res, err := mcpgw.StopInstance(ctx, target, instanceKey)
	if err != nil {
		return acphub.StopUnknown, asAgentError(err)
	}
	switch res {
	case mcpgw.StopRemoved:
		return acphub.StopRemoved, nil
	case mcpgw.StopNotFound:
		return acphub.StopNotFound, nil
	}
	return acphub.StopUnknown, nil
}

// probeTarget is the router of containerID for a call that needs feature of
// its server's agent. A route the gateway cannot resolve because the agent is
// not connected or not usable is ErrRouterUnreachable; a missing feature is
// unsupported, checked before any request to the router.
func (a agentRelay) probeTarget(ctx context.Context, containerID, feature string, unsupported error) (mcpgw.RouterTarget, error) {
	target, c, err := a.targetOf(ctx, containerID)
	var unavailable *ErrAgentUnavailable
	switch {
	case errors.As(err, &unavailable):
		return mcpgw.RouterTarget{}, fmt.Errorf("%w: %w", acphub.ErrRouterUnreachable, err)
	case err != nil:
		return mcpgw.RouterTarget{}, err
	}
	if !a.s.AgentFeatures.Has(c.ServerID, feature) {
		return mcpgw.RouterTarget{}, unsupported
	}
	return target, nil
}

// probeError maps the router client's errors of a probe: a 404 is
// acphub.ErrInstanceGone, a 503 or no answer acphub.ErrRouterUnreachable.
func probeError(err error) error {
	var un *mcpgw.UnavailableError
	switch {
	case errors.Is(err, mcpgw.ErrInstanceNotFound):
		return fmt.Errorf("%w: %w", acphub.ErrInstanceGone, err)
	case errors.As(err, &un):
		return fmt.Errorf("%w: %w", acphub.ErrRouterUnreachable, err)
	}
	return err
}

// LastStderr reads GET <router>/c/<id>/u/<key>/last-stderr: the masked stderr
// tail of the instance, whether it was read from the running instance, and the
// boot id of the answering agent process. The boot id comes back with
// acphub.ErrInstanceGone too. The caller's ctx bounds the call.
func (a agentRelay) LastStderr(ctx context.Context, containerID, instanceKey string) (acphub.Tail, error) {
	target, err := a.probeTarget(ctx, containerID, agentFeatureInstanceLastStderr, acphub.ErrRelayUnsupported)
	if err != nil {
		return acphub.Tail{}, err
	}
	res, err := mcpgw.InstanceLastStderr(ctx, target, instanceKey)
	if err != nil {
		return acphub.Tail{BootID: res.BootID}, probeError(err)
	}
	return acphub.Tail{Text: res.Text, BootID: res.BootID, Live: res.Live}, nil
}

// AreaStates reads GET <router>/c/<id>/u/<key>/areas: the sync state of the
// instance's area working copies. A server whose agent lacks area_sync has
// none (an empty list); acphub.ErrInstanceGone for a 404,
// acphub.ErrRouterUnreachable for a 503 or no answer.
func (a agentRelay) AreaStates(ctx context.Context, containerID, instanceKey string) ([]mcpgw.AreaSyncState, error) {
	target, err := a.probeTarget(ctx, containerID, portal.AgentFeatureAreaSync, errAreaSyncUnsupported)
	if errors.Is(err, errAreaSyncUnsupported) {
		return []mcpgw.AreaSyncState{}, nil
	}
	if err != nil {
		return nil, err
	}
	states, err := mcpgw.InstanceAreaStates(ctx, target, instanceKey)
	if err != nil {
		return nil, probeError(err)
	}
	return states, nil
}

// errAreaSyncUnsupported: the server's agent keeps no area working copies.
var errAreaSyncUnsupported = errors.New("agent: the server's agent does not declare area_sync")

// MaskInstance pushes vault values to the log masker of the live instance
// (POST <router>/c/<id>/u/<key>/mask) and returns how many the masker holds
// now. portal.ErrMaskUnsupported when the agent lacks instance_mask,
// acphub.ErrInstanceGone for a 404, acphub.ErrRouterUnreachable for a 503 or no
// answer, mcpgw.ErrMaskLimit when the masker is full.
func (a agentRelay) MaskInstance(ctx context.Context, containerID, instanceKey string, values []mcpgw.MaskValue) (int, error) {
	target, err := a.probeTarget(ctx, containerID, agentFeatureInstanceMask, portal.ErrMaskUnsupported)
	if err != nil {
		return 0, err
	}
	res, err := mcpgw.MaskInstance(ctx, target, instanceKey, values)
	if err != nil {
		return 0, probeError(err)
	}
	return res.Masked, nil
}

// agentInstanceMasker is the portal's InstanceMasker: it hands a released
// vault value to agentRelay.MaskInstance.
type agentInstanceMasker struct{ relay agentRelay }

// InstanceMasker returns the masker to wire into portal.Service.SetInstanceMasker.
func (s *Server) InstanceMasker() portal.InstanceMasker {
	return agentInstanceMasker{relay: agentRelay{s: s}}
}

func (m agentInstanceMasker) MaskInstance(ctx context.Context, containerID, instanceKey string, values []portal.MaskValue) (int, error) {
	return m.relay.MaskInstance(ctx, containerID, instanceKey, toMCPMaskValues(values))
}

func toMCPMaskValues(values []portal.MaskValue) []mcpgw.MaskValue {
	out := make([]mcpgw.MaskValue, len(values))
	for i, v := range values {
		out[i] = mcpgw.MaskValue{Name: v.Name, Value: v.Value}
	}
	return out
}
