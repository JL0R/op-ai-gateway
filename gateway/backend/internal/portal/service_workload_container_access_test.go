// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"errors"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"slices"
	"testing"
)

var errContainerStore = errors.New("injected store failure")

// failingContainerLinks fails the container -> groups read of ContainerAccess.
type failingContainerLinks struct{ routing.Store }

func (failingContainerLinks) ResourceGroupsByContainer(context.Context, string) ([]routing.ResourceGroup, error) {
	return nil, errContainerStore
}

// containerGrantFixture: container "app-one" on the workload server srv_wl,
// linked into rgLinked; rgUnlinked has no container. Principals:
//
//	usr_pdirect  provisioned directly into rgLinked
//	usr_pgroup   member of user group UG, which is provisioned into rgLinked
//	svc_linked   service provisioned into rgLinked
//	usr_punlink  provisioned directly into rgUnlinked only
type containerGrantFixture struct {
	f                    accessFixture
	wlCM                 auth.Token
	container            WorkloadContainerDTO
	rgLinked, rgUnlinked routing.ResourceGroup
}

func newContainerGrantFixture(t *testing.T) containerGrantFixture {
	t.Helper()
	f := newAccessFixture(t)
	wlCM, _, _, wl, _ := addWorkloadFixture(t, f)
	e := f.e
	e.svc.cipher = newTestCipher(t)
	for _, id := range []string{"usr_pdirect", "usr_pgroup", "usr_punlink"} {
		e.createUser(id, "user")
	}
	e.mustAddMembers(f.system, f.sg.ID, "usr_pdirect", "usr_pgroup", "usr_punlink")
	e.mustAddMembers(f.agOwner, f.ag.ID, "usr_pgroup")
	ug := e.mustCreateGroup(token("usr_pgroup"), CreateGroupInput{Tier: store.GroupTierUser, Name: "UG", ParentGroupID: f.ag.ID})

	dto, err := e.svc.CreateWorkloadContainer(e.ctx, wlCM, validContainerRequest(wl.ID))
	if err != nil {
		t.Fatal(err)
	}
	mk := func(id string) routing.ResourceGroup {
		return e.mustCreateResourceGroup(routing.ResourceGroup{ID: id, Name: id, Status: routing.ServerStatusActive, SystemGroupID: f.sg.ID, CreatedAt: e.now, UpdatedAt: e.now})
	}
	g := containerGrantFixture{f: f, wlCM: wlCM, container: dto, rgLinked: mk("rgrp_linked"), rgUnlinked: mk("rgrp_unlinked")}
	if err := e.routes.SetResourceGroupContainer(e.ctx, g.rgLinked.ID, dto.ID); err != nil {
		t.Fatal(err)
	}
	e.mustProvisionResourceGroup(g.rgLinked.ID, routing.ProvisionKindUser, "usr_pdirect")
	e.mustProvisionResourceGroup(g.rgLinked.ID, routing.ProvisionKindUserGroup, ug.ID)
	e.mustProvisionResourceGroup(g.rgLinked.ID, routing.ProvisionKindService, "svc_linked")
	e.mustProvisionResourceGroup(g.rgUnlinked.ID, routing.ProvisionKindUser, "usr_punlink")
	return g
}

