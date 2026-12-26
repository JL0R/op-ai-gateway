// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"op-ai-gateway/internal/storeerr"
	"path"
	"regexp"
	"slices"
	"strings"
)

// The persistent volumes of workload containers (spec §6.6): each volume is
// an exclusive file area owned by the instance it belongs to -- owner_kind
// workload, owner_id the container id (a single-instance definition) or
// "<container id>/<instance key>" (one instance of a per_user MCP server),
// scope volume, scope_ref the volume name. The ServerAgent takes the area's
// lease (holder "<workload server id>/<owner id>", the same across an agent
// restart), restores it into a working copy, mounts it at the volume's
// mount_path and snapshots it every sync_interval_seconds. The areas outlive
// restarts and spec changes (a volume removed from the definition and added
// back finds its data again); the sweep soft-deletes one whose container is
// gone or whose per-user instance key no user has any more.
const (
	AreaOwnerWorkload = "workload"
	AreaScopeVolume   = "volume"
	// AgentAreaKindVolume is the kind of a volume entry in
	// X-OP-Instance-Areas (server-agent wlrt.AreaKindVolume).
	AgentAreaKindVolume = "volume"
	// AgentFeatureWorkloadVolumes is the feature a workload ServerAgent
	// declares when it runs volumes (declared exactly with area_sync).
	AgentFeatureWorkloadVolumes = "workload_volumes"

	maxWorkloadVolumes        = 16
	maxVolumePreSnapshotArgs  = 64
	maxVolumePreSnapshotBytes = 16 << 10
	minVolumeIntervalSeconds  = 10
	maxVolumeIntervalSeconds  = 86400
	maxVolumeMountPathBytes   = 1024
	volumeWriterPrefix        = "volume "
)

var volumeNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)

// WorkloadVolumeRequest is one volume of a container request. Pause is nil
// for the default (true); SyncIntervalSeconds 0 for the default (60).
type WorkloadVolumeRequest struct {
	Name                string   `json:"name"`
	MountPath           string   `json:"mount_path"`
	Pause               *bool    `json:"pause"`
	PreSnapshot         []string `json:"pre_snapshot"`
	SyncIntervalSeconds int      `json:"sync_interval_seconds"`
}

// WorkloadVolumeDTO is one volume of a container definition as the portal
// shows it (PreSnapshot never null).
type WorkloadVolumeDTO struct {
	Name                string   `json:"name"`
	MountPath           string   `json:"mount_path"`
	Pause               bool     `json:"pause"`
	PreSnapshot         []string `json:"pre_snapshot"`
	SyncIntervalSeconds int      `json:"sync_interval_seconds"`
}

func workloadVolumeDTOs(vs []routing.WorkloadVolume) []WorkloadVolumeDTO {
	out := make([]WorkloadVolumeDTO, 0, len(vs))
	for _, v := range vs {
		out = append(out, WorkloadVolumeDTO{
			Name: v.Name, MountPath: v.MountPath, Pause: v.Pause,
			PreSnapshot: append([]string{}, v.PreSnapshot...), SyncIntervalSeconds: v.SyncIntervalSeconds,
		})
	}
	return out
}

// AgentWorkloadVolumeDTO is one volume of a document container (server-agent
// wlrt.VolumeSpec, same JSON names). The area fields are set only for a
// single-instance container whose volume can run (files on, the agent
// declares workload_volumes): the agent refuses to start a container with a
// volume that lacks them (volume_unavailable). A per_user container's
// entries never carry them; each instance gets its own in
// X-OP-Instance-Areas. DEK and Secret are plaintext; the String, GoString
// and LogValue forms redact them.
type AgentWorkloadVolumeDTO struct {
	Name                string          `json:"name"`
	MountPath           string          `json:"mount_path"`
	Pause               bool            `json:"pause"`
	PreSnapshot         []string        `json:"pre_snapshot,omitempty"`
	SyncIntervalSeconds int             `json:"sync_interval_seconds"`
	AreaID              string          `json:"area_id,omitempty"`
	DEK                 string          `json:"dek,omitempty"`
	Secret              string          `json:"secret,omitempty"`
	Targets             []AreaTargetDTO `json:"targets,omitempty"`
	RelayURL            string          `json:"relay_url,omitempty"`
	LeaseHolder         string          `json:"lease_holder,omitempty"`
}

type plainWorkloadVolume AgentWorkloadVolumeDTO // no methods: avoids recursion in String

func (v AgentWorkloadVolumeDTO) redacted() plainWorkloadVolume {
	p := plainWorkloadVolume(v)
	if p.DEK != "" {
		p.DEK = "[redacted]"
	}
	if p.Secret != "" {
		p.Secret = "[redacted]"
	}
	return p
}

// String redacts DEK and Secret for %v, %+v and %s.
func (v AgentWorkloadVolumeDTO) String() string { return fmt.Sprintf("%+v", v.redacted()) }

