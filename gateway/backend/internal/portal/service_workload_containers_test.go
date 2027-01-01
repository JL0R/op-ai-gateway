// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"strings"
	"testing"
	"time"
)

const testContainerImage = "registry.example.test/team/app@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func validContainerRequest(serverID string) WorkloadContainerRequest {
	port := 8080
	return WorkloadContainerRequest{
		Slug: "app-one", Name: "App one", ServerID: serverID, Image: testContainerImage,
		Port: &port, MemoryMB: 256, Mode: routing.WorkloadModeOnDemand,
	}
}

func TestCreateWorkloadContainerValidation(t *testing.T) {
	f := newAccessFixture(t)
	_, _, _, wl, _ := addWorkloadFixture(t, f)
	s, ctx := f.e.svc, f.e.ctx
	s.cipher = newTestCipher(t)

	tests := []struct {
		name string
		edit func(*WorkloadContainerRequest)
		want error
	}{
		{"tag only image", func(r *WorkloadContainerRequest) { r.Image = "nginx:1.27" }, ErrContainerImageDigestRequired},
		{"short digest", func(r *WorkloadContainerRequest) { r.Image = "nginx@sha256:abc" }, ErrContainerImageDigestRequired},
		{"upper case digest", func(r *WorkloadContainerRequest) {
			r.Image = "nginx@sha256:" + strings.Repeat("A", 64)
		}, ErrContainerImageDigestRequired},
		{"bad slug", func(r *WorkloadContainerRequest) { r.Slug = "Bad_Slug" }, ErrContainerSlugInvalid},
		{"one char slug", func(r *WorkloadContainerRequest) { r.Slug = "a" }, ErrContainerSlugInvalid},
		{"on demand without port", func(r *WorkloadContainerRequest) { r.Port = nil }, ErrContainerPortRequiredForOnDemand},
		{"port range", func(r *WorkloadContainerRequest) { r.Port = intPtr(70000) }, ErrContainerPortInvalid},
		{"memory", func(r *WorkloadContainerRequest) { r.MemoryMB = 8 }, ErrContainerMemoryRequired},
		{"mode", func(r *WorkloadContainerRequest) { r.Mode = "sometimes" }, ErrContainerModeInvalid},
		{"env key", func(r *WorkloadContainerRequest) { r.Env = map[string]string{"1BAD": "x"} }, ErrContainerEnvInvalid},
		{"startup timeout", func(r *WorkloadContainerRequest) { r.StartupTimeoutSeconds = 3601 }, ErrContainerTimeoutInvalid},
		{"negative idle", func(r *WorkloadContainerRequest) { r.IdleTimeoutSeconds = -1 }, ErrContainerTimeoutInvalid},
		{"cpu", func(r *WorkloadContainerRequest) { r.CPUMillis = intPtr(0) }, ErrContainerCPUInvalid},
		{"health path", func(r *WorkloadContainerRequest) { r.HealthPath = "healthz" }, ErrContainerHealthPathInvalid},
		{"registry auth not json", func(r *WorkloadContainerRequest) { r.RegistryAuth = strPtr("bot:pat") }, ErrContainerRegistryAuthInvalid},
		{"registry auth token only", func(r *WorkloadContainerRequest) {
			r.RegistryAuth = strPtr(`{"username":"","password":"pat"}`)
		}, ErrContainerRegistryAuthInvalid},
		{"registry auth user only", func(r *WorkloadContainerRequest) {
			r.RegistryAuth = strPtr(`{"username":"bot"}`)
		}, ErrContainerRegistryAuthInvalid},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := validContainerRequest(wl.ID)
			tt.edit(&req)
			if _, err := s.CreateWorkloadContainer(ctx, f.system, req); !errors.Is(err, tt.want) {
				t.Fatalf("err = %v, want %v", err, tt.want)
			}
		})
	}

	dto, err := s.CreateWorkloadContainer(ctx, f.system, validContainerRequest(wl.ID))
	if err != nil {
		t.Fatal(err)
	}
	if dto.IdleTimeoutSeconds != 600 || dto.StartupTimeoutSeconds != 120 || dto.URLPath != "/containers/app-one/" || dto.ServerName != wl.Name {
		t.Fatalf("defaults/dto = %+v", dto)
	}
	if _, err := s.CreateWorkloadContainer(ctx, f.system, validContainerRequest(wl.ID)); !errors.Is(err, ErrContainerSlugTaken) {
		t.Fatalf("duplicate slug = %v", err)
	}
	noPort := validContainerRequest(wl.ID)
	noPort.Slug, noPort.Port, noPort.Mode = "no-port", nil, routing.WorkloadModePinned
	if d, err := s.CreateWorkloadContainer(ctx, f.system, noPort); err != nil || d.URLPath != "" {
		t.Fatalf("no port: %+v %v", d, err)
	}
}

func TestWorkloadContainerRights(t *testing.T) {
	f := newAccessFixture(t)
	wlCM, _, _, a, b0 := addWorkloadFixture(t, f)
	s, ctx := f.e.svc, f.e.ctx
	s.cipher = newTestCipher(t)
	// B: a workload server the workload co-manager does not manage.
	srvB := mustCreateAIServer(t, f.e, routing.AIServer{ID: "srv_wl_b", Name: "B", Roles: []string{routing.ServerRoleWorkload}})

	dto, err := s.CreateWorkloadContainer(ctx, wlCM, validContainerRequest(a.ID))
	if err != nil {
		t.Fatal(err)
	}
	other := validContainerRequest(srvB.ID)
	other.Slug = "app-two"
	if _, err := s.CreateWorkloadContainer(ctx, wlCM, other); !errors.Is(err, ErrServerNotFound) {
		t.Fatalf("create on B = %v, want ErrServerNotFound", err)
	}
	// Moving A -> B needs the right on both.
	move := validContainerRequest(srvB.ID)
	if _, err := s.UpdateWorkloadContainer(ctx, wlCM, dto.ID, move); !errors.Is(err, ErrServerNotFound) {
		t.Fatalf("move to B = %v, want ErrServerNotFound", err)
	}
	move = validContainerRequest(b0.ID)
	moved, err := s.UpdateWorkloadContainer(ctx, wlCM, dto.ID, move)
	if err != nil || moved.ServerID != b0.ID {
		t.Fatalf("move to managed server: %+v %v", moved, err)
	}
	if moved.Slug != "app-one" {
		t.Fatalf("slug changed on update: %q", moved.Slug)
	}
	// Visibility.
	if got, err := s.ListWorkloadContainers(ctx, wlCM); err != nil || len(got) != 1 {
		t.Fatalf("manager list = %+v %v", got, err)
	}
	for name, p := range map[string]auth.Token{"stranger": f.stranger, "aiCM": f.aiCM} {
		got, err := s.ListWorkloadContainers(ctx, p)
		if err != nil || len(got) != 0 {
			t.Fatalf("%s list = %+v %v, want empty", name, got, err)
		}
		if err := s.DeleteWorkloadContainer(ctx, p, dto.ID); !errors.Is(err, ErrContainerNotFound) {
			t.Fatalf("%s delete = %v, want ErrContainerNotFound", name, err)
		}
	}
	if got, _ := s.ListWorkloadContainers(ctx, f.system); len(got) != 1 {
		t.Fatalf("system list = %+v", got)
	}
	if err := s.DeleteWorkloadContainer(ctx, wlCM, "missing"); !errors.Is(err, ErrContainerNotFound) {
		t.Fatalf("unknown id = %v", err)
	}
	// Module off.
	setWorkloadModule(t, s, false)
	if _, err := s.ListWorkloadContainers(ctx, wlCM); !errors.Is(err, ErrWorkloadModuleDisabled) {
		t.Fatalf("list module off = %v", err)
	}
	if _, err := s.CreateWorkloadContainer(ctx, wlCM, validContainerRequest(a.ID)); !errors.Is(err, ErrWorkloadModuleDisabled) {
		t.Fatalf("create module off = %v", err)
	}
	setWorkloadModule(t, s, true)
	if err := s.DeleteWorkloadContainer(ctx, wlCM, dto.ID); err != nil {
		t.Fatal(err)
	}
}

