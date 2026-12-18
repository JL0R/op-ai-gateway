// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"errors"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/storeerr"
	"slices"
	"sort"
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
	if _, err := s.authorizeContainer(ctx, principal, id); err != nil {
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
	for _, rgID := range slices.Concat(add, remove) {
		if _, err := s.authorizeResourceGroup(ctx, principal, rgID); err != nil {
			return WorkloadContainerDTO{}, err
		}
	}
	if err := s.writeResourceGroupContainerLinks(ctx, add, remove, func(rgID string) (string, string) { return rgID, id }); err != nil {
		return WorkloadContainerDTO{}, err
	}
	return s.reloadContainerDTO(ctx, id)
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
		if dto.State != containerStateServerMissingRole {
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