// GoString redacts DEK and Secret for %#v.
func (v AgentWorkloadVolumeDTO) GoString() string { return fmt.Sprintf("%#v", v.redacted()) }

// LogValue redacts DEK and Secret for slog.
func (v AgentWorkloadVolumeDTO) LogValue() slog.Value { return slog.StringValue(v.String()) }

// normalizeWorkloadVolumes checks a request's volumes and returns them as
// stored, defaults applied. Every refusal is ErrWorkloadVolumeInvalid.
func normalizeWorkloadVolumes(reqs []WorkloadVolumeRequest, workloadType string) ([]routing.WorkloadVolume, error) {
	if len(reqs) == 0 {
		return []routing.WorkloadVolume{}, nil
	}
	if workloadType == routing.WorkloadTypeAgent || len(reqs) > maxWorkloadVolumes {
		return nil, ErrWorkloadVolumeInvalid
	}
	out := make([]routing.WorkloadVolume, 0, len(reqs))
	for _, r := range reqs {
		v := normalizeWorkloadVolume(r)
		if !validWorkloadVolume(v) {
			return nil, ErrWorkloadVolumeInvalid
		}
		for _, o := range out {
			if o.Name == v.Name || pathsNest(o.MountPath, v.MountPath) {
				return nil, ErrWorkloadVolumeInvalid
			}
		}
		out = append(out, v)
	}
	return out, nil
}

// normalizeWorkloadVolume is the requested volume r as stored, defaults
// applied.
func normalizeWorkloadVolume(r WorkloadVolumeRequest) routing.WorkloadVolume {
	v := routing.WorkloadVolume{
		Name: r.Name, MountPath: r.MountPath, Pause: r.Pause == nil || *r.Pause,
		SyncIntervalSeconds: r.SyncIntervalSeconds,
	}
	if len(r.PreSnapshot) > 0 {
		v.PreSnapshot = append([]string(nil), r.PreSnapshot...)
	}
	if v.SyncIntervalSeconds == 0 {
		v.SyncIntervalSeconds = routing.DefaultWorkloadVolumeIntervalSeconds
	}
	return v
}

// validWorkloadVolume checks one normalized volume on its own: its name,
// mount path, pre-snapshot command and sync interval.
func validWorkloadVolume(v routing.WorkloadVolume) bool {
	return volumeNamePattern.MatchString(v.Name) && validVolumeMountPath(v.MountPath) && validVolumePreSnapshot(v.PreSnapshot) &&
		v.SyncIntervalSeconds >= minVolumeIntervalSeconds && v.SyncIntervalSeconds <= maxVolumeIntervalSeconds
}

// validVolumeMountPath mirrors the agent (wlrt.validVolumeMount): absolute,
// clean, not /, no control character or backslash, not in /proc, /sys or
// /dev.
func validVolumeMountPath(p string) bool {
	if len(p) < 2 || len(p) > maxVolumeMountPathBytes || p[0] != '/' || path.Clean(p) != p {
		return false
	}
	for _, c := range p {
		if c < 0x20 || c == 0x7f || c == '\\' {
			return false
		}
	}
	for _, reserved := range []string{"/proc", "/sys", "/dev"} {
		if p == reserved || strings.HasPrefix(p, reserved+"/") {
			return false
		}
	}
	return true
}

// validVolumePreSnapshot mirrors the agent (wlrt.validPreSnapshot): at most
// maxVolumePreSnapshotArgs arguments of maxVolumePreSnapshotBytes together,
// a non-empty program, no control character but tab and newline.
func validVolumePreSnapshot(cmd []string) bool {
	if len(cmd) > maxVolumePreSnapshotArgs || len(cmd) > 0 && cmd[0] == "" {
		return false
	}
	total := 0
	for _, a := range cmd {
		total += len(a)
		for _, c := range a {
			if c < 0x20 && c != '\t' && c != '\n' || c == 0x7f {
				return false
			}
		}
	}
	return total <= maxVolumePreSnapshotBytes
}