func TestWorkloadContainerSecretsWriteOnly(t *testing.T) {
	f := newAccessFixture(t)
	_, _, _, wl, _ := addWorkloadFixture(t, f)
	s, ctx := f.e.svc, f.e.ctx
	s.cipher = newTestCipher(t)
	req := validContainerRequest(wl.ID)
	req.Env = map[string]string{"PLAIN": "visible"}
	dto, err := s.CreateWorkloadContainer(ctx, f.system, req)
	if err != nil {
		t.Fatal(err)
	}
	const secret = "s3cr3t-value-xyz"
	dto, err = s.SetWorkloadContainerSecrets(ctx, f.system, dto.ID, map[string]string{"API_KEY": secret, "OTHER": "o"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(dto.SecretNames) != 2 || dto.SecretNames[0] != "API_KEY" {
		t.Fatalf("secret names = %v", dto.SecretNames)
	}
	raw, _ := json.Marshal(dto)
	if strings.Contains(string(raw), secret) {
		t.Fatalf("dto leaks the secret: %s", raw)
	}
	stored, err := f.e.routes.WorkloadContainerSecrets(ctx, dto.ID)
	if err != nil || len(stored) != 2 || !strings.HasPrefix(stored[0].Value, "enc:") || strings.Contains(stored[0].Value, secret) {
		t.Fatalf("stored = %+v %v", stored, err)
	}
	// A secret may not shadow a plain env key, nor the reverse.
	if _, err := s.SetWorkloadContainerSecrets(ctx, f.system, dto.ID, map[string]string{"PLAIN": "x"}, nil); !errors.Is(err, ErrContainerEnvInvalid) {
		t.Fatalf("secret over env key = %v", err)
	}
	if _, err := s.SetWorkloadContainerSecrets(ctx, f.system, dto.ID, map[string]string{"bad name": "x"}, nil); !errors.Is(err, ErrContainerEnvInvalid) {
		t.Fatalf("bad secret name = %v", err)
	}
	clash := validContainerRequest(wl.ID)
	clash.Env = map[string]string{"API_KEY": "v"}
	if _, err := s.UpdateWorkloadContainer(ctx, f.system, dto.ID, clash); !errors.Is(err, ErrContainerEnvInvalid) {
		t.Fatalf("env key over secret = %v", err)
	}
	dto, err = s.SetWorkloadContainerSecrets(ctx, f.system, dto.ID, nil, []string{"OTHER"})
	if err != nil || len(dto.SecretNames) != 1 {
		t.Fatalf("clear: %+v %v", dto.SecretNames, err)
	}
	// An update keeps the secrets.
	dto, err = s.UpdateWorkloadContainer(ctx, f.system, dto.ID, validContainerRequest(wl.ID))
	if err != nil || len(dto.SecretNames) != 1 {
		t.Fatalf("update dropped secrets: %+v %v", dto.SecretNames, err)
	}
}

func TestWorkloadContainerRegistryAuthKeepClearSet(t *testing.T) {
	f := newAccessFixture(t)
	_, _, _, wl, _ := addWorkloadFixture(t, f)
	s, ctx := f.e.svc, f.e.ctx
	s.cipher = newTestCipher(t)
	dto, err := s.CreateWorkloadContainer(ctx, f.system, validContainerRequest(wl.ID))
	if err != nil || dto.RegistryAuthSet {
		t.Fatalf("create: %+v %v", dto, err)
	}
	update := func(v *string) WorkloadContainerDTO {
		t.Helper()
		req := validContainerRequest(wl.ID)
		req.RegistryAuth = v
		d, err := s.UpdateWorkloadContainer(ctx, f.system, dto.ID, req)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	const cred = `{"username":"user","password":"pass-123"}`
	if !update(&[]string{cred}[0]).RegistryAuthSet {
		t.Fatal("set did not stick")
	}
	stored, _ := f.e.routes.WorkloadContainer(ctx, dto.ID)
	if !strings.HasPrefix(stored.RegistryAuth, "enc:") || strings.Contains(stored.RegistryAuth, cred) {
		t.Fatalf("stored = %q", stored.RegistryAuth)
	}
	if !update(nil).RegistryAuthSet {
		t.Fatal("nil must keep")
	}
	if update(&[]string{""}[0]).RegistryAuthSet {
		t.Fatal("empty must clear")
	}
}

func TestWorkloadContainerAdminState(t *testing.T) {
	f := newAccessFixture(t)
	_, _, _, wl, _ := addWorkloadFixture(t, f)
	s, ctx := f.e.svc, f.e.ctx
	s.cipher = newTestCipher(t)
	dto, err := s.CreateWorkloadContainer(ctx, f.system, validContainerRequest(wl.ID))
	if err != nil {
		t.Fatal(err)
	}
	for action, want := range map[string]string{
		"start": routing.WorkloadAdminForceRunning, "stop": routing.WorkloadAdminForceStopped, "reset": "",
	} {
		got, err := s.SetWorkloadContainerAdminState(ctx, f.system, dto.ID, action)
		if err != nil || got.AdminState != want {
			t.Fatalf("%s: %q %v, want %q", action, got.AdminState, err, want)
		}
	}
	if _, err := s.SetWorkloadContainerAdminState(ctx, f.system, dto.ID, "pause"); !errors.Is(err, ErrContainerActionInvalid) {
		t.Fatalf("bad action = %v", err)
	}
	// An update keeps the admin state.
	if _, err := s.SetWorkloadContainerAdminState(ctx, f.system, dto.ID, "stop"); err != nil {
		t.Fatal(err)
	}
	got, err := s.UpdateWorkloadContainer(ctx, f.system, dto.ID, validContainerRequest(wl.ID))
	if err != nil || got.AdminState != routing.WorkloadAdminForceStopped {
		t.Fatalf("update changed admin state: %q %v", got.AdminState, err)
	}
}

func TestWorkloadContainerGatewayState(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	reader := fakeAgentPresenceReader{reporting: map[string]bool{"on": true}}
	svc, routes := newAgentStatusTestService(t, now, reader)
	ctx := context.Background()
	mk := func(id string, roles []string) routing.AIServer {
		srv := routing.AIServer{ID: id, Name: id, Domain: id + ".example.test", Status: routing.ServerStatusActive, Roles: roles, CreatedAt: now, UpdatedAt: now}
		if err := routes.CreateAIServer(ctx, srv); err != nil {
			t.Fatal(err)
		}
		return srv
	}
	wlRole := []string{routing.ServerRoleWorkload}
	docker := []routing.WorkloadKind{{Kind: "docker"}}
	usable := &WorkloadCaps{Docker: &WorkloadKindCaps{Allowed: true, Available: true}}
	tests := []struct {
		name       string
		roles      []string
		kinds      []routing.WorkloadKind
		features   []string
		caps       *WorkloadCaps
		wantState  string
		wantReason string
	}{
		{"no role", []string{routing.ServerRoleAI}, nil, nil, nil, "server_missing_role", ""},
		{"docker not enabled", wlRole, nil, nil, nil, "docker_not_enabled", ""},
		{"offline", wlRole, docker, nil, nil, "agent_offline", ""},
		{"unsupported", wlRole, docker, []string{AgentFeatureWorkloadRole}, usable, "agent_unsupported", ""},
		{"not usable", wlRole, docker, []string{AgentFeatureWorkloadDocker}, &WorkloadCaps{Docker: &WorkloadKindCaps{Allowed: true, Reason: "docker_no_access"}}, "docker_not_usable", "docker_no_access"},
		{"no caps", wlRole, docker, []string{AgentFeatureWorkloadDocker}, nil, "docker_not_usable", "not_allowed"},
		{"unknown", wlRole, docker, []string{AgentFeatureWorkloadDocker}, usable, "unknown", ""},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			id := "srv" + string(rune('a'+i))
			srv := mk(id, tt.roles)
			if tt.kinds != nil {
				if err := routes.ReplaceWorkloadKinds(ctx, id, tt.kinds); err != nil {
					t.Fatal(err)
				}
			}
			online := tt.name != "offline"
			reader.reporting[id] = online
			if online {
				svc.agentFeatures = fakeAgentFeatures{id: tt.features}
			} else {
				svc.agentFeatures = fakeAgentFeatures{}
			}
			svc.NoteWorkloadCaps(id, tt.caps)
			state, reason, err := svc.workloadContainerGatewayState(ctx, srv, routing.WorkloadIsolationContainer, nil, false)
			if err != nil || state != tt.wantState || reason != tt.wantReason {
				t.Fatalf("state = %q/%q err=%v, want %q/%q", state, reason, err, tt.wantState, tt.wantReason)
			}
		})
	}
}

func TestWorkloadContainerEffectiveStatePrecedence(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	code := 137
	since := now.Add(-time.Hour)
	reader := fakeAgentPresenceReader{reporting: map[string]bool{}}
	svc, routes := newAgentStatusTestService(t, now, reader)
	ctx := context.Background()
	wlRole := []string{routing.ServerRoleWorkload}
	docker := []routing.WorkloadKind{{Kind: "docker"}}
	usable := &WorkloadKindCaps{Allowed: true, Available: true}
	report := func(k *WorkloadKindCaps, st *WorkloadContainerStatus) *WorkloadCaps {
		caps := &WorkloadCaps{Docker: k}
		if st != nil {
			caps.Containers = []WorkloadContainerStatus{*st}
		}
		return caps
	}
	crashed := &WorkloadContainerStatus{ID: "ctr_1", State: "crashed", Reason: "oom_killed", Since: since, Restarts: 3, ExitCode: &code, MemoryBytes: 4096}
	notPermitted := &WorkloadContainerStatus{ID: "ctr_1", State: "not_permitted", Reason: "image_not_allowed"}
	tests := []struct {
		name       string
		roles      []string
		kinds      []routing.WorkloadKind
		online     bool
		features   []string
		caps       *WorkloadCaps
		wantState  string
		wantReason string
	}{
		{"missing role wins over a report", []string{routing.ServerRoleAI}, nil, true, []string{AgentFeatureWorkloadDocker}, report(usable, crashed), "server_missing_role", ""},
		{"docker not enabled wins over a report", wlRole, nil, true, []string{AgentFeatureWorkloadDocker}, report(usable, crashed), "docker_not_enabled", ""},
		{"agent offline wins over a report", wlRole, docker, false, nil, report(usable, crashed), "agent_offline", ""},
		{"agent unsupported wins over a report", wlRole, docker, true, []string{AgentFeatureWorkloadRole}, report(usable, crashed), "agent_unsupported", ""},
		{"docker not usable wins over a report", wlRole, docker, true, []string{AgentFeatureWorkloadDocker}, report(&WorkloadKindCaps{Allowed: true, Reason: "docker_no_access"}, crashed), "docker_not_usable", "docker_no_access"},
		{"not permitted agent state", wlRole, docker, true, []string{AgentFeatureWorkloadDocker}, report(usable, notPermitted), "not_permitted", "image_not_allowed"},
		{"agent state", wlRole, docker, true, []string{AgentFeatureWorkloadDocker}, report(usable, crashed), "crashed", "oom_killed"},
		{"agent omitted the container", wlRole, docker, true, []string{AgentFeatureWorkloadDocker}, report(usable, nil), "unknown", ""},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			id := "srv" + string(rune('a'+i))
			srv := routing.AIServer{ID: id, Name: id, Domain: id + ".example.test", Status: routing.ServerStatusActive, Roles: tt.roles, CreatedAt: now, UpdatedAt: now}
			if err := routes.CreateAIServer(ctx, srv); err != nil {
				t.Fatal(err)
			}
			if tt.kinds != nil {
				if err := routes.ReplaceWorkloadKinds(ctx, id, tt.kinds); err != nil {
					t.Fatal(err)
				}
			}
			reader.reporting[id] = tt.online
			svc.agentFeatures = fakeAgentFeatures{id: tt.features}
			svc.NoteWorkloadCaps(id, tt.caps)
			c := routing.WorkloadContainer{
				ID: "ctr_1", Slug: "app", Name: "app", ServerID: id, Image: testContainerImage, MemoryMB: 64, Mode: routing.WorkloadModePinned,
				IdleTimeoutSeconds: 1, StartupTimeoutSeconds: 1, CreatedAt: now, UpdatedAt: now,
			}
			dto, err := svc.workloadContainerDTO(ctx, token("usr_s", "system", "admin"), c, nil, false, nil)
			if err != nil || dto.State != tt.wantState || dto.Reason != tt.wantReason {
				t.Fatalf("state = %q/%q err=%v, want %q/%q", dto.State, dto.Reason, err, tt.wantState, tt.wantReason)
			}
			if tt.wantState == "crashed" && (dto.Since == nil || !dto.Since.Equal(since) || dto.Restarts != 3 || dto.ExitCode == nil || *dto.ExitCode != 137 || dto.MemoryBytes != 4096) {
				t.Fatalf("agent fields not merged: %+v", dto)
			}
			if tt.wantState != "crashed" && tt.wantState != "not_permitted" && (dto.Since != nil || dto.Restarts != 0 || dto.ExitCode != nil || dto.MemoryBytes != 0) {
				t.Fatalf("agent fields leaked into a gateway state: %+v", dto)
			}
		})
	}
}

