// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"encoding/json"
	"errors"
	"fmt"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"op-ai-gateway/internal/storeerr"
	"strings"
	"testing"
)

// agentTemplateFixture is the container fixture with the agents module on and
// a user (own) who holds the own-agents right through the access group.
type agentTemplateFixture struct {
	*mcpContainerFixture
	own   auth.Token
	other auth.Token
}

func newAgentTemplateFixture(t *testing.T) *agentTemplateFixture {
	t.Helper()
	x := &agentTemplateFixture{mcpContainerFixture: newMcpContainerFixture(t)}
	setAgentsModule(t, x.s, true)
	e := x.e
	for _, id := range []string{"usr_own", "usr_other"} {
		e.createUser(id, "admin")
	}
	e.mustAddMembers(x.f.system, x.f.sg.ID, "usr_own", "usr_other")
	e.mustAddMembers(x.f.agOwner, x.f.ag.ID, "usr_own", "usr_other")
	for _, id := range []string{"usr_own", "usr_other"} {
		if err := x.s.PromoteManager(x.ctx, x.f.agOwner, x.f.ag.ID, id, ManagerPermissions{CanCreateOwnAgents: true}); err != nil {
			t.Fatal(err)
		}
	}
	x.own, x.other = token("usr_own"), token("usr_other")
	return x
}

func (x *agentTemplateFixture) input(slug string) AgentTemplateInput {
	return AgentTemplateInput{Slug: slug, Name: slug, ServerID: x.wl.ID, Image: testContainerImage, MemoryMB: 256}
}

func (x *agentTemplateFixture) create(t *testing.T, principal auth.Token, in AgentTemplateInput) AgentTemplateDTO {
	t.Helper()
	dto, err := x.s.CreateAgentTemplate(x.ctx, principal, in)
	if err != nil {
		t.Fatalf("CreateAgentTemplate(%s): %v", in.Slug, err)
	}
	return dto
}

func TestApprovalWaitSecondsRange(t *testing.T) {
	x := newAgentTemplateFixture(t)
	for secs, want := range map[int]error{59: ErrAgentTimeoutInvalid, 3501: ErrAgentTimeoutInvalid, -1: ErrAgentTimeoutInvalid} {
		in := x.input("wait")
		in.ApprovalWaitSeconds = secs
		if _, err := x.s.CreateAgentTemplate(x.ctx, x.wlCM, in); !errors.Is(err, want) {
			t.Fatalf("approval_wait_seconds %d = %v, want %v", secs, err, want)
		}
	}
	for secs, want := range map[int]int{0: 3300, 60: 60, 3500: 3500} {
		in := x.input("wait")
		in.ApprovalWaitSeconds = secs
		dto := x.create(t, x.wlCM, in)
		if dto.ApprovalWaitSeconds != want {
			t.Fatalf("approval_wait_seconds %d stored as %d, want %d", secs, dto.ApprovalWaitSeconds, want)
		}
		if err := x.s.DeleteAgentTemplate(x.ctx, x.wlCM, dto.ID); err != nil {
			t.Fatal(err)
		}
	}
}

// TestAgentTemplateSyncSettings: the area sync settings default to auto, 30 s,
// 1000:1000 and no state directory, and an explicit value (root's 0 included)
// is stored and survives an update that leaves the pointers unset as defaults.
func TestAgentTemplateSyncSettings(t *testing.T) {
	x := newAgentTemplateFixture(t)
	dto := x.create(t, x.wlCM, x.input("sync-default"))
	if dto.SyncMode != routing.AgentSyncAuto || dto.SyncIntervalSeconds != 30 || dto.WorkspaceUID != 1000 || dto.WorkspaceGID != 1000 || dto.StateDir != "" {
		t.Fatalf("defaults = %q %d %d %d %q", dto.SyncMode, dto.SyncIntervalSeconds, dto.WorkspaceUID, dto.WorkspaceGID, dto.StateDir)
	}
	in := x.input("sync-set")
	zero, gid := 0, 1002
	in.SyncMode, in.SyncIntervalSeconds, in.WorkspaceUID, in.WorkspaceGID, in.StateDir = routing.AgentSyncStartEnd, 60, &zero, &gid, " /home/node/.codex "
	dto = x.create(t, x.wlCM, in)
	if dto.SyncMode != routing.AgentSyncStartEnd || dto.SyncIntervalSeconds != 60 || dto.WorkspaceUID != 0 || dto.WorkspaceGID != 1002 || dto.StateDir != "/home/node/.codex" {
		t.Fatalf("stored = %q %d %d %d %q", dto.SyncMode, dto.SyncIntervalSeconds, dto.WorkspaceUID, dto.WorkspaceGID, dto.StateDir)
	}
	// The update body of the DTO keeps every value.
	upd, err := x.s.UpdateAgentTemplate(x.ctx, x.wlCM, dto.ID, dto.Input())
	if err != nil || upd.SyncMode != routing.AgentSyncStartEnd || upd.WorkspaceUID != 0 || upd.WorkspaceGID != 1002 || upd.StateDir != "/home/node/.codex" {
		t.Fatalf("update = %+v, %v", upd, err)
	}
}

