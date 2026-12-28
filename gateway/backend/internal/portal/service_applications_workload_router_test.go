// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"errors"
	"op-ai-gateway/internal/routing"
	"testing"
)

// newWorkloadRouterAppFixture is a server with the ai and workload roles; with
// docker set, the docker kind is enabled so its router port is in use.
func newWorkloadRouterAppFixture(t *testing.T, docker bool) (*Service, context.Context, accessFixture, routing.AIServer) {
	t.Helper()
	f := newAccessFixture(t)
	_, _, _, _, srv := addWorkloadFixture(t, f)
	s, ctx := f.e.svc, f.e.ctx
	t.Cleanup(s.waitPolicySideEffects)
	if docker {
		if err := s.routes.ReplaceWorkloadKinds(ctx, srv.ID, []routing.WorkloadKind{{Kind: routing.WorkloadKindDocker}}); err != nil {
			t.Fatal(err)
		}
	}
	return s, ctx, f, srv
}

func TestCreateApplicationRefusesTheWorkloadRouterPort(t *testing.T) {
	s, ctx, f, srv := newWorkloadRouterAppFixture(t, true)
	router := routing.DefaultWorkloadRouterPort
	if _, err := s.CreateApplication(ctx, f.system, srv.ID, CreateApplicationRequest{Type: routing.ProviderVLLM, Port: router, Scheme: "http"}); !errors.Is(err, ErrApplicationPortWorkloadRouter) {
		t.Fatalf("application port on the router port = %v, want %v", err, ErrApplicationPortWorkloadRouter)
	}
	if _, err := s.CreateApplication(ctx, f.system, srv.ID, CreateApplicationRequest{Type: routing.ProviderVLLM, Port: 8000, Scheme: "http", ProxyListenPort: router}); !errors.Is(err, ErrApplicationPortWorkloadRouter) {
		t.Fatalf("proxy listen port on the router port = %v, want %v", err, ErrApplicationPortWorkloadRouter)
	}
	// A configured router port moves the refusal with it.
	if _, err := s.SetServerWorkloadRouterPort(ctx, f.system, srv.ID, 9100); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateApplication(ctx, f.system, srv.ID, CreateApplicationRequest{Type: routing.ProviderVLLM, Port: 9100, Scheme: "http"}); !errors.Is(err, ErrApplicationPortWorkloadRouter) {
		t.Fatalf("application port on the configured router port = %v, want %v", err, ErrApplicationPortWorkloadRouter)
	}
	if _, err := s.CreateApplication(ctx, f.system, srv.ID, CreateApplicationRequest{Type: routing.ProviderVLLM, Port: router, Scheme: "http"}); err != nil {
		t.Fatalf("the default port once the router moved off it = %v", err)
	}
}

func TestCreateApplicationOnTheRouterPortWhileDockerIsOff(t *testing.T) {
	s, ctx, f, srv := newWorkloadRouterAppFixture(t, false)
	if _, err := s.CreateApplication(ctx, f.system, srv.ID, CreateApplicationRequest{Type: routing.ProviderVLLM, Port: routing.DefaultWorkloadRouterPort, Scheme: "http"}); err != nil {
		t.Fatalf("router port while docker is not enabled = %v", err)
	}
}

func TestUpdateApplicationRefusesTheWorkloadRouterPort(t *testing.T) {
	s, ctx, f, srv := newWorkloadRouterAppFixture(t, false)
	router := routing.DefaultWorkloadRouterPort
	created, err := s.CreateApplication(ctx, f.system, srv.ID, CreateApplicationRequest{Type: routing.ProviderVLLM, Port: 8000, Scheme: "http"})
	if err != nil {
		t.Fatal(err)
	}
	// Stored on the port before docker was enabled.
	onRouter, err := s.CreateApplication(ctx, f.system, srv.ID, CreateApplicationRequest{Type: routing.ProviderVLLM, Port: router, Scheme: "http"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.routes.ReplaceWorkloadKinds(ctx, srv.ID, []routing.WorkloadKind{{Kind: routing.WorkloadKindDocker}}); err != nil {
		t.Fatal(err)
	}
	// An unchanged port is not re-checked, so that application stays editable.
	priority := 7
	if _, err := s.UpdateApplication(ctx, f.system, onRouter.ID, UpdateApplicationRequest{Port: &router, Priority: &priority}); err != nil {
		t.Fatalf("unchanged port = %v", err)
	}
	// The proxy port does not collide with another application's port, so the
	// refusal is the router's alone.
	if _, err := s.UpdateApplication(ctx, f.system, created.ID, UpdateApplicationRequest{ProxyListenPort: &router}); !errors.Is(err, ErrApplicationPortWorkloadRouter) {
		t.Fatalf("proxy port update onto the router port = %v, want %v", err, ErrApplicationPortWorkloadRouter)
	}
	// Free the port of every application, so only the router holds it.
	if err := s.routes.DeleteApplication(ctx, onRouter.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateApplication(ctx, f.system, created.ID, UpdateApplicationRequest{Port: &router}); !errors.Is(err, ErrApplicationPortWorkloadRouter) {
		t.Fatalf("port update onto the router port = %v, want %v", err, ErrApplicationPortWorkloadRouter)
	}
	other := 8001
	if _, err := s.UpdateApplication(ctx, f.system, created.ID, UpdateApplicationRequest{Port: &other, ProxyListenPort: &other}); err != nil {
		t.Fatalf("free ports = %v", err)
	}
}

// TestWorkloadRouterPolicyPortVMOnly: the vm/qemu kind alone puts the router
// to use, so the access policy opens its port and applications avoid it.
func TestWorkloadRouterPolicyPortVMOnly(t *testing.T) {
	s, ctx, f, srv := newWorkloadRouterAppFixture(t, false)
	if err := s.routes.ReplaceWorkloadKinds(ctx, srv.ID, []routing.WorkloadKind{{Kind: routing.WorkloadKindVM, Hypervisor: routing.HypervisorQEMU}}); err != nil {
		t.Fatal(err)
	}
	s.agentFeatures = fakeAgentFeatures{srv.ID: {AgentFeatureWorkloadDocker, AgentFeatureWorkloadVM}}
	cur, err := s.routes.AIServerByID(ctx, srv.ID)
	if err != nil {
		t.Fatal(err)
	}
	if port, err := s.workloadRouterPolicyPort(ctx, cur); err != nil || port != routing.DefaultWorkloadRouterPort {
		t.Fatalf("policy port = %d %v, want %d", port, err, routing.DefaultWorkloadRouterPort)
	}
	if _, err := s.CreateApplication(ctx, f.system, srv.ID, CreateApplicationRequest{Type: routing.ProviderVLLM, Port: routing.DefaultWorkloadRouterPort, Scheme: "http"}); !errors.Is(err, ErrApplicationPortWorkloadRouter) {
		t.Fatalf("application on the router port of a vm-only server = %v, want %v", err, ErrApplicationPortWorkloadRouter)
	}
}