func TestWorkloadContainerDTOMergesAgentStatus(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	reader := fakeAgentPresenceReader{reporting: map[string]bool{"srv": true}}
	svc, routes := newAgentStatusTestService(t, now, reader)
	ctx := context.Background()
	srv := routing.AIServer{ID: "srv", Name: "srv", Domain: "srv.example.test", Status: routing.ServerStatusActive, Roles: []string{routing.ServerRoleWorkload}, CreatedAt: now, UpdatedAt: now}
	if err := routes.CreateAIServer(ctx, srv); err != nil {
		t.Fatal(err)
	}
	if err := routes.ReplaceWorkloadKinds(ctx, "srv", []routing.WorkloadKind{{Kind: "docker"}}); err != nil {
		t.Fatal(err)
	}
	svc.agentFeatures = fakeAgentFeatures{"srv": {AgentFeatureWorkloadDocker}}
	c := routing.WorkloadContainer{
		ID: "ctr_1", Slug: "app", Name: "app", ServerID: "srv", Image: testContainerImage, MemoryMB: 64, Mode: routing.WorkloadModePinned,
		IdleTimeoutSeconds: 1, StartupTimeoutSeconds: 1, CreatedAt: now, UpdatedAt: now,
	}
	if err := routes.CreateWorkloadContainer(ctx, c); err != nil {
		t.Fatal(err)
	}
	svc.NoteWorkloadCaps("srv", &WorkloadCaps{
		Docker:     &WorkloadKindCaps{Allowed: true, Available: true},
		Containers: []WorkloadContainerStatus{{ID: "ctr_1", State: "running", Restarts: 2}},
	})
	dto, err := svc.workloadContainerDTO(ctx, token("usr_s", "system", "admin"), c, nil, false, nil)
	if err != nil || dto.State != "running" || dto.Restarts != 2 {
		t.Fatalf("dto = %q restarts=%d err=%v", dto.State, dto.Restarts, err)
	}
	svc.NoteWorkloadCaps("srv", &WorkloadCaps{Docker: &WorkloadKindCaps{Allowed: true, Available: true}})
	if dto, err = svc.workloadContainerDTO(ctx, token("usr_s", "system", "admin"), c, nil, false, nil); err != nil || dto.State != "unknown" {
		t.Fatalf("unreported = %q err=%v", dto.State, err)
	}
}