// pathsNest reports whether a and b are the same path or one lies below the
// other.
func pathsNest(a, b string) bool {
	return a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

// checkWorkloadVolumesAvailable refuses volumes that could not run on
// serverID (ErrWorkloadVolumesUnavailable): the files or storage module is
// off, the area key is not usable, the server's agent does not declare
// workload_volumes, or the default storage server's agent does not declare
// area_exclusive. No volumes are always fine.
func (s *Service) checkWorkloadVolumesAvailable(ctx context.Context, serverID string, vs []routing.WorkloadVolume) error {
	if len(vs) == 0 {
		return nil
	}
	if s.areasReady(ctx) != nil || !s.agentHas(serverID, AgentFeatureWorkloadVolumes) {
		return ErrWorkloadVolumesUnavailable
	}
	// The default storage server places the volume areas: its agent must
	// take exclusive areas (area_exclusive), or no lease would fence a
	// second writer. A missing default is left to the placement, which
	// reports it per volume.
	settings, err := s.FilesSettings(ctx)
	if err != nil {
		return err
	}
	if srv, err := s.placementServer(ctx, settings); err == nil && !s.agentHas(srv.ID, AgentFeatureAreaExclusive) {
		return ErrWorkloadVolumesUnavailable
	}
	return nil
}

// workloadVolumeOwner is the owner id of a container's volumes: the
// container id, plus "/<user id>" for a per-user server's. A user keeps
// the same volumes across instance keys (a rotated credential, a group or
// identity change gives the user a new instance, never new volumes).
func workloadVolumeOwner(containerID, userID string) string {
	if userID == "" {
		return containerID
	}
	return containerID + "/" + userID
}

// workloadAreaPrincipal is the principal of a volume owner's area secrets.
func workloadAreaPrincipal(ownerID string) string { return AreaPrincipalWorkloadPrefix + ownerID }

// volumesRunnable reports whether the volumes of a container on serverID can
// get their areas: files usable and the agent declares workload_volumes.
func (s *Service) volumesRunnable(ctx context.Context, serverID string) bool {
	return s.fileAreas != nil && s.routes != nil && s.areasReady(ctx) == nil && s.agentHas(serverID, AgentFeatureWorkloadVolumes)
}

// volumeArea is one ensured volume area with the owner's secret of it.
type volumeArea struct {
	area   store.FileArea
	dek    string // base64
	secret string
}

// ensureVolumeArea returns the live area of ownerID's volume name, creating
// it (exclusive, on the default storage server, with the user quota) when
// there is none, and ownerID's rw secret of it. changed reports a written
// row (the storage server's document must follow). It runs as the system:
// the area belongs to the workload instance, never to a caller.
func (s *Service) ensureVolumeArea(ctx context.Context, ownerID, name string) (volumeArea, bool, error) {
	area, created, err := s.ensureExclusiveArea(ctx, AreaOwnerWorkload, ownerID, AreaScopeVolume, name)
	if err != nil {
		return volumeArea{}, false, err
	}
	dek, err := s.areaDEK(area.DEKSealed)
	if err != nil {
		return volumeArea{}, false, err
	}
	secret, changed, err := s.agentSessionSecret(ctx, area.ID, workloadAreaPrincipal(ownerID), AreaAccessRW)
	if err != nil {
		return volumeArea{}, false, err
	}
	return volumeArea{area: area, dek: base64.StdEncoding.EncodeToString(dek), secret: secret}, created || changed, nil
}

// ensureExclusiveArea returns the live exclusive area of
// ownerKind/ownerID/scope/scopeRef, creating it on the default storage
// server with the user quota when there is none (a concurrent creation is
// read back).
func (s *Service) ensureExclusiveArea(ctx context.Context, ownerKind, ownerID, scope, scopeRef string) (store.FileArea, bool, error) {
	live, err := s.fileAreas.LiveFileAreaFor(ctx, ownerKind, ownerID, scope, scopeRef)
	if err == nil {
		return live, false, nil
	}
	if !errors.Is(err, storeerr.ErrNotFound) {
		return store.FileArea{}, false, err
	}
	settings, err := s.FilesSettings(ctx)
	if err != nil {
		return store.FileArea{}, false, err
	}
	srv, err := s.placementServer(ctx, settings)
	if err != nil {
		return store.FileArea{}, false, err
	}
	if !s.agentHas(srv.ID, AgentFeatureAreaExclusive) {
		return store.FileArea{}, false, ErrExclusiveAreasUnsupported
	}
	area, secret, err := s.newAreaRows(ownerKind, ownerID, scope, scopeRef, srv.ID, settings.UserAreaQuotaBytes)
	if err != nil {
		return store.FileArea{}, false, err
	}
	area.Mode = AreaModeExclusive
	if err := s.fileAreas.CreateFileArea(ctx, area, secret); err != nil {
		if errors.Is(err, store.ErrConflict) {
			live, err := s.fileAreas.LiveFileAreaFor(ctx, ownerKind, ownerID, scope, scopeRef)
			return live, false, err
		}
		return store.FileArea{}, false, err
	}
	return area, true, nil
}

// volumeAreaUnavailable reports an error that means the volume cannot get
// an area now (no storage server for areas, the module or the key off) as
// opposed to a failed read.
func volumeAreaUnavailable(err error) bool {
	return errors.Is(err, ErrFilesNoStorageServer) || errors.Is(err, ErrExclusiveAreasUnsupported) || errors.Is(err, ErrFilesModuleDisabled) ||
		errors.Is(err, ErrStorageModuleDisabled) || errors.Is(err, ErrFilesKeyRequired)
}

// adminStopped reports whether c cannot start without a gateway round trip:
// force_stopped by an administrator, or mode manual without force_running
// (the agent's block() reasons force_stopped and manual). An always, pinned
// or on_demand container that is merely down restarts on its own and needs
// its keys.
func adminStopped(c routing.WorkloadContainer) bool {
	if c.AdminState == routing.WorkloadAdminForceStopped {
		return true
	}
	return c.Mode == routing.WorkloadModeManual && c.AdminState != routing.WorkloadAdminForceRunning
}

// documentVolumes is the document entries of c's volumes. A single-instance
// container whose volumes can run gets each volume's area, secret, targets
// and lease holder (an admin-stopped one only the area id: the agent
// refuses a start without keys, volume_unavailable, and a running set keeps
// the keys it opened with); a per_user one (each instance gets its own volumes) and
// one whose volumes cannot run get the settings only, which the agent
// refuses to start with (volume_unavailable). A volume area that cannot be
// placed (no storage server for areas) is left out like that and logged; a
// failed read fails the document.
func (s *Service) documentVolumes(ctx context.Context, c routing.WorkloadContainer, perUser bool) ([]AgentWorkloadVolumeDTO, error) {
	if len(c.Volumes) == 0 {
		return nil, nil
	}
	out := make([]AgentWorkloadVolumeDTO, 0, len(c.Volumes))
	for _, v := range c.Volumes {
		out = append(out, AgentWorkloadVolumeDTO{
			Name: v.Name, MountPath: v.MountPath, Pause: v.Pause,
			PreSnapshot: append([]string(nil), v.PreSnapshot...), SyncIntervalSeconds: v.SyncIntervalSeconds,
		})
	}
	if perUser || !s.volumesRunnable(ctx, c.ServerID) {
		return out, nil
	}
	workload, err := s.routes.AIServerByID(ctx, c.ServerID)
	if err != nil {
		return nil, err
	}
	tc := newAreaTargetCache(s, workload)
	defer tc.pushChanged()
	owner := workloadVolumeOwner(c.ID, "")
	keyless := adminStopped(c)
	for i := range out {
		va, didChange, err := s.ensureVolumeArea(ctx, owner, out[i].Name)
		if volumeAreaUnavailable(err) {
			slog.Warn("workload volume: no area can be placed; the container does not start", "container_id", c.ID, "volume", out[i].Name, "error", err)
			return stripVolumeAreas(out), nil
		}
		if err != nil {
			return nil, err
		}
		if keyless {
			// The area id stays (it is in the spec hash, and the agent
			// keeps its working copy by it); the keys come back with the
			// admin start, which pushes a new document anyway.
			out[i].AreaID = va.area.ID
			tc.noteChange(va.area.StorageServerID, didChange)
			continue
		}
		targets, err := tc.targetsOf(ctx, va.area.StorageServerID, didChange)
		if err != nil {
			return nil, err
		}
		out[i].AreaID, out[i].DEK, out[i].Secret = va.area.ID, va.dek, va.secret
		out[i].Targets, out[i].RelayURL = targets, AgentAreaRelayPath
		out[i].LeaseHolder = c.ServerID + "/" + owner
	}
	return out, nil
}

// stripVolumeAreas drops the area fields of every entry (all or none of a
// container's volumes carry them).
func stripVolumeAreas(vs []AgentWorkloadVolumeDTO) []AgentWorkloadVolumeDTO {
	for i := range vs {
		vs[i].AreaID, vs[i].DEK, vs[i].Secret, vs[i].Targets, vs[i].RelayURL, vs[i].LeaseHolder = "", "", "", nil, "", ""
	}
	return vs
}

// budgetVolumes is c's volume entries for the document budget: the settings
// with every area field at its longest likely size, so a volume getting its
// area later never pushes the document over -- for a per-user server's
// definition the settings only, which is all its entry ever carries (its
// instances get their areas in X-OP-Instance-Areas).
func budgetVolumes(c routing.WorkloadContainer, perUser bool) []AgentWorkloadVolumeDTO {
	if len(c.Volumes) == 0 {
		return nil
	}
	if perUser {
		out := make([]AgentWorkloadVolumeDTO, 0, len(c.Volumes))
		for _, v := range c.Volumes {
			out = append(out, AgentWorkloadVolumeDTO{
				Name: v.Name, MountPath: v.MountPath, Pause: v.Pause, PreSnapshot: v.PreSnapshot, SyncIntervalSeconds: v.SyncIntervalSeconds,
			})
		}
		return out
	}
	out := make([]AgentWorkloadVolumeDTO, 0, len(c.Volumes))
	target := AreaTargetDTO{BaseURL: "https://" + strings.Repeat("h", 253) + ":65535", ServerName: strings.Repeat("h", 253), TLS: true}
	for _, v := range c.Volumes {
		out = append(out, AgentWorkloadVolumeDTO{
			Name: v.Name, MountPath: v.MountPath, Pause: v.Pause, PreSnapshot: v.PreSnapshot, SyncIntervalSeconds: v.SyncIntervalSeconds,
			AreaID: "far_" + strings.Repeat("0", 32), DEK: strings.Repeat("A", 44), Secret: strings.Repeat("0", 64),
			Targets: []AreaTargetDTO{target, target}, RelayURL: AgentAreaRelayPath, LeaseHolder: strings.Repeat("s", 128),
		})
	}
	return out
}

// volumeAreaIndex is the live volume areas of every workload container,
// read once per document build: container id -> area ids.
type volumeAreaIndex map[string][]string

// readVolumeAreaIndex reads the volume areas of all workload owners (a
// container's own and its users': owner "<container id>[/<user id>]"). It
// returns nil when the areas are not usable (no file areas, the module or
// the key off) or cannot be read: the document then lists no areas and the
// agent keeps retained copies by age only. A read error is logged and does
// not fail the document, so a server whose containers have no volume areas
// never depends on the file-area store.
//
// Scale: this reads every workload volume area gateway-wide, for every
// server's document build and for the document budget check, including
// servers without volume containers. That is fine at today's numbers; if
// per-user servers grow to many users, filter the read by the server's
// container ids instead.
func (s *Service) readVolumeAreaIndex(ctx context.Context) volumeAreaIndex {
	if s.fileAreas == nil || s.areasReady(ctx) != nil {
		return nil
	}
	areas, err := s.fileAreas.FileAreasByOwnerKind(ctx, AreaOwnerWorkload)
	if err != nil {
		slog.Warn("workload document: volume areas could not be read; no area list is sent", "error", err)
		return nil
	}
	idx := volumeAreaIndex{}
	for _, a := range areas {
		if a.Scope != AreaScopeVolume {
			continue
		}
		container, _, _ := strings.Cut(a.OwnerID, "/")
		idx[container] = append(idx[container], a.ID)
	}
	for _, ids := range idx {
		slices.Sort(ids)
	}
	return idx
}

// maxDocumentVolumeAreaIDs bounds a container entry's VolumeAreaIDs (about
// 10 KiB): a container with more live volume areas (a per_user server with
// many users) is sent without the list, and the agent keeps its retained
// working copies by age only (volumeRetainMax there).
const maxDocumentVolumeAreaIDs = 256

// idsOf is the VolumeAreaIDs of container containerID: the ids of its live
// volume areas, [] for none; nil when they are not listed (no index, or more
// than maxDocumentVolumeAreaIDs).
func (idx volumeAreaIndex) idsOf(containerID string) *[]string {
	if idx == nil {
		return nil
	}
	ids := idx[containerID]
	if len(ids) > maxDocumentVolumeAreaIDs {
		return nil
	}
	out := append(make([]string, 0, len(ids)), ids...)
	return &out
}

// budgetVolumeAreaIDs is a VolumeAreaIDs of n ids, for the document budget.
func budgetVolumeAreaIDs(n int) []string {
	ids := make([]string, n)
	for i := range ids {
		ids[i] = "far_" + strings.Repeat("0", 32)
	}
	return ids
}

// volumeHashEntry is what a volume adds to the spec hash: its settings and
// its area (a new area is another volume), never its keys, targets or
// lease holder.
type volumeHashEntry struct {
	Name                string   `json:"name"`
	MountPath           string   `json:"mount_path"`
	Pause               bool     `json:"pause"`
	PreSnapshot         []string `json:"pre_snapshot,omitempty"`
	SyncIntervalSeconds int      `json:"sync_interval_seconds"`
	AreaID              string   `json:"area_id,omitempty"`
}

func volumesInHash(vs []AgentWorkloadVolumeDTO) []volumeHashEntry {
	if len(vs) == 0 {
		return nil
	}
	out := make([]volumeHashEntry, 0, len(vs))
	for _, v := range vs {
		out = append(out, volumeHashEntry{v.Name, v.MountPath, v.Pause, v.PreSnapshot, v.SyncIntervalSeconds, v.AreaID})
	}
	return out
}

// WorkloadInstanceVolumes is the X-OP-Instance-Areas value of user
// userID's per-user instance instanceKey of container containerID: one
// volume entry per declared volume, each with its own exclusive area (owner
// id "<container id>/<user id>": the user's, whatever instance key the
// user's credentials and identity give), the owner's rw secret, the targets
// and the lease holder "<workload server id>/<owner id>/<instance key>" (an
// instance under a new key is another holder: the agent stops the old one
// first, and the area's lease tells an old one on another server apart).
// "" when the container declares no volume or its volumes cannot run (the
// agent then refuses to create the instance, volume_unavailable). The value
// holds secrets: it goes into X-OP-Instance-Areas only.
func (s *Service) WorkloadInstanceVolumes(ctx context.Context, containerID, userID, instanceKey string) (string, error) {
	if s.routes == nil || userID == "" || strings.Contains(userID, "/") || !validInstanceKey(instanceKey) {
		return "", nil
	}
	c, ok, err := s.runnableVolumeContainer(ctx, containerID)
	if err != nil || !ok {
		return "", err
	}
	workload, err := s.routes.AIServerByID(ctx, c.ServerID)
	if err != nil {
		return "", err
	}
	tc := newAreaTargetCache(s, workload)
	defer tc.pushChanged()
	owner := workloadVolumeOwner(c.ID, userID)
	// A new area is listed in the workload document (VolumeAreaIDs) at
	// once, so the agent never takes its kept working copy for an orphan.
	listed := false
	defer func() {
		if listed {
			s.workloadDocumentChanged(c.ServerID)
		}
	}()
	out := make([]InstanceAreaDTO, 0, len(c.Volumes))
	for _, v := range c.Volumes {
		va, didChange, err := s.ensureVolumeArea(ctx, owner, v.Name)
		if volumeAreaUnavailable(err) {
			slog.Warn("workload volume: no area can be placed; the instance does not start", "container_id", c.ID, "volume", v.Name, "error", err)
			return "", nil
		}
		if err != nil {
			return "", err
		}
		listed = listed || didChange
		targets, err := tc.targetsOf(ctx, va.area.StorageServerID, didChange)
		if err != nil {
			return "", err
		}
		out = append(out, instanceVolumeDTO(v, va, targets, c.ServerID+"/"+owner+"/"+instanceKey))
	}
	return EncodeInstanceAreas(out)
}

// runnableVolumeContainer reads container containerID; ok is false when it
// is gone, declares no volume or its volumes cannot run.
func (s *Service) runnableVolumeContainer(ctx context.Context, containerID string) (routing.WorkloadContainer, bool, error) {
	c, err := s.routes.WorkloadContainer(ctx, containerID)
	if errors.Is(err, storeerr.ErrNotFound) {
		return routing.WorkloadContainer{}, false, nil
	}
	if err != nil {
		return routing.WorkloadContainer{}, false, err
	}
	if len(c.Volumes) == 0 || !s.volumesRunnable(ctx, c.ServerID) {
		return routing.WorkloadContainer{}, false, nil
	}
	return c, true, nil
}

// instanceVolumeDTO is the instance area entry of volume v of a per-user
// instance: its area va with targets, held by leaseHolder.
func instanceVolumeDTO(v routing.WorkloadVolume, va volumeArea, targets []AreaTargetDTO, leaseHolder string) InstanceAreaDTO {
	return InstanceAreaDTO{
		AreaID: va.area.ID, Access: AreaAccessRW, DEK: va.dek, Targets: targets,
		RelayURL: AgentAreaRelayPath, Secret: va.secret, Mode: routing.AgentSyncInterval, IntervalSeconds: v.SyncIntervalSeconds,
		Writer: volumeWriterPrefix + v.Name, Kind: AgentAreaKindVolume, MountPath: v.MountPath,
		LeaseHolder: leaseHolder, VolumeName: v.Name, Pause: v.Pause,
		PreSnapshot: append([]string(nil), v.PreSnapshot...),
	}
}

// validInstanceKey reports a per-user instance key (24 lowercase hex).
func validInstanceKey(k string) bool {
	if len(k) != routing.McpInstanceKeyLen {
		return false
	}
	for _, c := range k {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// workloadVolumeOrphaned reports whether the volume area of ownerID is no
// container's or user's any more: its container is gone, or (a per-user
// server's volume, "<container id>/<user id>") its user is. Two reads at
// most, whatever the number of users. A change of the container's type or
// identity mode orphans nothing: switching back finds the volumes again.
func (s *Service) workloadVolumeOrphaned(ctx context.Context, ownerID string) (bool, error) {
	if s.routes == nil {
		return false, nil
	}
	containerID, userID, perUser := strings.Cut(ownerID, "/")
	_, err := s.routes.WorkloadContainer(ctx, containerID)
	if gone, err := lookupGone(err); gone || err != nil {
		return gone, err
	}
	if !perUser || s.users == nil {
		return false, nil
	}
	_, err = s.users.UserByID(ctx, userID)
	return lookupGone(err)
}

// sameWorkloadVolumes reports whether a and b declare the same volumes.
func sameWorkloadVolumes(a, b []routing.WorkloadVolume) bool {
	return slices.EqualFunc(a, b, func(x, y routing.WorkloadVolume) bool {
		return x.Name == y.Name && x.MountPath == y.MountPath && x.Pause == y.Pause &&
			x.SyncIntervalSeconds == y.SyncIntervalSeconds && slices.Equal(x.PreSnapshot, y.PreSnapshot)
	})
}

// AdminVolumeArea is a workload volume area as the admin routes act on it.
// Running reports whether the container behind it is running on any
// workload server according to the agents' last reports, even when the
// area's lease looks free (a holder may have lost it and still write).
type AdminVolumeArea struct {
	Area        store.FileArea
	ContainerID string
	Running     bool
}

// AdminWorkloadVolumeArea resolves the live volume area id for an admin (admin
// scope). Every area that is not a workload volume (a user's, a project's, an
// agent's state area), a soft-deleted or unknown one is ErrFilesNotFound, so an
// admin never learns that another kind of area exists under an id.
func (s *Service) AdminWorkloadVolumeArea(ctx context.Context, principal auth.Token, id string) (AdminVolumeArea, error) {
	if !isAdmin(principal) {
		return AdminVolumeArea{}, ErrPrincipalForbidden
	}
	area, err := s.liveVolumeArea(ctx, id)
	if err != nil {
		return AdminVolumeArea{}, err
	}
	containerID, _, _ := strings.Cut(area.OwnerID, "/")
	return AdminVolumeArea{Area: area, ContainerID: containerID, Running: s.containerActive(containerID)}, nil
}

// liveVolumeArea returns the live workload volume area id.
func (s *Service) liveVolumeArea(ctx context.Context, id string) (store.FileArea, error) {
	if s.fileAreas == nil {
		return store.FileArea{}, ErrFilesNotFound
	}
	area, err := s.fileAreas.FileAreaByID(ctx, id)
	if errors.Is(err, storeerr.ErrNotFound) {
		return store.FileArea{}, ErrFilesNotFound
	}
	if err != nil {
		return store.FileArea{}, err
	}
	if area.DeletedAt != nil || area.OwnerKind != AreaOwnerWorkload || area.Scope != AreaScopeVolume {
		return store.FileArea{}, ErrFilesNotFound
	}
	return area, nil
}

// containerActive reports whether any workload server last reported the
// container (or one of its per-user instances) as starting, running or
// stopping. The server the container is defined on is not asked: a
// container moved to another server may still run on the old one.
func (s *Service) containerActive(containerID string) bool {
	s.workload.mu.RLock()
	defer s.workload.mu.RUnlock()
	for _, caps := range s.workload.caps {
		if caps == nil {
			continue
		}
		for i := range caps.Containers {
			if caps.Containers[i].ID == containerID && containerStatusActive(&caps.Containers[i]) {
				return true
			}
		}
	}
	return false
}

// containerStatusActive reports whether the agent's report shows the
// container, or one of its instances, in a state that can still write its
// volumes.
func containerStatusActive(st *WorkloadContainerStatus) bool {
	if workloadStateActive(st.State) {
		return true
	}
	for _, in := range st.Instances {
		if workloadStateActive(in.State) {
			return true
		}
	}
	return false
}

func workloadStateActive(state string) bool {
	switch state {
	case "pulling", "starting", "running", "stopping":
		return true
	}
	return false
}

// AdminNewVolumeArea creates the empty volume area name for the owner of the
// volume area srcID (admin scope): exclusive, scope volume, on the default
// storage server with the user quota. The container's spec does not get the
// volume; the admin adds it there, and its next start finds the area by its
// name. An invalid name is ErrWorkloadVolumeInvalid, one the owner already
// has (live) ErrFilesConflict.
func (s *Service) AdminNewVolumeArea(ctx context.Context, principal auth.Token, srcID, name string) (store.FileArea, error) {
	src, err := s.AdminWorkloadVolumeArea(ctx, principal, srcID)
	if err != nil {
		return store.FileArea{}, err
	}
	if !volumeNamePattern.MatchString(name) {
		return store.FileArea{}, ErrWorkloadVolumeInvalid
	}
	if err := s.areasReady(ctx); err != nil {
		return store.FileArea{}, err
	}
	area, created, err := s.ensureExclusiveArea(ctx, AreaOwnerWorkload, src.Area.OwnerID, AreaScopeVolume, name)
	if err != nil {
		return store.FileArea{}, err
	}
	if !created {
		return store.FileArea{}, ErrFilesConflict
	}
	s.transferDocumentChanged(area.StorageServerID)
	// The new area is listed in the workload document (volume_area_ids) at
	// once, so the agent never takes a kept working copy of it for an orphan.
	if c, err := s.routes.WorkloadContainer(ctx, src.ContainerID); err == nil {
		s.workloadDocumentChanged(c.ServerID)
	}
	return area, nil
}

// AdminDiscardVolumeArea soft-deletes the volume area id (admin scope): the
// files loop's sweep purges it. It undoes AdminNewVolumeArea after a restore
// into it failed.
func (s *Service) AdminDiscardVolumeArea(ctx context.Context, principal auth.Token, id string) error {
	a, err := s.AdminWorkloadVolumeArea(ctx, principal, id)
	if err != nil {
		return err
	}
	if err := s.fileAreas.SoftDeleteFileArea(ctx, id, s.clock().UTC()); err != nil && !errors.Is(err, storeerr.ErrNotFound) {
		return err
	}
	if c, err := s.routes.WorkloadContainer(ctx, a.ContainerID); err == nil {
		s.workloadDocumentChanged(c.ServerID)
	}
	return nil
}

// VolumeAreaRef is one volume area of a container.
type VolumeAreaRef struct {
	AreaID  string
	OwnerID string
}

// WorkloadVolumeAreas lists the live volume areas of containerID: its own
// and every per-user one ("<container id>/<user id>").
func (s *Service) WorkloadVolumeAreas(ctx context.Context, containerID string) ([]VolumeAreaRef, error) {
	if s.fileAreas == nil || containerID == "" {
		return nil, nil
	}
	areas, err := s.fileAreas.FileAreasByOwnerTree(ctx, AreaOwnerWorkload, containerID)
	if err != nil {
		return nil, err
	}
	var out []VolumeAreaRef
	for _, a := range areas {
		if a.Scope == AreaScopeVolume && a.DeletedAt == nil {
			out = append(out, VolumeAreaRef{AreaID: a.ID, OwnerID: a.OwnerID})
		}
	}
	return out, nil
}

// WorkloadVolumeHolder reports whether holder is a lease holder string of
// an instance of volume owner ownerID on workload server serverID: exactly
// "<server id>/<container id>" for a single-instance container's owner, and
// "<server id>/<container id>/<user id>/<instance key>" for a per_user one's
// (owner "<container id>/<user id>"; the instance key is not known here).
func WorkloadVolumeHolder(serverID, ownerID, holder string) bool {
	base := serverID + "/" + ownerID
	if !strings.Contains(ownerID, "/") {
		return holder == base
	}
	return strings.HasPrefix(holder, base+"/")
}

// SetWorkloadInstanceGoneHook sets (or replaces) the callback run when a
// workload server's report shows a container that was running there no
// longer running (stopped, crashed, failed to start or no longer reported).
// The hook runs on its own goroutine and must not assume the report's state
// still holds. The gateway breaks the volume leases that instance held.
func (s *Service) SetWorkloadInstanceGoneHook(fn func(serverID, containerID string)) {
	s.workload.mu.Lock()
	defer s.workload.mu.Unlock()
	s.workload.goneHook = fn
}

// goneContainers lists the containers that old reports active and next shows
// as lost: see containerLost.
func goneContainers(old, next *WorkloadCaps) []string {
	if old == nil || next == nil {
		return nil
	}
	var gone []string
	for i := range old.Containers {
		o := &old.Containers[i]
		if containerStatusActive(o) && containerLost(next, o.ID) {
			gone = append(gone, o.ID)
		}
	}
	return gone
}

// containerLost reports whether the report caps shows container id's instance
// as lost, not merely stopped. A clean stop is not a loss: the run released
// its volumes itself, and an on-demand container may already have started a
// new run that holds them. Lost is a crash, a start that failed or was not
// permitted, or an entry the report no longer has, unless the report dropped
// entries (DroppedContainers > 0): then the entry may be one of those. Whether
// the definition still sits on the server is WorkloadInstanceLost's check.
func containerLost(caps *WorkloadCaps, id string) bool {
	if caps == nil {
		return false
	}
	st := reportedContainerStatus(caps, id)
	if st == nil {
		return caps.DroppedContainers == 0
	}
	if containerStatusActive(st) {
		return false
	}
	switch st.State {
	case "crashed", "start_failed", "not_permitted":
		return true
	}
	return false
}

// WorkloadInstanceLost re-checks that container containerID is lost on server
// serverID: the container's definition still sits on that server (it is in
// that server's workload document), and the server's current report shows it
// lost (containerLost). A container that was moved to another server or
// deleted left the document on purpose: the agent sets its removal at once
// and the old run makes its final push under its own lease, which must not
// be broken; the old server's release, or the lease's TTL, hands the volume
// over. A server that has no report (offline) cannot say, and the answer is
// false.
func (s *Service) WorkloadInstanceLost(ctx context.Context, serverID, containerID string) bool {
	c, err := s.routes.WorkloadContainer(ctx, containerID)
	if err != nil || c.ServerID != serverID {
		return false
	}
	return containerLost(s.workloadCapsOf(serverID), containerID)
}

// runGoneHook calls the instance-gone hook for each container of gone, off
// the caller's goroutine.
func (s *Service) runGoneHook(hook func(serverID, containerID string), serverID string, gone []string) {
	if hook == nil || len(gone) == 0 {
		return
	}
	go func() {
		for _, id := range gone {
			hook(serverID, id)
		}
	}()
}
