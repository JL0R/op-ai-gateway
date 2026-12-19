// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/mcpconf"
	"op-ai-gateway/internal/routing"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

// mcpContainerFixture is the MCP fixture plus a workload server whose agent
// declares workload_docker and workload_mcp, with the workload module on.
//
//	wlCM    holds the workload right on the server (and the admin scope)
//	plain   admin scope only: no right on the server (f.aiCM)
//	holder  the workload right without the admin scope
type mcpContainerFixture struct {
	*mcpFixture
	wl            routing.AIServer
	wlCM, holder  auth.Token
	plain         auth.Token
	docChanges    *atomic.Int32
	containerSeqN int
}

func newMcpContainerFixture(t *testing.T) *mcpContainerFixture {
	t.Helper()
	m := newMcpFixture(t)
	wlCM, _, _, wl, _ := addWorkloadFixture(t, m.f)
	s := m.s
	if err := s.routes.ReplaceWorkloadKinds(m.ctx, wl.ID, []routing.WorkloadKind{{Kind: routing.WorkloadKindDocker}}); err != nil {
		t.Fatal(err)
	}
	s.agentFeatures = fakeAgentFeatures{wl.ID: {AgentFeatureWorkloadDocker, AgentFeatureWorkloadMcp}}
	s.SetMcpPublicURL("https://gw.example/portal")
	t.Cleanup(s.waitPolicySideEffects)
	x := &mcpContainerFixture{mcpFixture: m, wl: wl, wlCM: wlCM, plain: m.f.aiCM, holder: token(wlCM.UserID), docChanges: &atomic.Int32{}}
	s.SetWorkloadContainerDocumentChangedHook(func(string) { x.docChanges.Add(1) })
	return x
}

// container creates a workload definition of the given type through the
// service, as wlCM; edit adjusts the request.
func (x *mcpContainerFixture) container(t *testing.T, workloadType string, edit func(*WorkloadContainerRequest)) WorkloadContainerDTO {
	t.Helper()
	x.containerSeqN++
	req := validContainerRequest(x.wl.ID)
	req.Slug = fmt.Sprintf("ctr-%d", x.containerSeqN)
	req.WorkloadType = workloadType
	if edit != nil {
		edit(&req)
	}
	dto, err := x.s.CreateWorkloadContainer(x.ctx, x.wlCM, req)
	if err != nil {
		t.Fatalf("CreateWorkloadContainer: %v", err)
	}
	return dto
}

func (x *mcpContainerFixture) createServer(principal auth.Token, containerID, slug, settings string) (McpServerDTO, error) {
	kind := mcpconf.KindContainer
	var raw json.RawMessage
	if settings != "" {
		raw = json.RawMessage(settings)
	}
	return x.s.CreateMcpServer(x.ctx, principal, McpServerRequest{Slug: &slug, Kind: kind, ContainerID: &containerID, Settings: raw})
}

func credField(name, env string, required bool) string {
	return fmt.Sprintf(`{"name":%q,"label":%q,"env":%q,"required":%v}`, name, strings.ToUpper(name), env, required)
}

