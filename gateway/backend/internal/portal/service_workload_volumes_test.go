// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"op-ai-gateway/internal/mcpconf"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"strings"
	"testing"
)

const (
	testVolumeContainer = "ctr_0123456789abcdef0123456789abcdef"
	testVolumeKeyA      = "0123456789abcdef01234567"
	testVolumeKeyB      = "fedcba9876543210fedcba98"
)

// volumeEnv is an areaEnv with a workload server (srv_wl, its agent
// declaring area_sync and workload_volumes) holding a generic container with
// one volume.
func volumeEnv(t *testing.T) (*areaEnv, routing.WorkloadContainer) {
	t.Helper()
	e := newAreaEnv(t)
	wl := filesServer(t, e.groupTestEnv, "srv_wl", []string{routing.ServerRoleAI}, false)
	wl.LANAddress, wl.LANSource = "127.0.0.1", routing.LANSourceManual
	if err := e.routes.UpdateAIServer(e.ctx, wl); err != nil {
		t.Fatal(err)
	}
	e.svc.agentFeatures = fakeAgentFeatures{
		"srv_files": {AgentFeatureStorageRole, AgentFeatureAreaStore},
		"srv_wl":    {AgentFeatureWorkloadDocker, AgentFeatureWorkloadMcp, AgentFeatureAreaSync, AgentFeatureWorkloadVolumes},
	}
	c := routing.WorkloadContainer{
		ID: testVolumeContainer, Slug: "db", Name: "db", ServerID: "srv_wl", Image: "postgres@sha256:aa", MemoryMB: 256,
		Mode: routing.WorkloadModePinned, WorkloadType: routing.WorkloadTypeGeneric, CreatedAt: e.now, UpdatedAt: e.now,
		Volumes: []routing.WorkloadVolume{{Name: "data", MountPath: "/var/lib/postgresql/data", Pause: true, PreSnapshot: []string{"pg_dump", "-f", "/var/lib/postgresql/data/dump.sql"}, SyncIntervalSeconds: 60}},
	}
	if err := e.routes.CreateWorkloadContainer(e.ctx, c); err != nil {
		t.Fatal(err)
	}
	setStorageListening(t, e, "srv_files")
	return e, c
}

// workloadSecrets lists the secret rows of principal workload:<owner> by area.
func (e *areaEnv) workloadSecrets(owner string) map[string]string {
	e.t.Helper()
	all, err := e.areas.AllFileAreas(e.ctx)
	if err != nil {
		e.t.Fatal(err)
	}
	out := map[string]string{}
	for _, a := range all {
		secs, _ := e.areas.FileAreaSecrets(e.ctx, a.ID)
		for _, sec := range secs {
			if sec.Principal == AreaPrincipalWorkloadPrefix+owner {
				out[a.ID] = sec.Access + " " + sec.SecretSHA256
			}
		}
	}
	return out
}

