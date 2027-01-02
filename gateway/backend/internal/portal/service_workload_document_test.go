// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"op-ai-gateway/internal/routing"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type workloadDocFixture struct {
	f   accessFixture
	s   *Service
	ctx context.Context
	wl  routing.AIServer
	id  string
}

// newWorkloadDocFixture is a workload server with docker enabled, a declared
// workload_docker agent and one container with a secret and a registry
// credential.

// testRegistryAuth is a pull credential in the shape the agent accepts.
const testRegistryAuth = `{"username":"user","password":"registry-pass"}`

func newWorkloadDocFixture(t *testing.T) workloadDocFixture {
	t.Helper()
	f := newAccessFixture(t)
	_, _, _, wl, _ := addWorkloadFixture(t, f)
	s, ctx := f.e.svc, f.e.ctx
	s.cipher = newTestCipher(t)
	if err := s.routes.ReplaceWorkloadKinds(ctx, wl.ID, []routing.WorkloadKind{{Kind: routing.WorkloadKindDocker}}); err != nil {
		t.Fatal(err)
	}
	s.agentFeatures = fakeAgentFeatures{wl.ID: {AgentFeatureWorkloadDocker}}
	// Mutators start background policy reconciles; none may outlive the test.
	t.Cleanup(s.waitPolicySideEffects)
	req := validContainerRequest(wl.ID)
	req.Env = map[string]string{"PLAIN": "visible"}
	req.Args = []string{"--serve"}
	reg := testRegistryAuth
	req.RegistryAuth = &reg
	dto, err := s.CreateWorkloadContainer(ctx, f.system, req)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetWorkloadContainerSecrets(ctx, f.system, dto.ID, map[string]string{"API_KEY": "s3cr3t-one"}, nil); err != nil {
		t.Fatal(err)
	}
	return workloadDocFixture{f: f, s: s, ctx: ctx, wl: wl, id: dto.ID}
}

func TestAgentWorkloadDocumentContent(t *testing.T) {
	x := newWorkloadDocFixture(t)
	doc, err := x.s.AgentWorkloadDocument(x.ctx, x.wl.ID)
	if err != nil {
		t.Fatal(err)
	}
	if doc.AwaitsAgentFeatures || doc.ETag == "" || doc.RouterPort != routing.DefaultWorkloadRouterPort || len(doc.RouterToken) != 64 {
		t.Fatalf("doc header = %+v", doc)
	}
	if len(doc.Containers) != 1 {
		t.Fatalf("containers = %+v", doc.Containers)
	}
	c := doc.Containers[0]
	if c.ID != x.id || c.Slug != "app-one" || c.Image != testContainerImage || c.Env["PLAIN"] != "visible" ||
		c.Secrets["API_KEY"] != "s3cr3t-one" || c.RegistryAuth != testRegistryAuth || c.SpecHash == "" ||
		c.MemoryMB != 256 || c.Mode != routing.WorkloadModeOnDemand || !reflect.DeepEqual(c.Args, []string{"--serve"}) {
		t.Fatalf("container = %+v", c)
	}

	// The wire names are the R1 contract the agent decodes.
	raw, _ := json.Marshal(doc)
	var wire map[string]json.RawMessage
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"etag", "router_port", "router_token", "containers"} {
		if _, ok := wire[k]; !ok {
			t.Fatalf("document lacks %q: %s", k, raw)
		}
	}
	if len(wire) != 4 {
		t.Fatalf("document has extra keys: %s", raw)
	}
	var cw map[string]json.RawMessage
	var list []json.RawMessage
	_ = json.Unmarshal(wire["containers"], &list)
	_ = json.Unmarshal(list[0], &cw)
	for _, k := range []string{"id", "slug", "name", "image", "port", "health_path", "args", "env", "secrets", "registry_auth", "memory_mb", "cpu_millis", "mode", "admin_state", "idle_timeout_seconds", "startup_timeout_seconds", "spec_hash", "workload_type", "transport", "per_user", "max_instances"} {
		if _, ok := cw[k]; !ok {
			t.Fatalf("container lacks %q: %s", k, list[0])
		}
	}
	if len(cw) != 21 {
		t.Fatalf("container has extra keys: %s", list[0])
	}

	// The token is stable, stored sealed, and the ETag follows the content.
	again, err := x.s.AgentWorkloadDocument(x.ctx, x.wl.ID)
	if err != nil || again.RouterToken != doc.RouterToken || again.ETag != doc.ETag {
		t.Fatalf("second derivation = %+v %v", again, err)
	}
	srv, _ := x.s.routes.AIServerByID(x.ctx, x.wl.ID)
	if !strings.HasPrefix(srv.WorkloadRouterToken, "enc:") || strings.Contains(srv.WorkloadRouterToken, doc.RouterToken) {
		t.Fatalf("stored token = %q", srv.WorkloadRouterToken)
	}
	if _, err := x.s.SetWorkloadContainerSecrets(x.ctx, x.f.system, x.id, map[string]string{"API_KEY": "s3cr3t-two"}, nil); err != nil {
		t.Fatal(err)
	}
	changed, err := x.s.AgentWorkloadDocument(x.ctx, x.wl.ID)
	if err != nil || changed.ETag == doc.ETag || changed.Containers[0].SpecHash == c.SpecHash {
		t.Fatalf("a secret change must move the etag and spec hash: %+v %v", changed, err)
	}

	// No containers without docker enabled or without the role; the token is
	// then not served.
	if err := x.s.routes.ReplaceWorkloadKinds(x.ctx, x.wl.ID, nil); err != nil {
		t.Fatal(err)
	}
	off, err := x.s.AgentWorkloadDocument(x.ctx, x.wl.ID)
	if err != nil || len(off.Containers) != 0 || off.Containers == nil || off.RouterToken != "" {
		t.Fatalf("docker not enabled: %+v %v", off, err)
	}
	if err := x.s.routes.ReplaceWorkloadKinds(x.ctx, x.wl.ID, []routing.WorkloadKind{{Kind: routing.WorkloadKindDocker}}); err != nil {
		t.Fatal(err)
	}
	if err := x.s.routes.UpdateServerRoles(x.ctx, x.wl.ID, []string{routing.ServerRoleAI}); err != nil {
		t.Fatal(err)
	}
	norole, err := x.s.AgentWorkloadDocument(x.ctx, x.wl.ID)
	if err != nil || len(norole.Containers) != 0 {
		t.Fatalf("no role: %+v %v", norole, err)
	}
}

func TestAgentWorkloadDocumentDecryptFailureFails(t *testing.T) {
	x := newWorkloadDocFixture(t)
	if err := x.s.routes.ReplaceWorkloadContainerSecrets(x.ctx, x.id, map[string]string{"API_KEY": "enc:!!not-base64!!"}, nil); err != nil {
		t.Fatal(err)
	}
	doc, err := x.s.AgentWorkloadDocument(x.ctx, x.wl.ID)
	if err == nil {
		t.Fatalf("a secret that cannot be opened must fail the derivation, got %+v", doc)
	}
	if strings.Contains(err.Error(), "not-base64") {
		t.Fatalf("error carries the stored value: %v", err)
	}
}