func TestContainerMcpServerCreateRules(t *testing.T) {
	x := newMcpContainerFixture(t)
	pinned := func(r *WorkloadContainerRequest) { r.Mode = routing.WorkloadModePinned }
	noPort := func(r *WorkloadContainerRequest) { r.Port, r.Mode = nil, routing.WorkloadModeManual }

	t.Run("a holder of the workload right creates it", func(t *testing.T) {
		c := x.container(t, routing.WorkloadTypeMcp, nil)
		before := x.docChanges.Load()
		dto, err := x.createServer(x.wlCM, c.ID, "files", "")
		if err != nil {
			t.Fatal(err)
		}
		if dto.Kind != mcpconf.KindContainer || dto.ContainerID != c.ID || dto.Slug != "files" {
			t.Fatalf("dto = %+v", dto)
		}
		var set map[string]any
		if err := json.Unmarshal(dto.Settings, &set); err != nil || set["transport"] != "http" || set["mcp_path"] != "/mcp" ||
			set["identity"] != "none" || set["approval"] != "required" || set["max_instances"] != float64(20) {
			t.Fatalf("settings = %s, %v", dto.Settings, err)
		}
		if x.docChanges.Load() == before {
			t.Error("creating a container server did not push the workload document")
		}
	})
	t.Run("admin scope alone is not enough", func(t *testing.T) {
		c := x.container(t, routing.WorkloadTypeMcp, nil)
		if _, err := x.createServer(x.plain, c.ID, "plain-admin", ""); !errors.Is(err, ErrContainerNotFound) {
			t.Fatalf("admin without the workload right = %v, want ErrContainerNotFound", err)
		}
		if _, err := x.createServer(x.f.stranger, c.ID, "stranger", ""); !errors.Is(err, ErrContainerNotFound) {
			t.Fatalf("stranger = %v, want ErrContainerNotFound", err)
		}
		// A holder without the admin scope may create it.
		if _, err := x.createServer(x.holder, c.ID, "holder-made", ""); err != nil {
			t.Fatalf("holder without the admin scope = %v", err)
		}
	})
	t.Run("unknown or missing container", func(t *testing.T) {
		if _, err := x.createServer(x.wlCM, "ctr_ghost", "ghost", ""); !errors.Is(err, ErrContainerNotFound) {
			t.Fatalf("unknown container = %v", err)
		}
		if _, err := x.s.CreateMcpServer(x.ctx, x.wlCM, McpServerRequest{Slug: ptr("nocontainer"), Kind: mcpconf.KindContainer}); !errors.Is(err, ErrContainerNotFound) {
			t.Fatalf("no container_id = %v", err)
		}
	})
	t.Run("agent without workload_mcp", func(t *testing.T) {
		c := x.container(t, routing.WorkloadTypeMcp, nil)
		x.s.agentFeatures = fakeAgentFeatures{x.wl.ID: {AgentFeatureWorkloadDocker}}
		defer func() {
			x.s.agentFeatures = fakeAgentFeatures{x.wl.ID: {AgentFeatureWorkloadDocker, AgentFeatureWorkloadMcp}}
		}()
		if _, err := x.createServer(x.wlCM, c.ID, "old-agent", ""); !errors.Is(err, ErrMcpAgentUnsupported) {
			t.Fatalf("err = %v, want ErrMcpAgentUnsupported", err)
		}
	})
	t.Run("generic container", func(t *testing.T) {
		c := x.container(t, routing.WorkloadTypeGeneric, nil)
		if _, err := x.createServer(x.wlCM, c.ID, "generic", ""); !errors.Is(err, ErrMcpContainerNotMcp) {
			t.Fatalf("err = %v, want ErrMcpContainerNotMcp", err)
		}
	})
	t.Run("jwt over stdio", func(t *testing.T) {
		c := x.container(t, routing.WorkloadTypeMcp, noPort)
		if _, err := x.createServer(x.wlCM, c.ID, "jwt-stdio", `{"transport":"stdio","identity":"jwt"}`); !errors.Is(err, ErrMcpIdentityTransportInvalid) {
			t.Fatalf("err = %v, want ErrMcpIdentityTransportInvalid", err)
		}
		if _, err := x.createServer(x.wlCM, c.ID, "stdio-ok", `{"transport":"stdio","identity":"none"}`); err != nil {
			t.Fatalf("stdio without a port = %v", err)
		}
	})
	t.Run("transport must match the port", func(t *testing.T) {
		withPort := x.container(t, routing.WorkloadTypeMcp, nil)
		if _, err := x.createServer(x.wlCM, withPort.ID, "stdio-port", `{"transport":"stdio"}`); !errors.Is(err, mcpconf.ErrSettingsInvalid) {
			t.Fatalf("stdio with a port = %v", err)
		}
		without := x.container(t, routing.WorkloadTypeMcp, noPort)
		if _, err := x.createServer(x.wlCM, without.ID, "http-noport", `{"transport":"http"}`); !errors.Is(err, mcpconf.ErrSettingsInvalid) {
			t.Fatalf("http without a port = %v", err)
		}
	})
	t.Run("per_user on a pinned container", func(t *testing.T) {
		c := x.container(t, routing.WorkloadTypeMcp, pinned)
		if _, err := x.createServer(x.wlCM, c.ID, "pin-user", `{"identity":"per_user"}`); !errors.Is(err, ErrMcpPerUserNotPinnable) {
			t.Fatalf("err = %v, want ErrMcpPerUserNotPinnable", err)
		}
		if _, err := x.createServer(x.wlCM, c.ID, "pin-jwt", `{"identity":"jwt"}`); err != nil {
			t.Fatalf("a shared pinned server = %v", err)
		}
	})
	t.Run("credential env collides", func(t *testing.T) {
		c := x.container(t, routing.WorkloadTypeMcp, func(r *WorkloadContainerRequest) { r.Env = map[string]string{"API_KEY": "x"} })
		doc := `{"identity":"per_user","user_credentials":[` + credField("key", "API_KEY", true) + `]}`
		if _, err := x.createServer(x.wlCM, c.ID, "env-clash", doc); !errors.Is(err, ErrMcpCredentialsInvalid) {
			t.Fatalf("env collision = %v", err)
		}
		dup := `{"identity":"per_user","user_credentials":[` + credField("a", "SAME", true) + `,` + credField("b", "SAME", false) + `]}`
		if _, err := x.createServer(x.wlCM, c.ID, "env-dup", dup); !errors.Is(err, ErrMcpCredentialsInvalid) {
			t.Fatalf("duplicate env = %v", err)
		}
		// A secret name of the definition counts as its env too.
		if _, err := x.s.SetWorkloadContainerSecrets(x.ctx, x.wlCM, c.ID, map[string]string{"SECRET_TOKEN": "s"}, nil); err != nil {
			t.Fatal(err)
		}
		clash := `{"identity":"per_user","user_credentials":[` + credField("t", "SECRET_TOKEN", true) + `]}`
		if _, err := x.createServer(x.wlCM, c.ID, "secret-clash", clash); !errors.Is(err, ErrMcpCredentialsInvalid) {
			t.Fatalf("secret name collision = %v", err)
		}
	})
	t.Run("one container is one server", func(t *testing.T) {
		c := x.container(t, routing.WorkloadTypeMcp, nil)
		if _, err := x.createServer(x.wlCM, c.ID, "first", ""); err != nil {
			t.Fatal(err)
		}
		if _, err := x.createServer(x.wlCM, c.ID, "second", ""); !errors.Is(err, ErrMcpContainerInUse) {
			t.Fatalf("err = %v, want ErrMcpContainerInUse", err)
		}
	})
	t.Run("workload module off", func(t *testing.T) {
		c := x.container(t, routing.WorkloadTypeMcp, nil)
		setWorkloadModule(t, x.s, false)
		defer setWorkloadModule(t, x.s, true)
		if _, err := x.createServer(x.wlCM, c.ID, "module-off", ""); !errors.Is(err, ErrWorkloadModuleDisabled) {
			t.Fatalf("err = %v, want ErrWorkloadModuleDisabled", err)
		}
	})
	t.Run("mcp module off", func(t *testing.T) {
		c := x.container(t, routing.WorkloadTypeMcp, nil)
		setMcpModule(t, x.s, false)
		defer setMcpModule(t, x.s, true)
		if _, err := x.createServer(x.wlCM, c.ID, "mcp-off", ""); !errors.Is(err, ErrMcpModuleDisabled) {
			t.Fatalf("err = %v, want ErrMcpModuleDisabled", err)
		}
	})
}

