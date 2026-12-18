// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"errors"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"testing"
)

type accessFixture struct {
	e                                 *groupTestEnv
	system, owner, aiCM, stCM, bothCM auth.Token
	stranger, agOwner                 auth.Token
	sg, ag                            UserGroupDTO
	ai, st, both                      routing.AIServer
}

func (f accessFixture) principals() map[string]auth.Token {
	return map[string]auth.Token{
		"system": f.system, "owner": f.owner, "aiCM": f.aiCM,
		"stCM": f.stCM, "bothCM": f.bothCM, "stranger": f.stranger,
	}
}

func newAccessFixture(t *testing.T) accessFixture {
	t.Helper()
	e := newGroupTestEnv(t)
	enableStorageModules(t, e.svc)    // storage roles can only be added while the module is on
	setWorkloadModule(t, e.svc, true) // likewise the workload role
	for _, id := range []string{"usr_s", "usr_owner", "usr_agowner", "usr_ai", "usr_st", "usr_both"} {
		role := "admin"
		if id == "usr_s" {
			role = "system_admin"
		}
		e.createUser(id, role)
	}
	e.createUser("usr_stranger", "user")
	sysAdmin := token("usr_s", "system", "admin")
	agOwner := token("usr_agowner", "admin")
	sg := e.mustCreateGroup(sysAdmin, CreateGroupInput{Tier: store.GroupTierSystem, Name: "SG"})
	e.mustAddMembers(sysAdmin, sg.ID, "usr_owner", "usr_agowner", "usr_ai", "usr_st", "usr_both")
	ag := e.mustCreateGroup(agOwner, CreateGroupInput{Tier: store.GroupTierAdmin, Name: "AG", ParentGroupID: sg.ID})
	e.mustAddMembers(agOwner, ag.ID, "usr_ai", "usr_st", "usr_both")
	promote := func(uid string, servers, storage bool) {
		if err := e.svc.PromoteManager(e.ctx, agOwner, ag.ID, uid, ManagerPermissions{CanManageServers: servers}); err != nil {
			t.Fatalf("promote %s: %v", uid, err)
		}
		if err := e.dir.SetUserGroupManagerPermissions(e.ctx, ag.ID, store.UserGroupManagerPerm{
			UserID: uid, CanManageServers: servers, CanManageStorageServers: storage,
		}); err != nil {
			t.Fatalf("perms %s: %v", uid, err)
		}
	}
	promote("usr_ai", true, false)
	promote("usr_st", false, true)
	promote("usr_both", true, true)

	mk := func(id string, roles []string) routing.AIServer {
		srv := mustCreateAIServer(t, e, routing.AIServer{ID: id, Name: id, Roles: roles})
		if err := e.routes.SetServerOwners(e.ctx, id, []string{"usr_owner"}); err != nil {
			t.Fatal(err)
		}
		if err := e.routes.SetServerAdminGroup(e.ctx, id, ag.ID); err != nil {
			t.Fatal(err)
		}
		return srv
	}
	return accessFixture{
		e: e, system: sysAdmin, owner: token("usr_owner", "admin"),
		aiCM: token("usr_ai", "admin"), stCM: token("usr_st", "admin"), bothCM: token("usr_both", "admin"),
		stranger: token("usr_stranger"), agOwner: agOwner, sg: sg, ag: ag,
		ai:   mk("srv_ai", []string{routing.ServerRoleAI}),
		st:   mk("srv_st", []string{routing.ServerRoleStorage}),
		both: mk("srv_both", []string{routing.ServerRoleAI, routing.ServerRoleStorage}),
	}
}

func listIDs(t *testing.T, resp ServerListResponse, err error) map[string]bool {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]bool{}
	for _, d := range resp.Data {
		out[d.ID] = true
	}
	return out
}

func wantErr(t *testing.T, what string, got, want error) {
	t.Helper()
	if !errors.Is(got, want) && got != want {
		t.Fatalf("%s = %v, want %v", what, got, want)
	}
}

