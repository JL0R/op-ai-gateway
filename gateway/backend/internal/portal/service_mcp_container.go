// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"errors"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/mcpconf"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/storeerr"
	"strings"
)

// AgentFeatureWorkloadMcp is the feature an agent declares when it runs MCP
// servers in containers (workload_type mcp: the router's JWT header move, the
// stdio relay and per-user instances).
const AgentFeatureWorkloadMcp = "workload_mcp"

// mcpServerForContainer is the MCP server running in the container, or false.
func (s *Service) mcpServerForContainer(ctx context.Context, containerID string) (routing.McpServer, bool, error) {
	srv, err := s.routes.McpServerByContainer(ctx, containerID)
	if errors.Is(err, storeerr.ErrNotFound) {
		return routing.McpServer{}, false, nil
	}
	if err != nil {
		return routing.McpServer{}, false, err
	}
	return srv, true, nil
}

// containerSettingsOf parses the stored settings of a container server.
func containerSettingsOf(srv routing.McpServer) (mcpconf.ContainerSettings, error) {
	parsed, err := mcpconf.ParseSettings(mcpconf.KindContainer, srv.Settings)
	if err != nil {
		return mcpconf.ContainerSettings{}, err
	}
	cs, ok := parsed.(mcpconf.ContainerSettings)
	if !ok {
		return mcpconf.ContainerSettings{}, mcpconf.ErrSettingsInvalid
	}
	return cs, nil
}

// mcpAgentSupported reports whether the agent of serverID declared
// workload_mcp. An unknown declaration counts as unsupported: the document
// fields would be ignored by an older agent.
func (s *Service) mcpAgentSupported(serverID string) bool {
	return s.agentFeatures != nil && s.agentFeatures.Has(serverID, AgentFeatureWorkloadMcp)
}

// validateContainerMcpSettings checks container server settings against the
// definition they run in: the credential envs may not collide with the
// definition's env or secret names, a per_user server cannot be pinned, and
// the transport must match the port (http needs one, stdio has none).
func validateContainerMcpSettings(cs mcpconf.ContainerSettings, c routing.WorkloadContainer, secretNames []string) error {
	names := make(map[string]string, len(c.Env)+len(secretNames))
	for k := range c.Env {
		names[k] = ""
	}
	for _, n := range secretNames {
		names[n] = ""
	}
	if err := mcpconf.ValidateContainerEnv(cs, names); err != nil {
		return err
	}
	if cs.Identity == mcpconf.IdentityPerUser && c.Mode == routing.WorkloadModePinned {
		return ErrMcpPerUserNotPinnable
	}
	if (cs.Transport == mcpconf.TransportHTTP) != (c.Port != nil) {
		return mcpconf.ErrSettingsInvalid
	}
	return nil
}

func (s *Service) containerSecretNameList(ctx context.Context, containerID string) ([]string, error) {
	return s.containerSecretNames(ctx, containerID)
}

// checkMcpContainerUpdate guards a definition update against the MCP server in
// it: an mcp definition cannot be switched back while a server runs in it, a
// definition switched to mcp may not be linked for container URLs, and the new
// definition must still fit the server's settings.
func (s *Service) checkMcpContainerUpdate(ctx context.Context, previousType string, next routing.WorkloadContainer) error {
	if previousType == "" {
		previousType = routing.WorkloadTypeGeneric
	}
	if previousType != routing.WorkloadTypeMcp && next.WorkloadType == routing.WorkloadTypeMcp {
		linked, err := s.routes.ResourceGroupsByContainer(ctx, next.ID)
		if err != nil {
			return err
		}
		if len(linked) > 0 {
			return ErrContainerMcpNotLinkable
		}
	}
	srv, found, err := s.mcpServerForContainer(ctx, next.ID)
	if err != nil || !found {
		return err
	}
	if next.WorkloadType != routing.WorkloadTypeMcp {
		return ErrMcpContainerInUse
	}
	cs, err := containerSettingsOf(srv)
	if err != nil {
		return nil // a stored document that no longer parses is repaired through the server, not blocked here
	}
	names, err := s.containerSecretNameList(ctx, next.ID)
	if err != nil {
		return err
	}
	return validateContainerMcpSettings(cs, next, names)
}

// checkMcpCredentialEnvClash refuses secret names that collide with the
// credential envs a container server declares.
func (s *Service) checkMcpCredentialEnvClash(ctx context.Context, containerID string, names []string) error {
	srv, found, err := s.mcpServerForContainer(ctx, containerID)
	if err != nil || !found {
		return err
	}
	cs, err := containerSettingsOf(srv)
	if err != nil {
		return nil
	}
	for _, n := range names {
		for _, f := range cs.UserCredentials {
			if f.Env == n {
				return ErrMcpCredentialsInvalid
			}
		}
	}
	return nil
}