// TestWorkloadContainerDTOSyncAndLeaseHolder: the DTO carries the agent's sync
// code and, for a volume_leased start, who holds the volume's lease. A server
// holder is named only for a caller who may see that server; everyone else
// gets a neutral holder. A gateway restore is its own kind, and an id the
// gateway does not know is shown (as itself) to system admins only.
func TestWorkloadContainerDTOSyncAndLeaseHolder(t *testing.T) {
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	reader := fakeAgentPresenceReader{reporting: map[string]bool{"srv": true}}
	svc, routes := newAgentStatusTestService(t, now, reader)
	ctx := context.Background()
	for _, srv := range []routing.AIServer{
		{ID: "srv", Name: "new host", Domain: "srv.example.test", Status: routing.ServerStatusActive, Roles: []string{routing.ServerRoleWorkload}, CreatedAt: now, UpdatedAt: now},
		{ID: "srv_old", Name: "old host", Domain: "old.example.test", Status: routing.ServerStatusActive, Roles: []string{routing.ServerRoleWorkload}, CreatedAt: now, UpdatedAt: now},
	} {
		if err := routes.CreateAIServer(ctx, srv); err != nil {
			t.Fatal(err)
		}
	}
	// usr_owner manages the container's server only; usr_admin manages both.
	if err := routes.SetServerOwners(ctx, "srv", []string{"usr_owner", "usr_admin"}); err != nil {
		t.Fatal(err)
	}
	if err := routes.SetServerOwners(ctx, "srv_old", []string{"usr_admin"}); err != nil {
		t.Fatal(err)
	}
	if err := routes.ReplaceWorkloadKinds(ctx, "srv", []routing.WorkloadKind{{Kind: "docker"}}); err != nil {
		t.Fatal(err)
	}
	svc.agentFeatures = fakeAgentFeatures{"srv": {AgentFeatureWorkloadDocker}}
	c := routing.WorkloadContainer{
		ID: "ctr_1", Slug: "app", Name: "app", ServerID: "srv", Image: testContainerImage, MemoryMB: 64, Mode: routing.WorkloadModePinned,
		IdleTimeoutSeconds: 1, StartupTimeoutSeconds: 1, CreatedAt: now, UpdatedAt: now,
	}
	if err := routes.CreateWorkloadContainer(ctx, c); err != nil {
		t.Fatal(err)
	}
	system, coManager, bothOwner := token("usr_s", "system", "admin"), token("usr_owner", "admin"), token("usr_admin", "admin")
	report := func(principal auth.Token, st WorkloadContainerStatus) WorkloadContainerDTO {
		t.Helper()
		svc.NoteWorkloadCaps("srv", &WorkloadCaps{Docker: &WorkloadKindCaps{Allowed: true, Available: true}, Containers: []WorkloadContainerStatus{st}})
		dto, err := svc.workloadContainerDTO(ctx, principal, c, nil, false, nil)
		if err != nil {
			t.Fatal(err)
		}
		return dto
	}
	leased := func(holder string) WorkloadContainerStatus {
		return WorkloadContainerStatus{ID: "ctr_1", State: "backoff", Reason: "volume_leased", LeaseHolderServer: holder}
	}
	if dto := report(system, WorkloadContainerStatus{ID: "ctr_1", State: "stopping", Reason: "image_not_allowed", Sync: "sync.final_push_failed"}); dto.State != "stopping" ||
		dto.Reason != "image_not_allowed" || dto.Sync != "sync.final_push_failed" || dto.LeaseHolderServerName != "" || dto.LeaseHolderKind != "" {
		t.Fatalf("failing final push: %+v", dto)
	}
	for _, tc := range []struct {
		name, holder string
		principal    auth.Token
		wantName     string
		wantKind     string
	}{
		{"visible server, system", "srv_old", system, "old host", leaseHolderKindServer},
		{"visible server, owner of both", "srv_old", bothOwner, "old host", leaseHolderKindServer},
		{"invisible server", "srv_old", coManager, "", leaseHolderKindOther},
		{"restore, system", RestoreLeaseHolderServer, system, "", leaseHolderKindRestore},
		{"restore, co-manager", RestoreLeaseHolderServer, coManager, "", leaseHolderKindRestore},
		{"unknown id, system", "srv_gone", system, "srv_gone", leaseHolderKindOther},
		{"unknown id, co-manager", "srv_gone", coManager, "", leaseHolderKindOther},
	} {
		if dto := report(tc.principal, leased(tc.holder)); dto.Reason != "volume_leased" || dto.Sync != "" ||
			dto.LeaseHolderServerName != tc.wantName || dto.LeaseHolderKind != tc.wantKind {
			t.Errorf("%s: name=%q kind=%q, want %q %q", tc.name, dto.LeaseHolderServerName, dto.LeaseHolderKind, tc.wantName, tc.wantKind)
		}
	}
	raw, err := json.Marshal(report(system, leased("srv_old")))
	if err != nil || !strings.Contains(string(raw), `"lease_holder_server_name":"old host"`) ||
		!strings.Contains(string(raw), `"lease_holder_kind":"server"`) || strings.Contains(string(raw), `"sync"`) {
		t.Fatalf("wire form: %s %v", raw, err)
	}

	// A failed holder lookup is best effort: the list still comes back, with
	// the neutral holder, even for a system admin.
	setWorkloadModule(t, svc, true)
	svc.routes = failServerLookupStore{MemoryStore: routes, failID: "srv_broken"}
	svc.NoteWorkloadCaps("srv", &WorkloadCaps{Docker: &WorkloadKindCaps{Allowed: true, Available: true}, Containers: []WorkloadContainerStatus{leased("srv_broken")}})
	list, err := svc.ListWorkloadContainers(ctx, system)
	if err != nil || len(list) != 1 {
		t.Fatalf("list with a failing holder lookup: %+v %v", list, err)
	}
	if dto := list[0]; dto.LeaseHolderServerName != "" || dto.LeaseHolderKind != leaseHolderKindOther {
		t.Fatalf("failing holder lookup: name=%q kind=%q", dto.LeaseHolderServerName, dto.LeaseHolderKind)
	}
}