func TestVolumeValidation(t *testing.T) {
	ok := WorkloadVolumeRequest{Name: "data", MountPath: "/var/lib/data"}
	got, err := normalizeWorkloadVolumes([]WorkloadVolumeRequest{ok}, routing.WorkloadTypeGeneric)
	if err != nil || len(got) != 1 || !got[0].Pause || got[0].SyncIntervalSeconds != 60 || got[0].PreSnapshot != nil {
		t.Fatalf("defaults: %+v, %v", got, err)
	}
	off := false
	if got, err := normalizeWorkloadVolumes([]WorkloadVolumeRequest{{Name: "x_1", MountPath: "/x", Pause: &off, SyncIntervalSeconds: 10}}, routing.WorkloadTypeMcp); err != nil || got[0].Pause {
		t.Fatalf("pause false: %+v, %v", got, err)
	}
	if got, err := normalizeWorkloadVolumes(nil, routing.WorkloadTypeAgent); err != nil || got == nil || len(got) != 0 {
		t.Fatalf("none: %#v, %v", got, err)
	}
	many := make([]WorkloadVolumeRequest, maxWorkloadVolumes+1)
	for i := range many {
		many[i] = WorkloadVolumeRequest{Name: fmt.Sprintf("v%d", i), MountPath: fmt.Sprintf("/v%d", i)}
	}
	for name, vs := range map[string][]WorkloadVolumeRequest{
		"root mount":        {{Name: "data", MountPath: "/"}},
		"proc mount":        {{Name: "data", MountPath: "/proc/x"}},
		"sys mount":         {{Name: "data", MountPath: "/sys"}},
		"dev mount":         {{Name: "data", MountPath: "/dev/shm"}},
		"relative mount":    {{Name: "data", MountPath: "data"}},
		"unclean mount":     {{Name: "data", MountPath: "/var/../etc"}},
		"trailing slash":    {{Name: "data", MountPath: "/data/"}},
		"control in mount":  {{Name: "data", MountPath: "/da\x01ta"}},
		"duplicate name":    {ok, {Name: "data", MountPath: "/other"}},
		"same mount":        {ok, {Name: "other", MountPath: "/var/lib/data"}},
		"nested mount":      {ok, {Name: "other", MountPath: "/var/lib/data/sub"}},
		"bad name":          {{Name: "Data!", MountPath: "/data"}},
		"empty name":        {{Name: "", MountPath: "/data"}},
		"long name":         {{Name: strings.Repeat("a", 64), MountPath: "/data"}},
		"interval too low":  {{Name: "data", MountPath: "/data", SyncIntervalSeconds: 9}},
		"interval too high": {{Name: "data", MountPath: "/data", SyncIntervalSeconds: 86401}},
		"negative interval": {{Name: "data", MountPath: "/data", SyncIntervalSeconds: -1}},
		"empty program":     {{Name: "data", MountPath: "/data", PreSnapshot: []string{""}}},
		"control in cmd":    {{Name: "data", MountPath: "/data", PreSnapshot: []string{"sh", "-c", "a\rb"}}},
		"long cmd":          {{Name: "data", MountPath: "/data", PreSnapshot: []string{strings.Repeat("a", maxVolumePreSnapshotBytes+1)}}},
		"too many":          many,
	} {
		if _, err := normalizeWorkloadVolumes(vs, routing.WorkloadTypeGeneric); !errors.Is(err, ErrWorkloadVolumeInvalid) {
			t.Errorf("%s: %v, want workload.volume_invalid", name, err)
		}
	}
	if _, err := normalizeWorkloadVolumes([]WorkloadVolumeRequest{ok}, routing.WorkloadTypeAgent); !errors.Is(err, ErrWorkloadVolumeInvalid) {
		t.Errorf("a volume on an agent definition: %v", err)
	}
	if !errors.Is(ErrWorkloadVolumeInvalid, ErrWorkloadVolumeInvalid) || ErrWorkloadVolumeInvalid.Error() != "workload.volume_invalid" ||
		ErrWorkloadVolumesUnavailable.Error() != "workload.volumes_unavailable" {
		t.Fatal("error codes changed")
	}
}

// A volume's settings and its area move the spec hash (the agent recreates
// the container); its keys, targets and lease holder do not; a container
// without volumes keeps its hash.
func TestVolumeChangesSpecHash(t *testing.T) {
	c := routing.WorkloadContainer{ID: "ctr_a", Image: "img@sha256:aa", MemoryMB: 64, Mode: routing.WorkloadModePinned}
	bare := workloadContainerEntry(c, map[string]string{}, "")
	withVol := bare
	withVol.Volumes = []AgentWorkloadVolumeDTO{{Name: "data", MountPath: "/data", Pause: true, SyncIntervalSeconds: 60}}
	base := workloadSpecHash(withVol)
	if base == bare.SpecHash {
		t.Fatal("adding a volume kept the hash")
	}
	empty := bare
	empty.Volumes = []AgentWorkloadVolumeDTO{}
	if workloadSpecHash(empty) != bare.SpecHash {
		t.Fatal("an empty volume list moved the hash of a container without volumes")
	}
	edit := func(fn func(v *AgentWorkloadVolumeDTO)) string {
		e := withVol
		e.Volumes = []AgentWorkloadVolumeDTO{withVol.Volumes[0]}
		fn(&e.Volumes[0])
		return workloadSpecHash(e)
	}
	for name, fn := range map[string]func(v *AgentWorkloadVolumeDTO){
		"name":         func(v *AgentWorkloadVolumeDTO) { v.Name = "other" },
		"mount path":   func(v *AgentWorkloadVolumeDTO) { v.MountPath = "/other" },
		"pause":        func(v *AgentWorkloadVolumeDTO) { v.Pause = false },
		"pre_snapshot": func(v *AgentWorkloadVolumeDTO) { v.PreSnapshot = []string{"sync"} },
		"interval":     func(v *AgentWorkloadVolumeDTO) { v.SyncIntervalSeconds = 30 },
		"area":         func(v *AgentWorkloadVolumeDTO) { v.AreaID = "far_" + strings.Repeat("1", 32) },
	} {
		if edit(fn) == base {
			t.Errorf("%s did not move the hash", name)
		}
	}
	for name, fn := range map[string]func(v *AgentWorkloadVolumeDTO){
		"dek":          func(v *AgentWorkloadVolumeDTO) { v.DEK = "x" },
		"secret":       func(v *AgentWorkloadVolumeDTO) { v.Secret = "x" },
		"targets":      func(v *AgentWorkloadVolumeDTO) { v.Targets = []AreaTargetDTO{{BaseURL: "http://x"}} },
		"relay":        func(v *AgentWorkloadVolumeDTO) { v.RelayURL = "/x" },
		"lease holder": func(v *AgentWorkloadVolumeDTO) { v.LeaseHolder = "srv/x" },
	} {
		if edit(fn) != base {
			t.Errorf("%s moved the hash", name)
		}
	}
}