func TestCreateAgentTemplateCreatesAgentContainer(t *testing.T) {
	x := newAgentTemplateFixture(t)
	in := x.input("codex")
	in.IdleTimeoutSeconds = 900
	dto := x.create(t, x.wlCM, in)

	c, err := x.s.routes.WorkloadContainer(x.ctx, dto.ContainerID)
	if err != nil {
		t.Fatal(err)
	}
	if c.WorkloadType != routing.WorkloadTypeAgent || c.Mode != routing.WorkloadModeOnDemand || c.Port != nil {
		t.Fatalf("container = type %q mode %q port %v", c.WorkloadType, c.Mode, c.Port)
	}
	if c.IdleTimeoutSeconds != 900 || dto.IdleTimeoutSeconds != 900 {
		t.Fatalf("idle timeout container %d template %d, want 900", c.IdleTimeoutSeconds, dto.IdleTimeoutSeconds)
	}
	if c.ServerID != x.wl.ID || c.Image != testContainerImage || c.MemoryMB != 256 {
		t.Fatalf("container = %+v", c)
	}
	if dto.MaxSessions != 10 || dto.MaxSessionSeconds != 86400 || dto.Approval != routing.AgentApprovalAgent ||
		dto.InitialMode != "agent" || !dto.RepoUserEditable || !dto.BindRunTokenAddress ||
		dto.TaskPermissionWaitSeconds != 600 || dto.ApprovalWaitSeconds != 3300 || dto.Personal || dto.OwnerUserID != nil {
		t.Fatalf("defaults = %+v", dto)
	}
	if dto.Container == nil || dto.Container.Image != testContainerImage || dto.Container.ServerName == "" {
		t.Fatalf("manager view lacks the container: %+v", dto.Container)
	}
	// An unset idle timeout is the template default, copied to the container.
	other := x.create(t, x.wlCM, x.input("codex-2"))
	if c2, _ := x.s.routes.WorkloadContainer(x.ctx, other.ContainerID); c2.IdleTimeoutSeconds != 1800 {
		t.Fatalf("default idle copied = %d, want 1800", c2.IdleTimeoutSeconds)
	}
}

func TestAgentTemplateValidation(t *testing.T) {
	x := newAgentTemplateFixture(t)
	x.create(t, x.wlCM, x.input("taken"))
	n := 0
	for name, tt := range map[string]struct {
		edit func(*AgentTemplateInput)
		want error
	}{
		"slug too short":      {func(in *AgentTemplateInput) { in.Slug = "a" }, ErrAgentSlugInvalid},
		"slug upper case":     {func(in *AgentTemplateInput) { in.Slug = "Codex" }, ErrAgentSlugInvalid},
		"slug underscore":     {func(in *AgentTemplateInput) { in.Slug = "co_dex" }, ErrAgentSlugInvalid},
		"slug taken":          {func(in *AgentTemplateInput) { in.Slug = "taken" }, ErrAgentSlugTaken},
		"repo http":           {func(in *AgentTemplateInput) { in.RepoURL = "http://git.example/r.git" }, ErrAgentRepoURLInvalid},
		"repo credentials":    {func(in *AgentTemplateInput) { in.RepoURL = "https://u:p@git.example/r.git" }, ErrAgentRepoURLInvalid},
		"repo query":          {func(in *AgentTemplateInput) { in.RepoURL = "https://git.example/r.git?x=1" }, ErrAgentRepoURLInvalid},
		"repo fragment":       {func(in *AgentTemplateInput) { in.RepoURL = "https://git.example/r.git#frag" }, ErrAgentRepoURLInvalid},
		"repo no host":        {func(in *AgentTemplateInput) { in.RepoURL = "https:///r.git" }, ErrAgentRepoURLInvalid},
		"repo with port":      {func(in *AgentTemplateInput) { in.RepoURL = "https://git.example:8443/r.git" }, ErrAgentRepoURLInvalid},
		"ref leading dash":    {func(in *AgentTemplateInput) { in.RepoRef = "--upload-pack=touch" }, ErrAgentFieldInvalid},
		"hosts with scheme":   {func(in *AgentTemplateInput) { in.RepoHosts = []string{"https://git.example"} }, ErrAgentRepoHostsInvalid},
		"hosts with port":     {func(in *AgentTemplateInput) { in.RepoHosts = []string{"git.example:443"} }, ErrAgentRepoHostsInvalid},
		"hosts wildcard":      {func(in *AgentTemplateInput) { in.RepoHosts = []string{"*.example"} }, ErrAgentRepoHostsInvalid},
		"max sessions zero<0": {func(in *AgentTemplateInput) { in.MaxSessions = -1 }, ErrAgentMaxSessionsInvalid},
		"max sessions 201":    {func(in *AgentTemplateInput) { in.MaxSessions = 201 }, ErrAgentMaxSessionsInvalid},
		"idle negative":       {func(in *AgentTemplateInput) { in.IdleTimeoutSeconds = -5 }, ErrAgentTimeoutInvalid},
		"max session short":   {func(in *AgentTemplateInput) { in.MaxSessionSeconds = 10 }, ErrAgentTimeoutInvalid},
		"approval wait low":   {func(in *AgentTemplateInput) { in.ApprovalWaitSeconds = 59 }, ErrAgentTimeoutInvalid},
		"approval unknown":    {func(in *AgentTemplateInput) { in.Approval = "always" }, ErrAgentApprovalInvalid},
		"sync mode unknown":   {func(in *AgentTemplateInput) { in.SyncMode = "sometimes" }, ErrAgentSyncInvalid},
		"sync interval low":   {func(in *AgentTemplateInput) { in.SyncIntervalSeconds = 4 }, ErrAgentSyncInvalid},
		"sync interval high":  {func(in *AgentTemplateInput) { in.SyncIntervalSeconds = 86401 }, ErrAgentSyncInvalid},
		"workspace uid < 0":   {func(in *AgentTemplateInput) { v := -1; in.WorkspaceUID = &v }, ErrAgentSyncInvalid},
		"workspace gid < 0":   {func(in *AgentTemplateInput) { v := -1; in.WorkspaceGID = &v }, ErrAgentSyncInvalid},
		"state dir relative":  {func(in *AgentTemplateInput) { in.StateDir = "home/node" }, ErrAgentSyncInvalid},
		"state dir climbs":    {func(in *AgentTemplateInput) { in.StateDir = "/home/../etc" }, ErrAgentSyncInvalid},
		"state dir root":      {func(in *AgentTemplateInput) { in.StateDir = "/" }, ErrAgentSyncInvalid},
		"state dir workspace": {func(in *AgentTemplateInput) { in.StateDir = "/workspace/.codex" }, ErrAgentSyncInvalid},
		"state dir proc":      {func(in *AgentTemplateInput) { in.StateDir = "/proc" }, ErrAgentSyncInvalid},
		"image not pinned":    {func(in *AgentTemplateInput) { in.Image = "nginx:1" }, ErrContainerImageDigestRequired},
		"reserved env":        {func(in *AgentTemplateInput) { in.Env = map[string]string{"OP_RUN_TOKEN": "x"} }, ErrContainerEnvInvalid},
		"unknown server":      {func(in *AgentTemplateInput) { in.ServerID = "srv_ghost" }, ErrServerNotFound},
		"ok": {func(in *AgentTemplateInput) {
			in.RepoURL = "https://git.example/r.git"
			in.RepoHosts = []string{"Git.Example"}
		}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			n++
			in := x.input(fmt.Sprintf("new-%d", n))
			tt.edit(&in)
			dto, err := x.s.CreateAgentTemplate(x.ctx, x.wlCM, in)
			if tt.want == nil {
				if err != nil || len(dto.RepoHosts) != 1 || dto.RepoHosts[0] != "git.example" {
					t.Fatalf("err = %v, hosts = %v", err, dto.RepoHosts)
				}
				return
			}
			if !errors.Is(err, tt.want) {
				t.Fatalf("err = %v, want %v", err, tt.want)
			}
		})
	}
	// A refused create leaves no container behind.
	list, _ := x.s.routes.WorkloadContainers(x.ctx)
	agents := 0
	for _, c := range list {
		if c.WorkloadType == routing.WorkloadTypeAgent {
			agents++
		}
	}
	if agents != 2 { // "taken" and the ok case
		t.Fatalf("agent containers = %d, want 2", agents)
	}
}

