// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/mcpconf"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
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
	wl := filesServer(t, e.groupTestEnv, "srv_wl", []string{routing.ServerRoleAI, routing.ServerRoleWorkload}, false)
	wl.LANAddress, wl.LANSource = "127.0.0.1", routing.LANSourceManual
	if err := e.routes.UpdateAIServer(e.ctx, wl); err != nil {
		t.Fatal(err)
	}
	e.svc.agentFeatures = fakeAgentFeatures{
		"srv_files": {AgentFeatureStorageRole, AgentFeatureAreaStore, AgentFeatureAreaExclusive},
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
	bare := workloadContainerEntry(c, map[string]string{}, "", routing.WorkloadIsolationContainer)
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
	if got.SpecHash != workloadSpecHash(got) || got.SpecHash == workloadContainerEntry(c, map[string]string{}, "", routing.WorkloadIsolationContainer).SpecHash {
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
		e.svc.agentFeatures = fakeAgentFeatures{"srv_files": {AgentFeatureStorageRole, AgentFeatureAreaStore, AgentFeatureAreaExclusive}, "srv_wl": {AgentFeatureWorkloadDocker, AgentFeatureAreaSync}}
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

// An admin-stopped container (admin state force_stopped, or mode manual
// without force_running) is sent without its volumes' keys: the entry keeps
// the area id, so the spec hash is the running container's, and the agent
// refuses a start without keys (volume_unavailable). An admin start changes
// the state and brings the keys back in the same document push.
func TestDocumentVolumesNoKeysWhenForceStopped(t *testing.T) {
	e, c := volumeEnv(t)
	running, err := e.svc.agentWorkloadContainer(e.ctx, c)
	if err != nil || running.Volumes[0].DEK == "" {
		t.Fatalf("running entry %+v, %v", running.Volumes, err)
	}
	c.AdminState = routing.WorkloadAdminForceStopped
	got, err := e.svc.agentWorkloadContainer(e.ctx, c)
	if err != nil || len(got.Volumes) != 1 {
		t.Fatalf("stopped entry %+v, %v", got.Volumes, err)
	}
	v := got.Volumes[0]
	if v.AreaID != running.Volumes[0].AreaID || v.AreaID == "" || v.DEK != "" || v.Secret != "" || len(v.Targets) != 0 || v.LeaseHolder != "" {
		t.Fatalf("a force-stopped volume entry: %+v", v)
	}
	if got.SpecHash != running.SpecHash || workloadSpecHash(got) != running.SpecHash {
		t.Fatal("the spec hash moved when the keys were stripped")
	}
}

// A keyless document for a container that gets its area now (a volume added
// while it is admin-stopped) still notifies the storage server: the grant
// was written, and the later admin start finds nothing changed to push.
func TestKeylessDocumentNotifiesTheStorageServer(t *testing.T) {
	e, c := volumeEnv(t)
	c.AdminState = routing.WorkloadAdminForceStopped
	before := len(e.changed)
	got, err := e.svc.documentVolumes(e.ctx, c, false)
	if err != nil || len(got) != 1 || got[0].AreaID == "" || got[0].DEK != "" {
		t.Fatalf("keyless entry %+v, %v", got, err)
	}
	if len(e.changed) != before+1 || e.changed[len(e.changed)-1] != "srv_files" {
		t.Fatalf("storage document pushes %v, want one more for srv_files", e.changed)
	}
	c.AdminState = routing.WorkloadAdminForceRunning
	if _, err := e.svc.documentVolumes(e.ctx, c, false); err != nil || len(e.changed) != before+1 {
		t.Fatalf("the start pushed again: %v, %v", e.changed, err)
	}
}

func TestDocumentVolumesNoKeysWhenManualStopped(t *testing.T) {
	e, c := volumeEnv(t)
	c.Mode = routing.WorkloadModeManual
	got, err := e.svc.documentVolumes(e.ctx, c, false)
	if err != nil || len(got) != 1 || got[0].AreaID == "" || got[0].DEK != "" || got[0].Secret != "" {
		t.Fatalf("a manual container at rest: %+v, %v", got, err)
	}
	// An on_demand or always container that is merely idle restarts on its
	// own and keeps its keys.
	c.Mode = routing.WorkloadModeOnDemand
	if got, err := e.svc.documentVolumes(e.ctx, c, false); err != nil || got[0].DEK == "" {
		t.Fatalf("an on_demand container: %+v, %v", got, err)
	}
}

func TestDocumentVolumesKeysBackOnStart(t *testing.T) {
	e, c := volumeEnv(t)
	c.Mode = routing.WorkloadModeManual
	c.AdminState = routing.WorkloadAdminForceRunning
	got, err := e.svc.documentVolumes(e.ctx, c, false)
	if err != nil || len(got) != 1 || got[0].DEK == "" || got[0].Secret == "" || got[0].LeaseHolder == "" || len(got[0].Targets) == 0 {
		t.Fatalf("a force-running manual container: %+v, %v", got, err)
	}
	c.Mode, c.AdminState = routing.WorkloadModePinned, routing.WorkloadAdminForceStopped
	got, err = e.svc.documentVolumes(e.ctx, c, false)
	if err != nil || len(got) != 1 || got[0].DEK != "" {
		t.Fatalf("force_stopped wins over a pinned mode: %+v, %v", got, err)
	}
	c.AdminState = ""
	got, err = e.svc.documentVolumes(e.ctx, c, false)
	if err != nil || len(got) != 1 || got[0].DEK == "" {
		t.Fatalf("a reset admin state: %+v, %v", got, err)
	}
}

// A container whose volumes were all removed from its definition still
// lists its live volume areas (a removed volume keeps its area), so the
// agent drops a retained copy when the area goes. The list is sent for every
// container once the areas are usable: [] for one without a live volume area.
func TestDocumentVolumeAreaIDsAfterAllVolumesRemoved(t *testing.T) {
	e, c := volumeEnv(t)
	with, err := e.svc.agentWorkloadContainer(e.ctx, c)
	if err != nil || with.VolumeAreaIDs == nil || len(*with.VolumeAreaIDs) != 1 {
		t.Fatalf("with the volume: %+v, %v", with.VolumeAreaIDs, err)
	}
	c.Volumes = nil
	got, err := e.svc.agentWorkloadContainer(e.ctx, c)
	if err != nil || got.VolumeAreaIDs == nil || !slices.Equal(*got.VolumeAreaIDs, *with.VolumeAreaIDs) {
		t.Fatalf("after removing the volumes: %v, %v", got.VolumeAreaIDs, err)
	}
	if got.SpecHash != workloadContainerEntry(c, map[string]string{}, "", routing.WorkloadIsolationContainer).SpecHash {
		t.Fatal("the area list moved the spec hash")
	}
	c.ID = "ctr_fedcba9876543210fedcba9876543210"
	if never, err := e.svc.agentWorkloadContainer(e.ctx, c); err != nil || never.VolumeAreaIDs == nil || len(*never.VolumeAreaIDs) != 0 {
		t.Fatalf("a container that never had a volume: %v, %v", never.VolumeAreaIDs, err)
	}
	// The budget counts the same list: an entry without volume areas
	// carries [], one with a live area at least that one.
	b, err := e.svc.budgetContainerEntry(e.ctx, c, nil, "", e.svc.readVolumeAreaIndex(e.ctx))
	if err != nil || b.VolumeAreaIDs == nil || len(*b.VolumeAreaIDs) != 0 {
		t.Fatalf("budget entry without areas: %v, %v", b.VolumeAreaIDs, err)
	}
}

// failingAreaKindStore fails the one read the document makes of all volume
// areas.
type failingAreaKindStore struct{ FileAreaStore }

func (failingAreaKindStore) FileAreasByOwnerKind(context.Context, string) ([]store.FileArea, error) {
	return nil, errors.New("read failed")
}

// A file-areas read error never fails the workload document: no area list is
// sent (the agent keeps retained copies by age only), the rest is intact.
func TestDocumentSurvivesAVolumeAreaReadError(t *testing.T) {
	e, c := volumeEnv(t)
	e.svc.fileAreas = failingAreaKindStore{e.svc.fileAreas}
	entry, err := e.svc.agentWorkloadContainer(e.ctx, c)
	if err != nil || entry.VolumeAreaIDs != nil || len(entry.Volumes) != 1 {
		t.Fatalf("entry %+v, %v", entry, err)
	}
}

// decodeInstanceAreas decodes an X-OP-Instance-Areas value.
func decodeInstanceAreas(t *testing.T, v string) []InstanceAreaDTO {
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

// Two users of a per_user container get two volume areas (owner
// <container id>/<user id>), each with its own rw secret; one user's
// instance keys share the user's area, each key its own lease holder
// <server>/<owner>/<key>, in the X-OP-Instance-Areas form the agent parses.
func TestPerUserInstancesGetOwnVolume(t *testing.T) {
	e, c := volumeEnv(t)
	ids := map[string]string{}
	for _, tc := range []struct{ user, key string }{{"usr_a", testVolumeKeyA}, {"usr_a", testVolumeKeyB}, {"usr_b", testVolumeKeyA}} {
		hdr, err := e.svc.WorkloadInstanceVolumes(e.ctx, c.ID, tc.user, tc.key)
		if err != nil || hdr == "" {
			t.Fatalf("%s/%s: %q, %v", tc.user, tc.key, hdr, err)
		}
		got := decodeInstanceAreas(t, hdr)
		owner := c.ID + "/" + tc.user
		area, err := e.areas.LiveFileAreaFor(e.ctx, AreaOwnerWorkload, owner, AreaScopeVolume, "data")
		if err != nil || area.Mode != AreaModeExclusive {
			t.Fatalf("area of %s: %+v, %v", owner, area, err)
		}
		if len(got) != 1 || got[0].Kind != AgentAreaKindVolume || got[0].AreaID != area.ID || got[0].VolumeName != "data" ||
			got[0].MountPath != "/var/lib/postgresql/data" || !got[0].Pause || len(got[0].PreSnapshot) != 3 ||
			got[0].Access != AreaAccessRW || got[0].Mode != routing.AgentSyncInterval || got[0].IntervalSeconds != 60 ||
			got[0].LeaseHolder != "srv_wl/"+owner+"/"+tc.key || got[0].Writer != "volume data" || got[0].Root != "" || got[0].Secret == "" {
			t.Fatalf("entries of %s/%s: %+v", tc.user, tc.key, got)
		}
		if s := e.workloadSecrets(owner); len(s) != 1 || !strings.HasPrefix(s[area.ID], AreaAccessRW+" ") {
			t.Fatalf("secrets of %s: %v", owner, s)
		}
		if prev, ok := ids[tc.user]; ok && prev != area.ID {
			t.Fatalf("%s: a new instance key gave a new volume", tc.user)
		}
		ids[tc.user] = area.ID
	}
	if ids["usr_a"] == ids["usr_b"] {
		t.Fatal("two users share a volume")
	}
	for name, tc := range map[string]struct{ user, key string }{
		"bad key": {"usr_a", "XYZ"}, "short key": {"usr_a", "0123"}, "no user": {"", testVolumeKeyA}, "user with a slash": {"usr_a/x", testVolumeKeyA},
	} {
		if hdr, err := e.svc.WorkloadInstanceVolumes(e.ctx, c.ID, tc.user, tc.key); err != nil || hdr != "" {
			t.Errorf("%s: %q, %v", name, hdr, err)
		}
	}
	if hdr, err := e.svc.WorkloadInstanceVolumes(e.ctx, "ctr_gone", "usr_a", testVolumeKeyA); err != nil || hdr != "" {
		t.Errorf("gone container: %q, %v", hdr, err)
	}
	e.svc.agentFeatures = fakeAgentFeatures{"srv_files": {AgentFeatureStorageRole, AgentFeatureAreaStore, AgentFeatureAreaExclusive}, "srv_wl": {AgentFeatureAreaSync}}
	if hdr, err := e.svc.WorkloadInstanceVolumes(e.ctx, c.ID, "usr_a", testVolumeKeyA); err != nil || hdr != "" {
		t.Errorf("an agent without workload_volumes: %q, %v", hdr, err)
	}
}

// perUserVolumeServer makes c the container of a per_user MCP server.
func perUserVolumeServer(t *testing.T, e *areaEnv, c *routing.WorkloadContainer) routing.McpServer {
	t.Helper()
	srv, err := e.routes.CreateMcpServer(e.ctx, routing.McpServer{
		ID: "mcp_1", Slug: "db", Name: "db", Kind: mcpconf.KindContainer, Enabled: true,
		Settings: json.RawMessage(`{"identity":"per_user"}`), ContainerID: c.ID, CreatedAt: e.now, UpdatedAt: e.now,
	})
	if err != nil {
		t.Fatal(err)
	}
	c.WorkloadType = routing.WorkloadTypeMcp
	if err := e.routes.UpdateWorkloadContainer(e.ctx, *c); err != nil {
		t.Fatal(err)
	}
	return srv
}

// A user's volume survives what gives the user a new instance key: a
// rotated credential (a new credential version) or a group change (a new
// identity hash) -- the instance under the new key gets the same area.
func TestUserVolumeKeptAcrossInstanceKeys(t *testing.T) {
	e, c := volumeEnv(t)
	perUserVolumeServer(t, e, &c)
	u, err := e.dir.UserByID(e.ctx, "usr_a")
	if err != nil {
		t.Fatal(err)
	}
	areaOf := func(version int, identityHash string) string {
		t.Helper()
		key := routing.McpInstanceKey(c.ID, u.ID, version, identityHash)
		hdr, err := e.svc.WorkloadInstanceVolumes(e.ctx, c.ID, u.ID, key)
		if err != nil || hdr == "" {
			t.Fatalf("key %s: %q, %v", key, hdr, err)
		}
		got := decodeInstanceAreas(t, hdr)
		if got[0].LeaseHolder != "srv_wl/"+c.ID+"/"+u.ID+"/"+key {
			t.Fatalf("lease holder %q", got[0].LeaseHolder)
		}
		return got[0].AreaID
	}
	before := areaOf(0, mcpIdentityHash(u, []string{"staff"}))
	if after := areaOf(1, mcpIdentityHash(u, []string{"staff"})); after != before {
		t.Fatalf("a rotated credential moved the volume: %s -> %s", before, after)
	}
	if after := areaOf(1, mcpIdentityHash(u, []string{"staff", "admins"})); after != before {
		t.Fatalf("a group change moved the volume: %s -> %s", before, after)
	}
	if err := e.svc.SweepFileAreas(e.ctx, e.now, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := e.areas.LiveFileAreaFor(e.ctx, AreaOwnerWorkload, c.ID+"/"+u.ID, AreaScopeVolume, "data"); err != nil {
		t.Fatalf("the sweep took the user's volume after a key change: %v", err)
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

// A storage agent that does not take exclusive areas (no area_exclusive,
// before 0.41.0) would not fence a second writer: volumes are refused at
// save and no volume area is placed on it.
func TestVolumesNeedAStorageAgentWithExclusiveAreas(t *testing.T) {
	e, c := volumeEnv(t)
	e.svc.agentFeatures = fakeAgentFeatures{
		"srv_files": {AgentFeatureStorageRole, AgentFeatureAreaStore},
		"srv_wl":    {AgentFeatureWorkloadDocker, AgentFeatureWorkloadMcp, AgentFeatureAreaSync, AgentFeatureWorkloadVolumes},
	}
	if err := e.svc.checkWorkloadVolumesAvailable(e.ctx, "srv_wl", c.Volumes); !errors.Is(err, ErrWorkloadVolumesUnavailable) {
		t.Fatalf("an old storage agent at save: %v", err)
	}
	if _, _, err := e.svc.ensureVolumeArea(e.ctx, c.ID, "data"); !errors.Is(err, ErrExclusiveAreasUnsupported) {
		t.Fatalf("a volume area on an old storage agent: %v", err)
	}
	if all, _ := e.areas.AllFileAreas(e.ctx); len(all) != 0 {
		t.Fatalf("areas were placed: %+v", all)
	}
}

// The sweep soft-deletes a volume area whose container is gone, and a
// per-user server's whose user is gone; the volumes of a live container and
// of a live user stay -- also when the container stops running a per_user
// server or is no MCP container any more (switching back finds them).
func TestSweepOrphansWorkloadVolumes(t *testing.T) {
	e, c := volumeEnv(t)
	srv := perUserVolumeServer(t, e, &c)
	for _, user := range []string{"usr_a", "usr_b"} {
		if _, err := e.svc.WorkloadInstanceVolumes(e.ctx, c.ID, user, testVolumeKeyA); err != nil {
			t.Fatal(err)
		}
	}
	// The container's single-instance volume (from before it ran a per_user
	// server) stays while the container lives.
	if _, _, err := e.svc.ensureVolumeArea(e.ctx, c.ID, "data"); err != nil {
		t.Fatal(err)
	}
	live := func(owner string) bool {
		_, err := e.areas.LiveFileAreaFor(e.ctx, AreaOwnerWorkload, owner, AreaScopeVolume, "data")
		return err == nil
	}
	sweep := func() {
		t.Helper()
		if err := e.svc.SweepFileAreas(e.ctx, e.now, nil); err != nil {
			t.Fatal(err)
		}
	}
	sweep()
	if !live(c.ID+"/usr_a") || !live(c.ID+"/usr_b") || !live(c.ID) {
		t.Fatal("a live user's volume was swept")
	}
	srv.Settings = json.RawMessage(`{"identity":"shared"}`)
	if _, err := e.routes.UpdateMcpServer(e.ctx, srv); err != nil {
		t.Fatal(err)
	}
	c.WorkloadType = routing.WorkloadTypeGeneric
	if err := e.routes.UpdateWorkloadContainer(e.ctx, c); err != nil {
		t.Fatal(err)
	}
	sweep()
	if !live(c.ID+"/usr_a") || !live(c.ID+"/usr_b") {
		t.Fatal("an identity or type switch orphaned the users' volumes")
	}
	e.dir.mu.Lock()
	delete(e.dir.users, "usr_b")
	e.dir.mu.Unlock()
	sweep()
	if live(c.ID+"/usr_b") || !live(c.ID+"/usr_a") {
		t.Fatal("the volume of a deleted user was kept, or another user's swept")
	}
	if err := e.routes.DeleteWorkloadContainer(e.ctx, c.ID); err != nil {
		t.Fatal(err)
	}
	sweep()
	if live(c.ID) || live(c.ID+"/usr_a") {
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

// lenOf is the length of an optional id list (-1 for none).
func lenOf(ids *[]string) int {
	if ids == nil {
		return -1
	}
	return len(*ids)
}

// The document budget counts a volume's area fields only where the entry
// carries them: a per_user server's definition holds the settings alone
// (its instances get their areas in X-OP-Instance-Areas).
func TestBudgetCountsPerUserVolumesAsSettings(t *testing.T) {
	e, c := volumeEnv(t)
	entry := func() AgentWorkloadContainerDTO {
		t.Helper()
		got, err := e.svc.budgetContainerEntry(e.ctx, c, nil, "", e.svc.readVolumeAreaIndex(e.ctx))
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	single := entry()
	if len(single.Volumes) != 1 || single.Volumes[0].AreaID == "" || single.Volumes[0].Secret == "" || single.Volumes[0].LeaseHolder == "" {
		t.Fatalf("a single-instance volume without its area at the budget: %+v", single.Volumes)
	}
	// A single instance has an area per volume, not the per_user maximum.
	if single.VolumeAreaIDs == nil || len(*single.VolumeAreaIDs) != len(c.Volumes) {
		t.Fatalf("single-instance VolumeAreaIDs at the budget: %d ids, want %d", lenOf(single.VolumeAreaIDs), len(c.Volumes))
	}
	perUserVolumeServer(t, e, &c)
	perUser := entry()
	if perUser.VolumeAreaIDs == nil || len(*perUser.VolumeAreaIDs) != maxDocumentVolumeAreaIDs {
		t.Fatalf("per_user VolumeAreaIDs at the budget: %d ids, want %d", lenOf(perUser.VolumeAreaIDs), maxDocumentVolumeAreaIDs)
	}
	want := []AgentWorkloadVolumeDTO{{Name: "data", MountPath: "/var/lib/postgresql/data", Pause: true, PreSnapshot: c.Volumes[0].PreSnapshot, SyncIntervalSeconds: 60}}
	if fmt.Sprint(perUser.Volumes) != fmt.Sprint(want) {
		t.Fatalf("per_user volumes at the budget: %+v, want the settings only", perUser.Volumes)
	}
}

// The document lists a volume container's live volume areas -- its own and
// its users', sorted, soft-deleted ones left out -- outside the spec hash;
// a user's new volume area and a swept one push the workload document; a
// container with more than maxDocumentVolumeAreaIDs areas is sent without
// the list.
func TestDocumentListsLiveVolumeAreas(t *testing.T) {
	e, c := volumeEnv(t)
	perUserVolumeServer(t, e, &c)
	var docPushes []string
	e.svc.SetWorkloadContainerDocumentChangedHook(func(id string) { docPushes = append(docPushes, id) })
	for _, user := range []string{"usr_a", "usr_b"} {
		if _, err := e.svc.WorkloadInstanceVolumes(e.ctx, c.ID, user, testVolumeKeyA); err != nil {
			t.Fatal(err)
		}
	}
	if len(docPushes) != 2 || docPushes[0] != "srv_wl" {
		t.Fatalf("workload document pushes for new volume areas: %v", docPushes)
	}
	if _, err := e.svc.WorkloadInstanceVolumes(e.ctx, c.ID, "usr_a", testVolumeKeyB); err != nil || len(docPushes) != 2 {
		t.Fatalf("an existing area pushed the document again: %v, %v", docPushes, err)
	}
	areaOf := func(owner string) string {
		t.Helper()
		a, err := e.areas.LiveFileAreaFor(e.ctx, AreaOwnerWorkload, owner, AreaScopeVolume, "data")
		if err != nil {
			t.Fatal(err)
		}
		return a.ID
	}
	entry := func() AgentWorkloadContainerDTO {
		t.Helper()
		got, err := e.svc.agentWorkloadContainer(e.ctx, c)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	got := entry()
	want := []string{areaOf(c.ID + "/usr_a"), areaOf(c.ID + "/usr_b")}
	slices.Sort(want)
	if got.VolumeAreaIDs == nil || !slices.Equal(*got.VolumeAreaIDs, want) {
		t.Fatalf("listed %v, want %v", got.VolumeAreaIDs, want)
	}
	hash := got.SpecHash
	if _, err := e.svc.WorkloadInstanceVolumes(e.ctx, c.ID, "usr_c", testVolumeKeyA); err != nil {
		t.Fatal(err)
	}
	if again := entry(); again.SpecHash != hash || len(*again.VolumeAreaIDs) != 3 {
		t.Fatalf("a new user's volume: hash moved %v, listed %v", again.SpecHash != hash, again.VolumeAreaIDs)
	}
	swept := areaOf(c.ID + "/usr_b")
	e.dir.mu.Lock()
	delete(e.dir.users, "usr_b")
	e.dir.mu.Unlock()
	docPushes = nil
	if err := e.svc.SweepFileAreas(e.ctx, e.now, nil); err != nil {
		t.Fatal(err)
	}
	if len(docPushes) != 1 || docPushes[0] != "srv_wl" {
		t.Fatalf("the swept area did not push the workload document: %v", docPushes)
	}
	if ids := *entry().VolumeAreaIDs; len(ids) != 2 || slices.Contains(ids, swept) {
		t.Fatalf("a swept area is still listed: %v", ids)
	}
	raw, err := json.Marshal(workloadContainerEntry(c, map[string]string{}, "", routing.WorkloadIsolationContainer))
	if err != nil || bytes.Contains(raw, []byte("volume_area_ids")) {
		t.Fatalf("an entry without a list carries the field: %s", raw)
	}
	for i := range maxDocumentVolumeAreaIDs {
		if _, _, err := e.svc.ensureVolumeArea(e.ctx, fmt.Sprintf("%s/usr_x%d", c.ID, i), "data"); err != nil {
			t.Fatal(err)
		}
	}
	if got := entry(); got.VolumeAreaIDs != nil {
		t.Fatalf("over the bound: listed %d ids", len(*got.VolumeAreaIDs))
	}
}

var volumeAdmin = auth.Token{ID: "tok_admin", UserID: "usr_admin", Active: true, Scopes: []string{"admin"}}

func TestAdminWorkloadVolumeAreaOnlyServesVolumes(t *testing.T) {
	e, c := volumeEnv(t)
	vol, _, err := e.svc.ensureVolumeArea(e.ctx, c.ID, "data")
	if err != nil {
		t.Fatal(err)
	}
	got, err := e.svc.AdminWorkloadVolumeArea(e.ctx, volumeAdmin, vol.area.ID)
	if err != nil || got.ContainerID != c.ID || got.Running {
		t.Fatalf("volume area %+v, %v", got, err)
	}
	if _, err := e.svc.AdminWorkloadVolumeArea(e.ctx, auth.Token{Scopes: []string{"gateway:use"}}, vol.area.ID); !errors.Is(err, ErrPrincipalForbidden) {
		t.Fatalf("a plain user: %v", err)
	}
	user, err := e.svc.EnsureUserArea(e.ctx, "usr_a", AreaScopeAll, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{user.ID, "far_unknown"} {
		if _, err := e.svc.AdminWorkloadVolumeArea(e.ctx, volumeAdmin, id); !errors.Is(err, ErrFilesNotFound) {
			t.Fatalf("area %s: %v, want ErrFilesNotFound", id, err)
		}
	}
	// Running comes from any server's report, the container's own or an old one.
	e.svc.NoteWorkloadCaps("srv_old", &WorkloadCaps{Containers: []WorkloadContainerStatus{{ID: c.ID, State: "stopping"}}})
	if got, _ := e.svc.AdminWorkloadVolumeArea(e.ctx, volumeAdmin, vol.area.ID); !got.Running {
		t.Fatal("a stopping container on another server is not running")
	}
	e.svc.NoteWorkloadCaps("srv_old", &WorkloadCaps{Containers: []WorkloadContainerStatus{{ID: c.ID, State: "crashed"}}})
	if got, _ := e.svc.AdminWorkloadVolumeArea(e.ctx, volumeAdmin, vol.area.ID); got.Running {
		t.Fatal("a crashed container counts as running")
	}
	e.svc.NoteWorkloadCaps("srv_wl", &WorkloadCaps{Containers: []WorkloadContainerStatus{{ID: c.ID, State: "stopped", Instances: []WorkloadInstanceStatus{{Key: testVolumeKeyA, State: "running"}}}}})
	if got, _ := e.svc.AdminWorkloadVolumeArea(e.ctx, volumeAdmin, vol.area.ID); !got.Running {
		t.Fatal("a running per-user instance does not count")
	}
	if err := e.svc.SweepFileAreas(e.ctx, e.now, nil); err != nil {
		t.Fatal(err)
	}
	if err := e.routes.DeleteWorkloadContainer(e.ctx, c.ID); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.SweepFileAreas(e.ctx, e.now, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.AdminWorkloadVolumeArea(e.ctx, volumeAdmin, vol.area.ID); !errors.Is(err, ErrFilesNotFound) {
		t.Fatalf("the area of a deleted container: %v", err)
	}
}

func TestAdminNewVolumeAreaSharesTheOwner(t *testing.T) {
	e, c := volumeEnv(t)
	perUser := c.ID + "/usr_a"
	src, _, err := e.svc.ensureVolumeArea(e.ctx, perUser, "data")
	if err != nil {
		t.Fatal(err)
	}
	var pushed []string
	e.svc.SetWorkloadContainerDocumentChangedHook(func(id string) { pushed = append(pushed, id) })
	changed := len(e.changed)
	area, err := e.svc.AdminNewVolumeArea(e.ctx, volumeAdmin, src.area.ID, "data-restored")
	if err != nil {
		t.Fatal(err)
	}
	if area.OwnerKind != AreaOwnerWorkload || area.OwnerID != perUser || area.Scope != AreaScopeVolume || area.ScopeRef != "data-restored" ||
		area.Mode != AreaModeExclusive || area.ID == src.area.ID || area.DeletedAt != nil {
		t.Fatalf("new area %+v", area)
	}
	if len(e.changed) != changed+1 || e.changed[len(e.changed)-1] != area.StorageServerID || !slices.Equal(pushed, []string{"srv_wl"}) {
		t.Fatalf("pushes: storage %v workload %v", e.changed[changed:], pushed)
	}
	// The name is the volume name rule's, and a live one is a conflict.
	for _, bad := range []string{"", "Data", "a b", "-x", strings.Repeat("a", 64)} {
		if _, err := e.svc.AdminNewVolumeArea(e.ctx, volumeAdmin, src.area.ID, bad); !errors.Is(err, ErrWorkloadVolumeInvalid) {
			t.Errorf("name %q: %v, want ErrWorkloadVolumeInvalid", bad, err)
		}
	}
	for _, taken := range []string{"data", "data-restored"} {
		if _, err := e.svc.AdminNewVolumeArea(e.ctx, volumeAdmin, src.area.ID, taken); !errors.Is(err, ErrFilesConflict) {
			t.Errorf("name %q: %v, want ErrFilesConflict", taken, err)
		}
	}
	// The area is listed for the container, and discarding it takes it away.
	refs, err := e.svc.WorkloadVolumeAreas(e.ctx, c.ID)
	if err != nil || len(refs) != 2 {
		t.Fatalf("volume areas %+v, %v", refs, err)
	}
	if err := e.svc.AdminDiscardVolumeArea(e.ctx, volumeAdmin, area.ID); err != nil {
		t.Fatal(err)
	}
	if refs, _ := e.svc.WorkloadVolumeAreas(e.ctx, c.ID); len(refs) != 1 || refs[0].AreaID != src.area.ID {
		t.Fatalf("after a discard %+v", refs)
	}
	if _, err := e.svc.AdminNewVolumeArea(e.ctx, volumeAdmin, area.ID, "again"); !errors.Is(err, ErrFilesNotFound) {
		t.Fatalf("a discarded area as the source: %v", err)
	}
}

func TestWorkloadVolumeHolder(t *testing.T) {
	for _, c := range []struct {
		holder string
		want   bool
	}{
		{"srv_a/ctr_1", true},
		{"srv_a/ctr_1/usr_1/0123456789abcdef01234567", false}, // another owner's
		{"srv_b/ctr_1", false},
		{"srv_a/ctr_10", false},
		{"", false},
	} {
		if got := WorkloadVolumeHolder("srv_a", "ctr_1", c.holder); got != c.want {
			t.Errorf("holder %q = %v, want %v", c.holder, got, c.want)
		}
	}
	if !WorkloadVolumeHolder("srv_a", "ctr_1/usr_1", "srv_a/ctr_1/usr_1/0123456789abcdef01234567") || WorkloadVolumeHolder("srv_a", "ctr_1/usr_1", "srv_a/ctr_1") {
		t.Fatal("a per_user owner's holder is server/container/user/key")
	}
}

// The hook fires for a container that ran and was lost: it crashed, failed to
// start, was refused, or vanished from a complete report. A clean stop does not
// fire it (the run released its volumes itself, and a restart may already hold
// them again), and neither does an entry missing from a report that dropped
// entries.
func TestInstanceGoneHookFiresOnTheTransition(t *testing.T) {
	e := newAreaEnv(t)
	var mu sync.Mutex
	var got []string
	fired := make(chan struct{}, 8)
	e.svc.SetWorkloadInstanceGoneHook(func(server, container string) {
		mu.Lock()
		got = append(got, server+"/"+container)
		mu.Unlock()
		fired <- struct{}{}
	})
	report := func(dropped int, states ...string) *WorkloadCaps {
		caps := &WorkloadCaps{DroppedContainers: dropped}
		for i, st := range states {
			if st != "" {
				caps.Containers = append(caps.Containers, WorkloadContainerStatus{ID: fmt.Sprintf("ctr_%d", i), State: st})
			}
		}
		return caps
	}
	e.svc.NoteWorkloadCaps("srv_1", report(0, "running", "running", "running", "starting", "running"))
	// ctr_1 stopped cleanly: no loss. ctr_2 crashed: a loss.
	e.svc.NoteWorkloadCaps("srv_1", report(0, "running", "stopped", "crashed", "running", "running"))
	// ctr_3 is not reported any more by a complete report: a loss.
	e.svc.NoteWorkloadCaps("srv_1", report(0, "running", "stopped", "crashed", "", "running"))
	for range 2 {
		select {
		case <-fired:
		case <-time.After(5 * time.Second):
			t.Fatal("the hook did not run")
		}
	}
	// ctr_4 is missing from a report that dropped entries: it may be one of
	// them, so it is no loss.
	e.svc.NoteWorkloadCaps("srv_1", report(3, "running", "stopped", "crashed", "", ""))
	e.svc.NoteWorkloadCaps("srv_1", nil) // an agent that went offline reports nothing: not a loss
	select {
	case <-fired:
		t.Fatal("the hook ran without a loss")
	case <-time.After(100 * time.Millisecond):
	}
	mu.Lock()
	defer mu.Unlock()
	slices.Sort(got)
	if !slices.Equal(got, []string{"srv_1/ctr_2", "srv_1/ctr_3"}) {
		t.Fatalf("hook calls %v", got)
	}
}

// WorkloadInstanceLost re-reads the server's current report: a container that
// already runs again there is not lost. A container whose definition left the
// server (moved or deleted) is never lost there, however the report reads: it
// left the server's workload document on purpose, and its old run still makes
// its final push under its lease.
func TestWorkloadInstanceLostRechecksTheReport(t *testing.T) {
	e, c := volumeEnv(t) // the definition sits on srv_wl
	status := func(dropped int, st ...WorkloadContainerStatus) *WorkloadCaps {
		return &WorkloadCaps{Containers: st, DroppedContainers: dropped}
	}
	lost := func(server, id string) bool { return e.svc.WorkloadInstanceLost(e.ctx, server, id) }
	e.svc.NoteWorkloadCaps("srv_wl", status(0,
		WorkloadContainerStatus{ID: c.ID, State: "crashed"},
		WorkloadContainerStatus{ID: "ctr_b", State: "running"},
		WorkloadContainerStatus{ID: "ctr_c", State: "stopped"}))
	if !lost("srv_wl", c.ID) {
		t.Error("a crash on the server that lists the container is a loss")
	}
	for _, id := range []string{"ctr_b", "ctr_c"} { // not defined here at all
		if lost("srv_wl", id) {
			t.Errorf("an unknown container %s is never lost", id)
		}
	}
	if lost("srv_other", c.ID) {
		t.Error("a server without a report cannot say a container is lost")
	}
	// Vanished from a complete report while still listed: lost.
	e.svc.NoteWorkloadCaps("srv_wl", status(0))
	if !lost("srv_wl", c.ID) {
		t.Error("an entry missing from a complete report is a loss")
	}
	// The same absence after the definition moved to another server, or was
	// deleted: the old run's final push is under way.
	moved := c
	mustCreateAIServer(t, e.groupTestEnv, routing.AIServer{ID: "srv_new", Name: "new", Domain: "new.example.test", Roles: []string{routing.ServerRoleAI}})
	moved.ServerID = "srv_new"
	if err := e.routes.UpdateWorkloadContainer(e.ctx, moved); err != nil {
		t.Fatal(err)
	}
	if lost("srv_wl", c.ID) {
		t.Error("a container moved to another server is not lost on the old one")
	}
	if err := e.routes.DeleteWorkloadContainer(e.ctx, c.ID); err != nil {
		t.Fatal(err)
	}
	if lost("srv_new", c.ID) {
		t.Error("a deleted container is not lost")
	}
}

// An entry missing from a report that dropped entries is not lost.
func TestWorkloadInstanceLostIgnoresDroppedReports(t *testing.T) {
	e, c := volumeEnv(t)
	e.svc.NoteWorkloadCaps("srv_wl", &WorkloadCaps{DroppedContainers: 2})
	if e.svc.WorkloadInstanceLost(e.ctx, "srv_wl", c.ID) {
		t.Error("an entry missing from a report that dropped entries is not lost")
	}
}

// The admin list names a volume area by its container and volume, never a
// user's or chat's ref.
func TestAdminAreaListNamesVolumeAreas(t *testing.T) {
	e, c := volumeEnv(t)
	if _, _, err := e.svc.ensureVolumeArea(e.ctx, c.ID+"/usr_a", "data"); err != nil {
		t.Fatal(err)
	}
	user, err := e.svc.EnsureUserArea(e.ctx, "usr_a", AreaScopeAll, "")
	if err != nil {
		t.Fatal(err)
	}
	list, err := e.svc.ListFileAreasAdmin(e.ctx, volumeAdmin)
	if err != nil || len(list) != 2 {
		t.Fatalf("list %+v, %v", list, err)
	}
	for _, a := range list {
		switch a.OwnerKind {
		case AreaOwnerWorkload:
			if a.ScopeRef != "data" || a.OwnerName != "db/usr_a" || a.Scope != AreaScopeVolume {
				t.Fatalf("volume area %+v", a)
			}
		case AreaOwnerUser:
			if a.ID != user.ID || a.ScopeRef != "" {
				t.Fatalf("user area %+v", a)
			}
		}
	}
}

// Saving an existing definition whose volumes are unchanged is not refused
// when the storage agent lacks area_exclusive (only a changed volume set or
// a move is checked, as the volumes would be placed on a store that cannot
// fence them); changing the volume set still is.
func TestUpdateKeepsVolumesOnOldStorageAgent(t *testing.T) {
	e, c := volumeEnv(t)
	setWorkloadModule(t, e.svc, true)
	e.createUser("usr_s", "system_admin")
	sys := token("usr_s", "system", "admin")
	e.svc.agentFeatures = fakeAgentFeatures{
		"srv_files": {AgentFeatureStorageRole, AgentFeatureAreaStore},
		"srv_wl":    {AgentFeatureWorkloadDocker, AgentFeatureWorkloadMcp, AgentFeatureAreaSync, AgentFeatureWorkloadVolumes},
	}
	if err := e.svc.checkWorkloadVolumesAvailable(e.ctx, "srv_wl", c.Volumes); !errors.Is(err, ErrWorkloadVolumesUnavailable) {
		t.Fatalf("precondition, the old storage agent refuses volumes: %v", err)
	}
	port := 8080
	req := WorkloadContainerRequest{Name: "renamed", ServerID: "srv_wl", Image: testContainerImage, Port: &port, MemoryMB: 256, Mode: routing.WorkloadModePinned}
	got, err := e.svc.UpdateWorkloadContainer(e.ctx, sys, c.ID, req)
	if err != nil || got.Name != "renamed" || len(got.Volumes) != 1 {
		t.Fatalf("an edit that keeps the volumes: %+v, %v", got.Volumes, err)
	}
	req.Volumes = []WorkloadVolumeRequest{{Name: "data", MountPath: "/var/lib/postgresql/data", SyncIntervalSeconds: 30}}
	if _, err := e.svc.UpdateWorkloadContainer(e.ctx, sys, c.ID, req); !errors.Is(err, ErrWorkloadVolumesUnavailable) {
		t.Fatalf("a changed volume set: %v", err)
	}
}