// A single-instance container's document volume carries its exclusive area
// (owner workload/<container id>, scope volume), the owner's rw secret, the
// targets and the lease holder <server>/<container id>; a second derivation
// reuses both, and the storage server's document follows the new grant.
func TestDocumentVolumesCarryTheArea(t *testing.T) {
	e, c := volumeEnv(t)
	got, err := e.svc.agentWorkloadContainer(e.ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Volumes) != 1 {
		t.Fatalf("volumes %+v", got.Volumes)
	}
	v := got.Volumes[0]
	area, err := e.areas.LiveFileAreaFor(e.ctx, AreaOwnerWorkload, c.ID, AreaScopeVolume, "data")
	if err != nil || area.Mode != AreaModeExclusive || area.StorageServerID != "srv_files" || area.Name != "Workload volume" {
		t.Fatalf("area %+v, %v", area, err)
	}
	if v.AreaID != area.ID || v.MountPath != "/var/lib/postgresql/data" || !v.Pause || v.SyncIntervalSeconds != 60 ||
		v.LeaseHolder != "srv_wl/"+c.ID || v.RelayURL != AgentAreaRelayPath || len(v.Targets) == 0 || len(v.PreSnapshot) != 3 {
		t.Fatalf("volume %+v", v)
	}
	if dek, err := base64.StdEncoding.DecodeString(v.DEK); err != nil || len(dek) != 32 {
		t.Fatalf("dek %d bytes, %v", len(dek), err)
	}
	secrets := e.workloadSecrets(c.ID)
	if len(secrets) != 1 || !strings.HasPrefix(secrets[area.ID], AreaAccessRW+" ") {
		t.Fatalf("secrets %v", secrets)
	}
	if len(e.changed) == 0 || e.changed[len(e.changed)-1] != "srv_files" {
		t.Fatalf("storage document pushes %v", e.changed)
	}
	if got.SpecHash != workloadSpecHash(got) || got.SpecHash == workloadContainerEntry(c, map[string]string{}, "").SpecHash {
		t.Fatal("the spec hash does not cover the volume")
	}
	pushes := len(e.changed)
	again, err := e.svc.agentWorkloadContainer(e.ctx, c)
	if err != nil || again.Volumes[0].AreaID != v.AreaID || again.Volumes[0].Secret != v.Secret || again.SpecHash != got.SpecHash {
		t.Fatalf("second derivation %+v, %v", again.Volumes, err)
	}
	if len(e.changed) != pushes {
		t.Fatalf("a derivation without a new row pushed %v", e.changed[pushes:])
	}
	var buf bytes.Buffer
	slog.New(slog.NewTextHandler(&buf, nil)).Info("x", "volume", v)
	if s := fmt.Sprintf("%v %+v %#v %s", v, v, v, buf.String()); strings.Contains(s, v.DEK) || strings.Contains(s, v.Secret) {
		t.Fatalf("a volume's keys in a printed form: %s", s)
	}
}

