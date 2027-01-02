// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"op-ai-gateway/internal/storeerr"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const testAgentSessionID = "ags_0123456789abcdef0123456789abcdef"

// agentAreaEnv is an areaEnv with a workload server (srv_wl, its agent
// declaring area_sync), an agent container on it and a template with
// distinct sync settings.
func agentAreaEnv(t *testing.T) (*areaEnv, routing.AgentTemplate) {
	t.Helper()
	e := newAreaEnv(t)
	wl := filesServer(t, e.groupTestEnv, "srv_wl", []string{routing.ServerRoleAI}, false)
	wl.LANAddress, wl.LANSource = "127.0.0.1", routing.LANSourceManual
	if err := e.routes.UpdateAIServer(e.ctx, wl); err != nil {
		t.Fatal(err)
	}
	e.svc.agentFeatures = fakeAgentFeatures{
		"srv_files": {AgentFeatureStorageRole, AgentFeatureAreaStore, AgentFeatureAreaExclusive},
		"srv_wl":    {AgentFeatureWorkloadAgent, AgentFeatureAreaSync},
	}
	if err := e.routes.CreateWorkloadContainer(e.ctx, routing.WorkloadContainer{
		ID: "wc_agent", Slug: "coder", Name: "coder", ServerID: "srv_wl", Image: "agent:1",
		WorkloadType: routing.WorkloadTypeAgent, CreatedAt: e.now, UpdatedAt: e.now,
	}); err != nil {
		t.Fatal(err)
	}
	tpl := routing.AgentTemplate{
		ID: "agt_1", Slug: "coder", Name: "Coder", ContainerID: "wc_agent", MaxSessions: 10, IdleTimeoutSeconds: 1800,
		MaxSessionSeconds: 86400, Approval: routing.AgentApprovalAgent, ApprovalWaitSeconds: 3300, TaskPermissionWaitSeconds: 600,
		InitialMode: "agent", SyncMode: routing.AgentSyncInterval, SyncIntervalSeconds: 45, WorkspaceUID: 1001, WorkspaceGID: 1002,
		CreatedAt: e.now, UpdatedAt: e.now,
	}
	if _, err := e.routes.CreateAgentTemplate(e.ctx, tpl); err != nil {
		t.Fatal(err)
	}
	setStorageListening(t, e, "srv_files")
	return e, tpl
}

// sessionSecrets lists the secret rows of principal agent_session:<id> on
// every area.
func (e *areaEnv) sessionSecrets(sessionID string) map[string]string {
	e.t.Helper()
	all, err := e.areas.AllFileAreas(e.ctx)
	if err != nil {
		e.t.Fatal(err)
	}
	out := map[string]string{}
	for _, a := range all {
		secs, _ := e.areas.FileAreaSecrets(e.ctx, a.ID)
		for _, sec := range secs {
			if sec.Principal == AreaPrincipalAgentSessionPrefix+sessionID {
				out[a.ID] = sec.Access + " " + sec.SecretSHA256
			}
		}
	}
	return out
}

func TestAgentSessionAreasMintsPerSessionKeys(t *testing.T) {
	e, tpl := agentAreaEnv(t)
	// usr_b reads project Alpha; its project-wide area exists (the owner made
	// it), the chat's project area does not (a reader never creates one).
	pid := e.project("usr_a", "Alpha", [2]string{"usr_b", FileProjectRoleReader})
	e.projectChat("chat_p", "usr_b", pid, true)
	projectArea, err := e.svc.EnsureArea(e.ctx, AreaCaller{UserID: "usr_a"}, AreaOwnerProject, pid, AreaScopeAll, "")
	if err != nil {
		t.Fatal(err)
	}
	e.changed = nil
	sess := routing.AgentSession{ID: testAgentSessionID, ChatID: "chat_p", UserID: "usr_b", TemplateID: tpl.ID}

	areas, err := e.svc.AgentSessionAreas(e.ctx, sess)
	if err != nil {
		t.Fatal(err)
	}
	if len(areas) != 2 || areas[0].Root != "/me" || areas[1].Root != "/project/Alpha" {
		t.Fatalf("areas = %+v", areas)
	}
	me, err := e.areas.LiveFileAreaFor(e.ctx, AreaOwnerUser, "usr_b", AreaScopeAll, "")
	if err != nil {
		t.Fatalf("the reader's /me area was not ensured: %v", err)
	}
	if areas[0].AreaID != me.ID || areas[0].Access != AreaAccessRW || areas[1].AreaID != projectArea.ID || areas[1].Access != AreaAccessRO {
		t.Fatalf("ids/access = %+v", areas)
	}
	for i, a := range areas {
		dek, err := base64.StdEncoding.DecodeString(a.DEK)
		if err != nil || len(dek) != 32 || len(a.Secret) != 64 {
			t.Fatalf("area %d dek %d bytes (%v), secret %d chars", i, len(dek), err, len(a.Secret))
		}
		if a.Mode != routing.AgentSyncInterval || a.IntervalSeconds != 45 || a.WorkspaceUID != 1001 || a.WorkspaceGID != 1002 ||
			a.Writer != "agent 01234567" || a.RelayURL != AgentAreaRelayPath {
			t.Fatalf("area %d settings = %+v", i, a)
		}
		if len(a.Targets) != 1 || a.Targets[0] != (AreaTargetDTO{BaseURL: "http://127.0.0.1:7443"}) {
			t.Fatalf("area %d targets = %+v", i, a.Targets)
		}
	}
	if areas[0].Secret == areas[1].Secret {
		t.Fatal("one secret for two areas")
	}

	// Two secret rows of the session's principal, ro for the reader's root.
	rows := e.sessionSecrets(testAgentSessionID)
	sum := func(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }
	want := map[string]string{me.ID: "rw " + sum(areas[0].Secret), projectArea.ID: "ro " + sum(areas[1].Secret)}
	if fmt.Sprint(rows) != fmt.Sprint(want) {
		t.Fatalf("secret rows = %v, want %v", rows, want)
	}
	for _, id := range []string{me.ID, projectArea.ID} {
		secs, _ := e.areas.FileAreaSecrets(e.ctx, id)
		for _, sec := range secs {
			if strings.Contains(sec.SecretSealed, areas[0].Secret) || strings.Contains(sec.SecretSealed, areas[1].Secret) || !strings.HasPrefix(sec.SecretSealed, "enc:") {
				t.Fatalf("a secret is stored unsealed: %+v", sec)
			}
		}
	}
	// The storage document carries their SHA-256 only and was pushed.
	if !slices.Contains(e.changed, "srv_files") {
		t.Fatalf("document pushes = %v", e.changed)
	}
	grants, err := e.svc.areaGrants(e.ctx, "srv_files")
	if err != nil {
		t.Fatal(err)
	}
	doc, _ := json.Marshal(grants)
	for _, a := range areas {
		if !bytes.Contains(doc, []byte(sum(a.Secret))) {
			t.Errorf("the document lacks the grant of %s", a.Root)
		}
		if bytes.Contains(doc, []byte(a.Secret)) || bytes.Contains(doc, []byte(a.DEK)) {
			t.Errorf("the document carries a secret of %s", a.Root)
		}
	}

	// A redial (or a recovery) gets the same keys: nothing is rotated or pushed.
	e.changed = nil
	again, err := e.svc.AgentSessionAreas(e.ctx, sess)
	if err != nil || len(again) != 2 || again[0].Secret != areas[0].Secret || again[1].Secret != areas[1].Secret {
		t.Fatalf("second call = %+v, %v", again, err)
	}
	if len(e.changed) != 0 {
		t.Fatalf("an unchanged grant pushed the document: %v", e.changed)
	}

	// The header form decodes to the same areas; the formatted and logged
	// forms never show a secret.
	hdr, err := EncodeInstanceAreas(areas)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := base64.StdEncoding.DecodeString(hdr)
	var decoded []InstanceAreaDTO
	if err := json.Unmarshal(raw, &decoded); err != nil || !slices.EqualFunc(decoded, areas, func(a, b InstanceAreaDTO) bool { return fmt.Sprint(a) == fmt.Sprint(b) && a.Secret == b.Secret }) {
		t.Fatalf("header decodes to %+v, %v", decoded, err)
	}
	var logs bytes.Buffer
	slog.New(slog.NewTextHandler(&logs, nil)).Info("x", "area", areas[0])
	for _, s := range []string{fmt.Sprint(areas[0]), fmt.Sprintf("%#v", areas[0]), fmt.Sprint(areas), logs.String()} {
		if strings.Contains(s, areas[0].Secret) || strings.Contains(s, areas[0].DEK) {
			t.Fatalf("a secret leaked: %s", s)
		}
	}
	if hdr, err := EncodeInstanceAreas(nil); err != nil || hdr != "" {
		t.Fatalf("no areas = %q, %v", hdr, err)
	}
}

