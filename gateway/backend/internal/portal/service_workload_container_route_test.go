// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"errors"
	"op-ai-gateway/internal/capture"
	"op-ai-gateway/internal/routing"
	"strconv"
	"testing"
	"time"
)

// TestContainerRouteRunnableChecks covers every refusal of ContainerRoute with
// its stable reason, and the targets it resolves: TLS with the agent's
// certificate name whenever the gateway holds a leaf for the server, plaintext
// only to a mesh or loopback address otherwise.
func TestContainerRouteRunnableChecks(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	reader := fakeAgentPresenceReader{reporting: map[string]bool{}}
	svc, routes := newAgentStatusTestService(t, now, reader)
	svc.cipher = newTestCipher(t)
	ctx := context.Background()
	features := fakeAgentFeatures{}
	svc.agentFeatures = features
	usable := &WorkloadKindCaps{Allowed: true, Available: true}
	port := 8080

	type setup struct {
		roles      []string
		docker     bool
		vm         bool
		online     bool
		features   []string
		caps       *WorkloadCaps
		netbirdIP  string
		lanAddress string
		cert       bool
		noToken    bool
		routerPort int
	}
	base := func() setup {
		return setup{
			roles: []string{routing.ServerRoleWorkload}, docker: true, online: true,
			features: []string{AgentFeatureWorkloadDocker}, caps: &WorkloadCaps{Docker: usable},
			netbirdIP: "100.64.1.2",
		}
	}
	tests := []struct {
		name       string
		edit       func(*setup)
		container  func(*routing.WorkloadContainer)
		wantReason string
		wantURL    string
		wantTLS    bool
		wantName   string
	}{
		{name: "no port", container: func(c *routing.WorkloadContainer) { c.Port = nil }, wantReason: "no_port"},
		{name: "a portless mcp definition passes (stdio relay)", edit: func(s *setup) {
			s.features = []string{AgentFeatureWorkloadDocker, AgentFeatureWorkloadMcp}
		}, container: func(c *routing.WorkloadContainer) {
			c.Port, c.WorkloadType = nil, routing.WorkloadTypeMcp
		}, wantURL: "http://100.64.1.2:8790"},
		{name: "an mcp definition on an agent without workload_mcp", container: func(c *routing.WorkloadContainer) {
			c.WorkloadType = routing.WorkloadTypeMcp
		}, wantReason: "agent_unsupported"},
		{name: "server missing role", edit: func(s *setup) { s.roles = []string{routing.ServerRoleAI} }, wantReason: "docker_not_usable"},
		{name: "docker not enabled", edit: func(s *setup) { s.docker = false }, wantReason: "docker_not_usable"},
		{name: "agent offline", edit: func(s *setup) { s.online = false }, wantReason: "agent_offline"},
		{name: "agent unsupported", edit: func(s *setup) { s.features = []string{AgentFeatureWorkloadRole} }, wantReason: "docker_not_usable"},
		{name: "docker not usable", edit: func(s *setup) {
			s.caps = &WorkloadCaps{Docker: &WorkloadKindCaps{Allowed: true, Reason: "docker_no_access"}}
		}, wantReason: "docker_not_usable"},
		{name: "vm not enabled", container: func(c *routing.WorkloadContainer) { c.Isolation = routing.WorkloadIsolationVM }, wantReason: "vm_not_enabled"},
		{name: "vm not usable", edit: func(s *setup) {
			s.vm, s.features = true, []string{AgentFeatureWorkloadDocker, AgentFeatureWorkloadVM}
			s.caps = &WorkloadCaps{Docker: usable, QEMU: &WorkloadKindCaps{Allowed: true, Reason: "guest_missing"}}
		}, container: func(c *routing.WorkloadContainer) { c.Isolation = routing.WorkloadIsolationVM }, wantReason: "vm_not_usable"},
		{name: "vm required", edit: func(s *setup) { s.caps = &WorkloadCaps{Docker: usable, RequireVM: true} }, wantReason: "vm_required"},
		{name: "a usable vm passes", edit: func(s *setup) {
			s.docker, s.vm, s.features = false, true, []string{AgentFeatureWorkloadDocker, AgentFeatureWorkloadVM}
			s.caps = &WorkloadCaps{QEMU: usable}
		}, container: func(c *routing.WorkloadContainer) { c.Isolation = routing.WorkloadIsolationVM }, wantURL: "http://100.64.1.2:8790"},
		{name: "not permitted", edit: func(s *setup) {
			s.caps = &WorkloadCaps{Docker: usable, Containers: []WorkloadContainerStatus{{ID: "ctr_route", State: "not_permitted", Reason: "image_not_allowed"}}}
		}, wantReason: "not_permitted"},
		{name: "force stopped", container: func(c *routing.WorkloadContainer) { c.AdminState = routing.WorkloadAdminForceStopped }, wantReason: "force_stopped"},
		{name: "no router token yet", edit: func(s *setup) { s.noToken = true }, wantReason: "agent_offline"},
		{name: "no dial address", edit: func(s *setup) { s.netbirdIP = "" }, wantReason: "agent_offline"},
		{name: "lan without a leaf is no secure path", edit: func(s *setup) { s.netbirdIP, s.lanAddress = "", "192.0.2.10" }, wantReason: "agent_offline"},
		{name: "mesh without a leaf is plaintext", wantURL: "http://100.64.1.2:8790"},
		{name: "crashed is left to the agent", edit: func(s *setup) {
			s.caps = &WorkloadCaps{Docker: usable, Containers: []WorkloadContainerStatus{{ID: "ctr_route", State: "crashed"}}}
		}, wantURL: "http://100.64.1.2:8790"},
		{name: "force running passes", container: func(c *routing.WorkloadContainer) { c.AdminState = routing.WorkloadAdminForceRunning }, wantURL: "http://100.64.1.2:8790"},
		{name: "mesh with a leaf is tls", edit: func(s *setup) { s.cert = true }, wantURL: "https://100.64.1.2:8790", wantTLS: true, wantName: "agent-route.example.test"},
		{name: "lan with a leaf is tls", edit: func(s *setup) { s.netbirdIP, s.lanAddress, s.cert = "", "192.0.2.10", true }, wantURL: "https://192.0.2.10:8790", wantTLS: true, wantName: "agent-route.example.test"},
		{name: "loopback without a leaf is plaintext", edit: func(s *setup) { s.netbirdIP, s.lanAddress = "", "127.0.0.1" }, wantURL: "http://127.0.0.1:8790"},
		{name: "stored router port", edit: func(s *setup) { s.routerPort = 9100 }, wantURL: "http://100.64.1.2:9100"},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := base()
			if tt.edit != nil {
				tt.edit(&st)
			}
			id := "srv_route_" + strconv.Itoa(i)
			srv := routing.AIServer{
				ID: id, Name: id, Domain: id + ".example.test", Status: routing.ServerStatusActive, Roles: st.roles,
				NetbirdEnabled: st.netbirdIP != "", NetbirdIP: st.netbirdIP, CreatedAt: now, UpdatedAt: now,
			}
			if st.lanAddress != "" {
				srv.LANAddress, srv.LANSource = st.lanAddress, routing.LANSourceManual
			}
			if err := routes.CreateAIServer(ctx, srv); err != nil {
				t.Fatal(err)
			}
			var kinds []routing.WorkloadKind
			if st.docker {
				kinds = append(kinds, routing.WorkloadKind{Kind: routing.WorkloadKindDocker})
			}
			if st.vm {
				kinds = append(kinds, routing.WorkloadKind{Kind: routing.WorkloadKindVM, Hypervisor: routing.HypervisorQEMU})
			}
			if len(kinds) > 0 && srv.HasRole(routing.ServerRoleWorkload) {
				if err := routes.ReplaceWorkloadKinds(ctx, id, kinds); err != nil {
					t.Fatal(err)
				}
			}
			sealed := ""
			if !st.noToken {
				var err error
				if sealed, err = capture.SealSecret(svc.cipher, false, "router-secret-"+id); err != nil {
					t.Fatal(err)
				}
			}
			if srv.HasRole(routing.ServerRoleWorkload) {
				if err := routes.SetServerWorkloadRouter(ctx, id, st.routerPort, sealed); err != nil {
					t.Fatal(err)
				}
			}
			if st.cert {
				if err := routes.UpsertCertificate(ctx, routing.Certificate{
					Domain: "agent-route.example.test", ServerID: id, FullchainPEM: "chain", KeySealed: "key",
					NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour), IssuedAt: now,
				}); err != nil {
					t.Fatal(err)
				}
			}
			reader.reporting[id] = st.online
			if st.online {
				features[id] = st.features
			} else {
				delete(features, id)
			}
			svc.NoteWorkloadCaps(id, st.caps)
			c := routing.WorkloadContainer{
				ID: "ctr_route", Slug: "route", Name: "route", ServerID: id, Image: testContainerImage, Port: &port,
				MemoryMB: 64, Mode: routing.WorkloadModeOnDemand, StartupTimeoutSeconds: 30, CreatedAt: now, UpdatedAt: now,
			}
			if tt.container != nil {
				tt.container(&c)
			}

			got, err := svc.ContainerRoute(ctx, c)
			if tt.wantReason != "" {
				var un *ContainerUnavailableError
				if !errors.As(err, &un) || un.Reason != tt.wantReason || !errors.Is(err, ErrContainerUnavailable) {
					t.Fatalf("err = %v, want reason %q", err, tt.wantReason)
				}
				if got.Token != "" {
					t.Fatal("a refusal carried the router token")
				}
				return
			}
			if err != nil {
				t.Fatalf("err = %v", err)
			}
			if got.BaseURL != tt.wantURL || got.TLS != tt.wantTLS || got.ServerName != tt.wantName {
				t.Fatalf("target = %+v, want %s tls=%v name=%q", got, tt.wantURL, tt.wantTLS, tt.wantName)
			}
			if got.Token != "router-secret-"+id {
				t.Fatal("router token not opened")
			}
			if got.IdleTimeout != time.Duration(DefaultWorkloadContainerIdleTimeoutSeconds)*time.Second {
				t.Fatalf("idle = %v", got.IdleTimeout)
			}
		})
	}
}