func TestContainerAccessGrant(t *testing.T) {
	g := newContainerGrantFixture(t)
	s, ctx := g.f.e.svc, g.f.e.ctx
	svcTok := auth.Token{Kind: "service", ServiceID: "svc_linked", Scopes: []string{"llm:invoke"}}

	rows := []struct {
		name    string
		p       auth.Token
		slug    string
		wantErr error
	}{
		{"unknown slug", g.wlCM, "nope", ErrContainerNotFound},
		{"server manager", g.wlCM, "app-one", nil},
		{"server owner", g.f.owner, "app-one", nil},
		{"user provisioned into a linked group", token("usr_pdirect"), "app-one", nil},
		{"user via a provisioned user group", token("usr_pgroup"), "app-one", nil},
		{"service provisioned into a linked group", svcTok, "app-one", nil},
		{"user provisioned into an unlinked group", token("usr_punlink"), "app-one", ErrContainerNotFound},
		{"stranger", g.f.stranger, "app-one", ErrContainerNotFound},
		{"ai-only manager", g.f.aiCM, "app-one", ErrContainerNotFound},
		{"system scope has no bypass", g.f.system, "app-one", ErrContainerNotFound},
	}
	for _, tc := range rows {
		t.Run(tc.name, func(t *testing.T) {
			c, err := s.ContainerAccess(ctx, tc.p, tc.slug)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if tc.wantErr == nil && c.ID != g.container.ID {
				t.Fatalf("container = %q, want %q", c.ID, g.container.ID)
			}
		})
	}

	t.Run("system admin who also owns the server is granted as owner", func(t *testing.T) {
		if err := g.f.e.routes.SetServerOwners(ctx, g.container.ServerID, []string{"usr_s"}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.ContainerAccess(ctx, g.f.system, "app-one"); err != nil {
			t.Fatalf("owner with system scope: %v", err)
		}
	})

	t.Run("store error fails closed", func(t *testing.T) {
		s.routes = failingContainerLinks{Store: s.routes}
		_, err := s.ContainerAccess(ctx, token("usr_pdirect"), "app-one")
		if !errors.Is(err, errContainerStore) {
			t.Fatalf("err = %v, want the store error", err)
		}
		if errors.Is(err, ErrContainerNotFound) {
			t.Fatal("a store error must not read as not-found")
		}
	})
}

func TestContainerAccessIgnoresProvisioningEnforce(t *testing.T) {
	g := newContainerGrantFixture(t)
	s, ctx := g.f.e.svc, g.f.e.ctx
	if err := s.settings.SetSystemSetting(ctx, "resource_provisioning_enforce", "false", g.f.e.now); err != nil {
		t.Fatal(err)
	}
	if s.ResourceProvisioningEnforce(ctx) {
		t.Fatal("enforce should be off")
	}
	if _, err := s.ContainerAccess(ctx, token("usr_punlink"), "app-one"); !errors.Is(err, ErrContainerNotFound) {
		t.Fatalf("unprovisioned user, enforce off = %v, want not found", err)
	}
	if _, err := s.ContainerAccess(ctx, token("usr_pdirect"), "app-one"); err != nil {
		t.Fatalf("provisioned user, enforce off = %v", err)
	}
}

func TestSetWorkloadContainerResourceGroupsRights(t *testing.T) {
	g := newContainerGrantFixture(t)
	s, ctx, e := g.f.e.svc, g.f.e.ctx, g.f.e
	cid := g.container.ID

	// The workload co-manager manages the container but no resource group.
	_, err := s.SetWorkloadContainerResourceGroups(ctx, g.wlCM, cid, []string{g.rgLinked.ID, g.rgUnlinked.ID})
	if !errors.Is(err, ErrResourceGroupNotFound) {
		t.Fatalf("add without the group right = %v, want ErrResourceGroupNotFound", err)
	}
	if ids, _ := e.routes.ResourceGroupContainers(ctx, g.rgUnlinked.ID); len(ids) != 0 {
		t.Fatalf("a link was written despite the refusal: %v", ids)
	}
	// Removal needs the group right too.
	if _, err := s.SetWorkloadContainerResourceGroups(ctx, g.wlCM, cid, nil); !errors.Is(err, ErrResourceGroupNotFound) {
		t.Fatalf("remove without the group right = %v, want ErrResourceGroupNotFound", err)
	}
	if ids, _ := e.routes.ResourceGroupContainers(ctx, g.rgLinked.ID); !slices.Equal(ids, []string{cid}) {
		t.Fatalf("link was removed despite the refusal: %v", ids)
	}
	// Unknown group is the same answer as a stranger's.
	if _, err := s.SetWorkloadContainerResourceGroups(ctx, g.wlCM, cid, []string{"rgrp_ghost"}); !errors.Is(err, ErrResourceGroupNotFound) {
		t.Fatalf("unknown group = %v", err)
	}
	// A caller without the container right learns nothing about the groups.
	if _, err := s.SetWorkloadContainerResourceGroups(ctx, g.f.stranger, cid, []string{g.rgUnlinked.ID}); !errors.Is(err, ErrContainerNotFound) {
		t.Fatalf("stranger = %v, want ErrContainerNotFound", err)
	}
	// System scope manages both: replace the set.
	dto, err := s.SetWorkloadContainerResourceGroups(ctx, g.f.system, cid, []string{g.rgUnlinked.ID})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(dto.ResourceGroupIDs, []string{g.rgUnlinked.ID}) {
		t.Fatalf("resource_group_ids = %v", dto.ResourceGroupIDs)
	}
	if ids, _ := e.routes.ResourceGroupContainers(ctx, g.rgLinked.ID); len(ids) != 0 {
		t.Fatalf("old link still present: %v", ids)
	}
}

func TestSetResourceGroupContainersRightsAndCandidates(t *testing.T) {
	g := newContainerGrantFixture(t)
	s, ctx, e := g.f.e.svc, g.f.e.ctx, g.f.e
	cid := g.container.ID

	// A resource-group manager without the workload right on the server cannot add.
	rgMgr := token("usr_rgmgr", "admin")
	e.createUser("usr_rgmgr", "admin")
	e.mustAddMembers(g.f.system, g.f.sg.ID, "usr_rgmgr")
	e.mustAddMembers(g.f.agOwner, g.f.ag.ID, "usr_rgmgr")
	if err := e.routes.SetResourceGroupAdminGroup(ctx, g.rgUnlinked.ID, g.f.ag.ID); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.PromoteManager(ctx, g.f.agOwner, g.f.ag.ID, "usr_rgmgr", ManagerPermissions{}); err != nil {
		t.Fatal(err)
	}
	if err := e.dir.SetUserGroupManagerPermissions(ctx, g.f.ag.ID, store.UserGroupManagerPerm{UserID: "usr_rgmgr", CanManageResources: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetResourceGroupContainers(ctx, rgMgr, g.rgUnlinked.ID, []string{cid}); !errors.Is(err, ErrContainerNotFound) {
		t.Fatalf("add without the server right = %v, want ErrContainerNotFound", err)
	}
	if ids, _ := e.routes.ResourceGroupContainers(ctx, g.rgUnlinked.ID); len(ids) != 0 {
		t.Fatalf("link written despite the refusal: %v", ids)
	}
	if _, err := s.SetResourceGroupContainers(ctx, g.f.stranger, g.rgUnlinked.ID, nil); !errors.Is(err, ErrResourceGroupNotFound) {
		t.Fatalf("stranger = %v, want ErrResourceGroupNotFound", err)
	}
	if _, err := s.SetResourceGroupContainers(ctx, g.f.system, g.rgUnlinked.ID, []string{"ctr_ghost"}); !errors.Is(err, ErrContainerNotFound) {
		t.Fatalf("unknown container = %v", err)
	}
	// System scope links it; the group manager can then drop it (removal needs only the group).
	dto, err := s.SetResourceGroupContainers(ctx, g.f.system, g.rgUnlinked.ID, []string{cid})
	if err != nil || !slices.Equal(dto.ContainerIDs, []string{cid}) {
		t.Fatalf("link = %+v %v", dto, err)
	}
	dto, err = s.SetResourceGroupContainers(ctx, rgMgr, g.rgUnlinked.ID, nil)
	if err != nil || len(dto.ContainerIDs) != 0 {
		t.Fatalf("manager drop = %+v %v", dto, err)
	}

	// Candidates: the workload co-manager sees the container but needs the group right first.
	if _, err := s.ResourceGroupContainerCandidates(ctx, g.wlCM, g.rgUnlinked.ID); !errors.Is(err, ErrResourceGroupNotFound) {
		t.Fatalf("candidates without the group right = %v", err)
	}
	cands, err := s.ResourceGroupContainerCandidates(ctx, g.f.system, g.rgUnlinked.ID)
	if err != nil || len(cands) != 1 || cands[0].ID != cid {
		t.Fatalf("system candidates = %+v %v", cands, err)
	}
	if cands, err := s.ResourceGroupContainerCandidates(ctx, rgMgr, g.rgUnlinked.ID); err != nil || len(cands) != 0 {
		t.Fatalf("rg manager without a server right sees %+v %v", cands, err)
	}
}

func TestResourceGroupDTOCarriesContainerIDs(t *testing.T) {
	g := newContainerGrantFixture(t)
	s, ctx := g.f.e.svc, g.f.e.ctx
	dto, err := s.resourceGroupDTO(ctx, g.rgLinked)
	if err != nil || !slices.Equal(dto.ContainerIDs, []string{g.container.ID}) {
		t.Fatalf("linked group = %+v %v", dto.ContainerIDs, err)
	}
	dto, err = s.resourceGroupDTO(ctx, g.rgUnlinked)
	if err != nil || dto.ContainerIDs == nil || len(dto.ContainerIDs) != 0 {
		t.Fatalf("unlinked group ContainerIDs = %#v %v, want empty non-nil", dto.ContainerIDs, err)
	}
	setWorkloadModule(t, s, false)
	dto, err = s.resourceGroupDTO(ctx, g.rgLinked)
	if err != nil || dto.ContainerIDs == nil || len(dto.ContainerIDs) != 0 {
		t.Fatalf("module off ContainerIDs = %#v %v, want empty", dto.ContainerIDs, err)
	}
}