func TestRevokeAfterStopRemovesGrant(t *testing.T) {
	e, tpl := agentAreaEnv(t)
	e.chat("chat_1", "usr_a")
	sess := routing.AgentSession{ID: testAgentSessionID, ChatID: "chat_1", UserID: "usr_a", TemplateID: tpl.ID}
	areas, err := e.svc.AgentSessionAreas(e.ctx, sess)
	if err != nil || len(areas) != 2 { // /me and /chat
		t.Fatalf("areas = %+v, %v", areas, err)
	}
	other := routing.AgentSession{ID: "ags_ffffffffffffffffffffffffffffffff", ChatID: "chat_1", UserID: "usr_a", TemplateID: tpl.ID}
	if _, err := e.svc.AgentSessionAreas(e.ctx, other); err != nil {
		t.Fatal(err)
	}
	e.changed = nil
	if err := e.svc.RevokeAgentSessionAreas(e.ctx, testAgentSessionID); err != nil {
		t.Fatal(err)
	}
	if rows := e.sessionSecrets(testAgentSessionID); len(rows) != 0 {
		t.Fatalf("rows left after the revoke: %v", rows)
	}
	if rows := e.sessionSecrets(other.ID); len(rows) != 2 {
		t.Fatalf("the other session lost its keys: %v", rows)
	}
	if !slices.Equal(e.changed, []string{"srv_files"}) {
		t.Fatalf("document pushes = %v, want one for srv_files", e.changed)
	}
	grants, _ := e.svc.areaGrants(e.ctx, "srv_files")
	doc, _ := json.Marshal(grants)
	for _, a := range areas {
		h := sha256.Sum256([]byte(a.Secret))
		if bytes.Contains(doc, []byte(hex.EncodeToString(h[:]))) {
			t.Fatalf("the revoked key of %s is still granted", a.Root)
		}
	}
	// The gateway's own secret stays.
	for _, a := range areas {
		if _, err := e.svc.areaGatewaySecret(e.ctx, a.AreaID); err != nil {
			t.Fatalf("gateway secret of %s: %v", a.Root, err)
		}
	}
	// A second revoke finds nothing and pushes nothing.
	e.changed = nil
	if err := e.svc.RevokeAgentSessionAreas(e.ctx, testAgentSessionID); err != nil || len(e.changed) != 0 {
		t.Fatalf("second revoke = %v, pushes %v", err, e.changed)
	}
}

func TestNoHeaderWithoutAreaSyncFeature(t *testing.T) {
	e, tpl := agentAreaEnv(t)
	e.chat("chat_1", "usr_a")
	sess := routing.AgentSession{ID: testAgentSessionID, ChatID: "chat_1", UserID: "usr_a", TemplateID: tpl.ID}
	check := func(name string) {
		t.Helper()
		areas, err := e.svc.AgentSessionAreas(e.ctx, sess)
		if err != nil || areas != nil {
			t.Fatalf("%s: areas = %+v, %v; want none", name, areas, err)
		}
		if hdr, _ := EncodeInstanceAreas(areas); hdr != "" {
			t.Fatalf("%s: header %q", name, hdr)
		}
		if rows := e.sessionSecrets(testAgentSessionID); len(rows) != 0 {
			t.Fatalf("%s: secrets minted: %v", name, rows)
		}
	}
	// The workload server's agent lacks area_sync.
	e.svc.agentFeatures = fakeAgentFeatures{
		"srv_files": {AgentFeatureStorageRole, AgentFeatureAreaStore, AgentFeatureAreaExclusive},
		"srv_wl":    {AgentFeatureWorkloadAgent},
	}
	check("no area_sync")
	if all, _ := e.areas.AllFileAreas(e.ctx); len(all) != 0 {
		t.Fatalf("areas were created: %+v", all)
	}
	e.svc.agentFeatures = fakeAgentFeatures{
		"srv_files": {AgentFeatureStorageRole, AgentFeatureAreaStore, AgentFeatureAreaExclusive},
		"srv_wl":    {AgentFeatureWorkloadAgent, AgentFeatureAreaSync},
	}
	// A session without a bound chat.
	sess.ChatID = ""
	check("no chat")
	sess.ChatID = "chat_1"
	// The files module off.
	setFilesSetting(t, e.svc, filesEnabledKey, "false")
	check("files off")
}