func TestAgentWorkloadDocumentAwaitsFeatures(t *testing.T) {
	x := newWorkloadDocFixture(t)
	x.s.agentFeatures = fakeAgentFeatures{}
	doc, err := x.s.AgentWorkloadDocument(x.ctx, x.wl.ID)
	if err != nil || !doc.AwaitsAgentFeatures || doc.ETag != "" || len(doc.Containers) != 0 {
		t.Fatalf("doc = %+v %v", doc, err)
	}
	if raw, _ := json.Marshal(doc); strings.Contains(string(raw), "wait") {
		t.Fatalf("AwaitsAgentFeatures is on the wire: %s", raw)
	}
}

func TestWorkloadDocumentHookFires(t *testing.T) {
	x := newWorkloadDocFixture(t)
	var mu sync.Mutex
	var got []string
	x.s.SetWorkloadContainerDocumentChangedHook(func(id string) {
		mu.Lock()
		defer mu.Unlock()
		got = append(got, id)
	})
	take := func() []string {
		mu.Lock()
		defer mu.Unlock()
		out := got
		got = nil
		return out
	}
	one := []string{x.wl.ID}
	check := func(name string, want []string) {
		t.Helper()
		if g := take(); !reflect.DeepEqual(g, want) {
			t.Fatalf("%s: hook calls = %v, want %v", name, g, want)
		}
	}
	system := x.f.system

	req := validContainerRequest(x.wl.ID)
	req.Slug = "app-two"
	two, err := x.s.CreateWorkloadContainer(x.ctx, system, req)
	if err != nil {
		t.Fatal(err)
	}
	check("create", one)
	if _, err := x.s.UpdateWorkloadContainer(x.ctx, system, two.ID, req); err != nil {
		t.Fatal(err)
	}
	check("update", one)
	if _, err := x.s.SetWorkloadContainerSecrets(x.ctx, system, two.ID, map[string]string{"K": "v"}, nil); err != nil {
		t.Fatal(err)
	}
	check("secrets", one)
	if _, err := x.s.SetWorkloadContainerAdminState(x.ctx, system, two.ID, "start"); err != nil {
		t.Fatal(err)
	}
	check("admin state", one)
	if err := x.s.DeleteWorkloadContainer(x.ctx, system, two.ID); err != nil {
		t.Fatal(err)
	}
	check("delete", one)
	if _, err := x.s.SetWorkloadKinds(x.ctx, system, x.wl.ID, nil); err != nil {
		t.Fatal(err)
	}
	check("kinds", one)
	if _, err := x.s.SetServerWorkloadRouterPort(x.ctx, system, x.wl.ID, 9001); err != nil {
		t.Fatal(err)
	}
	check("router port", one)
	if err := x.s.RotateServerWorkloadRouterToken(x.ctx, system, x.wl.ID); err != nil {
		t.Fatal(err)
	}
	check("router token", one)
	if _, err := x.s.SetServerRoles(x.ctx, system, x.wl.ID, []string{routing.ServerRoleWorkload, routing.ServerRoleAI}); err != nil {
		t.Fatal(err)
	}
	check("roles, workload unchanged", nil)
	x.s.waitPolicySideEffects()
	if _, err := x.s.SetServerRoles(x.ctx, system, x.wl.ID, []string{routing.ServerRoleAI}); err != nil {
		t.Fatal(err)
	}
	check("role removed", one)

	// Resource-group links do not change the document.
	now := time.Now().UTC()
	if err := x.s.routes.CreateResourceGroup(x.ctx, routing.ResourceGroup{ID: "rg1", Name: "rg", CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := x.s.routes.SetResourceGroupContainer(x.ctx, "rg1", x.id); err != nil {
		t.Fatal(err)
	}
	check("link", nil)
}

func TestWorkloadDocumentHookFiresForBothServersOnMove(t *testing.T) {
	x := newWorkloadDocFixture(t)
	other := mustCreateAIServer(t, x.f.e, routing.AIServer{ID: "srv_wl2", Name: "wl2", Roles: []string{routing.ServerRoleWorkload}})
	var got []string
	x.s.SetWorkloadContainerDocumentChangedHook(func(id string) { got = append(got, id) })
	req := validContainerRequest(other.ID)
	if _, err := x.s.UpdateWorkloadContainer(x.ctx, x.f.system, x.id, req); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0] == got[1] {
		t.Fatalf("hook calls = %v, want both servers", got)
	}
}

func TestSetServerWorkloadRouterPort(t *testing.T) {
	x := newWorkloadDocFixture(t)
	for _, bad := range []int{-1, 65536} {
		if _, err := x.s.SetServerWorkloadRouterPort(x.ctx, x.f.system, x.wl.ID, bad); !errors.Is(err, ErrWorkloadRouterPortInvalid) {
			t.Fatalf("port %d = %v", bad, err)
		}
	}
	before, _ := x.s.AgentWorkloadDocument(x.ctx, x.wl.ID)
	dto, err := x.s.SetServerWorkloadRouterPort(x.ctx, x.f.system, x.wl.ID, 9001)
	if err != nil || dto.Workload == nil || dto.Workload.RouterPort != 9001 {
		t.Fatalf("dto = %+v %v", dto.Workload, err)
	}
	after, _ := x.s.AgentWorkloadDocument(x.ctx, x.wl.ID)
	if after.RouterPort != 9001 || after.RouterToken != before.RouterToken {
		t.Fatalf("port change must keep the token: %+v", after)
	}
	if err := x.s.RotateServerWorkloadRouterToken(x.ctx, x.f.system, x.wl.ID); err != nil {
		t.Fatal(err)
	}
	rotated, _ := x.s.AgentWorkloadDocument(x.ctx, x.wl.ID)
	if rotated.RouterToken == before.RouterToken || rotated.RouterPort != 9001 {
		t.Fatalf("rotate: %+v", rotated)
	}
	// A port of 0 returns to the default.
	dto, err = x.s.SetServerWorkloadRouterPort(x.ctx, x.f.system, x.wl.ID, 0)
	if err != nil || dto.Workload.RouterPort != routing.DefaultWorkloadRouterPort {
		t.Fatalf("reset = %+v %v", dto.Workload, err)
	}
	// An unmanaged caller and a role-less server are not found.
	if _, err := x.s.SetServerWorkloadRouterPort(x.ctx, token("usr_nobody", "user"), x.wl.ID, 9002); !errors.Is(err, ErrServerNotFound) {
		t.Fatalf("outsider = %v", err)
	}
}

func TestServerAccessPolicyOpensWorkloadRouterPort(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	svc, routes := newNetbirdServerTestService(t, now)
	t.Cleanup(svc.waitPolicySideEffects)
	ctx := context.Background()
	srv := routing.AIServer{ID: "srvW", Name: "W", Status: routing.ServerStatusActive, Roles: []string{routing.ServerRoleWorkload}, CreatedAt: now, UpdatedAt: now}
	if err := routes.CreateAIServer(ctx, srv); err != nil {
		t.Fatal(err)
	}
	docker := []routing.WorkloadKind{{Kind: routing.WorkloadKindDocker}}
	ports := func() []string {
		t.Helper()
		cur, err := routes.AIServerByID(ctx, "srvW")
		if err != nil {
			t.Fatal(err)
		}
		got, ok := svc.activeAppPorts(ctx, cur)
		if !ok {
			t.Fatal("activeAppPorts failed")
		}
		return got
	}
	def := []string{"8790"}

	// Docker not enabled: closed, however the agent declares.
	svc.agentFeatures = fakeAgentFeatures{"srvW": {AgentFeatureWorkloadDocker}}
	if got := ports(); len(got) != 0 {
		t.Fatalf("docker not enabled: %v", got)
	}
	if err := routes.ReplaceWorkloadKinds(ctx, "srvW", docker); err != nil {
		t.Fatal(err)
	}
	if got := ports(); !reflect.DeepEqual(got, def) {
		t.Fatalf("role + docker + feature: %v", got)
	}
	// Declared without workload_docker, and no registry at all: closed.
	svc.agentFeatures = fakeAgentFeatures{"srvW": {AgentFeatureWorkloadRole}}
	if got := ports(); len(got) != 0 {
		t.Fatalf("feature missing: %v", got)
	}
	svc.agentFeatures = nil
	if got := ports(); len(got) != 0 {
		t.Fatalf("no feature registry: %v", got)
	}
	// While the declaration is unknown (gateway restart, unreadable sample) the
	// port is closed: it opens on the first sample that declares workload_docker.
	svc.agentFeatures = fakeAgentFeatures{}
	if got := ports(); len(got) != 0 {
		t.Fatalf("declaration unknown: %v", got)
	}
	// A configured port wins; the role missing closes it.
	svc.agentFeatures = fakeAgentFeatures{"srvW": {AgentFeatureWorkloadDocker}}
	if err := routes.SetServerWorkloadRouter(ctx, "srvW", 9001, ""); err != nil {
		t.Fatal(err)
	}
	if got := ports(); !reflect.DeepEqual(got, []string{"9001"}) {
		t.Fatalf("configured port: %v", got)
	}
	if err := routes.UpdateServerRoles(ctx, "srvW", []string{routing.ServerRoleAI}); err != nil {
		t.Fatal(err)
	}
	if got := ports(); len(got) != 0 {
		t.Fatalf("role missing: %v", got)
	}
}

func TestAgentWorkloadDocumentOpenFailures(t *testing.T) {
	t.Run("registry credential", func(t *testing.T) {
		x := newWorkloadDocFixture(t)
		c, err := x.s.routes.WorkloadContainer(x.ctx, x.id)
		if err != nil {
			t.Fatal(err)
		}
		c.RegistryAuth = "enc:!!broken-registry!!"
		if err := x.s.routes.UpdateWorkloadContainer(x.ctx, c); err != nil {
			t.Fatal(err)
		}
		_, err = x.s.AgentWorkloadDocument(x.ctx, x.wl.ID)
		if err == nil || strings.Contains(err.Error(), "broken-registry") {
			t.Fatalf("registry credential failure = %v", err)
		}
	})
	t.Run("router token", func(t *testing.T) {
		x := newWorkloadDocFixture(t)
		if err := x.s.routes.SetServerWorkloadRouter(x.ctx, x.wl.ID, 0, "enc:!!broken-token!!"); err != nil {
			t.Fatal(err)
		}
		doc, err := x.s.AgentWorkloadDocument(x.ctx, x.wl.ID)
		if err == nil || strings.Contains(err.Error(), "broken-token") {
			t.Fatalf("router token failure = %v (doc %+v)", err, doc)
		}
	})
}

// reversedContainersStore returns a server's containers in reverse id order.
type reversedContainersStore struct {
	*routing.MemoryStore
}

func (r reversedContainersStore) WorkloadContainersByServer(ctx context.Context, id string) ([]routing.WorkloadContainer, error) {
	list, err := r.MemoryStore.WorkloadContainersByServer(ctx, id)
	slices.Reverse(list)
	return list, err
}

func TestAgentWorkloadDocumentETagIndependentOfStoreOrder(t *testing.T) {
	x := newWorkloadDocFixture(t)
	req := validContainerRequest(x.wl.ID)
	req.Slug = "app-two"
	if _, err := x.s.CreateWorkloadContainer(x.ctx, x.f.system, req); err != nil {
		t.Fatal(err)
	}
	a, err := x.s.AgentWorkloadDocument(x.ctx, x.wl.ID)
	if err != nil || len(a.Containers) != 2 {
		t.Fatalf("doc = %+v %v", a, err)
	}
	mem, ok := x.s.routes.(*routing.MemoryStore)
	if !ok {
		t.Skip("memory store expected")
	}
	x.s.routes = reversedContainersStore{mem}
	b, err := x.s.AgentWorkloadDocument(x.ctx, x.wl.ID)
	if err != nil || b.ETag != a.ETag || b.Containers[0].ID != a.Containers[0].ID {
		t.Fatalf("a reordered store result moved the document: %q vs %q", a.ETag, b.ETag)
	}
}

func TestSetServerWorkloadRouterPortRefusesCollisions(t *testing.T) {
	x := newWorkloadDocFixture(t)
	for _, port := range []int{22, 80, 1023} {
		if _, err := x.s.SetServerWorkloadRouterPort(x.ctx, x.f.system, x.wl.ID, port); !errors.Is(err, ErrWorkloadRouterPortInvalid) {
			t.Fatalf("port %d = %v", port, err)
		}
	}
	now := time.Now().UTC()
	seedApp(t, x.s.routes.(*routing.MemoryStore), "app-9090", x.wl.ID, 9090, routing.ServerStatusActive, now)
	if _, err := x.s.SetServerWorkloadRouterPort(x.ctx, x.f.system, x.wl.ID, 9090); !errors.Is(err, ErrWorkloadRouterPortInvalid) {
		t.Fatalf("application port = %v", err)
	}
	if _, err := x.s.SetServerWorkloadRouterPort(x.ctx, x.f.system, x.wl.ID, 9091); err != nil {
		t.Fatalf("free port = %v", err)
	}
	// Moving the router off its own port is not a collision with itself.
	if _, err := x.s.SetServerWorkloadRouterPort(x.ctx, x.f.system, x.wl.ID, 9091); err != nil {
		t.Fatalf("same port again = %v", err)
	}
}

func TestAgentWorkloadDocumentRouterPortOnlyWhileDockerIsEnabled(t *testing.T) {
	x := newWorkloadDocFixture(t)
	on, err := x.s.AgentWorkloadDocument(x.ctx, x.wl.ID)
	if err != nil || on.RouterPort != routing.DefaultWorkloadRouterPort {
		t.Fatalf("enabled: %+v %v", on, err)
	}
	// Docker not enabled: port 0 tells the agent not to listen.
	if err := x.s.routes.ReplaceWorkloadKinds(x.ctx, x.wl.ID, nil); err != nil {
		t.Fatal(err)
	}
	if off, err := x.s.AgentWorkloadDocument(x.ctx, x.wl.ID); err != nil || off.RouterPort != 0 {
		t.Fatalf("docker not enabled: port %d %v", off.RouterPort, err)
	}
	// Role missing (docker still listed): no router either.
	if err := x.s.routes.ReplaceWorkloadKinds(x.ctx, x.wl.ID, []routing.WorkloadKind{{Kind: routing.WorkloadKindDocker}}); err != nil {
		t.Fatal(err)
	}
	if err := x.s.routes.UpdateServerRoles(x.ctx, x.wl.ID, []string{routing.ServerRoleAI}); err != nil {
		t.Fatal(err)
	}
	if norole, err := x.s.AgentWorkloadDocument(x.ctx, x.wl.ID); err != nil || norole.RouterPort != 0 {
		t.Fatalf("no role: port %d %v", norole.RouterPort, err)
	}
	// Unknown server: no router.
	x.s.agentFeatures = fakeAgentFeatures{"srv_gone": {AgentFeatureWorkloadDocker}}
	if gone, err := x.s.AgentWorkloadDocument(x.ctx, "srv_gone"); err != nil || gone.RouterPort != 0 || gone.ETag == "" {
		t.Fatalf("unknown server: %+v %v", gone, err)
	}
}

func TestEffectiveDefaultRouterPortIsCollisionChecked(t *testing.T) {
	x := newWorkloadDocFixture(t)
	now := time.Now().UTC()
	seedApp(t, x.s.routes.(*routing.MemoryStore), "app-8790", x.wl.ID, routing.DefaultWorkloadRouterPort, routing.ServerStatusActive, now)
	// Resetting to the default (0) checks the effective port.
	if _, err := x.s.SetServerWorkloadRouterPort(x.ctx, x.f.system, x.wl.ID, 0); !errors.Is(err, ErrWorkloadRouterPortInvalid) {
		t.Fatalf("default port taken by an application = %v", err)
	}
	// Enabling docker with the default port taken is refused too.
	if err := x.s.routes.ReplaceWorkloadKinds(x.ctx, x.wl.ID, nil); err != nil {
		t.Fatal(err)
	}
	docker := []routing.WorkloadKind{{Kind: routing.WorkloadKindDocker}}
	if _, err := x.s.SetWorkloadKinds(x.ctx, x.f.system, x.wl.ID, docker); !errors.Is(err, ErrWorkloadRouterPortInvalid) {
		t.Fatalf("enable docker on a taken default port = %v", err)
	}
	// With an explicit free port the same change passes.
	if _, err := x.s.SetServerWorkloadRouterPort(x.ctx, x.f.system, x.wl.ID, 9001); err != nil {
		t.Fatal(err)
	}
	if _, err := x.s.SetWorkloadKinds(x.ctx, x.f.system, x.wl.ID, docker); err != nil {
		t.Fatalf("enable docker on a free port = %v", err)
	}
	// Re-saving the kinds while docker stays enabled is not re-checked.
	seedApp(t, x.s.routes.(*routing.MemoryStore), "app-9001", x.wl.ID, 9001, routing.ServerStatusActive, now)
	if _, err := x.s.SetWorkloadKinds(x.ctx, x.f.system, x.wl.ID, docker); err != nil {
		t.Fatalf("re-save with docker already enabled = %v", err)
	}
}

// A gateway restart leaves every agent's declaration unknown until its first
// sample, while Loop B reconciles at once: the router port the policy already
// opens is kept through a bounded grace instead of being closed and reopened.
func TestAccessPolicyKeepsRouterPortWhileDeclarationUnknownAfterStart(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	svc, routes := newNetbirdServerTestService(t, now)
	t.Cleanup(svc.waitPolicySideEffects)
	fake := newFakeNetbird(t)
	fake.seedGroup("gw-portal", "op-gw-portal")
	enableNetbirdPolicies(t, svc, fake.srv.URL, "all", false, false)
	svc.waitPolicySideEffects()
	ctx := context.Background()
	if err := routes.CreateAIServer(ctx, routing.AIServer{
		ID: "srvW", Name: "W", Status: routing.ServerStatusActive, Roles: []string{routing.ServerRoleWorkload},
		NetbirdEnabled: true, NetbirdGroupID: "track-W", CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := routes.ReplaceWorkloadKinds(ctx, "srvW", []routing.WorkloadKind{{Kind: routing.WorkloadKindDocker}}); err != nil {
		t.Fatal(err)
	}
	fake.seedPolicy("pol-W", NetbirdManagedPolicyPrefix+"srvW", true, []string{"8790"}, "gw-portal", "track-W")
	svc.agentFeatures = fakeAgentFeatures{} // nothing heard since the start

	svc.reconcileServerPolicy(ctx, "srvW")
	if fake.wasPolicyDeleted("pol-W") || fake.policyUpdateCount() != 0 {
		t.Fatalf("router port closed while the declaration is unknown after a start: deleted=%v updates=%d",
			fake.wasPolicyDeleted("pol-W"), fake.policyUpdateCount())
	}
	// The grace keeps, never opens: a server whose policy lacks the port gets none.
	if ports, ok := svc.activeAppPorts(ctx, mustServer(t, routes, "srvW")); !ok || len(ports) != 0 {
		t.Fatalf("unknown declaration must not open the port: %v %v", ports, ok)
	}
	// Past the grace an agent that never declared loses the port.
	svc.clock = func() time.Time { return now.Add(workloadRouterPolicyStartupGrace + time.Second) }
	svc.reconcileServerPolicy(ctx, "srvW")
	if !fake.wasPolicyDeleted("pol-W") {
		t.Fatal("router port kept past the startup grace")
	}
}

func TestAccessPolicyRouterPortGraceOnlyForUnknownDeclarations(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	svc, routes := newNetbirdServerTestService(t, now)
	t.Cleanup(svc.waitPolicySideEffects)
	fake := newFakeNetbird(t)
	fake.seedGroup("gw-portal", "op-gw-portal")
	enableNetbirdPolicies(t, svc, fake.srv.URL, "all", false, false)
	svc.waitPolicySideEffects()
	ctx := context.Background()
	if err := routes.CreateAIServer(ctx, routing.AIServer{
		ID: "srvW", Name: "W", Status: routing.ServerStatusActive, Roles: []string{routing.ServerRoleWorkload},
		NetbirdEnabled: true, NetbirdGroupID: "track-W", CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := routes.ReplaceWorkloadKinds(ctx, "srvW", []routing.WorkloadKind{{Kind: routing.WorkloadKindDocker}}); err != nil {
		t.Fatal(err)
	}
	fake.seedPolicy("pol-W", NetbirdManagedPolicyPrefix+"srvW", true, []string{"8790"}, "gw-portal", "track-W")
	// Known without workload_docker: closed at once, grace or not.
	svc.agentFeatures = fakeAgentFeatures{"srvW": {AgentFeatureWorkloadRole}}
	svc.reconcileServerPolicy(ctx, "srvW")
	if !fake.wasPolicyDeleted("pol-W") {
		t.Fatal("an agent known to lack workload_docker kept the router port")
	}
}

func mustServer(t *testing.T, routes *routing.MemoryStore, id string) routing.AIServer {
	t.Helper()
	srv, err := routes.AIServerByID(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return srv
}

// goldenContainerSpecHash is workloadSpecHash of specHashFixture, pinned on the
// code before the isolation field existed: a container entry must keep it.
const goldenContainerSpecHash = "f0baf47b3136f46a37fd28c86f57bb3ddea9c2c18092c07bc464035fa13852c3"

// specHashFixture is a generic container on port 8080 with one env value and
// one secret.
func specHashFixture() AgentWorkloadContainerDTO {
	port := 8080
	return AgentWorkloadContainerDTO{
		ID: "wlc_golden", Image: "registry.example.test/app@sha256:" + "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		Port: &port, Args: []string{}, Env: map[string]string{"PLAIN": "visible"},
		Secrets: map[string]string{"API_KEY": "s3cr3t-one"}, MemoryMB: 256, WorkloadType: routing.WorkloadTypeGeneric,
	}
}

func TestWorkloadSpecHashUnchangedForContainer(t *testing.T) {
	if got := workloadSpecHash(specHashFixture()); got != goldenContainerSpecHash {
		t.Fatalf("container spec hash = %s, want the pinned %s", got, goldenContainerSpecHash)
	}
}

func TestWorkloadSpecHashMovesWithIsolation(t *testing.T) {
	c := specHashFixture()
	c.Isolation = routing.WorkloadIsolationVM
	if got := workloadSpecHash(c); got == goldenContainerSpecHash {
		t.Fatal("a vm entry kept the container's spec hash")
	}
}

var (
	vmKind     = routing.WorkloadKind{Kind: routing.WorkloadKindVM, Hypervisor: routing.HypervisorQEMU}
	dockerKind = routing.WorkloadKind{Kind: routing.WorkloadKindDocker}
)

// vmDocFixture is newWorkloadDocFixture (one container definition) plus a vm
// definition, with the given kinds enabled and features declared.
func vmDocFixture(t *testing.T, kinds []routing.WorkloadKind, features []string) (x workloadDocFixture, vmID string) {
	t.Helper()
	x = newWorkloadDocFixture(t)
	req := validContainerRequest(x.wl.ID)
	req.Slug, req.Isolation = "app-vm", routing.WorkloadIsolationVM
	dto, err := x.s.CreateWorkloadContainer(x.ctx, x.f.system, req)
	if err != nil {
		t.Fatal(err)
	}
	if err := x.s.routes.ReplaceWorkloadKinds(x.ctx, x.wl.ID, kinds); err != nil {
		t.Fatal(err)
	}
	x.s.agentFeatures = fakeAgentFeatures{x.wl.ID: features}
	return x, dto.ID
}

// entryIDs is the ids of doc's entries mapped to their isolation.
func entryIDs(doc AgentWorkloadDocumentDTO) map[string]string {
	out := map[string]string{}
	for _, c := range doc.Containers {
		out[c.ID] = c.Isolation
	}
	return out
}

func TestWorkloadDocumentSentWhenOnlyVMEnabled(t *testing.T) {
	x, vmID := vmDocFixture(t, []routing.WorkloadKind{vmKind}, []string{AgentFeatureWorkloadDocker, AgentFeatureWorkloadVM})
	doc, err := x.s.AgentWorkloadDocument(x.ctx, x.wl.ID)
	if err != nil {
		t.Fatal(err)
	}
	if doc.RouterPort != routing.DefaultWorkloadRouterPort || len(doc.RouterToken) != 64 || doc.IsolationPolicy != "" {
		t.Fatalf("doc header = port %d token %d policy %q", doc.RouterPort, len(doc.RouterToken), doc.IsolationPolicy)
	}
	if got := entryIDs(doc); !reflect.DeepEqual(got, map[string]string{vmID: "vm"}) {
		t.Fatalf("entries = %v, want only the vm definition with isolation vm", got)
	}
}

func TestWorkloadDocumentOmitsVMEntriesWithoutFeature(t *testing.T) {
	x, _ := vmDocFixture(t, []routing.WorkloadKind{dockerKind, vmKind}, []string{AgentFeatureWorkloadDocker})
	doc, err := x.s.AgentWorkloadDocument(x.ctx, x.wl.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got := entryIDs(doc); !reflect.DeepEqual(got, map[string]string{x.id: ""}) {
		t.Fatalf("entries = %v, want only the container definition", got)
	}
}

func TestWorkloadDocumentVMPolicyForcesVM(t *testing.T) {
	x, vmID := vmDocFixture(t, []routing.WorkloadKind{dockerKind, vmKind}, []string{AgentFeatureWorkloadDocker, AgentFeatureWorkloadVM})
	before, err := x.s.AgentWorkloadDocument(x.ctx, x.wl.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got := entryIDs(before); !reflect.DeepEqual(got, map[string]string{x.id: "", vmID: "vm"}) {
		t.Fatalf("container policy: entries = %v", got)
	}
	var containerHash string
	for _, c := range before.Containers {
		if c.ID == x.id {
			containerHash = c.SpecHash
		}
	}
	if raw, _ := json.Marshal(before); strings.Contains(string(raw), `"isolation_policy"`) || strings.Count(string(raw), `"isolation":`) != 1 {
		t.Fatalf("container policy: only the vm entry may carry an isolation key: %s", raw)
	}

	if _, err := x.s.SetServerWorkloadIsolation(x.ctx, x.f.system, x.wl.ID, routing.WorkloadIsolationVM); err != nil {
		t.Fatal(err)
	}
	doc, err := x.s.AgentWorkloadDocument(x.ctx, x.wl.ID)
	if err != nil {
		t.Fatal(err)
	}
	if doc.IsolationPolicy != "vm" || doc.ETag == before.ETag {
		t.Fatalf("policy = %q etag moved %v, want vm and a new etag", doc.IsolationPolicy, doc.ETag != before.ETag)
	}
	if got := entryIDs(doc); !reflect.DeepEqual(got, map[string]string{x.id: "vm", vmID: "vm"}) {
		t.Fatalf("vm policy: entries = %v, want every entry vm", got)
	}
	for _, c := range doc.Containers {
		if c.ID == x.id && c.SpecHash == containerHash {
			t.Fatal("the forced vm entry kept its container spec hash")
		}
	}
	raw, _ := json.Marshal(doc)
	var wire map[string]json.RawMessage
	if err := json.Unmarshal(raw, &wire); err != nil || string(wire["isolation_policy"]) != `"vm"` {
		t.Fatalf("wire isolation_policy = %s (%v)", wire["isolation_policy"], err)
	}
}

func TestWorkloadDocumentContainerNeedsDockerKind(t *testing.T) {
	x := newWorkloadDocFixture(t)
	if err := x.s.routes.ReplaceWorkloadKinds(x.ctx, x.wl.ID, []routing.WorkloadKind{vmKind}); err != nil {
		t.Fatal(err)
	}
	x.s.agentFeatures = fakeAgentFeatures{x.wl.ID: {AgentFeatureWorkloadDocker, AgentFeatureWorkloadVM}}
	doc, err := x.s.AgentWorkloadDocument(x.ctx, x.wl.ID)
	if err != nil {
		t.Fatal(err)
	}
	if doc.Containers == nil || len(doc.Containers) != 0 || doc.RouterPort == 0 {
		t.Fatalf("vm kind only: containers %+v port %d, want none and the router up", doc.Containers, doc.RouterPort)
	}
}

// Enabling the vm/qemu kind alone turns the router on, so it is collision
// checked like enabling docker.
func TestEnablingVMKindChecksTheRouterPort(t *testing.T) {
	x := newWorkloadDocFixture(t)
	if err := x.s.routes.ReplaceWorkloadKinds(x.ctx, x.wl.ID, nil); err != nil {
		t.Fatal(err)
	}
	seedApp(t, x.s.routes.(*routing.MemoryStore), "app-8790", x.wl.ID, routing.DefaultWorkloadRouterPort, routing.ServerStatusActive, time.Now().UTC())
	if _, err := x.s.SetWorkloadKinds(x.ctx, x.f.system, x.wl.ID, []routing.WorkloadKind{vmKind}); !errors.Is(err, ErrWorkloadRouterPortInvalid) {
		t.Fatalf("enable vm on a taken default port = %v, want %v", err, ErrWorkloadRouterPortInvalid)
	}
	if _, err := x.s.SetServerWorkloadRouterPort(x.ctx, x.f.system, x.wl.ID, 9001); err != nil {
		t.Fatal(err)
	}
	if _, err := x.s.SetWorkloadKinds(x.ctx, x.f.system, x.wl.ID, []routing.WorkloadKind{vmKind}); err != nil {
		t.Fatalf("enable vm on a free port = %v", err)
	}
}

// catalogTestImage stores a ready image package of name on serverID with
// index digest imageDigest(d), catalogued at created.
func catalogTestImage(t *testing.T, e *groupTestEnv, id, serverID, name, version, d string, created time.Time) {
	t.Helper()
	meta := routing.StorageImageMeta{
		IndexDigest: imageDigest(d), IndexSize: 100, Origin: routing.StorageImageOriginUpload,
		Platforms: []routing.StorageImagePlatform{{Platform: "linux/amd64", ManifestDigest: imageDigest("2"), ConfigDigest: imageDigest("4"), Bytes: 10, Layers: 1}},
	}
	raw, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	p := routing.StoragePackage{
		ID: id, ServerID: serverID, Kind: routing.StorageKindImage, Name: name, Version: version,
		ArchiveFormat: routing.StorageArchiveOCI, Source: routing.StorageSourceUpload, State: routing.StoragePackageReady,
		ImageJSON: string(raw), CreatedAt: created, UpdatedAt: created,
	}
	if err := e.routes.CreateStoragePackage(e.ctx, p); err != nil {
		t.Fatal(err)
	}
}

// imageDefinition stores a container definition on serverID running image.
func imageDefinition(t *testing.T, e *groupTestEnv, id, serverID, image string) {
	t.Helper()
	c := routing.WorkloadContainer{
		ID: id, Slug: "slug-" + id, Name: "Name " + id, ServerID: serverID, Image: image,
		MemoryMB: 256, Mode: routing.WorkloadModeManual, WorkloadType: routing.WorkloadTypeGeneric,
		CreatedAt: e.now, UpdatedAt: e.now,
	}
	if err := e.routes.CreateWorkloadContainer(e.ctx, c); err != nil {
		t.Fatal(err)
	}
}

// imageCopyJob stores a copy job of the image version (name, imageDigest(d))
// onto targetID in state.
func imageCopyJob(t *testing.T, e *groupTestEnv, id, sourceID, targetID, name, version, d, state string) {
	t.Helper()
	snap := StorageJobSnapshot{
		ID: "spk_" + id, Kind: routing.StorageKindImage, Name: name, Version: version, ArchiveFormat: routing.StorageArchiveOCI,
		Image: &AgentImageCopyDTO{IndexDigest: imageDigest(d), Platform: "linux/amd64", ManifestDigest: imageDigest("2"), ConfigDigest: imageDigest("4"), Bytes: 10},
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	j := routing.StorageJob{
		ID: id, Kind: routing.StorageJobCopy, State: state, SourceServerID: sourceID, TargetServerID: targetID,
		PackageID: snap.ID, PackageSnapshot: string(raw), CreatedAt: e.now,
	}
	if err := e.routes.CreateStorageJob(e.ctx, j); err != nil {
		t.Fatal(err)
	}
}

// TestWorkloadDocumentImageKeysOnlyForFeature: an agent without
// workload_images gets today's document byte for byte; with the feature the
// document gains held_images and image_names, and no spec_hash moves.
func TestWorkloadDocumentImageKeysOnlyForFeature(t *testing.T) {
	x := newWorkloadDocFixture(t)
	e := x.f.e
	catalogTestImage(t, e, "spk_v1", x.f.st.ID, testImageName, "v1", "1", e.now)
	catalogTestImage(t, e, "spk_v2", x.f.st.ID, testImageName, "v2", "9", e.now.Add(time.Hour))
	imageDefinition(t, e, "wlc_img", x.wl.ID, routing.ImageReference(testImageName, imageDigest("1")))

	without, err := x.s.AgentWorkloadDocument(x.ctx, x.wl.ID)
	if err != nil {
		t.Fatal(err)
	}
	rawWithout, _ := json.Marshal(without)
	if strings.Contains(string(rawWithout), "held_images") || strings.Contains(string(rawWithout), "image_names") {
		t.Fatalf("an agent without the feature got image keys: %s", rawWithout)
	}

	x.s.agentFeatures = fakeAgentFeatures{x.wl.ID: {AgentFeatureWorkloadDocker, AgentFeatureWorkloadImages}}
	with, err := x.s.AgentWorkloadDocument(x.ctx, x.wl.ID)
	if err != nil {
		t.Fatal(err)
	}
	rawWith, _ := json.Marshal(with)
	var wire map[string]json.RawMessage
	if err := json.Unmarshal(rawWith, &wire); err != nil {
		t.Fatal(err)
	}
	if _, ok := wire["held_images"]; !ok {
		t.Fatalf("held_images missing: %s", rawWith)
	}
	if _, ok := wire["image_names"]; !ok {
		t.Fatalf("image_names missing: %s", rawWith)
	}
	wantHeld := []AgentHeldImageDTO{{Image: routing.ImageReference(testImageName, imageDigest("9")), Reason: HeldReasonNext}}
	if !reflect.DeepEqual(with.HeldImages, wantHeld) || !reflect.DeepEqual(with.ImageNames, []string{testImageName}) {
		t.Fatalf("held = %+v names = %v", with.HeldImages, with.ImageNames)
	}
	if with.ETag == without.ETag {
		t.Fatal("the image keys must move the etag of a feature agent")
	}

	// The document derived with the image code disabled: the feature
	// document without its two keys, its etag recomputed.
	disabled := with
	disabled.HeldImages, disabled.ImageNames = nil, nil
	disabled.ETag = agentWorkloadDocumentETag(disabled)
	rawDisabled, _ := json.Marshal(disabled)
	if string(rawDisabled) != string(rawWithout) {
		t.Fatalf("without the feature the document differs:\n%s\n%s", rawWithout, rawDisabled)
	}
	if len(with.Containers) != len(without.Containers) || len(with.Containers) != 2 {
		t.Fatalf("containers: %d vs %d", len(with.Containers), len(without.Containers))
	}
	for i := range with.Containers {
		if with.Containers[i].SpecHash != without.Containers[i].SpecHash {
			t.Fatalf("spec_hash of %s moved", with.Containers[i].ID)
		}
	}
}

// TestHeldImagesNextIsLatestNewerThanPin: a definition on v1 with v2 the
// latest holds v2 as next; one already on the latest holds nothing.
func TestHeldImagesNextIsLatestNewerThanPin(t *testing.T) {
	f := newWorkloadImagesFixture(t)
	f.ready(t, "spk_v1", "v1", "1", f.hours(0))
	f.ready(t, "spk_v2", "v2", "9", f.hours(1))
	f.definition(t, "wlc_old", f.wl1.ID, testImageRef("1"))
	f.definition(t, "wlc_new", f.wl2.ID, testImageRef("9"))
	f.definition(t, "wlc_registry", f.wl2.ID, testContainerImage)

	held, err := f.e.svc.heldImagesFor(f.e.ctx, f.wl1.ID)
	if err != nil {
		t.Fatal(err)
	}
	if want := []AgentHeldImageDTO{{Image: testImageRef("9"), Reason: HeldReasonNext}}; !reflect.DeepEqual(held, want) {
		t.Fatalf("held = %+v, want %+v", held, want)
	}
	held, err = f.e.svc.heldImagesFor(f.e.ctx, f.wl2.ID)
	if err != nil || len(held) != 0 {
		t.Fatalf("a definition on the latest holds %+v (%v)", held, err)
	}
}

// TestHeldImagesCoverInFlightAndDeliveredCopies: a queued or running image
// copy to the server holds its version as next, catalogued or not and
// however old; of the done copies only the newest-ranked one per name that
// ranks newer than the pins is held; failed and cancelled copies, copies to
// another server and a pinned version are not held.
func TestHeldImagesCoverInFlightAndDeliveredCopies(t *testing.T) {
	f := newWorkloadImagesFixture(t)
	f.ready(t, "spk_v0", "v0", "a", f.hours(-1))
	f.ready(t, "spk_v1", "v1", "1", f.hours(0))
	f.ready(t, "spk_v2", "v2", "2", f.hours(2))
	f.ready(t, "spk_v3", "v3", "3", f.hours(3))
	f.definition(t, "wlc_one", f.wl1.ID, testImageRef("1"))
	e := f.e
	imageCopyJob(t, e, "sjb_v2", f.st.ID, f.wl1.ID, testImageName, "v2", "2", routing.StorageJobDone)
	imageCopyJob(t, e, "sjb_v3", f.st.ID, f.wl1.ID, testImageName, "v3", "3", routing.StorageJobDone)
	imageCopyJob(t, e, "sjb_v3b", f.st.ID, f.wl1.ID, testImageName, "v3", "3", routing.StorageJobDone)
	imageCopyJob(t, e, "sjb_v0", f.st.ID, f.wl1.ID, testImageName, "v0", "a", routing.StorageJobRunning)
	imageCopyJob(t, e, "sjb_v5", f.st.ID, f.wl1.ID, testImageName, "v5", "5", routing.StorageJobRunning)
	imageCopyJob(t, e, "sjb_v6", f.st.ID, f.wl1.ID, testImageName, "v6", "6", routing.StorageJobQueued)
	imageCopyJob(t, e, "sjb_v4", f.st.ID, f.wl1.ID, testImageName, "v4", "4", routing.StorageJobFailed)
	imageCopyJob(t, e, "sjb_v7", f.st.ID, f.wl1.ID, testImageName, "v7", "7", routing.StorageJobCancelled)
	imageCopyJob(t, e, "sjb_v1", f.st.ID, f.wl1.ID, testImageName, "v1", "1", routing.StorageJobRunning)
	imageCopyJob(t, e, "sjb_other", f.st.ID, f.wl2.ID, testImageName, "v8", "8", routing.StorageJobDone)

	held, err := e.svc.heldImagesFor(e.ctx, f.wl1.ID)
	if err != nil {
		t.Fatal(err)
	}
	want := []AgentHeldImageDTO{
		{Image: testImageRef("a"), Reason: HeldReasonNext},
		{Image: testImageRef("3"), Reason: HeldReasonNext},
		{Image: testImageRef("5"), Reason: HeldReasonNext},
		{Image: testImageRef("6"), Reason: HeldReasonNext},
	}
	slices.SortFunc(want, func(a, b AgentHeldImageDTO) int { return strings.Compare(a.Image, b.Image) })
	if !reflect.DeepEqual(held, want) {
		t.Fatalf("held = %+v, want %+v", held, want)
	}
}

// TestHeldImagesDoneCopiesAreBounded: a done copy is held only as the
// newest-ranked done copy of its name, newer than every pin, and only
// while its version is catalogued.
func TestHeldImagesDoneCopiesAreBounded(t *testing.T) {
	held := func(t *testing.T, f workloadImagesFixture, serverID string) []AgentHeldImageDTO {
		t.Helper()
		out, err := f.e.svc.heldImagesFor(f.e.ctx, serverID)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	t.Run("the newer done copy supersedes the older", func(t *testing.T) {
		f := newWorkloadImagesFixture(t)
		f.ready(t, "spk_v1", "v1", "1", f.hours(0))
		f.ready(t, "spk_v2", "v2", "2", f.hours(1))
		imageCopyJob(t, f.e, "sjb_v1", f.st.ID, f.wl1.ID, testImageName, "v1", "1", routing.StorageJobDone)
		imageCopyJob(t, f.e, "sjb_v2", f.st.ID, f.wl1.ID, testImageName, "v2", "2", routing.StorageJobDone)
		if got, want := held(t, f, f.wl1.ID), []AgentHeldImageDTO{{Image: testImageRef("2"), Reason: HeldReasonNext}}; !reflect.DeepEqual(got, want) {
			t.Fatalf("held = %+v, want %+v", got, want)
		}
	})
	t.Run("a done copy older than a pin", func(t *testing.T) {
		f := newWorkloadImagesFixture(t)
		f.ready(t, "spk_v2", "v2", "2", f.hours(1))
		f.ready(t, "spk_v3", "v3", "3", f.hours(2))
		f.definition(t, "wlc_v3", f.wl1.ID, testImageRef("3"))
		imageCopyJob(t, f.e, "sjb_v2", f.st.ID, f.wl1.ID, testImageName, "v2", "2", routing.StorageJobDone)
		if got := held(t, f, f.wl1.ID); len(got) != 0 {
			t.Fatalf("held = %+v, want none", got)
		}
	})
	t.Run("a done copy of a version retention deleted", func(t *testing.T) {
		f := newWorkloadImagesFixture(t)
		f.image(t, "spk_v2", f.st.ID, testImageName, "v2", "2", routing.StoragePackageDeleting, f.hours(1), nil)
		imageCopyJob(t, f.e, "sjb_v2", f.st.ID, f.wl1.ID, testImageName, "v2", "2", routing.StorageJobDone)
		if got := held(t, f, f.wl1.ID); len(got) != 0 {
			t.Fatalf("held = %+v, want none", got)
		}
	})
	t.Run("a running copy of an old version", func(t *testing.T) {
		f := newWorkloadImagesFixture(t)
		f.ready(t, "spk_v1", "v1", "1", f.hours(0))
		f.ready(t, "spk_v3", "v3", "3", f.hours(2))
		f.definition(t, "wlc_v3", f.wl1.ID, testImageRef("3"))
		imageCopyJob(t, f.e, "sjb_v1", f.st.ID, f.wl1.ID, testImageName, "v1", "1", routing.StorageJobRunning)
		if got, want := held(t, f, f.wl1.ID), []AgentHeldImageDTO{{Image: testImageRef("1"), Reason: HeldReasonNext}}; !reflect.DeepEqual(got, want) {
			t.Fatalf("held = %+v, want %+v", got, want)
		}
	})
}

// TestWorkloadDocumentImageKeysWithoutKinds: with neither the docker nor
// the vm kind enabled a feature agent still gets its held images (the
// copies and the pins no entry names) and image names; any other agent's
// document stays the empty one it was.
func TestWorkloadDocumentImageKeysWithoutKinds(t *testing.T) {
	x := newWorkloadDocFixture(t)
	e := x.f.e
	catalogTestImage(t, e, "spk_v1", x.f.st.ID, testImageName, "v1", "1", e.now)
	imageDefinition(t, e, "wlc_img", x.wl.ID, routing.ImageReference(testImageName, imageDigest("1")))
	imageCopyJob(t, e, "sjb_v5", x.f.st.ID, x.wl.ID, testImageName, "v5", "5", routing.StorageJobRunning)
	if err := x.s.routes.ReplaceWorkloadKinds(x.ctx, x.wl.ID, nil); err != nil {
		t.Fatal(err)
	}

	without, err := x.s.AgentWorkloadDocument(x.ctx, x.wl.ID)
	if err != nil {
		t.Fatal(err)
	}
	empty := AgentWorkloadDocumentDTO{Containers: []AgentWorkloadContainerDTO{}}
	empty.ETag = agentWorkloadDocumentETag(empty)
	rawWithout, _ := json.Marshal(without)
	rawEmpty, _ := json.Marshal(empty)
	if string(rawWithout) != string(rawEmpty) {
		t.Fatalf("without the feature: %s, want %s", rawWithout, rawEmpty)
	}

	x.s.agentFeatures = fakeAgentFeatures{x.wl.ID: {AgentFeatureWorkloadDocker, AgentFeatureWorkloadImages}}
	with, err := x.s.AgentWorkloadDocument(x.ctx, x.wl.ID)
	if err != nil {
		t.Fatal(err)
	}
	wantHeld := []AgentHeldImageDTO{
		{Image: routing.ImageReference(testImageName, imageDigest("1")), Reason: HeldReasonNext},
		{Image: routing.ImageReference(testImageName, imageDigest("5")), Reason: HeldReasonNext},
	}
	if len(with.Containers) != 0 || with.RouterPort != 0 || !reflect.DeepEqual(with.HeldImages, wantHeld) ||
		!reflect.DeepEqual(with.ImageNames, []string{testImageName}) {
		t.Fatalf("no kinds with the feature: %+v", with)
	}
	if with.ETag != agentWorkloadDocumentETag(with) || with.ETag == without.ETag {
		t.Fatalf("etag = %s", with.ETag)
	}
}

// TestWorkloadDocumentBudgetCountsImageKeys: for a feature agent the write
// budget counts held_images and image_names.
func TestWorkloadDocumentBudgetCountsImageKeys(t *testing.T) {
	x := newWorkloadDocFixture(t)
	e := x.f.e
	x.s.agentFeatures = fakeAgentFeatures{x.wl.ID: {AgentFeatureWorkloadDocker, AgentFeatureWorkloadImages}}
	// About 120 KiB of held images: queued copies of distinct versions.
	for i := range 1000 {
		digest := fmt.Sprintf("sha256:%064x", i+1)
		snap := StorageJobSnapshot{
			ID: fmt.Sprintf("spk_q%d", i), Kind: routing.StorageKindImage, Name: testImageName, Version: fmt.Sprintf("q%d", i),
			ArchiveFormat: routing.StorageArchiveOCI, Image: &AgentImageCopyDTO{IndexDigest: digest, Platform: "linux/amd64"},
		}
		raw, _ := json.Marshal(snap)
		j := routing.StorageJob{
			ID: fmt.Sprintf("sjb_q%d", i), Kind: routing.StorageJobCopy, State: routing.StorageJobQueued,
			SourceServerID: x.f.st.ID, TargetServerID: x.wl.ID, PackageID: snap.ID, PackageSnapshot: string(raw), CreatedAt: e.now,
		}
		if err := e.routes.CreateStorageJob(e.ctx, j); err != nil {
			t.Fatal(err)
		}
	}
	big := strings.Repeat("y", maxContainerSecretValueBytes)
	secrets := map[string]string{}
	var err error
	for n := 0; ; n++ {
		secrets[fmt.Sprintf("S%02d", n)] = big
		if _, err = x.s.SetWorkloadContainerSecrets(x.ctx, x.f.system, x.id, secrets, nil); err != nil {
			break
		}
		if n > 64 {
			t.Fatal("budget never reached")
		}
	}
	if !errors.Is(err, ErrContainerDocumentTooLarge) {
		t.Fatalf("secret beyond the budget = %v", err)
	}
	doc, err := x.s.AgentWorkloadDocument(x.ctx, x.wl.ID)
	if err != nil {
		t.Fatal(err)
	}
	if raw, _ := json.Marshal(doc); len(doc.HeldImages) != 1000 || len(raw) > workloadDocumentBudgetBytes {
		t.Fatalf("document with image keys: %d held, %d bytes, budget %d", len(doc.HeldImages), len(raw), workloadDocumentBudgetBytes)
	}
	// Without the feature the keys are gone and the refused secret fits.
	x.s.agentFeatures = fakeAgentFeatures{x.wl.ID: {AgentFeatureWorkloadDocker}}
	if _, err := x.s.SetWorkloadContainerSecrets(x.ctx, x.f.system, x.id, secrets, nil); err != nil {
		t.Fatalf("without the image keys the secret must fit: %v", err)
	}
}

// TestCatalogImageNames: every catalogued name, sorted, at most 64.
func TestCatalogImageNames(t *testing.T) {
	f := newWorkloadImagesFixture(t)
	for i := range 70 {
		name := "img-" + strconv.Itoa(100+i)
		f.image(t, "spk_"+name, f.st.ID, name, "v1", "1", routing.StoragePackageReady, f.hours(0), nil)
	}
	names, err := f.e.svc.catalogImageNames(f.e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(names) != 64 || names[0] != "img-100" || names[63] != "img-163" || !slices.IsSorted(names) {
		t.Fatalf("names = %v", names)
	}

	// A document's image_names put the names its definitions pin first.
	f.image(t, "spk_zz", f.st.ID, "zz-pinned", "v1", "1", routing.StoragePackageReady, f.hours(0), nil)
	defs := []routing.WorkloadContainer{
		{ID: "wlc_z", Image: routing.ImageReference("zz-pinned", imageDigest("1"))},
		{ID: "wlc_u", Image: routing.ImageReference("uncatalogued", imageDigest("1"))},
		{ID: "wlc_r", Image: testContainerImage},
	}
	versions, err := f.e.svc.allImageVersions(f.e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	doc := workloadImageNames(defs, versions)
	if len(doc) != 64 || doc[0] != "uncatalogued" || doc[1] != "zz-pinned" || doc[2] != "img-100" || doc[63] != "img-161" {
		t.Fatalf("document names = %v", doc)
	}
}