// failServerLookupStore fails AIServerByID for one server id.
type failServerLookupStore struct {
	*routing.MemoryStore
	failID string
}

func (s failServerLookupStore) AIServerByID(ctx context.Context, id string) (routing.AIServer, error) {
	if id == s.failID {
		return routing.AIServer{}, errors.New("store unavailable")
	}
	return s.MemoryStore.AIServerByID(ctx, id)
}

func TestWorkloadContainerRegistryAuthValidation(t *testing.T) {
	f := newAccessFixture(t)
	_, _, _, wl, _ := addWorkloadFixture(t, f)
	s, ctx := f.e.svc, f.e.ctx
	s.cipher = newTestCipher(t)

	req := validContainerRequest(wl.ID)
	req.RegistryAuth = strPtr(`{"username":"bot","password":"pat","serveraddress":"ghcr.io"}`)
	dto, err := s.CreateWorkloadContainer(ctx, f.system, req)
	if err != nil || !dto.RegistryAuthSet {
		t.Fatalf("create with credential: %+v %v", dto, err)
	}
	partial := validContainerRequest(wl.ID)
	partial.RegistryAuth = strPtr(`{"username":"bot","password":""}`)
	if _, err := s.UpdateWorkloadContainer(ctx, f.system, dto.ID, partial); !errors.Is(err, ErrContainerRegistryAuthInvalid) {
		t.Fatalf("update with partial credential = %v", err)
	}
	if got, err := s.AuthorizeWorkloadContainer(ctx, f.system, dto.ID); err != nil || got.RegistryAuth == "" {
		t.Fatalf("refused update must keep the credential: %v", err)
	}
	clear := validContainerRequest(wl.ID)
	clear.RegistryAuth = strPtr("")
	if got, err := s.UpdateWorkloadContainer(ctx, f.system, dto.ID, clear); err != nil || got.RegistryAuthSet {
		t.Fatalf("clear: %+v %v", got, err)
	}
}

func TestWorkloadContainerValueCaps(t *testing.T) {
	x := newWorkloadDocFixture(t)
	big := func(n int) string { return strings.Repeat("x", n) }
	tests := []struct {
		name string
		edit func(*WorkloadContainerRequest)
	}{
		{"env value", func(r *WorkloadContainerRequest) {
			r.Env = map[string]string{"BIG": big(maxContainerEnvValueBytes + 1)}
		}},
		{"args total", func(r *WorkloadContainerRequest) {
			r.Args = []string{big(maxContainerArgsBytes / 2), big(maxContainerArgsBytes/2 + 1)}
		}},
		{"registry credential", func(r *WorkloadContainerRequest) {
			v := `{"username":"u","password":"` + big(maxContainerRegistryAuthBytes) + `"}`
			r.RegistryAuth = &v
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := validContainerRequest(x.wl.ID)
			req.Slug = "too-big"
			tc.edit(&req)
			if _, err := x.s.CreateWorkloadContainer(x.ctx, x.f.system, req); !errors.Is(err, ErrContainerDocumentTooLarge) {
				t.Fatalf("create = %v, want ErrContainerDocumentTooLarge", err)
			}
			req.ServerID = x.wl.ID
			if _, err := x.s.UpdateWorkloadContainer(x.ctx, x.f.system, x.id, req); !errors.Is(err, ErrContainerDocumentTooLarge) {
				t.Fatalf("update = %v, want ErrContainerDocumentTooLarge", err)
			}
		})
	}
	// At the caps the values pass.
	req := validContainerRequest(x.wl.ID)
	req.Slug = "at-cap"
	req.Env = map[string]string{"AT": big(maxContainerEnvValueBytes)}
	req.Args = []string{big(maxContainerArgsBytes)}
	if _, err := x.s.CreateWorkloadContainer(x.ctx, x.f.system, req); err != nil {
		t.Fatalf("values at the caps = %v", err)
	}
	if _, err := x.s.SetWorkloadContainerSecrets(x.ctx, x.f.system, x.id, map[string]string{"S": big(maxContainerSecretValueBytes + 1)}, nil); !errors.Is(err, ErrContainerDocumentTooLarge) {
		t.Fatalf("secret over the cap = %v", err)
	}
	if _, err := x.s.SetWorkloadContainerSecrets(x.ctx, x.f.system, x.id, map[string]string{"S": big(maxContainerSecretValueBytes)}, nil); err != nil {
		t.Fatalf("secret at the cap = %v", err)
	}
}