// TestContainerRouteIdleTimeoutSetting reads the gateway setting, falls back to
// the default for a value below the minimum, and refuses such a write.
func TestContainerRouteIdleTimeoutSetting(t *testing.T) {
	values := map[string]string{}
	if got := WorkloadContainerIdleTimeoutSeconds(values); got != 1800 {
		t.Fatalf("default = %d", got)
	}
	values[workloadContainerIdleTimeoutKey] = "120"
	if got := WorkloadContainerIdleTimeoutSeconds(values); got != 120 {
		t.Fatalf("set = %d", got)
	}
	for _, bad := range []string{"59", "x", "-1", strconv.Itoa(MaxWorkloadContainerIdleTimeoutSeconds + 1)} {
		values[workloadContainerIdleTimeoutKey] = bad
		if got := WorkloadContainerIdleTimeoutSeconds(values); got != 1800 {
			t.Fatalf("%q = %d, want the default", bad, got)
		}
	}

	f := newAccessFixture(t)
	s, ctx := f.e.svc, f.e.ctx
	settings := NewMemorySystemSettings()
	s.settings = settings
	tooShort := 59
	if _, err := s.UpdateSystemSettings(ctx, f.system, UpdateSystemSettingsRequest{WorkloadContainerIdleTimeoutSeconds: &tooShort}); !errors.Is(err, ErrWorkloadContainerIdleTimeoutInvalid) {
		t.Fatalf("59 s err = %v", err)
	}
	ok := 600
	dto, err := s.UpdateSystemSettings(ctx, f.system, UpdateSystemSettingsRequest{WorkloadContainerIdleTimeoutSeconds: &ok})
	if err != nil || dto.WorkloadContainerIdleTimeoutSeconds != 600 {
		t.Fatalf("600 s: %d %v", dto.WorkloadContainerIdleTimeoutSeconds, err)
	}
	if got := s.SystemSettingsView(ctx).WorkloadContainerIdleTimeoutSeconds; got != 600 {
		t.Fatalf("view = %d", got)
	}
}