func TestAIOnlyServerAuthorizationUnchanged(t *testing.T) {
	f := newAccessFixture(t)
	pass := map[string]bool{"system": true, "owner": true, "aiCM": true, "bothCM": true}
	for name, p := range f.principals() {
		var want error
		if !pass[name] {
			want = ErrServerNotFound
		}
		_, err := f.e.svc.authorizeServer(f.e.ctx, p, f.ai.ID)
		wantErr(t, name+" authorizeServer", err, want)
		_, err = f.e.svc.authorizeServerInfra(f.e.ctx, p, f.ai.ID)
		wantErr(t, name+" infra", err, want)
		_, err = f.e.svc.authorizeServerView(f.e.ctx, p, f.ai.ID)
		wantErr(t, name+" view", err, want)
		_, err = f.e.svc.authorizeStorageServer(f.e.ctx, p, f.ai.ID)
		wantErr(t, name+" storage", err, ErrServerNotFound)
		ids := listOf(t)(mustList(f, p))
		if ids[f.ai.ID] != pass[name] {
			t.Fatalf("%s ListServers contains ai server = %v, want %v", name, ids[f.ai.ID], pass[name])
		}
	}
}

func listOf(t *testing.T) func(ServerListResponse, error) map[string]bool {
	return func(r ServerListResponse, err error) map[string]bool { return listIDs(t, r, err) }
}

func mustList(f accessFixture, p auth.Token) (ServerListResponse, error) {
	return f.e.svc.ListServers(f.e.ctx, p)
}

func TestDualRoleServerInfraNeedsBothRights(t *testing.T) {
	f := newAccessFixture(t)
	s, ctx := f.e.svc, f.e.ctx
	id := f.both.ID
	_, err := s.authorizeServer(ctx, f.aiCM, id)
	wantErr(t, "aiCM authorizeServer", err, nil)
	_, err = s.authorizeServerView(ctx, f.aiCM, id)
	wantErr(t, "aiCM view", err, nil)
	_, err = s.authorizeServerInfra(ctx, f.aiCM, id)
	wantErr(t, "aiCM infra", err, ErrServerRoleRightMissing)
	_, err = s.authorizeStorageServer(ctx, f.aiCM, id)
	wantErr(t, "aiCM storage", err, ErrServerNotFound)
	_, err = s.authorizeServerInfra(ctx, f.stCM, id)
	wantErr(t, "stCM infra", err, ErrServerRoleRightMissing)
	for _, p := range []auth.Token{f.bothCM, f.owner, f.system} {
		for _, gate := range []func() error{
			func() error { _, err := s.authorizeServer(ctx, p, id); return err },
			func() error { _, err := s.authorizeStorageServer(ctx, p, id); return err },
			func() error { _, err := s.authorizeServerView(ctx, p, id); return err },
			func() error { _, err := s.authorizeServerInfra(ctx, p, id); return err },
		} {
			wantErr(t, "privileged gate", gate(), nil)
		}
	}
	_, err = s.authorizeServerInfra(ctx, f.stranger, id)
	wantErr(t, "stranger infra", err, ErrServerNotFound)
}

func TestStorageOnlyServerHiddenFromAISide(t *testing.T) {
	f := newAccessFixture(t)
	s, ctx := f.e.svc, f.e.ctx
	storageSide := map[string]bool{"system": true, "owner": true, "stCM": true, "bothCM": true}
	for name, p := range f.principals() {
		_, err := s.authorizeServer(ctx, p, f.st.ID)
		wantErr(t, name+" authorizeServer", err, ErrServerNotFound)
		if listOf(t)(mustList(f, p))[f.st.ID] {
			t.Fatalf("%s sees the storage-only server in ListServers", name)
		}
		got := listOf(t)(s.ListStorageServers(ctx, p))
		if got[f.st.ID] != storageSide[name] {
			t.Fatalf("%s ListStorageServers storage-only = %v, want %v", name, got[f.st.ID], storageSide[name])
		}
		if got[f.ai.ID] {
			t.Fatalf("%s sees the ai-only server in ListStorageServers", name)
		}
	}
}

func TestStorageRightNeverGrantsAISide(t *testing.T) {
	f := newAccessFixture(t)
	for _, id := range []string{f.ai.ID, f.both.ID} {
		_, err := f.e.svc.authorizeServer(f.e.ctx, f.stCM, id)
		wantErr(t, "stCM authorizeServer "+id, err, ErrServerNotFound)
	}
	if listOf(t)(mustList(f, f.stCM))[f.both.ID] {
		t.Fatal("storage-only co-manager lists the dual server on the AI side")
	}
}

func TestServerRightNeverGrantsStorageSide(t *testing.T) {
	f := newAccessFixture(t)
	for _, id := range []string{f.st.ID, f.both.ID} {
		_, err := f.e.svc.authorizeStorageServer(f.e.ctx, f.aiCM, id)
		wantErr(t, "aiCM authorizeStorageServer "+id, err, ErrServerNotFound)
	}
	if listOf(t)(f.e.svc.ListStorageServers(f.e.ctx, f.aiCM))[f.both.ID] {
		t.Fatal("AI co-manager lists the dual server on the storage side")
	}
}