func TestWorkloadDocumentBudgetIsCheckedOnWrite(t *testing.T) {
	x := newWorkloadDocFixture(t)
	big := strings.Repeat("y", maxContainerSecretValueBytes)
	// Fill the server's document close to the budget with secrets of the
	// fixture container, each within the per-value cap.
	var err error
	n := 0
	for ; ; n++ {
		_, err = x.s.SetWorkloadContainerSecrets(x.ctx, x.f.system, x.id, map[string]string{fmt.Sprintf("S%02d", n): big}, nil)
		if err != nil {
			break
		}
		if n > 64 {
			t.Fatal("budget never reached")
		}
	}
	if !errors.Is(err, ErrContainerDocumentTooLarge) {
		t.Fatalf("secret beyond the budget = %v", err)
	}
	doc, derr := x.s.AgentWorkloadDocument(x.ctx, x.wl.ID)
	if derr != nil {
		t.Fatal(derr)
	}
	raw, _ := json.Marshal(doc)
	if len(raw) > workloadDocumentBudgetBytes {
		t.Fatalf("stored document is %d bytes, over the budget %d", len(raw), workloadDocumentBudgetBytes)
	}
	// Another container on the same server is refused once the rest no longer fits.
	req := validContainerRequest(x.wl.ID)
	req.Slug = "second"
	req.Env = map[string]string{}
	for i := 0; i < 4; i++ {
		req.Env[fmt.Sprintf("E%d", i)] = strings.Repeat("z", maxContainerEnvValueBytes)
	}
	if _, err := x.s.CreateWorkloadContainer(x.ctx, x.f.system, req); !errors.Is(err, ErrContainerDocumentTooLarge) {
		t.Fatalf("second container over the budget = %v", err)
	}
	// Clearing secrets frees the budget again (a shrinking write always passes).
	clear := []string{}
	for i := 0; i < n; i++ {
		clear = append(clear, fmt.Sprintf("S%02d", i))
	}
	if _, err := x.s.SetWorkloadContainerSecrets(x.ctx, x.f.system, x.id, nil, clear); err != nil {
		t.Fatalf("clearing secrets = %v", err)
	}
	if _, err := x.s.CreateWorkloadContainer(x.ctx, x.f.system, req); err != nil {
		t.Fatalf("second container after clearing = %v", err)
	}
}

func TestUpdateWorkloadContainerEmptyNameFallsBackToSlug(t *testing.T) {
	x := newWorkloadDocFixture(t)
	req := validContainerRequest(x.wl.ID)
	req.Slug = "" // read on create only
	req.Name = "  "
	dto, err := x.s.UpdateWorkloadContainer(x.ctx, x.f.system, x.id, req)
	if err != nil {
		t.Fatal(err)
	}
	if dto.Name != "app-one" {
		t.Fatalf("name after an empty update = %q, want the slug like create", dto.Name)
	}
}

func TestWorkloadContainerIsolationValidation(t *testing.T) {
	f := newAccessFixture(t)
	_, _, _, wl, _ := addWorkloadFixture(t, f)
	s, ctx := f.e.svc, f.e.ctx
	s.cipher = newTestCipher(t)

	// No kind is enabled on wl: vm is accepted on any workload server.
	for i, tc := range []struct{ in, want string }{{"", "container"}, {"container", "container"}, {"vm", "vm"}} {
		req := validContainerRequest(wl.ID)
		req.Slug, req.Isolation = fmt.Sprintf("iso-%d", i), tc.in
		dto, err := s.CreateWorkloadContainer(ctx, f.system, req)
		if err != nil || dto.Isolation != tc.want {
			t.Fatalf("isolation %q: %q %v, want %q", tc.in, dto.Isolation, err, tc.want)
		}
		if stored, _ := f.e.routes.WorkloadContainer(ctx, dto.ID); stored.Isolation != tc.want {
			t.Fatalf("isolation %q stored as %q, want %q", tc.in, stored.Isolation, tc.want)
		}
	}
	for _, bad := range []string{"kata", "VM", "Container", " vm"} {
		req := validContainerRequest(wl.ID)
		req.Slug, req.Isolation = "iso-bad", bad
		if _, err := s.CreateWorkloadContainer(ctx, f.system, req); !errors.Is(err, ErrContainerIsolationInvalid) {
			t.Fatalf("create isolation %q = %v, want ErrContainerIsolationInvalid", bad, err)
		}
	}
	dto, err := s.CreateWorkloadContainer(ctx, f.system, validContainerRequest(wl.ID))
	if err != nil {
		t.Fatal(err)
	}
	upd := validContainerRequest(wl.ID)
	upd.Isolation = "kata"
	if _, err := s.UpdateWorkloadContainer(ctx, f.system, dto.ID, upd); !errors.Is(err, ErrContainerIsolationInvalid) {
		t.Fatalf("update isolation kata = %v, want ErrContainerIsolationInvalid", err)
	}
}

func TestWorkloadContainerIsolationKeptOnUpdate(t *testing.T) {
	f := newAccessFixture(t)
	_, _, _, wl, _ := addWorkloadFixture(t, f)
	s, ctx := f.e.svc, f.e.ctx
	s.cipher = newTestCipher(t)
	req := validContainerRequest(wl.ID)
	req.Isolation = "vm"
	dto, err := s.CreateWorkloadContainer(ctx, f.system, req)
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.UpdateWorkloadContainer(ctx, f.system, dto.ID, validContainerRequest(wl.ID))
	if err != nil || got.Isolation != "vm" {
		t.Fatalf("update with an empty isolation: %q %v, want vm kept", got.Isolation, err)
	}
	upd := validContainerRequest(wl.ID)
	upd.Isolation = "container"
	if got, err = s.UpdateWorkloadContainer(ctx, f.system, dto.ID, upd); err != nil || got.Isolation != "container" {
		t.Fatalf("update to container: %q %v", got.Isolation, err)
	}
}