func ptr[T any](v T) *T { return &v }

func TestMcpContainerNotLinkable(t *testing.T) {
	x := newMcpContainerFixture(t)
	c := x.container(t, routing.WorkloadTypeMcp, nil)
	generic := x.container(t, routing.WorkloadTypeGeneric, nil)

	// Container side.
	if _, err := x.s.SetWorkloadContainerResourceGroups(x.ctx, x.f.system, c.ID, []string{x.rgLinked.ID}); !errors.Is(err, ErrContainerMcpNotLinkable) {
		t.Fatalf("container side = %v, want ErrContainerMcpNotLinkable", err)
	}
	// Resource-group side.
	if _, err := x.s.SetResourceGroupContainers(x.ctx, x.f.system, x.rgLinked.ID, []string{c.ID}); !errors.Is(err, ErrContainerMcpNotLinkable) {
		t.Fatalf("group side = %v, want ErrContainerMcpNotLinkable", err)
	}
	if ids, _ := x.s.routes.ResourceGroupContainers(x.ctx, x.rgLinked.ID); len(ids) != 0 {
		t.Fatalf("a refused link was written: %v", ids)
	}
	// A generic container still links, and the picker leaves the mcp one out.
	if _, err := x.s.SetResourceGroupContainers(x.ctx, x.f.system, x.rgLinked.ID, []string{generic.ID}); err != nil {
		t.Fatalf("generic link = %v", err)
	}
	cands, err := x.s.ResourceGroupContainerCandidates(x.ctx, x.f.system, x.rgLinked.ID)
	if err != nil || len(cands) != 1 || cands[0].ID != generic.ID {
		t.Fatalf("candidates = %+v, %v; want only the generic container", cands, err)
	}
	// The container-URL grant never opens an mcp container.
	if _, err := x.s.ContainerAccess(x.ctx, token("usr_pdirect"), "ctr-1"); !errors.Is(err, ErrContainerNotFound) {
		t.Fatalf("ContainerAccess on an mcp container = %v", err)
	}
	// Switching a linked generic container to mcp is refused too.
	req := validContainerRequest(x.wl.ID)
	req.Slug, req.WorkloadType = generic.Slug, routing.WorkloadTypeMcp
	if _, err := x.s.UpdateWorkloadContainer(x.ctx, x.wlCM, generic.ID, req); !errors.Is(err, ErrContainerMcpNotLinkable) {
		t.Fatalf("generic -> mcp while linked = %v", err)
	}
}