func TestInfraCallersUseInfraGate(t *testing.T) {
	f := newAccessFixture(t)
	s, ctx := f.e.svc, f.e.ctx
	id := f.both.ID
	_, err := s.GenerateAgentToken(ctx, f.aiCM, id)
	wantErr(t, "GenerateAgentToken", err, ErrServerRoleRightMissing)
	err = s.RevokeAgentToken(ctx, f.aiCM, id)
	wantErr(t, "RevokeAgentToken", err, ErrServerRoleRightMissing)
	_, err = s.DeleteServer(ctx, f.aiCM, id, false)
	wantErr(t, "DeleteServer", err, ErrServerRoleRightMissing)
	_, err = s.SetServerAdminGroups(ctx, f.aiCM, id, nil)
	wantErr(t, "SetServerAdminGroups", err, ErrServerRoleRightMissing)
	_, err = s.GetServer(ctx, f.aiCM, id)
	wantErr(t, "GetServer", err, nil)
	_, _, err = s.ServerHardware(ctx, f.aiCM, id)
	wantErr(t, "ServerHardware", err, nil)
	_, err = s.AgentTokenStatus(ctx, f.aiCM, id)
	wantErr(t, "AgentTokenStatus", err, nil)
}

// addWorkloadFixture adds co-managers of the admin group with exactly the
// given flags and workload-carrying servers, on top of the access fixture.
func addWorkloadFixture(t *testing.T, f accessFixture) (wlCM, wlServerCM, wlAI auth.Token, wl, aiWl routing.AIServer) {
	t.Helper()
	e := f.e
	for _, id := range []string{"usr_wl", "usr_wlsrv"} {
		e.createUser(id, "admin")
	}
	e.mustAddMembers(f.system, f.sg.ID, "usr_wl", "usr_wlsrv")
	e.mustAddMembers(f.agOwner, f.ag.ID, "usr_wl", "usr_wlsrv")
	for uid, perm := range map[string]store.UserGroupManagerPerm{
		"usr_wl":    {CanManageWorkloadServers: true},
		"usr_wlsrv": {CanManageServers: true, CanManageWorkloadServers: true},
	} {
		if err := e.svc.PromoteManager(e.ctx, f.agOwner, f.ag.ID, uid, ManagerPermissions{}); err != nil {
			t.Fatalf("promote %s: %v", uid, err)
		}
		perm.UserID = uid
		if err := e.dir.SetUserGroupManagerPermissions(e.ctx, f.ag.ID, perm); err != nil {
			t.Fatalf("perms %s: %v", uid, err)
		}
	}
	mk := func(id string, roles []string) routing.AIServer {
		srv := mustCreateAIServer(t, e, routing.AIServer{ID: id, Name: id, Roles: roles})
		if err := e.routes.SetServerOwners(e.ctx, id, []string{"usr_owner"}); err != nil {
			t.Fatal(err)
		}
		if err := e.routes.SetServerAdminGroup(e.ctx, id, f.ag.ID); err != nil {
			t.Fatal(err)
		}
		return srv
	}
	wl = mk("srv_wl", []string{routing.ServerRoleWorkload})
	aiWl = mk("srv_aiwl", []string{routing.ServerRoleAI, routing.ServerRoleWorkload})
	return token("usr_wl", "admin"), token("usr_wlsrv", "admin"), f.aiCM, wl, aiWl
}