// Without the agent's workload_volumes, with files off, or for a per_user
// container, the document volume carries only its settings (the agent then
// refuses the start, or takes the volumes from each instance's header).
func TestDocumentVolumesWithoutTheirArea(t *testing.T) {
	check := func(t *testing.T, e *areaEnv, c routing.WorkloadContainer, perUser bool) {
		t.Helper()
		got, err := e.svc.documentVolumes(e.ctx, c, perUser)
		if err != nil || len(got) != 1 || got[0].Name != "data" || got[0].AreaID != "" || got[0].DEK != "" || got[0].Secret != "" || got[0].LeaseHolder != "" {
			t.Fatalf("volumes %+v, %v", got, err)
		}
		if all, _ := e.areas.AllFileAreas(e.ctx); len(all) != 0 {
			t.Fatalf("areas made: %+v", all)
		}
	}
	t.Run("agent without the feature", func(t *testing.T) {
		e, c := volumeEnv(t)
		e.svc.agentFeatures = fakeAgentFeatures{"srv_files": {AgentFeatureStorageRole, AgentFeatureAreaStore}, "srv_wl": {AgentFeatureWorkloadDocker, AgentFeatureAreaSync}}
		check(t, e, c, false)
	})
	t.Run("files off", func(t *testing.T) {
		e, c := volumeEnv(t)
		setFilesSetting(t, e.svc, filesEnabledKey, "false")
		check(t, e, c, false)
	})
	t.Run("per_user", func(t *testing.T) {
		e, c := volumeEnv(t)
		check(t, e, c, true)
	})
	t.Run("no storage server for areas", func(t *testing.T) {
		e, c := volumeEnv(t)
		setFilesSetting(t, e.svc, filesDefaultStorageServerKey, "")
		check(t, e, c, false)
	})
}