func TestAgentTemplateNeedsWorkloadRight(t *testing.T) {
	x := newAgentTemplateFixture(t)
	for name, p := range map[string]auth.Token{"admin without the right": x.plain, "stranger": x.f.stranger} {
		if _, err := x.s.CreateAgentTemplate(x.ctx, p, x.input("nope")); !errors.Is(err, ErrServerNotFound) {
			t.Fatalf("%s = %v, want ErrServerNotFound", name, err)
		}
	}
	dto := x.create(t, x.wlCM, x.input("ops"))
	if _, err := x.s.UpdateAgentTemplate(x.ctx, x.f.stranger, dto.ID, AgentTemplateInput{}); !errors.Is(err, ErrAgentNotFound) {
		t.Fatalf("stranger update = %v", err)
	}
	if err := x.s.DeleteAgentTemplate(x.ctx, x.f.stranger, dto.ID); !errors.Is(err, ErrAgentNotFound) {
		t.Fatalf("stranger delete = %v", err)
	}
	if _, err := x.s.GetAgentTemplate(x.ctx, x.f.stranger, dto.ID); !errors.Is(err, ErrAgentNotFound) {
		t.Fatalf("stranger get = %v", err)
	}
	if list, err := x.s.AgentTemplatesForManager(x.ctx, x.f.stranger); err != nil || len(list) != 0 {
		t.Fatalf("stranger list = %v, %v", list, err)
	}
	if list, err := x.s.AgentTemplatesForManager(x.ctx, x.wlCM); err != nil || len(list) != 1 || list[0].ID != dto.ID {
		t.Fatalf("manager list = %v, %v", list, err)
	}
	setAgentsModule(t, x.s, false)
	if _, err := x.s.CreateAgentTemplate(x.ctx, x.wlCM, x.input("off")); !errors.Is(err, ErrAgentsModuleDisabled) {
		t.Fatalf("module off = %v", err)
	}
}