func TestProjectMemberAgentSessions(t *testing.T) {
	e, tpl := agentAreaEnv(t)
	pid := e.project("usr_a", "Alpha", [2]string{"usr_b", FileProjectRoleWriter})
	other := e.project("usr_a", "Beta", [2]string{"usr_b", FileProjectRoleWriter})
	e.projectChat("chat_p", "usr_b", pid, true)
	e.projectChat("chat_q", "usr_b", other, true)
	e.chat("chat_own", "usr_b")
	for i, s := range []routing.AgentSession{
		{ChatID: "chat_p", UserID: "usr_b"},                                 // ends
		{ChatID: "chat_q", UserID: "usr_b"},                                 // another project
		{ChatID: "chat_own", UserID: "usr_b"},                               // a personal chat
		{ChatID: "chat_p", UserID: "usr_a"},                                 // another member
		{ChatID: "chat_p", UserID: "usr_b", State: routing.AgentStateEnded}, // not running
	} {
		s.ID = fmt.Sprintf("ags_%032x", i)
		s.TemplateID, s.Origin, s.CreatedAt, s.LastActivityAt = tpl.ID, routing.AgentOriginACP, e.now, e.now
		if s.State == "" {
			s.State = routing.AgentStateReady
		}
		if _, err := e.routes.CreateAgentSession(e.ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	ids, err := e.svc.ProjectMemberAgentSessions(e.ctx, pid, "usr_b")
	if err != nil || !slices.Equal(ids, []string{fmt.Sprintf("ags_%032x", 0)}) {
		t.Fatalf("sessions = %v, %v", ids, err)
	}
}

// TestProjectAccessLostAgentSessions: the sweep's re-check names the active
// sessions of a user who left the project (member_removed) and of a reader
// whose session still holds a writable project key (role_changed), here after
// member changes that bypassed the member hook. A reader with only a
// read-only key, the owner, a personal chat and an ended session stay off
// the list; a deleted project ends every session of its chats.
func TestProjectAccessLostAgentSessions(t *testing.T) {
	e, tpl := agentAreaEnv(t)
	pid := e.project("usr_a", "Alpha",
		[2]string{"usr_b", FileProjectRoleWriter}, [2]string{"usr_c", FileProjectRoleWriter}, [2]string{"usr_d", FileProjectRoleReader})
	other := e.project("usr_a", "Beta", [2]string{"usr_b", FileProjectRoleWriter})
	e.projectChat("chat_p", "usr_a", pid, true)
	e.projectChat("chat_q", "usr_a", other, true)
	e.chat("chat_own", "usr_b")
	area, err := e.svc.EnsureArea(e.ctx, AreaCaller{UserID: "usr_a"}, AreaOwnerProject, pid, AreaScopeAll, "")
	if err != nil {
		t.Fatal(err)
	}
	id := func(i int) string { return fmt.Sprintf("ags_%032x", i) }
	for i, s := range []routing.AgentSession{
		{ChatID: "chat_p", UserID: "usr_b"},                                 // 0: removed below
		{ChatID: "chat_p", UserID: "usr_c"},                                 // 1: demoted below, holds rw
		{ChatID: "chat_p", UserID: "usr_d"},                                 // 2: reader, holds ro
		{ChatID: "chat_p", UserID: "usr_a"},                                 // 3: owner
		{ChatID: "chat_own", UserID: "usr_b"},                               // 4: personal chat
		{ChatID: "chat_p", UserID: "usr_b", State: routing.AgentStateEnded}, // 5: not running
		{ChatID: "chat_q", UserID: "usr_b"},                                 // 6: project deleted below
	} {
		s.ID = id(i)
		s.TemplateID, s.Origin, s.CreatedAt, s.LastActivityAt = tpl.ID, routing.AgentOriginACP, e.now, e.now
		if s.State == "" {
			s.State = routing.AgentStateReady
		}
		if _, err := e.routes.CreateAgentSession(e.ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	for i, access := range map[int]string{1: AreaAccessRW, 2: AreaAccessRO, 3: AreaAccessRW} {
		if _, _, err := e.svc.agentSessionSecret(e.ctx, area.ID, agentSessionAreaPrincipal(id(i)), access); err != nil {
			t.Fatal(err)
		}
	}
	lost, err := e.svc.ProjectAccessLostAgentSessions(e.ctx)
	if err != nil || len(lost) != 0 {
		t.Fatalf("before any change: %v, %v", lost, err)
	}
	// The changes bypass the service, so no member hook ran.
	if err := e.projects.RemoveFileProjectMember(e.ctx, pid, "usr_b"); err != nil {
		t.Fatal(err)
	}
	if err := e.projects.SetFileProjectMember(e.ctx, store.FileProjectMember{ProjectID: pid, UserID: "usr_c", Role: FileProjectRoleReader, JoinedAt: e.now}); err != nil {
		t.Fatal(err)
	}
	if err := e.projects.SoftDeleteFileProject(e.ctx, other, e.now); err != nil {
		t.Fatal(err)
	}
	lost, err = e.svc.ProjectAccessLostAgentSessions(e.ctx)
	want := map[string]string{
		id(0): routing.AgentEndMemberRemoved, id(1): routing.AgentEndRoleChanged, id(6): routing.AgentEndMemberRemoved,
	}
	if err != nil || !maps.Equal(lost, want) {
		t.Fatalf("lost = %v, %v; want %v", lost, err, want)
	}
}

// failingAreaReads fails FileAreaByID for one area id.
type failingAreaReads struct {
	FileAreaStore
	fail string
}

func (f failingAreaReads) FileAreaByID(ctx context.Context, id string) (store.FileArea, error) {
	if id == f.fail {
		return store.FileArea{}, errors.New("read failed")
	}
	return f.FileAreaStore.FileAreaByID(ctx, id)
}

// TestRevokeKeepsPushingPastAnUnreadableArea: the rows are gone once the delete
// returned, so an area that cannot be read does not hold back the document of the
// servers the others name; its error comes back.
func TestRevokeKeepsPushingPastAnUnreadableArea(t *testing.T) {
	e, tpl := agentAreaEnv(t)
	e.chat("chat_1", "usr_a")
	sess := routing.AgentSession{ID: testAgentSessionID, ChatID: "chat_1", UserID: "usr_a", TemplateID: tpl.ID}
	areas, err := e.svc.AgentSessionAreas(e.ctx, sess)
	if err != nil || len(areas) != 2 {
		t.Fatalf("areas = %+v, %v", areas, err)
	}
	ids := []string{areas[0].AreaID, areas[1].AreaID}
	slices.Sort(ids)
	e.svc.fileAreas = failingAreaReads{FileAreaStore: e.svc.fileAreas, fail: ids[0]}
	e.changed = nil
	if err := e.svc.RevokeAgentSessionAreas(e.ctx, testAgentSessionID); err == nil {
		t.Fatal("the read error was swallowed")
	}
	if !slices.Equal(e.changed, []string{"srv_files"}) {
		t.Fatalf("document pushes = %v, want srv_files despite the failed read", e.changed)
	}
	if rows := e.sessionSecrets(testAgentSessionID); len(rows) != 0 {
		t.Fatalf("rows left: %v", rows)
	}
}

// TestAgentSessionsWithAreaKeys lists the sessions holding area secrets, by id.
func TestAgentSessionsWithAreaKeys(t *testing.T) {
	e, tpl := agentAreaEnv(t)
	e.chat("chat_1", "usr_a")
	if ids, err := e.svc.AgentSessionsWithAreaKeys(e.ctx); err != nil || len(ids) != 0 {
		t.Fatalf("before any session = %v, %v", ids, err)
	}
	for _, id := range []string{testAgentSessionID, "ags_ffffffffffffffffffffffffffffffff"} {
		if _, err := e.svc.AgentSessionAreas(e.ctx, routing.AgentSession{ID: id, ChatID: "chat_1", UserID: "usr_a", TemplateID: tpl.ID}); err != nil {
			t.Fatal(err)
		}
	}
	ids, err := e.svc.AgentSessionsWithAreaKeys(e.ctx)
	if err != nil || !slices.Equal(ids, []string{testAgentSessionID, "ags_ffffffffffffffffffffffffffffffff"}) {
		t.Fatalf("sessions = %v, %v", ids, err)
	}
	if err := e.svc.RevokeAgentSessionAreas(e.ctx, testAgentSessionID); err != nil {
		t.Fatal(err)
	}
	if ids, _ := e.svc.AgentSessionsWithAreaKeys(e.ctx); !slices.Equal(ids, []string{"ags_ffffffffffffffffffffffffffffffff"}) {
		t.Fatalf("after a revoke = %v", ids)
	}
}

// The state area of a session whose template has a state_dir: an exclusive
// area owned by the session (scope state), sent as the kind state entry
// mounted at the state_dir with an interval sync and the session's lease
// holder. It has no root: neither the chat's roots nor the user's own areas
// list it, so no file view, tool or other member sees it. A second start
// (a recovery) finds the same area and secret again.
// TestStateAreaSkippedOnAStorageAgentWithoutExclusiveAreas: a storage agent
// without area_exclusive (before 0.41.0) would not fence a second writer of
// the state area, so the session starts with its roots and no state area.
func TestStateAreaSkippedOnAStorageAgentWithoutExclusiveAreas(t *testing.T) {
	e, tpl := agentAreaEnv(t)
	e.svc.agentFeatures = fakeAgentFeatures{
		"srv_files": {AgentFeatureStorageRole, AgentFeatureAreaStore},
		"srv_wl":    {AgentFeatureWorkloadAgent, AgentFeatureAreaSync},
	}
	tpl.StateDir = "/home/node/.codex"
	if _, err := e.routes.UpdateAgentTemplate(e.ctx, tpl); err != nil {
		t.Fatal(err)
	}
	e.chat("chat_a", "usr_a")
	sess := routing.AgentSession{ID: testAgentSessionID, ChatID: "chat_a", UserID: "usr_a", TemplateID: tpl.ID}
	areas, err := e.svc.AgentSessionAreas(e.ctx, sess)
	if err != nil {
		t.Fatal(err)
	}
	if len(areas) == 0 {
		t.Fatal("the roots were dropped with the state area")
	}
	for _, a := range areas {
		if a.Kind == AgentAreaKindState {
			t.Fatalf("a state area on an old storage agent: %+v", a)
		}
	}
	if _, err := e.areas.LiveFileAreaFor(e.ctx, AreaOwnerSession, testAgentSessionID, AreaScopeState, ""); !errors.Is(err, storeerr.ErrNotFound) {
		t.Fatalf("a state area was created: %v", err)
	}
}

func TestStateAreaHiddenFromRoots(t *testing.T) {
	e, tpl := agentAreaEnv(t)
	tpl.StateDir = "/home/node/.codex"
	if _, err := e.routes.UpdateAgentTemplate(e.ctx, tpl); err != nil {
		t.Fatal(err)
	}
	e.chat("chat_a", "usr_a")
	sess := routing.AgentSession{
		ID: testAgentSessionID, ChatID: "chat_a", UserID: "usr_a", TemplateID: tpl.ID,
		State: routing.AgentStateReady, CreatedAt: e.now, LastActivityAt: e.now,
	}
	if _, err := e.routes.CreateAgentSession(e.ctx, sess); err != nil {
		t.Fatal(err)
	}

	areas, err := e.svc.AgentSessionAreas(e.ctx, sess)
	if err != nil {
		t.Fatal(err)
	}
	var state *InstanceAreaDTO
	for i := range areas {
		if areas[i].Kind == AgentAreaKindState {
			if state != nil {
				t.Fatal("two state areas")
			}
			state = &areas[i]
		} else if areas[i].MountPath != "" || areas[i].LeaseHolder != "" {
			t.Fatalf("a root carries state fields: %+v", areas[i])
		}
	}
	if state == nil || areas[len(areas)-1].Kind != AgentAreaKindState {
		t.Fatalf("no state area last in %+v", areas)
	}
	if state.Root != "" || state.MountPath != "/home/node/.codex" || state.Access != AreaAccessRW ||
		state.Mode != routing.AgentSyncInterval || state.IntervalSeconds != 30 ||
		state.LeaseHolder != "srv_wl/"+testAgentSessionID || state.Writer != "agent 01234567" ||
		len(state.Targets) != 1 || state.RelayURL != AgentAreaRelayPath {
		t.Fatalf("state entry = %+v", *state)
	}
	row, err := e.areas.FileAreaByID(e.ctx, state.AreaID)
	if err != nil {
		t.Fatal(err)
	}
	if row.OwnerKind != AreaOwnerSession || row.OwnerID != testAgentSessionID || row.Scope != AreaScopeState ||
		row.Mode != AreaModeExclusive || row.Name != "Agent state" {
		t.Fatalf("state area row = %+v", row)
	}
	if rows := e.sessionSecrets(testAgentSessionID); rows[state.AreaID] == "" || !strings.HasPrefix(rows[state.AreaID], "rw ") {
		t.Fatalf("no rw session secret on the state area: %v", rows)
	}

	roots, err := e.svc.FileRoots(e.ctx, "usr_a", "chat_a")
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range roots {
		if r.AreaID == state.AreaID || r.Scope == AreaScopeState {
			t.Fatalf("the state area is a root: %+v", r)
		}
	}
	mine, err := e.svc.ListMyAreas(e.ctx, "usr_a")
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range mine {
		if a.ID == state.AreaID {
			t.Fatalf("the state area is listed among the user's areas: %+v", a)
		}
	}
	if has, err := e.svc.AgentSessionHasStateArea(e.ctx, testAgentSessionID, "/home/node/.codex"); err != nil || !has {
		t.Fatalf("AgentSessionHasStateArea = %v, %v", has, err)
	}
	if has, err := e.svc.AgentSessionHasStateArea(e.ctx, "ags_other", "/home/node/.codex"); err != nil || has {
		t.Fatalf("another session: %v, %v", has, err)
	}
	// The session cannot be re-created from its state area once the template's
	// state_dir moved, file areas are off, or the server's agent lost area_sync.
	if has, err := e.svc.AgentSessionHasStateArea(e.ctx, testAgentSessionID, "/home/node/.claude"); err != nil || has {
		t.Fatalf("another state dir: %v, %v", has, err)
	}
	features := e.svc.agentFeatures
	e.svc.agentFeatures = fakeAgentFeatures{"srv_files": {AgentFeatureStorageRole, AgentFeatureAreaStore, AgentFeatureAreaExclusive}, "srv_wl": {AgentFeatureWorkloadAgent}}
	if has, err := e.svc.AgentSessionHasStateArea(e.ctx, testAgentSessionID, "/home/node/.codex"); err != nil || has {
		t.Fatalf("without area_sync: %v, %v", has, err)
	}
	e.svc.agentFeatures = features
	setFilesSetting(t, e.svc, filesEnabledKey, "false")
	if has, err := e.svc.AgentSessionHasStateArea(e.ctx, testAgentSessionID, "/home/node/.codex"); err != nil || has {
		t.Fatalf("with file areas off: %v, %v", has, err)
	}
	setFilesSetting(t, e.svc, filesEnabledKey, "true")

	again, err := e.svc.AgentSessionAreas(e.ctx, sess)
	if err != nil {
		t.Fatal(err)
	}
	last := again[len(again)-1]
	if last.AreaID != state.AreaID || last.Secret != state.Secret {
		t.Fatalf("a recovery got another state area or key: %+v", last)
	}

	// Without a state_dir there is no state area.
	tpl.StateDir = ""
	if _, err := e.routes.UpdateAgentTemplate(e.ctx, tpl); err != nil {
		t.Fatal(err)
	}
	other := sess
	other.ID = "ags_fedcba9876543210fedcba9876543210"
	plain, err := e.svc.AgentSessionAreas(e.ctx, other)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range plain {
		if a.Kind != "" {
			t.Fatalf("a state area without a state_dir: %+v", a)
		}
	}
}

// The sweep soft-deletes a session's state area once the session's chat is
// gone (or the session row itself), and not before.
func TestSweepOrphansStateAreaWithItsChat(t *testing.T) {
	e, tpl := agentAreaEnv(t)
	e.chat("chat_a", "usr_a")
	if _, err := e.routes.CreateAgentSession(e.ctx, routing.AgentSession{
		ID: testAgentSessionID, ChatID: "chat_a", UserID: "usr_a", TemplateID: tpl.ID,
		State: routing.AgentStateReady, CreatedAt: e.now, LastActivityAt: e.now,
	}); err != nil {
		t.Fatal(err)
	}
	area, _, err := e.svc.ensureAgentStateArea(e.ctx, testAgentSessionID)
	if err != nil {
		t.Fatal(err)
	}
	orphan, _, err := e.svc.ensureAgentStateArea(e.ctx, "ags_without_a_row")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.svc.SweepFileAreas(e.ctx, e.now, nil); err != nil {
		t.Fatal(err)
	}
	if a, _ := e.areas.FileAreaByID(e.ctx, area.ID); a.DeletedAt != nil {
		t.Fatal("the state area of a live chat was soft-deleted")
	}
	if a, _ := e.areas.FileAreaByID(e.ctx, orphan.ID); a.DeletedAt == nil {
		t.Fatal("the state area of a gone session was kept")
	}
	if err := e.chats.DeleteChat(e.ctx, "chat_a"); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.SweepFileAreas(e.ctx, e.now, nil); err != nil {
		t.Fatal(err)
	}
	if a, _ := e.areas.FileAreaByID(e.ctx, area.ID); a.DeletedAt == nil {
		t.Fatal("the state area outlived its chat")
	}
}

// The state area of a session that ended is orphaned once its area-key hold
// settled (the keys are revoked after a confirmed instance stop, or at the
// deadline): no instance of it writes the area any more. A live or recovering
// session keeps it, and so does an ended one whose keys are still held.
func TestSweepOrphansStateAreaOfAnEndedSession(t *testing.T) {
	e, tpl := agentAreaEnv(t)
	tpl.StateDir = "/home/node/.codex"
	if _, err := e.routes.UpdateAgentTemplate(e.ctx, tpl); err != nil {
		t.Fatal(err)
	}
	states := map[string]string{
		"ags_00000000000000000000000000000001": routing.AgentStateReady,
		"ags_00000000000000000000000000000002": routing.AgentStateStarting, // recovering after a restart
		"ags_00000000000000000000000000000003": routing.AgentStateEnded,    // keys still held
		"ags_00000000000000000000000000000004": routing.AgentStateFailed,   // hold settled
	}
	stateArea := map[string]string{}
	for id, st := range states {
		chat := "chat_" + id[len(id)-1:]
		e.chat(chat, "usr_a")
		sess := routing.AgentSession{ID: id, ChatID: chat, UserID: "usr_a", TemplateID: tpl.ID, State: routing.AgentStateReady, CreatedAt: e.now, LastActivityAt: e.now}
		if _, err := e.routes.CreateAgentSession(e.ctx, sess); err != nil {
			t.Fatal(err)
		}
		areas, err := e.svc.AgentSessionAreas(e.ctx, sess) // mints the session's keys
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range areas {
			if a.Kind == AgentAreaKindState {
				stateArea[id] = a.AreaID
			}
		}
		if stateArea[id] == "" {
			t.Fatalf("no state area for %s", id)
		}
		sess.State = st
		if err := e.routes.UpdateAgentSession(e.ctx, sess); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.svc.RevokeAgentSessionAreas(e.ctx, "ags_00000000000000000000000000000004"); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.SweepFileAreas(e.ctx, e.now, nil); err != nil {
		t.Fatal(err)
	}
	for id, wantGone := range map[string]bool{
		"ags_00000000000000000000000000000001": false, "ags_00000000000000000000000000000002": false,
		"ags_00000000000000000000000000000003": false, "ags_00000000000000000000000000000004": true,
	} {
		a, err := e.areas.FileAreaByID(e.ctx, stateArea[id])
		if err != nil || (a.DeletedAt != nil) != wantGone {
			t.Errorf("state area of %s (%s) orphaned = %v, want %v (%v)", id, states[id], a.DeletedAt != nil, wantGone, err)
		}
	}
	// Once the ended session's hold settles too, its state area goes.
	if err := e.svc.RevokeAgentSessionAreas(e.ctx, "ags_00000000000000000000000000000003"); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.SweepFileAreas(e.ctx, e.now, nil); err != nil {
		t.Fatal(err)
	}
	if a, _ := e.areas.FileAreaByID(e.ctx, stateArea["ags_00000000000000000000000000000003"]); a.DeletedAt == nil {
		t.Fatal("the state area of an ended session whose hold settled was kept")
	}
}

// A project soft-deleted longer than the purge window is hard-deleted by the
// sweep: its chats go with it (and with them their agent sessions), and the
// state areas of those sessions become orphans. Before the window it stays.
func TestSweepHardDeletesProjectsPastThePurgeWindow(t *testing.T) {
	e, tpl := agentAreaEnv(t)
	tpl.StateDir = "/home/node/.codex"
	if _, err := e.routes.UpdateAgentTemplate(e.ctx, tpl); err != nil {
		t.Fatal(err)
	}
	pid := e.project("usr_a", "Old")
	e.projectChat("chat_old", "usr_a", pid, true)
	sess := routing.AgentSession{ID: testAgentSessionID, ChatID: "chat_old", UserID: "usr_a", TemplateID: tpl.ID, State: routing.AgentStateReady, CreatedAt: e.now, LastActivityAt: e.now}
	if _, err := e.routes.CreateAgentSession(e.ctx, sess); err != nil {
		t.Fatal(err)
	}
	areas, err := e.svc.AgentSessionAreas(e.ctx, sess)
	if err != nil {
		t.Fatal(err)
	}
	stateID := ""
	for _, a := range areas {
		if a.Kind == AgentAreaKindState {
			stateID = a.AreaID
		}
	}
	if stateID == "" {
		t.Fatal("no state area")
	}
	group, err := e.svc.CreateChatGroup(e.ctx, "usr_a", AreaOwnerProject, pid, "Docs")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.svc.DeleteFileProject(e.ctx, "usr_a", pid); err != nil {
		t.Fatal(err)
	}
	e.now = e.now.Add(time.Hour)
	if err := e.svc.SweepFileAreas(e.ctx, e.now, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := e.projects.FileProjectByID(e.ctx, pid); err != nil {
		t.Fatalf("a project inside the purge window was hard-deleted: %v", err)
	}
	if a, _ := e.areas.FileAreaByID(e.ctx, stateID); a.DeletedAt != nil {
		t.Fatal("the state area of a chat of a project inside the purge window was orphaned")
	}
	e.now = e.now.Add(fileAreaPurgeWindow)
	if err := e.svc.SweepFileAreas(e.ctx, e.now, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := e.projects.FileProjectByID(e.ctx, pid); !errors.Is(err, storeerr.ErrNotFound) {
		t.Fatalf("a project past the purge window = %v, want hard-deleted", err)
	}
	if _, err := e.chats.ChatOwner(e.ctx, "chat_old"); !errors.Is(err, storeerr.ErrNotFound) {
		t.Fatalf("the project's chat = %v, want gone", err)
	}
	if _, err := e.groups.ChatGroupByID(e.ctx, group.ID); !errors.Is(err, storeerr.ErrNotFound) {
		t.Fatalf("the project's chat group = %v, want gone", err)
	}
	if a, _ := e.areas.FileAreaByID(e.ctx, stateID); a.DeletedAt == nil {
		t.Fatal("the state area of the hard-deleted project's chat was not orphaned")
	}
}

// failingChatMeta fails ChatMetaByID for one chat id with a non-NotFound error.
type failingChatMeta struct {
	ChatStore
	fail string
}

func (f failingChatMeta) ChatMetaByID(ctx context.Context, id string) (store.ChatMeta, error) {
	if id == f.fail {
		return store.ChatMeta{}, errors.New("meta read failed")
	}
	return f.ChatStore.ChatMetaByID(ctx, id)
}

// seedAgentSessions creates ready sessions ags_<i> for the given rows.
func seedAgentSessions(t *testing.T, e *areaEnv, tplID string, rows []routing.AgentSession) {
	t.Helper()
	for i, s := range rows {
		s.ID = fmt.Sprintf("ags_%032x", i)
		s.TemplateID, s.Origin, s.CreatedAt, s.LastActivityAt = tplID, routing.AgentOriginACP, e.now, e.now
		s.State = routing.AgentStateReady
		if _, err := e.routes.CreateAgentSession(e.ctx, s); err != nil {
			t.Fatal(err)
		}
	}
}

// TestProjectAccessLostSkipsFailedRow: one session whose chat cannot be read does
// not hide the sessions that did lose their access; the decided rows come back
// together with the error, so nothing ends on a guess and nothing is held back.
func TestProjectAccessLostSkipsFailedRow(t *testing.T) {
	e, tpl := agentAreaEnv(t)
	pid := e.project("usr_a", "Alpha", [2]string{"usr_b", FileProjectRoleWriter}, [2]string{"usr_c", FileProjectRoleWriter})
	e.projectChat("chat_p", "usr_a", pid, true)
	e.projectChat("chat_bad", "usr_a", pid, true)
	seedAgentSessions(t, e, tpl.ID, []routing.AgentSession{
		{ChatID: "chat_p", UserID: "usr_b"},
		{ChatID: "chat_p", UserID: "usr_c"},
		{ChatID: "chat_bad", UserID: "usr_b"},
	})
	for _, u := range []string{"usr_b", "usr_c"} {
		if err := e.projects.RemoveFileProjectMember(e.ctx, pid, u); err != nil {
			t.Fatal(err)
		}
	}
	e.svc.chats = failingChatMeta{ChatStore: e.svc.chats, fail: "chat_bad"}
	lost, err := e.svc.ProjectAccessLostAgentSessions(e.ctx)
	want := map[string]string{
		fmt.Sprintf("ags_%032x", 0): routing.AgentEndMemberRemoved,
		fmt.Sprintf("ags_%032x", 1): routing.AgentEndMemberRemoved,
	}
	if err == nil || !maps.Equal(lost, want) {
		t.Fatalf("lost = %v, err = %v; want %v and an error", lost, err, want)
	}
}

// TestProjectMemberAgentSessionsSkipsFailedRow: the same for the member hook's
// list: the sessions that were decided come back with the error.
func TestProjectMemberAgentSessionsSkipsFailedRow(t *testing.T) {
	e, tpl := agentAreaEnv(t)
	pid := e.project("usr_a", "Alpha", [2]string{"usr_b", FileProjectRoleWriter})
	e.projectChat("chat_p", "usr_b", pid, true)
	e.projectChat("chat_bad", "usr_b", pid, true)
	seedAgentSessions(t, e, tpl.ID, []routing.AgentSession{
		{ChatID: "chat_p", UserID: "usr_b"},
		{ChatID: "chat_bad", UserID: "usr_b"},
		{ChatID: "chat_p", UserID: "usr_b"},
	})
	e.svc.chats = failingChatMeta{ChatStore: e.svc.chats, fail: "chat_bad"}
	ids, err := e.svc.ProjectMemberAgentSessions(e.ctx, pid, "usr_b")
	want := []string{fmt.Sprintf("ags_%032x", 0), fmt.Sprintf("ags_%032x", 2)}
	if err == nil || !slices.Equal(ids, want) {
		t.Fatalf("ids = %v, err = %v; want %v and an error", ids, err, want)
	}
}

// cancellingChatMeta cancels the sweep's context at the first chat read and
// counts the reads that come after it.
type cancellingChatMeta struct {
	ChatStore
	cancel context.CancelFunc
	reads  *atomic.Int32
}

func (f cancellingChatMeta) ChatMetaByID(ctx context.Context, id string) (store.ChatMeta, error) {
	if f.reads.Add(1) == 1 {
		f.cancel()
		return store.ChatMeta{}, ctx.Err()
	}
	return f.ChatStore.ChatMetaByID(ctx, id)
}

// TestAgentSessionSweepsStopOnCancel: a sweep whose context ends stops at
// once instead of adding one error per remaining row; it returns what it
// decided so far with the context's error.
func TestAgentSessionSweepsStopOnCancel(t *testing.T) {
	e, tpl := agentAreaEnv(t)
	pid := e.project("usr_a", "Alpha", [2]string{"usr_b", FileProjectRoleWriter})
	e.projectChat("chat_p", "usr_b", pid, true)
	seedAgentSessions(t, e, tpl.ID, []routing.AgentSession{
		{ChatID: "chat_p", UserID: "usr_b"},
		{ChatID: "chat_p", UserID: "usr_b"},
		{ChatID: "chat_p", UserID: "usr_b"},
	})
	chats := e.svc.chats
	for name, sweep := range map[string]func(ctx context.Context) error{
		"member": func(ctx context.Context) error {
			_, err := e.svc.ProjectMemberAgentSessions(ctx, pid, "usr_b")
			return err
		},
		"access lost": func(ctx context.Context) error {
			_, err := e.svc.ProjectAccessLostAgentSessions(ctx)
			return err
		},
	} {
		ctx, cancel := context.WithCancel(e.ctx)
		var reads atomic.Int32
		e.svc.chats = cancellingChatMeta{ChatStore: chats, cancel: cancel, reads: &reads}
		err := sweep(ctx)
		cancel()
		if !errors.Is(err, context.Canceled) {
			t.Errorf("%s: err = %v, want context.Canceled", name, err)
		}
		if n := reads.Load(); n != 1 {
			t.Errorf("%s: %d chat reads, want only the one that was cancelled", name, n)
		}
	}
}

// stateSession creates session id (chat chat) in state st and returns it.
func (e *areaEnv) stateSession(t *testing.T, tplID, id, chat, st string, mut func(*routing.AgentSession)) routing.AgentSession {
	t.Helper()
	sess := routing.AgentSession{ID: id, ChatID: chat, UserID: "usr_a", TemplateID: tplID, State: st, CreatedAt: e.now, LastActivityAt: e.now}
	if mut != nil {
		mut(&sess)
	}
	if _, err := e.routes.CreateAgentSession(e.ctx, sess); err != nil {
		t.Fatal(err)
	}
	return sess
}

// bindChat stores the agent session id a chat is bound to in its document.
func (e *areaEnv) bindChat(t *testing.T, chat, sessionID string) {
	t.Helper()
	row, err := e.chats.ChatByID(e.ctx, chat)
	if err != nil {
		t.Fatal(err)
	}
	upd, err := e.svc.sealedChatUpdate(row, row.Title, json.RawMessage(`{"messages":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := e.chats.UpdateChat(e.ctx, upd); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.BindAgentChat(e.ctx, auth.Token{UserID: "usr_a"}, chat, ChatRunSettings{AgentTemplateID: "agt_1", AgentSessionID: sessionID}); err != nil {
		t.Fatal(err)
	}
}

// stateAreaOf is the state area id in areas.
func stateAreaOf(areas []InstanceAreaDTO) (InstanceAreaDTO, bool) {
	for _, a := range areas {
		if a.Kind == AgentAreaKindState {
			return a, true
		}
	}
	return InstanceAreaDTO{}, false
}

// TestAgentSessionAreasHandsStateOver: the resuming session gets the area of
// the session it resumes from (same id, its own lease holder), and a second
// call is stable.
func TestAgentSessionAreasHandsStateOver(t *testing.T) {
	e, tpl := agentAreaEnv(t)
	tpl.StateDir = "/home/node/.codex"
	if _, err := e.routes.UpdateAgentTemplate(e.ctx, tpl); err != nil {
		t.Fatal(err)
	}
	e.chat("chat_a", "usr_a")
	s1 := e.stateSession(t, tpl.ID, "ags_00000000000000000000000000000001", "chat_a", routing.AgentStateEnded, nil)
	s2 := e.stateSession(t, tpl.ID, "ags_00000000000000000000000000000002", "chat_a", routing.AgentStateStarting, func(s *routing.AgentSession) {
		s.ResumedFrom, s.ResumeMode = s1.ID, routing.AgentResumeState
	})
	first, err := e.svc.AgentSessionAreas(e.ctx, s1)
	if err != nil {
		t.Fatal(err)
	}
	old, ok := stateAreaOf(first)
	if !ok {
		t.Fatal("no state area for the source")
	}
	for i := 0; i < 2; i++ {
		areas, err := e.svc.AgentSessionAreas(e.ctx, s2)
		if err != nil {
			t.Fatal(err)
		}
		got, ok := stateAreaOf(areas)
		if !ok || got.AreaID != old.AreaID {
			t.Fatalf("call %d: state area = %+v, want area %s", i, got, old.AreaID)
		}
		if want := "srv_wl/" + s2.ID; got.LeaseHolder != want {
			t.Fatalf("call %d: lease holder = %q, want %q", i, got.LeaseHolder, want)
		}
	}
	if _, err := e.areas.LiveFileAreaFor(e.ctx, AreaOwnerSession, s1.ID, AreaScopeState, ""); !errors.Is(err, storeerr.ErrNotFound) {
		t.Fatalf("the source still owns a state area: %v", err)
	}
}

// sweepStateEnv seeds s1 (state st1, with an agent session id) holding a state
// area, no area keys, and s2 bound by the chat, built by mutate2.
func sweepStateEnv(t *testing.T, st1 string, endReason string, bind2 bool, mutate2 func(*routing.AgentSession)) (*areaEnv, string) {
	t.Helper()
	e, tpl := agentAreaEnv(t)
	tpl.StateDir = "/home/node/.codex"
	if _, err := e.routes.UpdateAgentTemplate(e.ctx, tpl); err != nil {
		t.Fatal(err)
	}
	e.chat("chat_a", "usr_a")
	s1 := e.stateSession(t, tpl.ID, "ags_00000000000000000000000000000001", "chat_a", st1, func(s *routing.AgentSession) {
		s.ACPSessionID, s.EndReason = "acp-1", endReason
	})
	area, _, err := e.svc.ensureAgentStateArea(e.ctx, s1.ID)
	if err != nil {
		t.Fatal(err)
	}
	bound := s1.ID
	if bind2 {
		s2 := e.stateSession(t, tpl.ID, "ags_00000000000000000000000000000002", "chat_a", routing.AgentStateStarting, mutate2)
		bound = s2.ID
	}
	e.bindChat(t, "chat_a", bound)
	return e, area.ID
}

func sweepDeleted(t *testing.T, e *areaEnv, areaID string) bool {
	t.Helper()
	if err := e.svc.SweepFileAreas(e.ctx, e.now, nil); err != nil {
		t.Fatal(err)
	}
	a, err := e.areas.FileAreaByID(e.ctx, areaID)
	if err != nil {
		t.Fatal(err)
	}
	return a.DeletedAt != nil
}

func TestSweepKeepsResumeSourceState(t *testing.T) {
	e, area := sweepStateEnv(t, routing.AgentStateEnded, routing.AgentEndIdle, false, nil)
	if sweepDeleted(t, e, area) {
		t.Fatal("the state area of the resumable session bound by its chat was released")
	}
}

func TestSweepKeepsStateDuringHandOverGap(t *testing.T) {
	e, area := sweepStateEnv(t, routing.AgentStateEnded, routing.AgentEndIdle, true, func(s *routing.AgentSession) {
		s.ResumedFrom, s.ResumeMode = "ags_00000000000000000000000000000001", routing.AgentResumeState
	})
	if sweepDeleted(t, e, area) {
		t.Fatal("the state area was released before the hand-over")
	}
}

func TestSweepReleasesStateAfterTemplateSwitch(t *testing.T) {
	e, area := sweepStateEnv(t, routing.AgentStateEnded, routing.AgentEndIdle, true, func(s *routing.AgentSession) {
		s.ResumedFrom, s.ResumeMode = "ags_00000000000000000000000000000001", routing.AgentResumeTranscript
	})
	if !sweepDeleted(t, e, area) {
		t.Fatal("the state area of a transcript resume was kept")
	}
}

func TestSweepReleasesStateOfNonResumableEnd(t *testing.T) {
	e, area := sweepStateEnv(t, routing.AgentStateEnded, routing.AgentEndParentLocked, false, nil)
	if !sweepDeleted(t, e, area) {
		t.Fatal("the state area of a non-resumable end was kept")
	}
}

// handOverAfterList lists the areas, then runs handOver: the listing is the
// stale snapshot a sweep decides on.
type handOverAfterList struct {
	FileAreaStore
	handOver func()
}

func (f handOverAfterList) AllFileAreas(ctx context.Context) ([]store.FileArea, error) {
	areas, err := f.FileAreaStore.AllFileAreas(ctx)
	f.handOver()
	return areas, err
}

// TestSweepKeepsStateHandedOverAfterItsListing: a sweep that listed the state
// area under its ended source session does not delete it once a resuming
// session took it over meanwhile; the delete is conditional on the owner it
// decided on.
func TestSweepKeepsStateHandedOverAfterItsListing(t *testing.T) {
	e, area := sweepStateEnv(t, routing.AgentStateEnded, routing.AgentEndParentLocked, false, nil)
	s2 := e.stateSession(t, "agt_1", "ags_00000000000000000000000000000002", "chat_a", routing.AgentStateReady, nil)
	e.svc.fileAreas = handOverAfterList{FileAreaStore: e.svc.fileAreas, handOver: func() {
		moved, err := e.areas.ReassignLiveFileAreaOwner(e.ctx, AreaOwnerSession, "ags_00000000000000000000000000000001", s2.ID, AreaScopeState, "")
		if err != nil || !moved {
			t.Fatalf("hand-over = %v, %v", moved, err)
		}
	}}
	if sweepDeleted(t, e, area) {
		t.Fatal("the sweep deleted the state area a resuming session took over after the listing")
	}
	if a, _ := e.areas.FileAreaByID(e.ctx, area); a.OwnerID != s2.ID {
		t.Fatalf("state area owner = %q, want %q", a.OwnerID, s2.ID)
	}
}

// failingChatByID fails every ChatByID read.
type failingChatByID struct{ ChatStore }

func (failingChatByID) ChatByID(context.Context, string) (store.ChatRow, error) {
	return store.ChatRow{}, errors.New("chat read failed")
}

// TestSweepReleasesNonSourceStateWithoutReadingTheChat: a terminal session
// that is no resume source keeps nothing for a resume, so its state area goes
// without the chat being read (a failing chat read does not hold it back).
func TestSweepReleasesNonSourceStateWithoutReadingTheChat(t *testing.T) {
	e, area := sweepStateEnv(t, routing.AgentStateEnded, routing.AgentEndParentLocked, false, nil)
	e.svc.chats = failingChatByID{ChatStore: e.svc.chats}
	if !sweepDeleted(t, e, area) {
		t.Fatal("the state area of a non-resumable end was kept")
	}
}

// TestAgentSessionAreasStateResumeWithoutSourceArea: a state resume whose
// source holds no state area (nothing to hand over) goes on with a fresh area
// of its own instead of failing.
func TestAgentSessionAreasStateResumeWithoutSourceArea(t *testing.T) {
	e, tpl := agentAreaEnv(t)
	tpl.StateDir = "/home/node/.codex"
	if _, err := e.routes.UpdateAgentTemplate(e.ctx, tpl); err != nil {
		t.Fatal(err)
	}
	e.chat("chat_a", "usr_a")
	s1 := e.stateSession(t, tpl.ID, "ags_00000000000000000000000000000001", "chat_a", routing.AgentStateEnded, nil)
	s2 := e.stateSession(t, tpl.ID, "ags_00000000000000000000000000000002", "chat_a", routing.AgentStateStarting, func(s *routing.AgentSession) {
		s.ResumedFrom, s.ResumeMode = s1.ID, routing.AgentResumeState
	})
	areas, err := e.svc.AgentSessionAreas(e.ctx, s2)
	if err != nil {
		t.Fatalf("areas of a state resume without a source area: %v", err)
	}
	got, ok := stateAreaOf(areas)
	if !ok {
		t.Fatal("no state area")
	}
	own, err := e.areas.LiveFileAreaFor(e.ctx, AreaOwnerSession, s2.ID, AreaScopeState, "")
	if err != nil || own.ID != got.AreaID {
		t.Fatalf("state area %s, own live area = %+v, %v", got.AreaID, own, err)
	}
}

// TestAgentSessionAreasStateResumeConflictKeepsOwnArea: when the resuming
// session already owns a state area, the hand-over is a conflict that is not
// an error: the session keeps its own area and the source keeps its area.
func TestAgentSessionAreasStateResumeConflictKeepsOwnArea(t *testing.T) {
	e, tpl := agentAreaEnv(t)
	tpl.StateDir = "/home/node/.codex"
	if _, err := e.routes.UpdateAgentTemplate(e.ctx, tpl); err != nil {
		t.Fatal(err)
	}
	e.chat("chat_a", "usr_a")
	s1 := e.stateSession(t, tpl.ID, "ags_00000000000000000000000000000001", "chat_a", routing.AgentStateEnded, nil)
	s2 := e.stateSession(t, tpl.ID, "ags_00000000000000000000000000000002", "chat_a", routing.AgentStateStarting, func(s *routing.AgentSession) {
		s.ResumedFrom, s.ResumeMode = s1.ID, routing.AgentResumeState
	})
	src, _, err := e.svc.ensureAgentStateArea(e.ctx, s1.ID)
	if err != nil {
		t.Fatal(err)
	}
	own, _, err := e.svc.ensureAgentStateArea(e.ctx, s2.ID)
	if err != nil {
		t.Fatal(err)
	}
	areas, err := e.svc.AgentSessionAreas(e.ctx, s2)
	if err != nil {
		t.Fatalf("areas after a conflicting hand-over: %v", err)
	}
	if got, ok := stateAreaOf(areas); !ok || got.AreaID != own.ID {
		t.Fatalf("state area = %+v, want the session's own %s", got, own.ID)
	}
	if a, err := e.areas.LiveFileAreaFor(e.ctx, AreaOwnerSession, s1.ID, AreaScopeState, ""); err != nil || a.ID != src.ID {
		t.Fatalf("source state area = %+v, %v; want %s left with the source", a, err, src.ID)
	}
}