// dropContainerMcpServerRefs removes the token selections of the MCP server in
// the container (before the store cascade deletes it) and returns its id, "" when
// none runs there.
func (s *Service) dropContainerMcpServerRefs(ctx context.Context, containerID string) (string, error) {
	srv, found, err := s.mcpServerForContainer(ctx, containerID)
	if err != nil || !found {
		return "", err
	}
	if s.tokens != nil {
		if err := s.tokens.RemoveMcpServerFromTokens(ctx, srv.ID); err != nil {
			return "", err
		}
	}
	return srv.ID, nil
}

// mcpServerAllowed reports whether principal may act on srv: manage = write,
// else read. A built-in needs the admin scope for either. A container server is
// managed with the workload right on its container's server (admin alone is not
// enough; the workload module must be on) and read by an admin or such a holder.
func (s *Service) mcpServerAllowed(ctx context.Context, principal auth.Token, srv routing.McpServer, manage bool) (bool, error) {
	admin := isAdmin(principal)
	if srv.Kind != mcpconf.KindContainer {
		return admin, nil
	}
	if !manage && admin {
		return true, nil
	}
	if s.RequireWorkloadModule(ctx) != nil || srv.ContainerID == "" {
		return false, nil
	}
	if _, err := s.authorizeContainer(ctx, principal, srv.ContainerID); err != nil {
		if errors.Is(err, ErrContainerNotFound) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// loadMcpServerFor loads a server for principal. The module switch is checked
// first. A principal who may not act on the server, and a non-admin asking for
// an unknown id, get ErrPrincipalForbidden (no existence leak); an admin asking
// for an unknown id gets ErrMcpServerNotFound. Managing a container server also
// needs the workload module (workload.module_disabled).
func (s *Service) loadMcpServerFor(ctx context.Context, principal auth.Token, id string, manage bool) (routing.McpServer, error) {
	if err := s.RequireMcpModule(ctx); err != nil {
		return routing.McpServer{}, err
	}
	srv, err := s.routes.McpServer(ctx, id)
	if errors.Is(err, storeerr.ErrNotFound) {
		if isAdmin(principal) {
			return routing.McpServer{}, ErrMcpServerNotFound
		}
		return routing.McpServer{}, ErrPrincipalForbidden
	}
	if err != nil {
		return routing.McpServer{}, err
	}
	if manage && srv.Kind == mcpconf.KindContainer && isAdmin(principal) {
		if err := s.RequireWorkloadModule(ctx); err != nil {
			return routing.McpServer{}, err
		}
	}
	ok, err := s.mcpServerAllowed(ctx, principal, srv, manage)
	if err != nil {
		return routing.McpServer{}, err
	}
	if !ok {
		return routing.McpServer{}, ErrPrincipalForbidden
	}
	return srv, nil
}

// createContainerMcpServer authorises the creation of a container server and
// returns the definition it runs in plus its validated, stored settings. The
// order of the refusals: workload module, the definition (unknown or not
// manageable: container.not_found), its type, the agent's workload_mcp, the
// one-server-per-container rule, then the settings.
func (s *Service) createContainerMcpServer(ctx context.Context, principal auth.Token, req McpServerRequest) (routing.WorkloadContainer, string, error) {
	fail := func(err error) (routing.WorkloadContainer, string, error) {
		return routing.WorkloadContainer{}, "", err
	}
	if err := s.RequireWorkloadModule(ctx); err != nil {
		return fail(err)
	}
	id := ""
	if req.ContainerID != nil {
		id = strings.TrimSpace(*req.ContainerID)
	}
	c, err := s.authorizeContainer(ctx, principal, id)
	if err != nil {
		return fail(err)
	}
	if c.WorkloadType != routing.WorkloadTypeMcp {
		return fail(ErrMcpContainerNotMcp)
	}
	if !s.mcpAgentSupported(c.ServerID) {
		return fail(ErrMcpAgentUnsupported)
	}
	if _, found, err := s.mcpServerForContainer(ctx, c.ID); err != nil {
		return fail(err)
	} else if found {
		return fail(ErrMcpContainerInUse)
	}
	settings, err := s.storedContainerMcpSettings(ctx, c, nil, req.Settings)
	if err != nil {
		return fail(err)
	}
	return c, string(settings), nil
}

// storedContainerMcpSettings is the document to store for a container server:
// validated, normalised and checked against the definition it runs in.
func (s *Service) storedContainerMcpSettings(ctx context.Context, c routing.WorkloadContainer, current, req []byte) ([]byte, error) {
	stored, err := s.storedMcpSettings(mcpconf.KindContainer, current, req)
	if err != nil {
		return nil, err
	}
	cs, err := containerSettingsOf(routing.McpServer{Settings: stored})
	if err != nil {
		return nil, err
	}
	names, err := s.containerSecretNameList(ctx, c.ID)
	if err != nil {
		return nil, err
	}
	if err := validateContainerMcpSettings(cs, c, names); err != nil {
		return nil, err
	}
	return stored, nil
}