func TestUpdateAgentTemplateKeepsUnsentFields(t *testing.T) {
	x := newAgentTemplateFixture(t)
	in := x.input("keep")
	in.Env = map[string]string{"A": "1"}
	in.Args = []string{"--x"}
	in.RepoHosts = []string{"git.example"}
	dto := x.create(t, x.wlCM, in)

	upd := dto.Input() // what a PATCH starts from
	upd.Name, upd.MaxSessions, upd.IdleTimeoutSeconds = "Renamed", 4, 120
	got, err := x.s.UpdateAgentTemplate(x.ctx, x.wlCM, dto.ID, upd)
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != "Renamed" || got.MaxSessions != 4 || got.Slug != "keep" || got.ContainerID != dto.ContainerID ||
		got.Container.Env["A"] != "1" || len(got.Container.Args) != 1 || len(got.RepoHosts) != 1 {
		t.Fatalf("updated = %+v", got)
	}
	if c, _ := x.s.routes.WorkloadContainer(x.ctx, dto.ContainerID); c.IdleTimeoutSeconds != 120 || c.Name != "Renamed" {
		t.Fatalf("container idle %d name %q, want the template's", c.IdleTimeoutSeconds, c.Name)
	}
	upd.Env, upd.RepoHosts = map[string]string{}, []string{}
	if got, err = x.s.UpdateAgentTemplate(x.ctx, x.wlCM, dto.ID, upd); err != nil || len(got.Container.Env) != 0 || len(got.RepoHosts) != 0 {
		t.Fatalf("clearing: %+v, %v", got, err)
	}
}