func TestWorkloadContainerGatewayStateVM(t *testing.T) {
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	reader := fakeAgentPresenceReader{reporting: map[string]bool{}}
	svc, routes := newAgentStatusTestService(t, now, reader)
	ctx := context.Background()
	wlRole := []string{routing.ServerRoleWorkload}
	vm := []routing.WorkloadKind{{Kind: routing.WorkloadKindVM, Hypervisor: routing.HypervisorQEMU}}
	docker := []routing.WorkloadKind{{Kind: routing.WorkloadKindDocker}}
	vmFeat := []string{AgentFeatureWorkloadRole, AgentFeatureWorkloadDocker, AgentFeatureWorkloadVM}
	qemu := func(k *WorkloadKindCaps) *WorkloadCaps { return &WorkloadCaps{QEMU: k} }
	usable := qemu(&WorkloadKindCaps{Allowed: true, Available: true})
	tests := []struct {
		name       string
		roles      []string
		kinds      []routing.WorkloadKind
		online     bool
		features   []string
		caps       *WorkloadCaps
		wantState  string
		wantReason string
	}{
		{"no role", []string{routing.ServerRoleAI}, nil, true, vmFeat, usable, "server_missing_role", ""},
		{"no vm kind", wlRole, docker, true, vmFeat, usable, "vm_not_enabled", ""},
		{"no kind at all", wlRole, nil, true, vmFeat, usable, "vm_not_enabled", ""},
		{"agent offline", wlRole, vm, false, nil, usable, "agent_offline", ""},
		{"no workload_vm", wlRole, vm, true, []string{AgentFeatureWorkloadRole, AgentFeatureWorkloadDocker}, usable, "agent_unsupported", ""},
		{"qemu not allowed", wlRole, vm, true, vmFeat, qemu(&WorkloadKindCaps{Allowed: false}), "vm_not_usable", "not_allowed"},
		{"no caps", wlRole, vm, true, vmFeat, nil, "vm_not_usable", "not_allowed"},
		{"guest missing", wlRole, vm, true, vmFeat, qemu(&WorkloadKindCaps{Allowed: true, Reason: "guest_missing"}), "vm_not_usable", "guest_missing"},
		{"unavailable without a reason", wlRole, vm, true, vmFeat, qemu(&WorkloadKindCaps{Allowed: true}), "vm_not_usable", "unavailable"},
		// The docker kind, the docker caps and require_vm do not matter for a vm definition.
		{"usable without docker", wlRole, vm, true, vmFeat, &WorkloadCaps{QEMU: usable.QEMU, Docker: &WorkloadKindCaps{Allowed: false}, RequireVM: true}, "unknown", ""},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			id := fmt.Sprintf("srv_vm%d", i)
			srv := routing.AIServer{ID: id, Name: id, Domain: id + ".example.test", Status: routing.ServerStatusActive, Roles: tt.roles, CreatedAt: now, UpdatedAt: now}
			if err := routes.CreateAIServer(ctx, srv); err != nil {
				t.Fatal(err)
			}
			if tt.kinds != nil {
				if err := routes.ReplaceWorkloadKinds(ctx, id, tt.kinds); err != nil {
					t.Fatal(err)
				}
			}
			reader.reporting[id] = tt.online
			if tt.online {
				svc.agentFeatures = fakeAgentFeatures{id: tt.features}
			} else {
				svc.agentFeatures = fakeAgentFeatures{}
			}
			svc.NoteWorkloadCaps(id, tt.caps)
			state, reason, err := svc.workloadContainerGatewayState(ctx, srv, routing.WorkloadIsolationVM, nil, false)
			if err != nil || state != tt.wantState || reason != tt.wantReason {
				t.Fatalf("state = %q/%q err=%v, want %q/%q", state, reason, err, tt.wantState, tt.wantReason)
			}
		})
	}
}

func TestWorkloadContainerGatewayStateVMRequired(t *testing.T) {
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	reader := fakeAgentPresenceReader{reporting: map[string]bool{"srv": true}}
	svc, routes := newAgentStatusTestService(t, now, reader)
	ctx := context.Background()
	srv := routing.AIServer{ID: "srv", Name: "srv", Domain: "srv.example.test", Status: routing.ServerStatusActive, Roles: []string{routing.ServerRoleWorkload}, CreatedAt: now, UpdatedAt: now}
	if err := routes.CreateAIServer(ctx, srv); err != nil {
		t.Fatal(err)
	}
	if err := routes.ReplaceWorkloadKinds(ctx, "srv", []routing.WorkloadKind{{Kind: routing.WorkloadKindDocker}}); err != nil {
		t.Fatal(err)
	}
	svc.agentFeatures = fakeAgentFeatures{"srv": {AgentFeatureWorkloadDocker}}
	svc.NoteWorkloadCaps("srv", &WorkloadCaps{Docker: &WorkloadKindCaps{Allowed: true, Available: true}, RequireVM: true})
	state, reason, err := svc.workloadContainerGatewayState(ctx, srv, routing.WorkloadIsolationContainer, nil, false)
	if err != nil || state != "vm_required" || reason != "" {
		t.Fatalf("state = %q/%q err=%v, want vm_required", state, reason, err)
	}
	// Without require_vm the container branch is unchanged.
	svc.NoteWorkloadCaps("srv", &WorkloadCaps{Docker: &WorkloadKindCaps{Allowed: true, Available: true}})
	if state, _, err := svc.workloadContainerGatewayState(ctx, srv, routing.WorkloadIsolationContainer, nil, false); err != nil || state != "unknown" {
		t.Fatalf("state = %q err=%v, want unknown", state, err)
	}
}

func TestDisablingVMKindIsNeverRefused(t *testing.T) {
	f := newAccessFixture(t)
	_, _, _, wl, _ := addWorkloadFixture(t, f)
	s, ctx := f.e.svc, f.e.ctx
	s.cipher = newTestCipher(t)
	t.Cleanup(s.waitPolicySideEffects)
	vm := routing.WorkloadKind{Kind: routing.WorkloadKindVM, Hypervisor: routing.HypervisorQEMU}
	if _, err := s.SetWorkloadKinds(ctx, f.system, wl.ID, []routing.WorkloadKind{vm, {Kind: routing.WorkloadKindDocker}}); err != nil {
		t.Fatal(err)
	}
	req := validContainerRequest(wl.ID)
	req.Isolation = "vm"
	dto, err := s.CreateWorkloadContainer(ctx, f.system, req)
	if err != nil {
		t.Fatal(err)
	}
	if dto.State == "vm_not_enabled" {
		t.Fatalf("state with vm enabled = %q", dto.State)
	}
	if _, err := s.SetWorkloadKinds(ctx, f.system, wl.ID, []routing.WorkloadKind{{Kind: routing.WorkloadKindDocker}}); err != nil {
		t.Fatalf("disabling vm while a vm definition exists = %v, want nil", err)
	}
	list, err := s.ListWorkloadContainers(ctx, f.system)
	if err != nil || len(list) != 1 || list[0].State != "vm_not_enabled" {
		t.Fatalf("list = %+v %v, want one vm_not_enabled definition", list, err)
	}
}

func TestVMVCPUs(t *testing.T) {
	if got := vmVCPUs(nil); got != 1 {
		t.Fatalf("vmVCPUs(nil) = %d, want 1", got)
	}
	for millis, want := range map[int]int{1: 1, 500: 1, 1000: 1, 1001: 2, 2000: 2, 4000: 4} {
		if got := vmVCPUs(&millis); got != want {
			t.Fatalf("vmVCPUs(%d) = %d, want %d", millis, got, want)
		}
	}
}

func TestInstancedState(t *testing.T) {
	st := func(state, reason string, instances ...string) *WorkloadContainerStatus {
		w := &WorkloadContainerStatus{State: state, Reason: reason}
		for i, in := range instances {
			w.Instances = append(w.Instances, WorkloadInstanceStatus{Key: fmt.Sprintf("%024x", i), State: in})
		}
		return w
	}
	for _, tc := range []struct {
		name                  string
		st                    *WorkloadContainerStatus
		wantState, wantReason string
	}{
		{"no instances", st("stopped", ""), containerStateReady, ""},
		{"idle", st("stopped", "idle"), containerStateReady, ""},
		{"running instances", st("stopped", "", "running", "starting"), containerStateReady, ""},
		{"stopping instance", st("stopped", "idle", "stopping"), containerStateReady, ""},
		{"backoff", st("stopped", "", "running", "backoff"), "backoff", ""},
		{"crashed beats backoff", st("stopped", "", "backoff", "crashed"), "crashed", ""},
		{"start_failed beats crashed", st("stopped", "idle", "crashed", "start_failed"), "start_failed", ""},
		{"force_stopped wins", st("stopped", "force_stopped", "crashed"), "stopped", "force_stopped"},
		{"manual", st("stopped", "manual"), "stopped", "manual"},
		{"docker_not_usable", st("stopped", "docker_not_usable"), "stopped", "docker_not_usable"},
		{"not_permitted", st("not_permitted", "not_permitted", "crashed"), "not_permitted", "not_permitted"},
		{"running", st("running", ""), "running", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if s, r := instancedState(tc.st); s != tc.wantState || r != tc.wantReason {
				t.Errorf("instancedState = %q, %q; want %q, %q", s, r, tc.wantState, tc.wantReason)
			}
		})
	}
}