// Two instance keys of a per_user container get two volume areas (owner
// <container id>/<key>), each with its own rw secret and lease holder, in
// the X-OP-Instance-Areas form the agent parses.
func TestPerUserInstancesGetOwnVolume(t *testing.T) {
	e, c := volumeEnv(t)
	decode := func(v string) []InstanceAreaDTO {
		t.Helper()
		raw, err := base64.StdEncoding.DecodeString(v)
		if err != nil {
			t.Fatal(err)
		}
		var out []InstanceAreaDTO
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	ids := map[string]string{}
	for _, key := range []string{testVolumeKeyA, testVolumeKeyB} {
		hdr, err := e.svc.WorkloadInstanceVolumes(e.ctx, c.ID, key)
		if err != nil || hdr == "" {
			t.Fatalf("key %s: %q, %v", key, hdr, err)
		}
		got := decode(hdr)
		owner := c.ID + "/" + key
		area, err := e.areas.LiveFileAreaFor(e.ctx, AreaOwnerWorkload, owner, AreaScopeVolume, "data")
		if err != nil || area.Mode != AreaModeExclusive {
			t.Fatalf("area of %s: %+v, %v", owner, area, err)
		}
		if len(got) != 1 || got[0].Kind != AgentAreaKindVolume || got[0].AreaID != area.ID || got[0].VolumeName != "data" ||
			got[0].MountPath != "/var/lib/postgresql/data" || !got[0].Pause || len(got[0].PreSnapshot) != 3 ||
			got[0].Access != AreaAccessRW || got[0].Mode != routing.AgentSyncInterval || got[0].IntervalSeconds != 60 ||
			got[0].LeaseHolder != "srv_wl/"+owner || got[0].Writer != "volume data" || got[0].Root != "" || got[0].Secret == "" {
			t.Fatalf("entries of %s: %+v", key, got)
		}
		if s := e.workloadSecrets(owner); len(s) != 1 || !strings.HasPrefix(s[area.ID], AreaAccessRW+" ") {
			t.Fatalf("secrets of %s: %v", owner, s)
		}
		ids[key] = area.ID
	}
	if ids[testVolumeKeyA] == ids[testVolumeKeyB] {
		t.Fatal("two instances share a volume")
	}
	again, err := e.svc.WorkloadInstanceVolumes(e.ctx, c.ID, testVolumeKeyA)
	if err != nil || decode(again)[0].AreaID != ids[testVolumeKeyA] {
		t.Fatalf("the instance's volume moved: %v", err)
	}
	for name, key := range map[string]string{"bad key": "XYZ", "short key": "0123"} {
		if hdr, err := e.svc.WorkloadInstanceVolumes(e.ctx, c.ID, key); err != nil || hdr != "" {
			t.Errorf("%s: %q, %v", name, hdr, err)
		}
	}
	if hdr, err := e.svc.WorkloadInstanceVolumes(e.ctx, "ctr_gone", testVolumeKeyA); err != nil || hdr != "" {
		t.Errorf("gone container: %q, %v", hdr, err)
	}
	e.svc.agentFeatures = fakeAgentFeatures{"srv_files": {AgentFeatureStorageRole, AgentFeatureAreaStore}, "srv_wl": {AgentFeatureAreaSync}}
	if hdr, err := e.svc.WorkloadInstanceVolumes(e.ctx, c.ID, testVolumeKeyA); err != nil || hdr != "" {
		t.Errorf("an agent without workload_volumes: %q, %v", hdr, err)
	}
}

// Saving volumes that cannot run is refused with 409
// workload.volumes_unavailable.
func TestVolumesUnavailableAtSave(t *testing.T) {
	e, c := volumeEnv(t)
	if err := e.svc.checkWorkloadVolumesAvailable(e.ctx, "srv_wl", c.Volumes); err != nil {
		t.Fatalf("available: %v", err)
	}
	if err := e.svc.checkWorkloadVolumesAvailable(e.ctx, "srv_files", c.Volumes); !errors.Is(err, ErrWorkloadVolumesUnavailable) {
		t.Fatalf("a server without workload_volumes: %v", err)
	}
	if err := e.svc.checkWorkloadVolumesAvailable(e.ctx, "srv_files", nil); err != nil {
		t.Fatalf("no volumes: %v", err)
	}
	setFilesSetting(t, e.svc, filesEnabledKey, "false")
	if err := e.svc.checkWorkloadVolumesAvailable(e.ctx, "srv_wl", c.Volumes); !errors.Is(err, ErrWorkloadVolumesUnavailable) {
		t.Fatalf("files off: %v", err)
	}
}

// The sweep soft-deletes a volume area whose container is gone, and a
// per-user instance's whose key is no user's current one; the volumes of a
// live container and of a user's current instance stay.
func TestSweepOrphansWorkloadVolumes(t *testing.T) {
	e, c := volumeEnv(t)
	if _, err := e.routes.CreateMcpServer(e.ctx, routing.McpServer{
		ID: "mcp_1", Slug: "db", Name: "db", Kind: mcpconf.KindContainer, Enabled: true,
		Settings: json.RawMessage(`{"identity":"per_user"}`), ContainerID: c.ID, CreatedAt: e.now, UpdatedAt: e.now,
	}); err != nil {
		t.Fatal(err)
	}
	c.WorkloadType = routing.WorkloadTypeMcp
	if err := e.routes.UpdateWorkloadContainer(e.ctx, c); err != nil {
		t.Fatal(err)
	}
	u, err := e.dir.UserByID(e.ctx, "usr_a")
	if err != nil {
		t.Fatal(err)
	}
	groups, err := e.svc.userGroupNames(e.ctx, u.ID)
	if err != nil {
		t.Fatal(err)
	}
	current := routing.McpInstanceKey(c.ID, u.ID, 0, mcpIdentityHash(u, groups))
	gone := testVolumeKeyB
	for _, key := range []string{current, gone} {
		if _, err := e.svc.WorkloadInstanceVolumes(e.ctx, c.ID, key); err != nil {
			t.Fatal(err)
		}
	}
	// The container's single-instance volume (from before it ran a per_user
	// server) stays while the container lives.
	if _, _, err := e.svc.ensureVolumeArea(e.ctx, c.ID, "data"); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.SweepFileAreas(e.ctx, e.now, nil); err != nil {
		t.Fatal(err)
	}
	live := func(owner string) bool {
		_, err := e.areas.LiveFileAreaFor(e.ctx, AreaOwnerWorkload, owner, AreaScopeVolume, "data")
		return err == nil
	}
	if !live(c.ID+"/"+current) || !live(c.ID) {
		t.Fatal("a live instance's volume was swept")
	}
	if live(c.ID + "/" + gone) {
		t.Fatal("the volume of a key no user has was kept")
	}
	if err := e.routes.DeleteWorkloadContainer(e.ctx, c.ID); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.SweepFileAreas(e.ctx, e.now, nil); err != nil {
		t.Fatal(err)
	}
	if live(c.ID) || live(c.ID+"/"+current) {
		t.Fatal("the volumes of a deleted container were kept")
	}
	all, _ := e.areas.AllFileAreas(e.ctx)
	for _, a := range all {
		if a.OwnerKind == AreaOwnerWorkload && a.DeletedAt == nil {
			t.Errorf("live volume area left: %+v", a)
		}
	}
}

// Create and update store the volumes, defaults applied; an update without
// volumes keeps them, [] removes them; volumes that cannot run are refused
// (409) only when they change or move to another server.
func TestWorkloadContainerVolumesCreateUpdate(t *testing.T) {
	f := newAccessFixture(t)
	_, _, _, wl, aiWl := addWorkloadFixture(t, f)
	s, ctx := f.e.svc, f.e.ctx
	s.cipher = newTestCipher(t)
	vol := []WorkloadVolumeRequest{{Name: "data", MountPath: "/data"}}

	req := validContainerRequest(wl.ID)
	req.Volumes = vol
	if _, err := s.CreateWorkloadContainer(ctx, f.system, req); !errors.Is(err, ErrWorkloadVolumesUnavailable) {
		t.Fatalf("files off: %v", err)
	}
	s.fileAreas = store.NewMemoryFileAreaStore()
	enableStorageModules(t, s)
	setFilesSetting(t, s, filesEnabledKey, "true")
	if _, err := s.CreateWorkloadContainer(ctx, f.system, req); !errors.Is(err, ErrWorkloadVolumesUnavailable) {
		t.Fatalf("an agent without workload_volumes: %v", err)
	}
	s.agentFeatures = fakeAgentFeatures{wl.ID: {AgentFeatureWorkloadDocker, AgentFeatureAreaSync, AgentFeatureWorkloadVolumes}}
	dto, err := s.CreateWorkloadContainer(ctx, f.system, req)
	if err != nil {
		t.Fatal(err)
	}
	if len(dto.Volumes) != 1 || dto.Volumes[0].Name != "data" || !dto.Volumes[0].Pause || dto.Volumes[0].SyncIntervalSeconds != 60 || dto.Volumes[0].PreSnapshot == nil {
		t.Fatalf("created volumes %+v", dto.Volumes)
	}
	agent := validContainerRequest(wl.ID)
	agent.Slug, agent.WorkloadType, agent.Port, agent.Volumes = "agent-one", routing.WorkloadTypeAgent, nil, vol
	if _, err := s.CreateWorkloadContainer(ctx, f.system, agent); !errors.Is(err, ErrWorkloadVolumeInvalid) {
		t.Fatalf("an agent definition with a volume: %v", err)
	}

	upd := validContainerRequest(wl.ID)
	upd.Name = "renamed"
	got, err := s.UpdateWorkloadContainer(ctx, f.system, dto.ID, upd)
	if err != nil || len(got.Volumes) != 1 || got.Name != "renamed" {
		t.Fatalf("an update without volumes: %+v, %v", got.Volumes, err)
	}
	// The agent goes away: an edit of something else still works, a change
	// of the volumes or a move does not.
	s.agentFeatures = fakeAgentFeatures{wl.ID: {AgentFeatureWorkloadDocker}}
	upd.Name = "again"
	if _, err := s.UpdateWorkloadContainer(ctx, f.system, dto.ID, upd); err != nil {
		t.Fatalf("an unrelated edit while volumes cannot run: %v", err)
	}
	upd.Volumes = []WorkloadVolumeRequest{{Name: "data", MountPath: "/data", SyncIntervalSeconds: 30}}
	if _, err := s.UpdateWorkloadContainer(ctx, f.system, dto.ID, upd); !errors.Is(err, ErrWorkloadVolumesUnavailable) {
		t.Fatalf("a volume change while they cannot run: %v", err)
	}
	move := validContainerRequest(aiWl.ID)
	if _, err := s.UpdateWorkloadContainer(ctx, f.system, dto.ID, move); !errors.Is(err, ErrWorkloadVolumesUnavailable) {
		t.Fatalf("a move to a server without workload_volumes: %v", err)
	}
	upd.Volumes = []WorkloadVolumeRequest{}
	if got, err := s.UpdateWorkloadContainer(ctx, f.system, dto.ID, upd); err != nil || len(got.Volumes) != 0 || got.Volumes == nil {
		t.Fatalf("removing the volumes: %#v, %v", got.Volumes, err)
	}
	stored, err := f.e.routes.WorkloadContainer(ctx, dto.ID)
	if err != nil || len(stored.Volumes) != 0 {
		t.Fatalf("stored %+v, %v", stored.Volumes, err)
	}
}