func TestAgentTemplateDeleteRemovesContainer(t *testing.T) {
	x := newAgentTemplateFixture(t)
	dto := x.create(t, x.wlCM, x.input("gone"))
	if err := x.s.DeleteAgentTemplate(x.ctx, x.wlCM, dto.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := x.s.routes.WorkloadContainer(x.ctx, dto.ContainerID); err == nil {
		t.Fatal("the container definition survived the template")
	}
	if _, err := x.s.routes.AgentTemplateByID(x.ctx, dto.ID); err == nil {
		t.Fatal("the template survived")
	}
	if err := x.s.DeleteAgentTemplate(x.ctx, x.wlCM, dto.ID); !errors.Is(err, ErrAgentNotFound) {
		t.Fatalf("second delete = %v", err)
	}
}

func TestPersonalTemplateNeedsRightAndServerOptIn(t *testing.T) {
	x := newAgentTemplateFixture(t)
	personal := func(p auth.Token) error {
		in := x.input("mine-" + strings.ReplaceAll(p.UserID, "_", "-"))
		in.Personal = true
		_, err := x.s.CreateAgentTemplate(x.ctx, p, in)
		return err
	}
	// Right but the server did not opt in.
	if err := personal(x.own); !errors.Is(err, ErrAgentOwnNotAllowed) {
		t.Fatalf("no opt-in = %v, want ErrAgentOwnNotAllowed", err)
	}
	if _, err := x.s.SetServerUserAgentsAllowed(x.ctx, x.wlCM, x.wl.ID, true); err != nil {
		t.Fatal(err)
	}
	// Opt-in but no right (a user without the group grant).
	if err := personal(x.f.stranger); !errors.Is(err, ErrAgentOwnNotAllowed) {
		t.Fatalf("no right = %v, want ErrAgentOwnNotAllowed", err)
	}
	if err := personal(x.own); err != nil {
		t.Fatalf("both keys = %v", err)
	}
	// An operator template is not reachable through the personal path.
	op := x.input("not-personal")
	if _, err := x.s.CreateAgentTemplate(x.ctx, x.own, op); !errors.Is(err, ErrServerNotFound) {
		t.Fatalf("own right is no workload right: %v", err)
	}
	// The server withdraws the opt-in: no new and no edited personal template.
	mine, _ := x.s.AgentTemplatesForManager(x.ctx, x.own)
	if _, err := x.s.SetServerUserAgentsAllowed(x.ctx, x.wlCM, x.wl.ID, false); err != nil {
		t.Fatal(err)
	}
	if err := personal(x.other); !errors.Is(err, ErrAgentOwnNotAllowed) {
		t.Fatalf("after withdrawal = %v", err)
	}
	if _, err := x.s.UpdateAgentTemplate(x.ctx, x.own, mine[0].ID, mine[0].Input()); !errors.Is(err, ErrAgentOwnNotAllowed) {
		t.Fatalf("edit after withdrawal = %v", err)
	}
	// Deleting one's own template always works, and a personal one is never linked.
	if _, err := x.s.SetAgentTemplateResourceGroups(x.ctx, x.own, mine[0].ID, []string{x.rgLinked.ID}); !errors.Is(err, ErrAgentPersonalNotLinkable) {
		t.Fatalf("link personal = %v", err)
	}
	if err := x.s.DeleteAgentTemplate(x.ctx, x.own, mine[0].ID); err != nil {
		t.Fatalf("delete own = %v", err)
	}
}

func usableSlugs(t *testing.T, x *agentTemplateFixture, p auth.Token) []string {
	t.Helper()
	list, err := x.s.UsableAgentTemplates(x.ctx, p)
	if err != nil || list == nil {
		t.Fatalf("UsableAgentTemplates = %v, %v", list, err)
	}
	slugs := make([]string, 0, len(list))
	for _, d := range list {
		slugs = append(slugs, d.Slug)
		if d.Container != nil {
			t.Fatalf("the usable list shows the container of %s", d.Slug)
		}
	}
	return slugs
}

func TestUsableAgentTemplates(t *testing.T) {
	x := newAgentTemplateFixture(t)
	linked := x.create(t, x.wlCM, x.input("linked"))
	x.create(t, x.wlCM, x.input("unlinked"))
	if _, err := x.s.SetAgentTemplateResourceGroups(x.ctx, x.f.system, linked.ID, []string{x.rgLinked.ID}); err != nil {
		t.Fatalf("link: %v", err)
	}
	if _, err := x.s.SetServerUserAgentsAllowed(x.ctx, x.wlCM, x.wl.ID, true); err != nil {
		t.Fatal(err)
	}
	in := x.input("mine")
	in.Personal = true
	mine := x.create(t, x.own, in)

	provisioned := token("usr_pdirect")
	if got := usableSlugs(t, x, provisioned); len(got) != 1 || got[0] != "linked" {
		t.Fatalf("provisioned user = %v, want [linked]", got)
	}
	if got := usableSlugs(t, x, token("usr_punlink")); len(got) != 0 {
		t.Fatalf("not provisioned = %v, want none", got)
	}
	if got := usableSlugs(t, x, x.wlCM); len(got) != 2 {
		t.Fatalf("server manager = %v, want both operator templates", got)
	}
	if got := usableSlugs(t, x, x.own); len(got) != 1 || got[0] != "mine" {
		t.Fatalf("creator = %v, want its personal template only", got)
	}
	if got := usableSlugs(t, x, x.other); len(got) != 0 {
		t.Fatalf("another user's personal template listed: %v", got)
	}
	if _, err := x.s.AgentTemplateUsable(x.ctx, x.other, mine.ID); !errors.Is(err, ErrAgentNotFound) {
		t.Fatalf("foreign personal = %v, want ErrAgentNotFound", err)
	}
	if _, err := x.s.AgentTemplateUsable(x.ctx, provisioned, linked.ID); err != nil {
		t.Fatalf("provisioned = %v", err)
	}
	if _, err := x.s.AgentTemplateUsable(x.ctx, token("usr_punlink"), linked.ID); !errors.Is(err, ErrAgentNotFound) {
		t.Fatalf("unprovisioned = %v", err)
	}
	// A user who may only use the template can read it, without its container.
	if d, err := x.s.GetAgentTemplate(x.ctx, provisioned, linked.ID); err != nil || d.Container != nil {
		t.Fatalf("user get = %+v, %v", d, err)
	}
	// Unlinking removes the access again; a service principal gets nothing.
	if _, err := x.s.SetAgentTemplateResourceGroups(x.ctx, x.f.system, linked.ID, nil); err != nil {
		t.Fatal(err)
	}
	if got := usableSlugs(t, x, provisioned); len(got) != 0 {
		t.Fatalf("after unlinking = %v", got)
	}
	if got := usableSlugs(t, x, auth.Token{Kind: "service", ServiceID: "svc_linked"}); len(got) != 0 {
		t.Fatalf("service principal = %v", got)
	}
	setAgentsModule(t, x.s, false)
	if got := usableSlugs(t, x, x.own); len(got) != 0 {
		t.Fatalf("module off = %v, want empty", got)
	}
	if _, err := x.s.AgentTemplateUsable(x.ctx, x.own, mine.ID); !errors.Is(err, ErrAgentsModuleDisabled) {
		t.Fatalf("module off usable = %v", err)
	}
}

func TestSetAgentTemplateResourceGroupsNeedsGroupRight(t *testing.T) {
	x := newAgentTemplateFixture(t)
	dto := x.create(t, x.wlCM, x.input("rg"))
	// wlCM manages the template but holds no right on the group.
	for _, rg := range []string{"rgrp_ghost", x.rgLinked.ID} {
		if _, err := x.s.SetAgentTemplateResourceGroups(x.ctx, x.wlCM, dto.ID, []string{rg}); !errors.Is(err, ErrResourceGroupNotFound) {
			t.Fatalf("group %s = %v, want ErrResourceGroupNotFound", rg, err)
		}
	}
	got, err := x.s.SetAgentTemplateResourceGroups(x.ctx, x.f.system, dto.ID, []string{x.rgLinked.ID, x.rgOther.ID, x.rgOther.ID})
	if err != nil || len(got.ResourceGroupIDs) != 2 {
		t.Fatalf("link = %+v, %v", got, err)
	}
	if _, err := x.s.SetAgentTemplateResourceGroups(x.ctx, x.f.stranger, dto.ID, nil); !errors.Is(err, ErrAgentNotFound) {
		t.Fatalf("stranger = %v", err)
	}
}

// A template whose server's agent lacks workload_agent is not refused at
// create time; its effective state reports agents.agent_unsupported instead.
func TestAgentTemplateStateReportsUnsupportedAgent(t *testing.T) {
	x := newAgentTemplateFixture(t)
	x.s.agentPresence = fakeAgentPresenceReader{reporting: map[string]bool{x.wl.ID: true}}
	x.s.NoteWorkloadCaps(x.wl.ID, &WorkloadCaps{Docker: &WorkloadKindCaps{Allowed: true, Available: true}})
	dto := x.create(t, x.wlCM, x.input("old-agent")) // features: docker + mcp, no workload_agent
	if dto.State != containerStateAgentUnsupported || dto.Reason != "agents.agent_unsupported" {
		t.Fatalf("state = %q/%q, want agent_unsupported/agents.agent_unsupported", dto.State, dto.Reason)
	}
	if list := usableSlugs(t, x, x.wlCM); len(list) != 1 {
		t.Fatalf("usable = %v", list)
	}
	if u, _ := x.s.UsableAgentTemplates(x.ctx, x.wlCM); u[0].State != containerStateAgentUnsupported {
		t.Fatalf("usable list state = %q", u[0].State)
	}
	x.s.agentFeatures = fakeAgentFeatures{x.wl.ID: {AgentFeatureWorkloadDocker, AgentFeatureWorkloadAgent}}
	got, err := x.s.GetAgentTemplate(x.ctx, x.wlCM, dto.ID)
	if err != nil || got.State != containerStateUnknown || got.Reason != "" {
		t.Fatalf("with workload_agent: %q/%q, %v", got.State, got.Reason, err)
	}
	x.s.agentFeatures = fakeAgentFeatures{x.wl.ID: {AgentFeatureWorkloadDocker, AgentFeatureWorkloadAgent}}
	x.s.agentPresence = fakeAgentPresenceReader{reporting: map[string]bool{}}
	if got, _ = x.s.GetAgentTemplate(x.ctx, x.wlCM, dto.ID); got.State != containerStateAgentOffline || got.InstancesRunning != nil {
		t.Fatalf("offline agent wins over unsupported: %q / %v, want no count", got.State, got.InstancesRunning)
	}
	// Supported and online, but no report: unknown with a zero count.
	x.s.agentPresence = fakeAgentPresenceReader{reporting: map[string]bool{x.wl.ID: true}}
	if got, _ = x.s.GetAgentTemplate(x.ctx, x.wlCM, dto.ID); got.State != containerStateUnknown || got.InstancesRunning == nil || *got.InstancesRunning != 0 {
		t.Fatalf("no report: %q / %v, want unknown / 0", got.State, got.InstancesRunning)
	}
	// An offline agent ignores a report that is still cached.
	x.s.NoteWorkloadCaps(x.wl.ID, &WorkloadCaps{
		Docker:     &WorkloadKindCaps{Allowed: true, Available: true},
		Containers: []WorkloadContainerStatus{{ID: dto.ContainerID, State: "stopped"}},
	})
	x.s.agentPresence = fakeAgentPresenceReader{reporting: map[string]bool{}}
	if got, _ = x.s.GetAgentTemplate(x.ctx, x.wlCM, dto.ID); got.State != containerStateAgentOffline {
		t.Fatalf("offline agent with a report: %q, want agent_offline", got.State)
	}
}

// A healthy template takes the agent's report: an idle definition is ready, the
// manager views carry the number of active sessions, the usable list does not.
func TestAgentTemplateStateLayersAgentReport(t *testing.T) {
	x := newAgentTemplateFixture(t)
	x.s.agentPresence = fakeAgentPresenceReader{reporting: map[string]bool{x.wl.ID: true}}
	x.s.agentFeatures = fakeAgentFeatures{x.wl.ID: {AgentFeatureWorkloadDocker, AgentFeatureWorkloadAgent}}
	dto := x.create(t, x.wlCM, x.input("layered"))
	if _, err := x.s.SetAgentTemplateResourceGroups(x.ctx, x.f.system, dto.ID, []string{x.rgLinked.ID}); err != nil {
		t.Fatal(err)
	}
	report := func(state, reason string, instanceStates ...string) {
		st := WorkloadContainerStatus{ID: dto.ContainerID, State: state, Reason: reason}
		for i, s := range instanceStates {
			st.Instances = append(st.Instances, WorkloadInstanceStatus{Key: fmt.Sprintf("%024x", i), State: s})
		}
		x.s.NoteWorkloadCaps(x.wl.ID, &WorkloadCaps{
			Docker:     &WorkloadKindCaps{Allowed: true, Available: true},
			Containers: []WorkloadContainerStatus{st},
		})
	}
	check := func(state, reason string, count int) {
		t.Helper()
		got, err := x.s.GetAgentTemplate(x.ctx, x.wlCM, dto.ID)
		if err != nil || got.State != state || got.Reason != reason || got.InstancesRunning == nil || *got.InstancesRunning != count {
			t.Fatalf("GetAgentTemplate = %q/%q/%v (%v), want %q/%q/%d", got.State, got.Reason, got.InstancesRunning, err, state, reason, count)
		}
		list, err := x.s.AgentTemplatesForManager(x.ctx, x.wlCM)
		if err != nil || len(list) != 1 || list[0].State != state || list[0].InstancesRunning == nil || *list[0].InstancesRunning != count {
			t.Fatalf("manager list = %+v (%v), want %q / %d", list, err, state, count)
		}
	}
	report("stopped", "", "running", "running", "stopped")
	check("ready", "", 2)
	usable, err := x.s.UsableAgentTemplates(x.ctx, token("usr_pdirect"))
	if err != nil || len(usable) != 1 || usable[0].State != "ready" || usable[0].InstancesRunning != nil {
		t.Fatalf("usable = %+v (%v), want ready without a count", usable, err)
	}
	raw, err := json.Marshal(usable[0])
	if err != nil || strings.Contains(string(raw), "instances_running") {
		t.Fatalf("usable JSON carries instances_running: %s (%v)", raw, err)
	}
	report("stopped", "force_stopped")
	check("stopped", "force_stopped", 0)
}

// An agent container is provisioned through its template only: the direct
// container route and the group-side route both refuse it.
func TestAgentContainerNotLinkableToResourceGroup(t *testing.T) {
	x := newMcpContainerFixture(t)
	c := x.container(t, routing.WorkloadTypeAgent, func(r *WorkloadContainerRequest) { r.Port = nil })
	if _, err := x.s.SetWorkloadContainerResourceGroups(x.ctx, x.f.system, c.ID, []string{x.rgLinked.ID}); !errors.Is(err, ErrContainerAgentNotLinkable) {
		t.Fatalf("container side = %v, want ErrContainerAgentNotLinkable", err)
	}
	if _, err := x.s.SetResourceGroupContainers(x.ctx, x.f.system, x.rgLinked.ID, []string{c.ID}); !errors.Is(err, ErrContainerAgentNotLinkable) {
		t.Fatalf("group side = %v, want ErrContainerAgentNotLinkable", err)
	}
	// A linked generic definition cannot be turned into an agent either.
	g := x.container(t, routing.WorkloadTypeGeneric, nil)
	if _, err := x.s.SetWorkloadContainerResourceGroups(x.ctx, x.f.system, g.ID, []string{x.rgLinked.ID}); err != nil {
		t.Fatal(err)
	}
	req := validContainerRequest(x.wl.ID)
	req.Slug, req.WorkloadType, req.Port = "", routing.WorkloadTypeAgent, nil
	if _, err := x.s.UpdateWorkloadContainer(x.ctx, x.wlCM, g.ID, req); !errors.Is(err, ErrContainerAgentNotLinkable) {
		t.Fatalf("switch of a linked definition = %v, want ErrContainerAgentNotLinkable", err)
	}
}

// The gateway owns the OP_ env namespace of an agent definition: the generic
// container routes refuse it for env and secrets like the template path does.
func TestAgentContainerReservedEnvOnGenericPath(t *testing.T) {
	x := newMcpContainerFixture(t)
	opEnv := func(r *WorkloadContainerRequest) { r.Port, r.Env = nil, map[string]string{"OP_RUN_TOKEN": "x"} }
	x.containerSeqN++
	req := validContainerRequest(x.wl.ID)
	req.Slug, req.WorkloadType = "agt-reserved", routing.WorkloadTypeAgent
	opEnv(&req)
	if _, err := x.s.CreateWorkloadContainer(x.ctx, x.wlCM, req); !errors.Is(err, ErrContainerEnvInvalid) {
		t.Fatalf("create with OP_ env = %v, want ErrContainerEnvInvalid", err)
	}
	c := x.container(t, routing.WorkloadTypeAgent, func(r *WorkloadContainerRequest) { r.Port = nil })
	upd := validContainerRequest(x.wl.ID)
	upd.WorkloadType = routing.WorkloadTypeAgent
	opEnv(&upd)
	if _, err := x.s.UpdateWorkloadContainer(x.ctx, x.wlCM, c.ID, upd); !errors.Is(err, ErrContainerEnvInvalid) {
		t.Fatalf("update with OP_ env = %v, want ErrContainerEnvInvalid", err)
	}
	if _, err := x.s.SetWorkloadContainerSecrets(x.ctx, x.wlCM, c.ID, map[string]string{"OP_SECRET": "v"}, nil); !errors.Is(err, ErrContainerEnvInvalid) {
		t.Fatalf("OP_ secret = %v, want ErrContainerEnvInvalid", err)
	}
	if _, err := x.s.SetWorkloadContainerSecrets(x.ctx, x.wlCM, c.ID, map[string]string{"TOKEN": "v"}, nil); err != nil {
		t.Fatalf("plain secret = %v", err)
	}
}

// A personal template stays usable only while its creator holds the
// own-agents right and the server still allows personal agents.
func TestPersonalTemplateUsableOnlyWhileRightAndOptInHold(t *testing.T) {
	setup := func(t *testing.T) (*agentTemplateFixture, AgentTemplateDTO) {
		x := newAgentTemplateFixture(t)
		if _, err := x.s.SetServerUserAgentsAllowed(x.ctx, x.wlCM, x.wl.ID, true); err != nil {
			t.Fatal(err)
		}
		in := x.input("mine")
		in.Personal = true
		dto := x.create(t, x.own, in)
		if got := usableSlugs(t, x, x.own); len(got) != 1 {
			t.Fatalf("usable before withdrawal = %v", got)
		}
		return x, dto
	}
	refused := func(t *testing.T, x *agentTemplateFixture, id string) {
		t.Helper()
		if got := usableSlugs(t, x, x.own); len(got) != 0 {
			t.Fatalf("usable after withdrawal = %v", got)
		}
		if _, err := x.s.AgentTemplateUsable(x.ctx, x.own, id); !errors.Is(err, ErrAgentNotFound) {
			t.Fatalf("AgentTemplateUsable = %v, want ErrAgentNotFound", err)
		}
	}
	t.Run("opt-in withdrawn", func(t *testing.T) {
		x, dto := setup(t)
		if _, err := x.s.SetServerUserAgentsAllowed(x.ctx, x.wlCM, x.wl.ID, false); err != nil {
			t.Fatal(err)
		}
		refused(t, x, dto.ID)
	})
	t.Run("right withdrawn", func(t *testing.T) {
		x, dto := setup(t)
		if err := x.e.dir.SetUserGroupManagerPermissions(x.ctx, x.f.ag.ID, store.UserGroupManagerPerm{UserID: "usr_own"}); err != nil {
			t.Fatal(err)
		}
		refused(t, x, dto.ID)
	})
}

// TestAgentTemplateWriteErrorMapping pins how a failed template or container
// write is answered: the store's conflict and not-found become the portal's
// own errors, anything else passes through unchanged.
func TestAgentTemplateWriteErrorMapping(t *testing.T) {
	other := errors.New("disk full")
	tests := []struct {
		name     string
		mapErr   func(error) error
		in, want error
	}{
		{"container slug conflict", agentContainerCreateErr, storeerr.ErrConflict, ErrContainerSlugTaken},
		{"container server gone", agentContainerCreateErr, storeerr.ErrNotFound, ErrServerNotFound},
		{"container other", agentContainerCreateErr, other, other},
		{"template slug taken", agentTemplateCreateErr, routing.ErrSlugTaken, ErrAgentSlugTaken},
		{"template server gone", agentTemplateCreateErr, storeerr.ErrNotFound, ErrServerNotFound},
		{"template other", agentTemplateCreateErr, other, other},
		{"update row gone", agentNotFoundErr, storeerr.ErrNotFound, ErrAgentNotFound},
		{"update other", agentNotFoundErr, other, other},
		{"update ok", agentNotFoundErr, nil, nil},
	}
	for _, tt := range tests {
		got := tt.mapErr(tt.in)
		if !errors.Is(got, tt.want) {
			t.Errorf("%s: got %v, want %v", tt.name, got, tt.want)
		}
	}
}

// TestEffectiveIsolationOnVMOnlyServer: on a server whose policy is vm, every
// definition there runs as vm (a generic definition and a personal agent
// template alike), while its own isolation field stays what it was set to.
func TestEffectiveIsolationOnVMOnlyServer(t *testing.T) {
	x := newAgentTemplateFixture(t)
	if _, err := x.s.SetServerUserAgentsAllowed(x.ctx, x.wlCM, x.wl.ID, true); err != nil {
		t.Fatal(err)
	}
	ctr := x.container(t, routing.WorkloadTypeGeneric, func(r *WorkloadContainerRequest) { r.CPUMillis = intPtr(2500) })
	if ctr.Isolation != "container" || ctr.EffectiveIsolation != "container" || ctr.VCPUs != 0 {
		t.Fatalf("container policy: %q/%q vcpus %d, want container/container and no vcpus", ctr.Isolation, ctr.EffectiveIsolation, ctr.VCPUs)
	}
	in := x.input("mine")
	in.Personal = true
	mine := x.create(t, x.own, in)
	if c := mine.Container; c == nil || c.Isolation != "container" || c.EffectiveIsolation != "container" {
		t.Fatalf("personal template container = %+v", mine.Container)
	}

	if _, err := x.s.SetServerWorkloadIsolation(x.ctx, x.wlCM, x.wl.ID, "vm"); err != nil {
		t.Fatal(err)
	}
	list, err := x.s.ListWorkloadContainers(x.ctx, x.wlCM)
	if err != nil {
		t.Fatal(err)
	}
	var got *WorkloadContainerDTO
	for i := range list {
		if list[i].ID == ctr.ID {
			got = &list[i]
		}
	}
	if got == nil || got.Isolation != "container" || got.EffectiveIsolation != "vm" || got.VCPUs != 3 {
		t.Fatalf("vm policy: %+v, want own container, effective vm, 3 vcpus", got)
	}
	reloaded, err := x.s.GetAgentTemplate(x.ctx, x.own, mine.ID)
	if err != nil {
		t.Fatal(err)
	}
	if c := reloaded.Container; c == nil || c.Isolation != "container" || c.EffectiveIsolation != "vm" {
		t.Fatalf("personal template on a vm server = %+v, want own container, effective vm", reloaded.Container)
	}
}

func TestAgentTemplateIsolation(t *testing.T) {
	x := newAgentTemplateFixture(t)
	in := x.input("iso")
	in.Isolation = "kata"
	if _, err := x.s.CreateAgentTemplate(x.ctx, x.wlCM, in); !errors.Is(err, ErrContainerIsolationInvalid) {
		t.Fatalf("create kata = %v, want ErrContainerIsolationInvalid", err)
	}
	in.Isolation = "vm"
	dto := x.create(t, x.wlCM, in)
	if c := dto.Container; c == nil || c.Isolation != "vm" || c.EffectiveIsolation != "vm" {
		t.Fatalf("create vm: %+v", dto.Container)
	}
	// An update that leaves isolation empty keeps it; Input carries it along.
	upd := x.input("iso")
	got, err := x.s.UpdateAgentTemplate(x.ctx, x.wlCM, dto.ID, upd)
	if err != nil || got.Container.Isolation != "vm" {
		t.Fatalf("update with empty isolation: %+v %v, want vm kept", got.Container, err)
	}
	if in := got.Input(); in.Isolation != "vm" {
		t.Fatalf("Input().Isolation = %q, want vm", in.Isolation)
	}
	upd.Isolation = "container"
	if got, err = x.s.UpdateAgentTemplate(x.ctx, x.wlCM, dto.ID, upd); err != nil || got.Container.Isolation != "container" {
		t.Fatalf("update to container: %+v %v", got.Container, err)
	}
}
