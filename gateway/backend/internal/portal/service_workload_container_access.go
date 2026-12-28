// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"errors"
	"net"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/capture"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/storeerr"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// SetWorkloadContainerResourceGroups replaces the set of resource groups a
// container is linked into. The container right is needed (authorizeContainer)
// and, for every group added or removed, the manage right on that group
// (authorizeResourceGroup, 404 without a leak). Every check runs before the
// first write, so a refused call changes nothing. A group already linked is
// not re-checked when the caller sends it again.
func (s *Service) SetWorkloadContainerResourceGroups(ctx context.Context, principal auth.Token, id string, rgIDs []string) (WorkloadContainerDTO, error) {
	if err := s.RequireWorkloadModule(ctx); err != nil {
		return WorkloadContainerDTO{}, err
	}
	c, err := s.authorizeContainer(ctx, principal, id)
	if err != nil {
		return WorkloadContainerDTO{}, err
	}
	linked, err := s.routes.ResourceGroupsByContainer(ctx, id)
	if err != nil {
		return WorkloadContainerDTO{}, err
	}
	current := make([]string, 0, len(linked))
	for _, g := range linked {
		current = append(current, g.ID)
	}
	add, remove := idSetDelta(current, trimmedUniqueIDs(rgIDs))
	// An MCP container is reached only through /mcp: no container-URL grant.
	if c.WorkloadType == routing.WorkloadTypeMcp && len(add) > 0 {
		return WorkloadContainerDTO{}, ErrContainerMcpNotLinkable
	}
	// An agent container is reached only through its template: no direct grant.
	if c.WorkloadType == routing.WorkloadTypeAgent && len(add) > 0 {
		return WorkloadContainerDTO{}, ErrContainerAgentNotLinkable
	}
	for _, rgID := range slices.Concat(add, remove) {
		if _, err := s.authorizeResourceGroup(ctx, principal, rgID); err != nil {
			return WorkloadContainerDTO{}, err
		}
	}
	if err := s.writeResourceGroupContainerLinks(ctx, add, remove, func(rgID string) (string, string) { return rgID, id }); err != nil {
		return WorkloadContainerDTO{}, err
	}
	return s.reloadContainerDTO(ctx, principal, id)
}

// SetResourceGroupContainers is the manager-side twin: it replaces the set of
// containers linked into a resource group. The group right gates the whole call
// (404 without a leak); ADDING a container also needs the workload right on the
// container's server (a container the caller cannot manage, and an unknown id,
// are both ErrContainerNotFound). Dropping a link needs only the group. All
// checks run before the first write.
func (s *Service) SetResourceGroupContainers(ctx context.Context, principal auth.Token, rgID string, containerIDs []string) (ResourceGroupDTO, error) {
	if err := s.RequireWorkloadModule(ctx); err != nil {
		return ResourceGroupDTO{}, err
	}
	rg, err := s.authorizeResourceGroup(ctx, principal, rgID)
	if err != nil {
		return ResourceGroupDTO{}, err
	}
	current, err := s.routes.ResourceGroupContainers(ctx, rgID)
	if err != nil {
		return ResourceGroupDTO{}, err
	}
	add, remove := idSetDelta(current, trimmedUniqueIDs(containerIDs))
	for _, cid := range add {
		c, err := s.routes.WorkloadContainer(ctx, cid)
		if errors.Is(err, storeerr.ErrNotFound) {
			return ResourceGroupDTO{}, ErrContainerNotFound
		}
		if err != nil {
			return ResourceGroupDTO{}, err
		}
		if _, err := s.authorizeWorkloadServer(ctx, principal, c.ServerID); err != nil {
			if errors.Is(err, ErrServerNotFound) {
				return ResourceGroupDTO{}, ErrContainerNotFound
			}
			return ResourceGroupDTO{}, err
		}
		if c.WorkloadType == routing.WorkloadTypeMcp {
			return ResourceGroupDTO{}, ErrContainerMcpNotLinkable
		}
		if c.WorkloadType == routing.WorkloadTypeAgent {
			return ResourceGroupDTO{}, ErrContainerAgentNotLinkable
		}
	}
	if err := s.writeResourceGroupContainerLinks(ctx, add, remove, func(cid string) (string, string) { return rgID, cid }); err != nil {
		return ResourceGroupDTO{}, err
	}
	return s.resourceGroupDTO(ctx, rg)
}

