// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"encoding/json"
	"errors"
	"op-ai-gateway/internal/routing"
	"reflect"
	"slices"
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