// TestWorkloadContainerDTOInstancedDefinition: an agent definition and a
// per-user MCP definition never run a container of their own, so the agent's
// "stopped" reads ready and the DTO counts the active instances; any other
// definition keeps its state and carries no count.
func TestWorkloadContainerDTOInstancedDefinition(t *testing.T) {
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	reader := fakeAgentPresenceReader{reporting: map[string]bool{"srv": true}}
	svc, routes := newAgentStatusTestService(t, now, reader)
	ctx := context.Background()
	srv := routing.AIServer{ID: "srv", Name: "srv", Domain: "srv.example.test", Status: routing.ServerStatusActive, Roles: []string{routing.ServerRoleWorkload}, CreatedAt: now, UpdatedAt: now}
	if err := routes.CreateAIServer(ctx, srv); err != nil {
		t.Fatal(err)
	}
	if err := routes.ReplaceWorkloadKinds(ctx, "srv", []routing.WorkloadKind{{Kind: "docker"}}); err != nil {
		t.Fatal(err)
	}
	svc.agentFeatures = fakeAgentFeatures{"srv": {AgentFeatureWorkloadDocker}}
	mk := func(id, workloadType, mode string) routing.WorkloadContainer {
		c := routing.WorkloadContainer{
			ID: id, Slug: id, Name: id, ServerID: "srv", Image: testContainerImage, MemoryMB: 64, Mode: mode, WorkloadType: workloadType,
			IdleTimeoutSeconds: 1, StartupTimeoutSeconds: 1, CreatedAt: now, UpdatedAt: now,
		}
		if err := routes.CreateWorkloadContainer(ctx, c); err != nil {
			t.Fatal(err)
		}
		return c
	}
	agentC := mk("ctr_agent", routing.WorkloadTypeAgent, routing.WorkloadModeOnDemand)
	pinned := mk("ctr_pinned", routing.WorkloadTypeGeneric, routing.WorkloadModePinned)
	perUser := mk("ctr_peruser", routing.WorkloadTypeMcp, routing.WorkloadModeOnDemand)
	noServer := mk("ctr_noserver", routing.WorkloadTypeMcp, routing.WorkloadModeOnDemand)
	port := 8080
	if _, err := routes.CreateMcpServer(ctx, routing.McpServer{
		ID: "mcp_1", Slug: "per-user", Name: "per-user", Kind: "container", Enabled: true, ContainerID: perUser.ID,
		Settings: json.RawMessage(fmt.Sprintf(`{"identity":"per_user","transport":"http","port":%d}`, port)), CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	admin := token("usr_s", "system", "admin")
	report := func(id, state, reason string, instanceStates ...string) {
		st := WorkloadContainerStatus{ID: id, State: state, Reason: reason}
		for i, s := range instanceStates {
			st.Instances = append(st.Instances, WorkloadInstanceStatus{Key: fmt.Sprintf("%024x", i), State: s})
		}
		svc.NoteWorkloadCaps("srv", &WorkloadCaps{
			Docker:     &WorkloadKindCaps{Allowed: true, Available: true},
			Containers: []WorkloadContainerStatus{st},
		})
	}
	dtoOf := func(c routing.WorkloadContainer) WorkloadContainerDTO {
		dto, err := svc.workloadContainerDTO(ctx, admin, c, nil, false, nil)
		if err != nil {
			t.Fatal(err)
		}
		return dto
	}
	check := func(t *testing.T, dto WorkloadContainerDTO, state, reason string, count *int) {
		t.Helper()
		if dto.State != state || dto.Reason != reason {
			t.Fatalf("state = %q/%q, want %q/%q", dto.State, dto.Reason, state, reason)
		}
		switch {
		case count == nil && dto.InstancesRunning != nil:
			t.Fatalf("InstancesRunning = %d, want nil", *dto.InstancesRunning)
		case count != nil && (dto.InstancesRunning == nil || *dto.InstancesRunning != *count):
			t.Fatalf("InstancesRunning = %v, want %d", dto.InstancesRunning, *count)
		}
	}

	t.Run("agent definition reads ready with its count", func(t *testing.T) {
		report("ctr_agent", "stopped", "", "running", "running", "starting", "stopping")
		check(t, dtoOf(agentC), containerStateReady, "", ptr(3))
	})
	t.Run("a failing instance is not ready", func(t *testing.T) {
		report("ctr_agent", "stopped", "", "running", "running", "crashed")
		check(t, dtoOf(agentC), "crashed", "", ptr(2))
	})
	t.Run("a deliberate stop stays stopped", func(t *testing.T) {
		report("ctr_agent", "stopped", "force_stopped", "stopping")
		check(t, dtoOf(agentC), "stopped", "force_stopped", ptr(0))
	})
	t.Run("unreported stays unknown with a zero count", func(t *testing.T) {
		report("other", "running", "")
		check(t, dtoOf(agentC), "unknown", "", ptr(0))
	})
	t.Run("a gateway-side state omits the count", func(t *testing.T) {
		report("ctr_agent", "stopped", "", "running")
		svc.agentPresence = fakeAgentPresenceReader{reporting: map[string]bool{}}
		defer func() { svc.agentPresence = reader }()
		dto := dtoOf(agentC)
		if dto.State != containerStateAgentOffline {
			t.Fatalf("state = %q, want agent_offline", dto.State)
		}
		check(t, dto, containerStateAgentOffline, dto.Reason, nil)
		raw, err := json.Marshal(dto)
		if err != nil || strings.Contains(string(raw), "instances_running") {
			t.Fatalf("json = %s, err = %v", raw, err)
		}
	})
	t.Run("a generic container has no count and no key", func(t *testing.T) {
		report("ctr_pinned", "stopped", "", "running")
		dto := dtoOf(pinned)
		check(t, dto, "stopped", "", nil)
		raw, err := json.Marshal(dto)
		if err != nil || strings.Contains(string(raw), "instances_running") {
			t.Fatalf("json = %s, err = %v", raw, err)
		}
	})
	t.Run("per-user mcp definition reads ready", func(t *testing.T) {
		report("ctr_peruser", "stopped", "idle", "running")
		check(t, dtoOf(perUser), containerStateReady, "", ptr(1))
	})
	t.Run("mcp without a server is not instanced", func(t *testing.T) {
		report("ctr_noserver", "stopped", "")
		check(t, dtoOf(noServer), "stopped", "", nil)
	})
}