// writeResourceGroupContainerLinks applies a validated delta. pair maps an
// element of add/remove to (resource group id, container id). The missing
// links are written first, then the surplus removed; each is one idempotent
// row, so a retry after a store failure converges. A target that vanished
// between validation and write is ErrContainerNotFound or
// ErrResourceGroupNotFound, whichever the caller's side is.
func (s *Service) writeResourceGroupContainerLinks(ctx context.Context, add, remove []string, pair func(string) (string, string)) error {
	for _, el := range add {
		rgID, cid := pair(el)
		if err := s.routes.SetResourceGroupContainer(ctx, rgID, cid); err != nil {
			if errors.Is(err, storeerr.ErrNotFound) {
				return ErrContainerNotFound
			}
			return err
		}
	}
	for _, el := range remove {
		rgID, cid := pair(el)
		if err := s.routes.RemoveResourceGroupContainer(ctx, rgID, cid); err != nil {
			return err
		}
	}
	return nil
}

// ResourceGroupContainerCandidates lists the container definitions the caller
// may add to resource group rgID (the membership-editor picker): the group
// right first (404 without a leak), then every definition on a server the
// caller manages on the workload side, so the picker never offers one the write
// path would refuse. Containers already in the group are included. Sorted by
// name, then id; never nil.
func (s *Service) ResourceGroupContainerCandidates(ctx context.Context, principal auth.Token, rgID string) ([]WorkloadContainerDTO, error) {
	if err := s.RequireWorkloadModule(ctx); err != nil {
		return nil, err
	}
	if _, err := s.authorizeResourceGroup(ctx, principal, rgID); err != nil {
		return nil, err
	}
	list, err := s.ListWorkloadContainers(ctx, principal)
	if err != nil {
		return nil, err
	}
	out := make([]WorkloadContainerDTO, 0, len(list))
	for _, dto := range list {
		if dto.State != containerStateServerMissingRole && dto.WorkloadType != routing.WorkloadTypeMcp && dto.WorkloadType != routing.WorkloadTypeAgent {
			out = append(out, dto)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

// resourceGroupContainerIDs is the container ids linked into rgID for the
// resource-group DTO; always non-nil. While the workload module is off the
// answer is empty and the store is not read.
func (s *Service) resourceGroupContainerIDs(ctx context.Context, rgID string) ([]string, error) {
	if s.RequireWorkloadModule(ctx) != nil {
		return []string{}, nil
	}
	return s.routes.ResourceGroupContainers(ctx, rgID)
}

// ContainerAccess decides whether principal may reach the container behind
// slug and returns it. It is the grant the container proxy asks on every
// request, so it is pure over the store and fails closed.
//
// The grant holds when either
//
//   - the principal manages the container's server on the workload side
//     (authorizeWorkloadServer semantics: owners and linked admin groups), or
//   - the principal is provisioned into a resource group the container is
//     linked into (provisionedRGsForPrincipal).
//
// An unknown slug and a refused grant are both ErrContainerNotFound (404,
// container.not_found), so a stranger cannot tell them apart; this is the same
// no-leak class as ErrServerNotFound. Any store error is returned as it is (a
// 500) and never grants.
//
// System scope gets no bypass here: the scope is stripped before the server
// check, so a system administrator reaches a container only as a manager or
// through a provisioned group, like everyone else. The enforce switch of
// resource provisioning is deliberately not read: a link is always a restriction
// and a grant.
func (s *Service) ContainerAccess(ctx context.Context, principal auth.Token, slug string) (routing.WorkloadContainer, error) {
	c, err := s.routes.WorkloadContainerBySlug(ctx, slug)
	if errors.Is(err, storeerr.ErrNotFound) {
		return routing.WorkloadContainer{}, ErrContainerNotFound
	}
	if err != nil {
		return routing.WorkloadContainer{}, err
	}
	if c.WorkloadType == routing.WorkloadTypeMcp || c.WorkloadType == routing.WorkloadTypeAgent {
		return routing.WorkloadContainer{}, ErrContainerNotFound // reached only through /mcp, or the agent relay
	}
	managed := principal
	managed.Scopes = slices.DeleteFunc(slices.Clone(principal.Scopes), func(scope string) bool { return scope == "system" })
	_, err = s.authorizeWorkloadServer(ctx, managed, c.ServerID)
	switch {
	case err == nil:
		return c, nil
	case !errors.Is(err, ErrServerNotFound):
		return routing.WorkloadContainer{}, err
	}
	provisioned, err := s.provisionedRGsForPrincipal(ctx, principal)
	if err != nil {
		return routing.WorkloadContainer{}, err
	}
	if len(provisioned) == 0 {
		return routing.WorkloadContainer{}, ErrContainerNotFound
	}
	linked, err := s.routes.ResourceGroupsByContainer(ctx, c.ID)
	if err != nil {
		return routing.WorkloadContainer{}, err
	}
	for _, g := range linked {
		if provisioned[g.ID] {
			return c, nil
		}
	}
	return routing.WorkloadContainer{}, ErrContainerNotFound
}

// ErrContainerUnavailable is the class of every ContainerUnavailableError: the
// container cannot be reached for a reason the gateway itself can tell (503
// container.unavailable with the reason).
var ErrContainerUnavailable = errors.New("container.unavailable")

// Reasons of a ContainerUnavailableError (the agent adds start_timeout).
const (
	ContainerUnavailableNoPort          = "no_port"
	ContainerUnavailableAgentOffline    = "agent_offline"
	ContainerUnavailableDockerNotUsable = "docker_not_usable"
	ContainerUnavailableForceStopped    = "force_stopped"
	ContainerUnavailableNotPermitted    = "not_permitted"
	// The vm counterparts of docker_not_usable, named like the gateway
	// state they come from: the vm/qemu kind is not enabled, the agent
	// reports qemu not usable, or the agent refuses containers (its
	// workload_require_vm) and the definition is not vm.
	ContainerUnavailableVMNotEnabled = "vm_not_enabled"
	ContainerUnavailableVMNotUsable  = "vm_not_usable"
	ContainerUnavailableVMRequired   = "vm_required"
	// ContainerUnavailableAgentUnsupported: an mcp definition on an agent
	// that does not declare workload_mcp, or an agent definition on one that
	// does not declare workload_agent (downgraded since the server was set
	// up): its router would not know /u/ or /stdio.
	ContainerUnavailableAgentUnsupported = "agent_unsupported"
)

// ContainerUnavailableError says why a granted container cannot be proxied
// to; Reason is one of the ContainerUnavailable* values.
type ContainerUnavailableError struct {
	Reason string
}

func (e *ContainerUnavailableError) Error() string { return "container unavailable: " + e.Reason }

// Is makes every ContainerUnavailableError match ErrContainerUnavailable.
func (e *ContainerUnavailableError) Is(target error) bool { return target == ErrContainerUnavailable }

func containerUnavailable(reason string) error { return &ContainerUnavailableError{Reason: reason} }

// ContainerRouterTarget is where the container proxy sends a request: the
// agent router's base URL (scheme, dial host and router port), the name its
// leaf is verified against (TLS only), the router's bearer token (opened per
// request, never logged) and the idle timeout of the connection.
type ContainerRouterTarget struct {
	BaseURL     string
	ServerName  string
	TLS         bool
	Token       string
	IdleTimeout time.Duration
}

// ContainerRoute runs the runnable checks for a container the caller was
// granted (ContainerAccess) and resolves its agent router. A check that fails
// is a *ContainerUnavailableError:
//
//   - no_port: the definition publishes no port (an mcp definition need not:
//     a stdio MCP server is reached over the router's relay, and the container
//     URL refuses mcp definitions before this check);
//   - docker_not_usable: the server lost the workload role, docker is not
//     enabled on it, its agent does not declare workload_docker (workload_vm
//     for a vm definition), or the agent reports docker as not usable;
//   - vm_not_enabled, vm_not_usable: the same for a definition whose
//     effective isolation is vm: the vm/qemu kind is not enabled, or the
//     agent reports qemu as not usable;
//   - vm_required: a container definition on an agent that refuses
//     containers (workload_require_vm);
//   - agent_offline: the agent is not reporting, has no router token yet, or
//     the gateway has no secure path to the router (below);
//   - agent_unsupported: an mcp definition whose agent does not declare
//     workload_mcp (management writes refuse that, but an agent can be
//     downgraded later);
//   - not_permitted: the agent refused the container (its policy);
//   - force_stopped: an administrator stopped it.
//
// Every other agent state (stopped, crashed, backoff, ...) is left to the
// agent, which starts an on-demand container or answers with its own 503.
//
// The router is dialled like the storage listener (storageDialAddress): the
// NetBird address of a NetBird-enabled server, else its effective LAN address.
// Whenever the gateway holds a valid certificate for the server -- the leaf it
// issued, which the agent's router serves -- the target is TLS, verified for
// the certificate's domain. Without one the router speaks plaintext, which the
// gateway accepts only to a mesh or loopback address (meshOrLoopbackHost), so
// the router token never crosses a LAN in the clear. Store errors are returned
// as they are.
func (s *Service) ContainerRoute(ctx context.Context, c routing.WorkloadContainer) (ContainerRouterTarget, error) {
	if c.Port == nil && c.WorkloadType != routing.WorkloadTypeMcp && c.WorkloadType != routing.WorkloadTypeAgent {
		return ContainerRouterTarget{}, containerUnavailable(ContainerUnavailableNoPort)
	}
	srv, err := s.routes.AIServerByID(ctx, c.ServerID)
	if err != nil {
		return ContainerRouterTarget{}, err
	}
	values, settingsOK := s.systemSettingsSnapshot(ctx)
	state, _, err := s.workloadContainerGatewayState(ctx, srv, routing.EffectiveWorkloadIsolation(c, srv), values, settingsOK)
	if err != nil {
		return ContainerRouterTarget{}, err
	}
	switch state {
	case containerStateUnknown:
	case containerStateAgentOffline:
		return ContainerRouterTarget{}, containerUnavailable(ContainerUnavailableAgentOffline)
	case containerStateVMNotEnabled:
		return ContainerRouterTarget{}, containerUnavailable(ContainerUnavailableVMNotEnabled)
	case containerStateVMNotUsable:
		return ContainerRouterTarget{}, containerUnavailable(ContainerUnavailableVMNotUsable)
	case containerStateVMRequired:
		return ContainerRouterTarget{}, containerUnavailable(ContainerUnavailableVMRequired)
	default: // server_missing_role, docker_not_enabled, agent_unsupported, docker_not_usable
		return ContainerRouterTarget{}, containerUnavailable(ContainerUnavailableDockerNotUsable)
	}
	if routing.NormalizeWorkloadType(c.WorkloadType) == routing.WorkloadTypeMcp && !s.mcpAgentSupported(srv.ID) {
		return ContainerRouterTarget{}, containerUnavailable(ContainerUnavailableAgentUnsupported)
	}
	if routing.NormalizeWorkloadType(c.WorkloadType) == routing.WorkloadTypeAgent && !s.agentWorkloadSupported(srv.ID) {
		return ContainerRouterTarget{}, containerUnavailable(ContainerUnavailableAgentUnsupported)
	}
	if caps := s.workloadCapsOf(srv.ID); caps != nil {
		for _, st := range caps.Containers {
			if st.ID == c.ID && st.State == ContainerUnavailableNotPermitted {
				return ContainerRouterTarget{}, containerUnavailable(ContainerUnavailableNotPermitted)
			}
		}
	}
	if c.AdminState == routing.WorkloadAdminForceStopped {
		return ContainerRouterTarget{}, containerUnavailable(ContainerUnavailableForceStopped)
	}
	if srv.WorkloadRouterToken == "" {
		// No document carried a token yet, so the router accepts nothing.
		return ContainerRouterTarget{}, containerUnavailable(ContainerUnavailableAgentOffline)
	}
	t, err := s.containerRouterEndpoint(ctx, srv)
	if err != nil {
		return ContainerRouterTarget{}, err
	}
	if t.Token, err = capture.OpenSecret(s.cipher, srv.WorkloadRouterToken); err != nil {
		return ContainerRouterTarget{}, errors.New("open the workload router token")
	}
	t.IdleTimeout = time.Duration(WorkloadContainerIdleTimeoutSeconds(values)) * time.Second
	return t, nil
}

// containerRouterEndpoint resolves the base URL and certificate name of srv's
// workload router (see ContainerRoute). No dial address, or plaintext to an
// address outside the mesh and loopback, is agent_offline.
func (s *Service) containerRouterEndpoint(ctx context.Context, srv routing.AIServer) (ContainerRouterTarget, error) {
	var host string
	switch {
	case srv.NetbirdEnabled && srv.NetbirdIP != "":
		host = srv.NetbirdIP
	default:
		res := LANResolutionOf(srv)
		if res.Address != "" {
			host = res.Address
		} else if res.Source == LANSourceDomain {
			host = strings.TrimSpace(srv.Domain)
		}
	}
	if host == "" {
		return ContainerRouterTarget{}, containerUnavailable(ContainerUnavailableAgentOffline)
	}
	var t ContainerRouterTarget
	scheme := "http"
	cert, err := s.agentCertRow(ctx, srv.ID)
	switch {
	case err == nil:
		t.TLS, t.ServerName, scheme = true, cert.Domain, "https"
	case !errors.Is(err, ErrCertificateNotFound):
		return ContainerRouterTarget{}, err
	case !meshOrLoopbackHost(srv, host):
		return ContainerRouterTarget{}, containerUnavailable(ContainerUnavailableAgentOffline)
	}
	t.BaseURL = scheme + "://" + net.JoinHostPort(host, strconv.Itoa(srv.EffectiveWorkloadRouterPort()))
	return t, nil
}