func TestAuthorizeWorkloadServer(t *testing.T) {
	f := newAccessFixture(t)
	wlCM, _, _, wl, _ := addWorkloadFixture(t, f)
	s, ctx := f.e.svc, f.e.ctx
	srv, err := s.authorizeWorkloadServer(ctx, wlCM, wl.ID)
	wantErr(t, "workload co-manager", err, nil)
	if srv.ID != wl.ID {
		t.Fatalf("server = %q, want %q", srv.ID, wl.ID)
	}
	for name, p := range map[string]auth.Token{"owner": f.owner, "system": f.system} {
		_, err = s.authorizeWorkloadServer(ctx, p, wl.ID)
		wantErr(t, name, err, nil)
	}
	// No workload flag: AI, storage and both-flag co-managers and strangers.
	for name, p := range map[string]auth.Token{"aiCM": f.aiCM, "stCM": f.stCM, "bothCM": f.bothCM, "stranger": f.stranger} {
		_, err = s.authorizeWorkloadServer(ctx, p, wl.ID)
		wantErr(t, name+" without the workload flag", err, ErrServerNotFound)
	}
	// An ai-only server is not a workload server for anyone, system included.
	for name, p := range f.principals() {
		_, err = s.authorizeWorkloadServer(ctx, p, f.ai.ID)
		wantErr(t, name+" on ai-only server", err, ErrServerNotFound)
	}
	_, err = s.authorizeWorkloadServer(ctx, wlCM, f.ai.ID)
	wantErr(t, "workload co-manager on ai-only server", err, ErrServerNotFound)
	_, err = s.authorizeWorkloadServer(ctx, wlCM, "srv_missing")
	wantErr(t, "unknown id", err, ErrServerNotFound)
}

func TestAuthorizeServerInfraDualRoleWorkload(t *testing.T) {
	f := newAccessFixture(t)
	wlCM, bothWL, _, _, aiWl := addWorkloadFixture(t, f)
	s, ctx := f.e.svc, f.e.ctx
	_, err := s.authorizeServerInfra(ctx, f.aiCM, aiWl.ID)
	wantErr(t, "ai right only", err, ErrServerRoleRightMissing)
	_, err = s.authorizeServerInfra(ctx, wlCM, aiWl.ID)
	wantErr(t, "workload right only", err, ErrServerRoleRightMissing)
	_, err = s.authorizeServerInfra(ctx, bothWL, aiWl.ID)
	wantErr(t, "both rights", err, nil)
	for name, p := range map[string]auth.Token{"owner": f.owner, "system": f.system} {
		_, err = s.authorizeServerInfra(ctx, p, aiWl.ID)
		wantErr(t, name, err, nil)
	}
	_, err = s.authorizeServerInfra(ctx, f.stCM, aiWl.ID)
	wantErr(t, "no matching right", err, ErrServerNotFound)
	_, err = s.authorizeServerInfra(ctx, f.stranger, aiWl.ID)
	wantErr(t, "stranger", err, ErrServerNotFound)
}

func TestAuthorizeServerViewWorkloadSide(t *testing.T) {
	f := newAccessFixture(t)
	wlCM, _, _, wl, aiWl := addWorkloadFixture(t, f)
	s, ctx := f.e.svc, f.e.ctx
	for _, id := range []string{wl.ID, aiWl.ID} {
		_, err := s.authorizeServerView(ctx, wlCM, id)
		wantErr(t, "workload right sees "+id, err, nil)
	}
	_, err := s.authorizeServerView(ctx, wlCM, f.ai.ID)
	wantErr(t, "workload right on ai-only server", err, ErrServerNotFound)
	_, err = s.authorizeServerView(ctx, f.aiCM, wl.ID)
	wantErr(t, "ai right on workload-only server", err, ErrServerNotFound)
	// The workload right never grants the AI or storage side.
	_, err = s.authorizeServer(ctx, wlCM, aiWl.ID)
	wantErr(t, "workload right authorizeServer", err, ErrServerNotFound)
}

func TestWorkloadManagedServers(t *testing.T) {
	f := newAccessFixture(t)
	wlCM, _, _, wl, aiWl := addWorkloadFixture(t, f)
	s, ctx := f.e.svc, f.e.ctx
	ids := func(p auth.Token) map[string]bool {
		servers, err := s.workloadManagedServers(ctx, p)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]bool{}
		for _, srv := range servers {
			out[srv.ID] = true
		}
		return out
	}
	// Role filtering is the caller's job; the set is every server in a group
	// the principal manages on the workload side.
	got := ids(wlCM)
	if !got[wl.ID] || !got[aiWl.ID] {
		t.Fatalf("workload co-manager manages %v, want the workload servers", got)
	}
	if got := ids(f.stranger); len(got) != 0 {
		t.Fatalf("stranger manages %v, want none", got)
	}
	if got := ids(f.aiCM); got[wl.ID] || got[aiWl.ID] {
		t.Fatalf("ai co-manager manages %v on the workload side", got)
	}
	if got := ids(f.system); !got[wl.ID] || !got[f.ai.ID] {
		t.Fatalf("system manages %v, want every server", got)
	}
	if got := ids(f.owner); !got[wl.ID] || !got[aiWl.ID] {
		t.Fatalf("owner manages %v, want the owned servers", got)
	}
}