func TestMcpContainerIDImmutable(t *testing.T) {
	x := newMcpContainerFixture(t)
	a := x.container(t, routing.WorkloadTypeMcp, nil)
	b := x.container(t, routing.WorkloadTypeMcp, nil)
	dto, err := x.createServer(x.wlCM, a.ID, "pinned-to-a", "")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := x.s.GetMcpServer(x.ctx, x.wlCM, dto.ID); err != nil || got.ContainerID != a.ID {
		t.Fatalf("get = %+v, %v; want container_id %s", got, err, a.ID)
	}
	if _, err := x.s.UpdateMcpServer(x.ctx, x.wlCM, dto.ID, McpServerRequest{ContainerID: &b.ID}); !errors.Is(err, ErrMcpContainerImmutable) {
		t.Fatalf("another container = %v, want ErrMcpContainerImmutable", err)
	}
	same := a.ID
	name := "Renamed"
	if got, err := x.s.UpdateMcpServer(x.ctx, x.wlCM, dto.ID, McpServerRequest{ContainerID: &same, Name: &name}); err != nil || got.ContainerID != a.ID || got.Name != name {
		t.Fatalf("the same container = %+v, %v", got, err)
	}
	// A settings change re-validates against the definition and pushes the document.
	before := x.docChanges.Load()
	got, err := x.s.UpdateMcpServer(x.ctx, x.wlCM, dto.ID, McpServerRequest{Settings: json.RawMessage(`{"identity":"per_user","max_instances":5}`)})
	if err != nil || !strings.Contains(string(got.Settings), `"max_instances":5`) || x.docChanges.Load() == before {
		t.Fatalf("settings update = %s, %v (doc pushes %d -> %d)", got.Settings, err, before, x.docChanges.Load())
	}
	// Plain admin without the right may read but not write.
	if _, err := x.s.GetMcpServer(x.ctx, x.plain, dto.ID); err != nil {
		t.Fatalf("admin read = %v", err)
	}
	if _, err := x.s.UpdateMcpServer(x.ctx, x.plain, dto.ID, McpServerRequest{Name: &name}); !errors.Is(err, ErrPrincipalForbidden) {
		t.Fatalf("admin write = %v, want ErrPrincipalForbidden", err)
	}
	if err := x.s.DeleteMcpServer(x.ctx, x.plain, dto.ID); !errors.Is(err, ErrPrincipalForbidden) {
		t.Fatalf("admin delete = %v, want ErrPrincipalForbidden", err)
	}
	// A definition edit may not break the server: pinned + per_user, and a
	// switch back to generic while the server runs there.
	pin := validContainerRequest(x.wl.ID)
	pin.Slug, pin.WorkloadType, pin.Mode = a.Slug, routing.WorkloadTypeMcp, routing.WorkloadModePinned
	if _, err := x.s.UpdateWorkloadContainer(x.ctx, x.wlCM, a.ID, pin); !errors.Is(err, ErrMcpPerUserNotPinnable) {
		t.Fatalf("pin a per_user container = %v", err)
	}
	gen := validContainerRequest(x.wl.ID)
	gen.Slug, gen.WorkloadType = a.Slug, routing.WorkloadTypeGeneric
	if _, err := x.s.UpdateWorkloadContainer(x.ctx, x.wlCM, a.ID, gen); !errors.Is(err, ErrMcpContainerInUse) {
		t.Fatalf("mcp -> generic while a server runs = %v", err)
	}
	if err := x.s.DeleteMcpServer(x.ctx, x.wlCM, dto.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := x.s.GetMcpServer(x.ctx, x.wlCM, dto.ID); !errors.Is(err, ErrMcpServerNotFound) && !errors.Is(err, ErrPrincipalForbidden) {
		t.Fatalf("after delete = %v", err)
	}
	if _, err := x.s.routes.WorkloadContainer(x.ctx, a.ID); err != nil {
		t.Fatalf("deleting the server removed the definition: %v", err)
	}
}

// CanManageMcpServers is the list's 200/403 predicate, never a second copy of it.
func TestCanManageMcpServersFollowsTheList(t *testing.T) {
	x := newMcpContainerFixture(t)
	check := func(label string) {
		t.Helper()
		for _, p := range []auth.Token{x.plain, x.holder, x.f.stranger, token("usr_pdirect")} {
			_, lerr := x.s.ListMcpServers(x.ctx, p)
			got, err := x.s.CanManageMcpServers(x.ctx, p)
			if err != nil {
				t.Fatalf("%s %s: %v", label, p.UserID, err)
			}
			if want := lerr == nil; got != want {
				t.Errorf("%s %s: can_manage = %v, list error = %v", label, p.UserID, got, lerr)
			}
		}
	}
	check("workload on")
	if ok, _ := x.s.CanManageMcpServers(x.ctx, x.holder); !ok {
		t.Fatal("a workload-right holder must be able to manage")
	}
	setWorkloadModule(t, x.s, false)
	check("workload off")
	if ok, _ := x.s.CanManageMcpServers(x.ctx, x.holder); ok {
		t.Fatal("with the workload module off a holder is just a user")
	}
}

func TestMcpServerListVisibility(t *testing.T) {
	x := newMcpContainerFixture(t)
	// The answer follows the right, not the data: a holder with no container
	// server yet gets an empty list, not a 403.
	if list, err := x.s.ListMcpServers(x.ctx, x.holder); err != nil || list == nil || len(list) != 0 {
		t.Fatalf("holder list before any container server = %#v, %v; want an empty list", list, err)
	}
	builtin := x.create(t, "search", mcpconf.KindWebSearch, webSettings(""))
	c := x.container(t, routing.WorkloadTypeMcp, nil)
	cont, err := x.createServer(x.wlCM, c.ID, "files", "")
	if err != nil {
		t.Fatal(err)
	}
	ids := func(list []McpServerDTO) []string {
		out := make([]string, 0, len(list))
		for _, d := range list {
			out = append(out, d.ID)
		}
		slices.Sort(out)
		return out
	}
	want := []string{builtin.ID, cont.ID}
	slices.Sort(want)

	list, err := x.s.ListMcpServers(x.ctx, x.plain)
	if err != nil || !slices.Equal(ids(list), want) {
		t.Fatalf("admin list = %v, %v; want built-ins and container servers", ids(list), err)
	}
	// A holder without the admin scope sees the container server only.
	list, err = x.s.ListMcpServers(x.ctx, x.holder)
	if err != nil || !slices.Equal(ids(list), []string{cont.ID}) {
		t.Fatalf("holder list = %v, %v; want only the container server", ids(list), err)
	}
	if _, err := x.s.GetMcpServer(x.ctx, x.holder, cont.ID); err != nil {
		t.Fatalf("holder get container server = %v", err)
	}
	// For a holder an invisible and an unknown id are the same 404.
	for name, id := range map[string]string{"built-in": builtin.ID, "unknown": "mcp_ghost"} {
		if _, err := x.s.GetMcpServer(x.ctx, x.holder, id); !errors.Is(err, ErrMcpServerNotFound) {
			t.Fatalf("holder get %s = %v, want ErrMcpServerNotFound", name, err)
		}
	}
	// No right anywhere: 403 on the list and on get, an unknown id included.
	for _, p := range []auth.Token{x.f.stranger, token("usr_pdirect")} {
		if _, err := x.s.ListMcpServers(x.ctx, p); !errors.Is(err, ErrPrincipalForbidden) {
			t.Errorf("%s list = %v, want ErrPrincipalForbidden", p.UserID, err)
		}
		for _, id := range []string{cont.ID, "mcp_ghost"} {
			if _, err := x.s.GetMcpServer(x.ctx, p, id); !errors.Is(err, ErrPrincipalForbidden) {
				t.Errorf("%s get %s = %v, want ErrPrincipalForbidden", p.UserID, id, err)
			}
		}
	}
	// With the workload module off a holder is just a user.
	setWorkloadModule(t, x.s, false)
	if _, err := x.s.ListMcpServers(x.ctx, x.holder); !errors.Is(err, ErrPrincipalForbidden) {
		t.Errorf("holder list with the workload module off = %v", err)
	}
	// Writing is the module error for everyone who holds the right, a stranger stays 403.
	name := "x"
	if _, err := x.s.UpdateMcpServer(x.ctx, x.holder, cont.ID, McpServerRequest{Name: &name}); !errors.Is(err, ErrWorkloadModuleDisabled) {
		t.Errorf("holder write with the workload module off = %v, want ErrWorkloadModuleDisabled", err)
	}
	if _, err := x.s.UpdateMcpServer(x.ctx, x.wlCM, cont.ID, McpServerRequest{Name: &name}); !errors.Is(err, ErrWorkloadModuleDisabled) {
		t.Errorf("admin holder write with the workload module off = %v, want ErrWorkloadModuleDisabled", err)
	}
	if _, err := x.s.UpdateMcpServer(x.ctx, x.f.stranger, cont.ID, McpServerRequest{Name: &name}); !errors.Is(err, ErrPrincipalForbidden) {
		t.Errorf("stranger write with the workload module off = %v, want ErrPrincipalForbidden", err)
	}
	if list, err := x.s.ListMcpServers(x.ctx, x.plain); err != nil || len(list) != 2 {
		t.Errorf("admin list with the workload module off = %d, %v", len(list), err)
	}
}

func TestMcpDeleteContainerRemovesServer(t *testing.T) {
	x := newMcpContainerFixture(t)
	c := x.container(t, routing.WorkloadTypeMcp, nil)
	srv, err := x.createServer(x.wlCM, c.ID, "gone", "")
	if err != nil {
		t.Fatal(err)
	}
	x.changes.take()
	if err := x.s.DeleteWorkloadContainer(x.ctx, x.wlCM, c.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := x.s.routes.McpServer(x.ctx, srv.ID); err == nil {
		t.Fatal("the MCP server outlived its container")
	}
	var told bool
	for _, ch := range x.changes.take() {
		told = told || slices.Contains(ch.ServerIDs, srv.ID)
	}
	if !told {
		t.Error("deleting the container did not announce the removed MCP server")
	}
}

func TestDocumentCarriesMcpFields(t *testing.T) {
	x := newMcpContainerFixture(t)
	gen := x.container(t, routing.WorkloadTypeGeneric, nil)
	genBefore := mustDocEntry(t, x, gen.ID)
	if genBefore.WorkloadType != "generic" || genBefore.PerUser || genBefore.MaxInstances != 0 {
		t.Fatalf("generic entry = %+v", genBefore)
	}

	c := x.container(t, routing.WorkloadTypeMcp, nil)
	bare := mustDocEntry(t, x, c.ID)
	if bare.WorkloadType != "mcp" || bare.Transport != "http" || bare.PerUser {
		t.Fatalf("mcp entry without a server = %+v", bare)
	}
	srv, err := x.createServer(x.wlCM, c.ID, "doc", `{"transport":"http","identity":"jwt"}`)
	if err != nil {
		t.Fatal(err)
	}
	httpEntry := mustDocEntry(t, x, c.ID)
	if httpEntry.Transport != "http" || httpEntry.PerUser || httpEntry.MaxInstances != 0 {
		t.Fatalf("jwt entry = %+v", httpEntry)
	}
	hashes := map[string]string{"http/jwt": httpEntry.SpecHash}
	step := func(name, settings string, wantTransport string, wantPerUser bool, wantMax int) {
		t.Helper()
		if _, err := x.s.UpdateMcpServer(x.ctx, x.wlCM, srv.ID, McpServerRequest{Settings: json.RawMessage(settings)}); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		e := mustDocEntry(t, x, c.ID)
		if e.Transport != wantTransport || e.PerUser != wantPerUser || e.MaxInstances != wantMax {
			t.Fatalf("%s entry = %+v", name, e)
		}
		for other, h := range hashes {
			if h == e.SpecHash {
				t.Errorf("%s keeps the spec hash of %s: the agent would not recreate the container", name, other)
			}
		}
		hashes[name] = e.SpecHash
	}
	// jwt carries the OP_GATEWAY_* environment and none does not, so the hash
	// follows the identity (the container is recreated without the keys).
	if _, err := x.s.UpdateMcpServer(x.ctx, x.wlCM, srv.ID, McpServerRequest{Settings: json.RawMessage(`{"identity":"none"}`)}); err != nil {
		t.Fatal(err)
	}
	if e := mustDocEntry(t, x, c.ID); e.SpecHash == httpEntry.SpecHash || e.Env["OP_GATEWAY_ISSUER"] != "" {
		t.Errorf("jwt -> none kept the jwt hash or env: %+v", e.Env)
	}
	if _, err := x.s.UpdateMcpServer(x.ctx, x.wlCM, srv.ID, McpServerRequest{Settings: json.RawMessage(`{"identity":"jwt"}`)}); err != nil {
		t.Fatal(err)
	}
	if e := mustDocEntry(t, x, c.ID); e.SpecHash != httpEntry.SpecHash {
		t.Error("none -> jwt did not return to the jwt hash")
	}
	// per_user flip, and a max_instances change under per_user.
	step("per_user/20", `{"identity":"per_user"}`, "http", true, 20)
	step("per_user/5", `{"identity":"per_user","max_instances":5}`, "http", true, 5)
	// The credential declarations shape every instance's environment: a new
	// field, or a field moved to another env name, drops the running
	// instances (they would keep the old names until they idle out).
	step("per_user/5 FOO", `{"identity":"per_user","max_instances":5,"user_credentials":[{"name":"key","env":"FOO"}]}`, "http", true, 5)
	step("per_user/5 BAR", `{"identity":"per_user","max_instances":5,"user_credentials":[{"name":"key","env":"BAR"}]}`, "http", true, 5)
	step("per_user/5 BAR+BAZ", `{"identity":"per_user","max_instances":5,"user_credentials":[{"name":"key","env":"BAR"},{"name":"other","env":"BAZ"}]}`, "http", true, 5)
	before := mustDocEntry(t, x, c.ID).SpecHash
	// A label, the required flag or the order changes no instance's env.
	if _, err := x.s.UpdateMcpServer(x.ctx, x.wlCM, srv.ID, McpServerRequest{Settings: json.RawMessage(`{"identity":"per_user","max_instances":5,"user_credentials":[{"name":"other","env":"BAZ","label":"Other"},{"name":"key","env":"BAR","required":true}]}`)}); err != nil {
		t.Fatal(err)
	}
	if after := mustDocEntry(t, x, c.ID).SpecHash; after != before {
		t.Error("a label, required or order change moved the spec hash")
	}
	// A transport change needs a definition without a port.
	req := validContainerRequest(x.wl.ID)
	req.Slug, req.WorkloadType, req.Port, req.Mode = c.Slug, routing.WorkloadTypeMcp, nil, routing.WorkloadModeManual
	if _, err := x.s.UpdateWorkloadContainer(x.ctx, x.wlCM, c.ID, req); !errors.Is(err, mcpconf.ErrSettingsInvalid) {
		t.Fatalf("dropping the port under an http server = %v", err)
	}
	other := x.container(t, routing.WorkloadTypeMcp, func(r *WorkloadContainerRequest) { r.Port, r.Mode = nil, routing.WorkloadModeManual })
	otherSrv, err := x.createServer(x.wlCM, other.ID, "stdio", `{"transport":"stdio","identity":"none"}`)
	if err != nil {
		t.Fatal(err)
	}
	stdio := mustDocEntry(t, x, other.ID)
	if stdio.Transport != "stdio" {
		t.Fatalf("stdio entry = %+v", stdio)
	}
	// Flipping only the transport (same container otherwise) changes the hash.
	if _, err := x.s.UpdateMcpServer(x.ctx, x.wlCM, otherSrv.ID, McpServerRequest{Settings: json.RawMessage(`{"transport":"stdio","identity":"per_user"}`)}); err != nil {
		t.Fatal(err)
	}
	if again := mustDocEntry(t, x, other.ID); again.SpecHash == stdio.SpecHash {
		t.Error("per_user on a stdio container kept the spec hash")
	}
	// A generic container's hash does not move with any of this.
	if genAfter := mustDocEntry(t, x, gen.ID); genAfter.SpecHash != genBefore.SpecHash {
		t.Errorf("generic spec hash changed: %s -> %s", genBefore.SpecHash, genAfter.SpecHash)
	}
	// The hash itself covers each of the four fields.
	base := AgentWorkloadContainerDTO{ID: "x", Image: "i", WorkloadType: "mcp", Transport: "http"}
	h := workloadSpecHash(base)
	for name, mut := range map[string]func(*AgentWorkloadContainerDTO){
		"transport":     func(d *AgentWorkloadContainerDTO) { d.Transport = "stdio" },
		"per_user":      func(d *AgentWorkloadContainerDTO) { d.PerUser = true },
		"max_instances": func(d *AgentWorkloadContainerDTO) { d.PerUser, d.MaxInstances = true, 7 },
		"workload_type": func(d *AgentWorkloadContainerDTO) { d.WorkloadType = "generic" },
	} {
		d := base
		mut(&d)
		if workloadSpecHash(d) == h {
			t.Errorf("workloadSpecHash ignores %s", name)
		}
	}
	generic := AgentWorkloadContainerDTO{ID: "x", Image: "i", WorkloadType: "generic"}
	noMcpFields := AgentWorkloadContainerDTO{ID: "x", Image: "i"}
	if workloadSpecHash(generic) != workloadSpecHash(noMcpFields) {
		t.Error("a generic container's hash depends on the MCP fields")
	}
}

func mustDocEntry(t *testing.T, x *mcpContainerFixture, id string) AgentWorkloadContainerDTO {
	t.Helper()
	doc, err := x.s.AgentWorkloadDocument(context.Background(), x.wl.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range doc.Containers {
		if e.ID == id {
			return e
		}
	}
	t.Fatalf("container %s not in the document", id)
	return AgentWorkloadContainerDTO{}
}

// failingMcpByContainer fails the MCP server read behind a container.
type failingMcpByContainer struct{ routing.Store }

func (failingMcpByContainer) McpServerByContainer(context.Context, string) (routing.McpServer, error) {
	return routing.McpServer{}, errMcpStore
}

func TestDocumentFailsWhenMcpServerCannotBeRead(t *testing.T) {
	x := newMcpContainerFixture(t)
	c := x.container(t, routing.WorkloadTypeMcp, nil)
	if _, err := x.createServer(x.wlCM, c.ID, "doc-err", `{"identity":"per_user"}`); err != nil {
		t.Fatal(err)
	}
	good := mustDocEntry(t, x, c.ID)
	if !good.PerUser {
		t.Fatalf("entry = %+v", good)
	}
	real := x.s.routes
	x.s.routes = failingMcpByContainer{real}
	if doc, err := x.s.AgentWorkloadDocument(x.ctx, x.wl.ID); !errors.Is(err, errMcpStore) {
		t.Fatalf("a store error behind an mcp container = %+v, %v; want the error, not a default-mode entry", doc, err)
	}
	x.s.routes = real
	// A stored document that no longer parses fails too, instead of defaulting.
	srv, err := real.McpServerByContainer(x.ctx, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	srv.Settings = json.RawMessage(`{"transport":"carrier-pigeon"}`)
	if _, err := real.UpdateMcpServer(x.ctx, srv); err != nil {
		t.Fatal(err)
	}
	if doc, err := x.s.AgentWorkloadDocument(x.ctx, x.wl.ID); err == nil {
		t.Fatalf("unparseable settings gave a document %+v", doc)
	}
}

func TestMcpDefinitionNeedsAgentSupport(t *testing.T) {
	x := newMcpContainerFixture(t)
	other := mustCreateAIServer(t, x.e, routing.AIServer{ID: "srv_old", Name: "old", Roles: []string{routing.ServerRoleWorkload}})
	if err := x.e.routes.SetServerOwners(x.ctx, other.ID, []string{"usr_owner"}); err != nil {
		t.Fatal(err)
	}
	if err := x.e.routes.SetServerAdminGroup(x.ctx, other.ID, x.f.ag.ID); err != nil {
		t.Fatal(err)
	}
	x.s.agentFeatures = fakeAgentFeatures{x.wl.ID: {AgentFeatureWorkloadDocker, AgentFeatureWorkloadMcp}, other.ID: {AgentFeatureWorkloadDocker}}

	// Creating an mcp definition on an old agent.
	req := validContainerRequest(other.ID)
	req.Slug, req.WorkloadType = "old-create", routing.WorkloadTypeMcp
	if _, err := x.s.CreateWorkloadContainer(x.ctx, x.wlCM, req); !errors.Is(err, ErrMcpAgentUnsupported) {
		t.Fatalf("create on an old agent = %v, want ErrMcpAgentUnsupported", err)
	}
	// Switching a generic definition to mcp there.
	req.WorkloadType = routing.WorkloadTypeGeneric
	gen, err := x.s.CreateWorkloadContainer(x.ctx, x.wlCM, req)
	if err != nil {
		t.Fatal(err)
	}
	req.WorkloadType = routing.WorkloadTypeMcp
	if _, err := x.s.UpdateWorkloadContainer(x.ctx, x.wlCM, gen.ID, req); !errors.Is(err, ErrMcpAgentUnsupported) {
		t.Fatalf("generic -> mcp on an old agent = %v, want ErrMcpAgentUnsupported", err)
	}
	// Moving an mcp definition with its running server to an old agent.
	c := x.container(t, routing.WorkloadTypeMcp, nil)
	if _, err := x.createServer(x.wlCM, c.ID, "mover", ""); err != nil {
		t.Fatal(err)
	}
	move := validContainerRequest(other.ID)
	move.Slug, move.WorkloadType = c.Slug, routing.WorkloadTypeMcp
	if _, err := x.s.UpdateWorkloadContainer(x.ctx, x.wlCM, c.ID, move); !errors.Is(err, ErrMcpAgentUnsupported) {
		t.Fatalf("move to an old agent = %v, want ErrMcpAgentUnsupported", err)
	}
	if got, _ := x.s.routes.WorkloadContainer(x.ctx, c.ID); got.ServerID != x.wl.ID {
		t.Fatalf("the refused move was stored: server %s", got.ServerID)
	}
	// An unrelated edit while the declaration is unknown is not blocked.
	x.s.agentFeatures = fakeAgentFeatures{}
	same := validContainerRequest(x.wl.ID)
	same.Slug, same.WorkloadType, same.Name = c.Slug, routing.WorkloadTypeMcp, "Renamed"
	if _, err := x.s.UpdateWorkloadContainer(x.ctx, x.wlCM, c.ID, same); err != nil {
		t.Fatalf("a rename with an unknown declaration = %v", err)
	}
}
