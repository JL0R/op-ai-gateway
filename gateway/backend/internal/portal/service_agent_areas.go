// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"op-ai-gateway/internal/capture"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"op-ai-gateway/internal/storeerr"
	"sort"
	"strconv"
	"strings"
)

// AgentFeatureAreaSync is the feature a workload ServerAgent declares when
// it keeps live-synced area working copies for agent instances (it has a
// workload_areas_dir). Without it a session gets no areas and runs as before.
const AgentFeatureAreaSync = "area_sync"

// AgentAreaRelayPath is the gateway's area relay below its own URL (the
// ServerAgent joins it to its configured gateway URL; never a URL of its own).
const AgentAreaRelayPath = "/api/agent/v1/area-relay"

// AgentWorkspaceDir is where an agent instance sees its areas: each root at
// AgentWorkspaceDir+root (server-agent wlrt.workspaceDir).
const AgentWorkspaceDir = "/workspace"

// maxInstanceAreas bounds the areas of one instance (server-agent
// wlrt.maxInstanceAreas); maxInstanceAreasBytes the encoded document.
const (
	maxInstanceAreas      = 64
	maxInstanceAreasBytes = 256 << 10
)

// InstanceAreaDTO is one area of an agent session's instance as the
// ServerAgent gets it in X-OP-Instance-Areas (server-agent wlrt.InstanceArea,
// same JSON names). DEK (base64 of the 32-byte data key) and Secret (the
// session's bearer of the area) are plaintext only inside that header: they
// are never logged, stored or put into the workload document or the
// container's environment. The String, GoString and LogValue forms redact
// them.
type InstanceAreaDTO struct {
	Root            string          `json:"root"`
	AreaID          string          `json:"area_id"`
	Access          string          `json:"access"`
	DEK             string          `json:"dek"`
	Targets         []AreaTargetDTO `json:"targets"`
	RelayURL        string          `json:"relay_url"`
	Secret          string          `json:"secret"`
	Mode            string          `json:"mode"`
	IntervalSeconds int             `json:"interval_seconds"`
	// Writer names the session in entries and conflict copies
	// ("agent <first 8 of the session id>").
	Writer string `json:"writer"`
	// WorkspaceUID and WorkspaceGID own the working tree in the container
	// (the template's workspace_uid and workspace_gid).
	WorkspaceUID int `json:"workspace_uid"`
	WorkspaceGID int `json:"workspace_gid"`
	// Kind is "" for a visible root and AgentAreaKindState for the session's
	// state area: no Root, mounted at MountPath (the template's state_dir),
	// exclusive and written under the lease of LeaseHolder.
	Kind        string `json:"kind,omitempty"`
	MountPath   string `json:"mount_path,omitempty"`
	LeaseHolder string `json:"lease_holder,omitempty"`
	// A volume of a per-user instance (Kind AgentAreaKindVolume, spec §6.6)
	// also names the volume, whether its snapshots pause the container and
	// the command run in the container before each.
	VolumeName  string   `json:"volume_name,omitempty"`
	Pause       bool     `json:"pause,omitempty"`
	PreSnapshot []string `json:"pre_snapshot,omitempty"`
}

// AgentAreaKindState is the kind of an agent session's state area in
// X-OP-Instance-Areas (server-agent wlrt.AreaKindState).
const AgentAreaKindState = "state"

// The state area of an agent session (spec §6.5, survival): the agent's own
// state directory (its home, for example CODEX_HOME, where it keeps the
// thread session/load reads) lives in a hidden, exclusive area owned by the
// session -- owner_kind session, owner_id the session id, scope state. It
// has no root, so no file view, tool or other member ever sees it. The
// ServerAgent mounts it at the template's state_dir and syncs it every
// agentStateIntervalSeconds plus a final push, under the area's lease, so a
// session whose instance is lost (a ServerAgent restart, a spec change) is
// re-created with it and session/load finds its thread. It is purged with
// the session's chat (SweepFileAreas).
const (
	AreaOwnerSession          = "session"
	AreaScopeState            = "state"
	agentStateIntervalSeconds = 30
)

// AreaTargetDTO is one direct way from the workload server to an area's
// storage server listener.
type AreaTargetDTO struct {
	BaseURL    string `json:"base_url"`
	ServerName string `json:"server_name"`
	TLS        bool   `json:"tls"`
}

type plainInstanceArea InstanceAreaDTO // no methods: avoids recursion in String

func (a InstanceAreaDTO) redacted() plainInstanceArea {
	p := plainInstanceArea(a)
	if p.DEK != "" {
		p.DEK = "[redacted]"
	}
	if p.Secret != "" {
		p.Secret = "[redacted]"
	}
	return p
}

// String redacts DEK and Secret for %v, %+v and %s.
func (a InstanceAreaDTO) String() string { return fmt.Sprintf("%+v", a.redacted()) }

// GoString redacts DEK and Secret for %#v.
func (a InstanceAreaDTO) GoString() string { return fmt.Sprintf("%#v", a.redacted()) }

// LogValue redacts DEK and Secret for slog.
func (a InstanceAreaDTO) LogValue() slog.Value { return slog.StringValue(a.String()) }

// EncodeInstanceAreas is the X-OP-Instance-Areas value of areas: base64 of
// their JSON array, "" for none. A document over the ServerAgent's limit is
// an error.
func EncodeInstanceAreas(areas []InstanceAreaDTO) (string, error) {
	if len(areas) == 0 {
		return "", nil
	}
	raw, err := json.Marshal(areas)
	if err != nil {
		return "", errors.New("portal: encoding the instance areas failed")
	}
	if len(raw) > maxInstanceAreasBytes {
		return "", errors.New("portal: the instance areas exceed the header limit")
	}
	return base64.StdEncoding.EncodeToString(raw), nil
}

// agentSessionAreaPrincipal is the principal of a session's area secrets.
func agentSessionAreaPrincipal(sessionID string) string {
	return AreaPrincipalAgentSessionPrefix + sessionID
}

// agentSessionWriter is the writer name of a session's working copies:
// "agent " and the first 8 characters of the session id after its prefix.
func agentSessionWriter(sessionID string) string {
	id := strings.TrimPrefix(sessionID, "ags_")
	if len(id) > 8 {
		id = id[:8]
	}
	return "agent " + id
}

// AgentSessionAreas lists the areas an agent session's instance gets as
// live-synced working copies: the roots the session's chat shows its creator
// (FileRoots(sess.UserID, sess.ChatID), the same as a chat turn of the
// creator), each area ensured, read-only for a root the creator may not
// write. Every area gets one secret of principal agent_session:<session id>
// (rw, or ro for a read-only root); an existing one is reused, so a redial
// or a recovery does not rotate a running instance's key. The storage
// document of every server that gained or changed a grant is pushed.
//
// No areas (nil) and no secret at all when the session has no bound chat,
// the files module is off, or the workload server's agent does not declare
// area_sync: the session then runs as before. A reader's project root whose
// area does not exist yet is left out (a reader never creates one). The
// result holds secrets: it goes into X-OP-Instance-Areas only.
func (s *Service) AgentSessionAreas(ctx context.Context, sess routing.AgentSession) ([]InstanceAreaDTO, error) {
	if sess.ChatID == "" || s.fileAreas == nil || s.routes == nil {
		return nil, nil
	}
	if err := s.areasReady(ctx); err != nil {
		if errors.Is(err, ErrFilesModuleDisabled) || errors.Is(err, ErrStorageModuleDisabled) {
			return nil, nil
		}
		return nil, err
	}
	tpl, c, ok, err := s.agentSessionContainer(ctx, sess)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, nil
	}
	workload, err := s.routes.AIServerByID(ctx, c.ServerID)
	if err != nil {
		return nil, err
	}
	roots, err := s.agentSessionRoots(ctx, sess, tpl)
	if err != nil {
		return nil, err
	}
	col := &agentAreaCollector{areaTargetCache: newAreaTargetCache(s, workload), out: make([]InstanceAreaDTO, 0, len(roots))}
	defer col.pushChanged()
	if err := col.addRoots(ctx, sess, tpl, roots); err != nil {
		return nil, err
	}
	if tpl.StateDir != "" {
		if err := col.addStateArea(ctx, sess, tpl, c.ServerID); err != nil {
			return nil, err
		}
	}
	return outOrNil(col.out), nil
}

// agentSessionContainer reads the session's template and workload
// container; ok is false when the workload server's agent does not declare
// area_sync.
func (s *Service) agentSessionContainer(ctx context.Context, sess routing.AgentSession) (routing.AgentTemplate, routing.WorkloadContainer, bool, error) {
	tpl, err := s.routes.AgentTemplateByID(ctx, sess.TemplateID)
	if err != nil {
		return routing.AgentTemplate{}, routing.WorkloadContainer{}, false, err
	}
	c, err := s.routes.WorkloadContainer(ctx, tpl.ContainerID)
	if err != nil {
		return routing.AgentTemplate{}, routing.WorkloadContainer{}, false, err
	}
	if s.agentFeatures == nil || !s.agentFeatures.Has(c.ServerID, AgentFeatureAreaSync) {
		return routing.AgentTemplate{}, routing.WorkloadContainer{}, false, nil
	}
	return tpl, c, true, nil
}

// addRoots adds the area of every root, leaving out one whose area does
// not exist.
func (col *agentAreaCollector) addRoots(ctx context.Context, sess routing.AgentSession, tpl routing.AgentTemplate, roots []AreaRoot) error {
	for _, root := range roots {
		dto, serverID, didChange, err := col.s.agentSessionArea(ctx, sess, tpl, root)
		if errors.Is(err, ErrFilesNotFound) {
			continue // e.g. a reader's project area that does not exist yet
		}
		if err != nil {
			return err
		}
		if err := col.add(ctx, dto, serverID, didChange); err != nil {
			return err
		}
	}
	return nil
}

// addStateArea adds the session's state area. A storage server whose agent
// does not take exclusive areas leaves it out (logged), not an error.
func (col *agentAreaCollector) addStateArea(ctx context.Context, sess routing.AgentSession, tpl routing.AgentTemplate, workloadServerID string) error {
	dto, serverID, didChange, err := col.s.agentSessionStateArea(ctx, sess, tpl, workloadServerID)
	if errors.Is(err, ErrExclusiveAreasUnsupported) {
		// The session runs without a state area: nothing would fence a
		// second writer of it on that storage server.
		slog.Warn("agent session: no state area; the storage server's agent does not take exclusive areas (area_exclusive, ServerAgent 0.41.0)",
			"session", sess.ID)
		return nil
	}
	if err != nil {
		return err
	}
	return col.add(ctx, dto, serverID, didChange)
}

// agentSessionRoots lists the session's file roots by path, capped at what
// an instance takes besides its state area.
func (s *Service) agentSessionRoots(ctx context.Context, sess routing.AgentSession, tpl routing.AgentTemplate) ([]AreaRoot, error) {
	roots, err := s.FileRoots(ctx, sess.UserID, sess.ChatID)
	if err != nil {
		return nil, err
	}
	sortRootsByPath(roots)
	maxRoots := maxInstanceAreas
	if tpl.StateDir != "" {
		maxRoots-- // the state area takes one slot
	}
	if len(roots) > maxRoots {
		slog.Warn("agent session: more roots than an instance takes; the rest are left out", "session", sess.ID, "roots", len(roots))
		roots = roots[:maxRoots]
	}
	return roots, nil
}

// areaTargetCache reads the targets of every storage server once and
// records the servers whose grants changed, whose storage documents
// pushChanged pushes.
type areaTargetCache struct {
	s        *Service
	workload routing.AIServer
	changed  map[string]bool
	targets  map[string][]AreaTargetDTO
}

func newAreaTargetCache(s *Service, workload routing.AIServer) *areaTargetCache {
	return &areaTargetCache{s: s, workload: workload, changed: map[string]bool{}, targets: map[string][]AreaTargetDTO{}}
}

// noteChange records a change of serverID's grants without reading its targets
// (a document entry that carries no keys still pushes the storage document).
func (tc *areaTargetCache) noteChange(serverID string, didChange bool) {
	if didChange {
		tc.changed[serverID] = true
	}
}

// targetsOf records a change of serverID's grants and returns the server's
// targets.
func (tc *areaTargetCache) targetsOf(ctx context.Context, serverID string, didChange bool) ([]AreaTargetDTO, error) {
	if didChange {
		tc.changed[serverID] = true
	}
	if _, ok := tc.targets[serverID]; !ok {
		var err error
		if tc.targets[serverID], err = tc.s.agentAreaTargets(ctx, serverID, tc.workload); err != nil {
			return nil, err
		}
	}
	return tc.targets[serverID], nil
}

// pushChanged pushes the storage document of every server whose grants
// changed.
func (tc *areaTargetCache) pushChanged() {
	for serverID := range tc.changed {
		tc.s.transferDocumentChanged(serverID)
	}
}

// agentAreaCollector gathers a session's area DTOs with their targets.
type agentAreaCollector struct {
	*areaTargetCache
	out []InstanceAreaDTO
}

// add gives dto the targets of its storage server serverID and appends it.
func (col *agentAreaCollector) add(ctx context.Context, dto InstanceAreaDTO, serverID string, didChange bool) error {
	targets, err := col.targetsOf(ctx, serverID, didChange)
	if err != nil {
		return err
	}
	dto.Targets = targets
	col.out = append(col.out, dto)
	return nil
}

// outOrNil is out, or nil when it is empty (no areas header).
func outOrNil(out []InstanceAreaDTO) []InstanceAreaDTO {
	if len(out) == 0 {
		return nil
	}
	return out
}

// agentSessionStateArea ensures the session's state area (created on its
// first start, found again on every later one: a recovery mounts the same
// state) and the session's rw secret of it. It answers the area's DTO
// (without targets), its storage server and whether a row was written. The
// lease holder names the workload server and the session, so it stays the
// same across a ServerAgent restart and the next run takes the lease over.
func (s *Service) agentSessionStateArea(ctx context.Context, sess routing.AgentSession, tpl routing.AgentTemplate, workloadServerID string) (InstanceAreaDTO, string, bool, error) {
	if sess.ResumeMode == routing.AgentResumeState && sess.ResumedFrom != "" {
		// A state resume: the ended session's area becomes this one's before
		// it is ensured. Nothing moved (already handed over, or the source
		// has none) or a conflict (the area is ours) continue unchanged.
		moved, err := s.fileAreas.ReassignLiveFileAreaOwner(ctx, AreaOwnerSession, sess.ResumedFrom, sess.ID, AreaScopeState, "")
		if err != nil && !errors.Is(err, storeerr.ErrConflict) {
			return InstanceAreaDTO{}, "", false, err
		}
		if moved {
			slog.Info("agents: state area handed over", "session", sess.ID, "from", sess.ResumedFrom)
		}
	}
	area, created, err := s.ensureAgentStateArea(ctx, sess.ID)
	if err != nil {
		return InstanceAreaDTO{}, "", false, err
	}
	dek, err := s.areaDEK(area.DEKSealed)
	if err != nil {
		return InstanceAreaDTO{}, "", false, err
	}
	secret, changed, err := s.agentSessionSecret(ctx, area.ID, agentSessionAreaPrincipal(sess.ID), AreaAccessRW)
	if err != nil {
		return InstanceAreaDTO{}, "", false, err
	}
	return InstanceAreaDTO{
		AreaID: area.ID, Access: AreaAccessRW, DEK: base64.StdEncoding.EncodeToString(dek),
		RelayURL: AgentAreaRelayPath, Secret: secret, Mode: routing.AgentSyncInterval, IntervalSeconds: agentStateIntervalSeconds,
		Writer: agentSessionWriter(sess.ID), WorkspaceUID: tpl.WorkspaceUID, WorkspaceGID: tpl.WorkspaceGID,
		Kind: AgentAreaKindState, MountPath: tpl.StateDir, LeaseHolder: workloadServerID + "/" + sess.ID,
	}, area.StorageServerID, created || changed, nil
}

// ensureAgentStateArea returns the live state area of session sessionID,
// creating it (exclusive, on the default storage server, with the user
// quota) when there is none. It runs as the system: the area belongs to the
// session, never to a caller, and no caller-facing route resolves it.
func (s *Service) ensureAgentStateArea(ctx context.Context, sessionID string) (store.FileArea, bool, error) {
	return s.ensureExclusiveArea(ctx, AreaOwnerSession, sessionID, AreaScopeState, "")
}

// AgentSessionHasStateArea reports whether session sessionID, started with
// state directory stateDir, can be re-created onto a new instance from its
// state area: a lost instance of it is re-created with its areas and the
// agent session reloaded, instead of ending instance_lost. That needs all of:
// the session's template still has stateDir as its state_dir (an edited
// template's new state directory never held the session's state), file areas
// and storage are on, the agent of the template's (current) workload server
// keeps area working copies (area_sync), and the session has a live state
// area. A session, template or container that is gone is false, as is any
// of the conditions not holding; only a failed lookup is an error.
func (s *Service) AgentSessionHasStateArea(ctx context.Context, sessionID, stateDir string) (bool, error) {
	if s.fileAreas == nil || s.routes == nil || sessionID == "" || stateDir == "" {
		return false, nil
	}
	if err := s.areasReady(ctx); err != nil {
		if errors.Is(err, ErrFilesModuleDisabled) || errors.Is(err, ErrStorageModuleDisabled) {
			return false, nil
		}
		return false, err
	}
	gone := func(err error) (bool, error) {
		if errors.Is(err, storeerr.ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	sess, err := s.routes.AgentSessionByID(ctx, sessionID)
	if err != nil {
		return gone(err)
	}
	tpl, err := s.routes.AgentTemplateByID(ctx, sess.TemplateID)
	if err != nil {
		return gone(err)
	}
	if tpl.StateDir != stateDir {
		return false, nil
	}
	c, err := s.routes.WorkloadContainer(ctx, tpl.ContainerID)
	if err != nil {
		return gone(err)
	}
	if s.agentFeatures == nil || !s.agentFeatures.Has(c.ServerID, AgentFeatureAreaSync) {
		return false, nil
	}
	if _, err := s.fileAreas.LiveFileAreaFor(ctx, AreaOwnerSession, sessionID, AreaScopeState, ""); err != nil {
		return gone(err)
	}
	return true, nil
}

// agentSessionArea ensures the area of root and the session's secret of it.
// It answers the area's DTO (without targets), its storage server and
// whether the secret row was written.
func (s *Service) agentSessionArea(ctx context.Context, sess routing.AgentSession, tpl routing.AgentTemplate, root AreaRoot) (InstanceAreaDTO, string, bool, error) {
	ownerKind, ownerID := root.OwnerKind, root.OwnerID
	if ownerKind == "" {
		ownerKind, ownerID = AreaOwnerUser, sess.UserID
	}
	area, err := s.EnsureArea(ctx, AreaCaller{UserID: sess.UserID}, ownerKind, ownerID, root.Scope, root.ScopeRef)
	if err != nil {
		return InstanceAreaDTO{}, "", false, err
	}
	dek, err := s.areaDEK(area.DEKSealed)
	if err != nil {
		return InstanceAreaDTO{}, "", false, err
	}
	access := AreaAccessRW
	if !root.Writable {
		access = AreaAccessRO
	}
	secret, changed, err := s.agentSessionSecret(ctx, area.ID, agentSessionAreaPrincipal(sess.ID), access)
	if err != nil {
		return InstanceAreaDTO{}, "", false, err
	}
	return InstanceAreaDTO{
		Root: root.Path, AreaID: area.ID, Access: access, DEK: base64.StdEncoding.EncodeToString(dek),
		RelayURL: AgentAreaRelayPath, Secret: secret, Mode: tpl.SyncMode, IntervalSeconds: tpl.SyncIntervalSeconds,
		Writer: agentSessionWriter(sess.ID), WorkspaceUID: tpl.WorkspaceUID, WorkspaceGID: tpl.WorkspaceGID,
	}, area.StorageServerID, changed, nil
}

// areaDEK unseals an area's 32-byte data key.
func (s *Service) areaDEK(dekSealed string) ([]byte, error) {
	dekHex, err := capture.OpenSecret(s.cipher, dekSealed)
	if err != nil {
		return nil, mapAreaSealErr(err)
	}
	dek, err := hex.DecodeString(dekHex)
	if err != nil || len(dek) != 32 {
		return nil, ErrFilesKeyRequired
	}
	return dek, nil
}

// agentSessionSecret returns principal's secret of the area, minting and
// storing a new one when there is none or its access differs. changed
// reports a written row.
func (s *Service) agentSessionSecret(ctx context.Context, areaID, principal, access string) (string, bool, error) {
	secrets, err := s.fileAreas.FileAreaSecrets(ctx, areaID)
	if err != nil {
		return "", false, err
	}
	for _, sec := range secrets {
		if sec.Principal != principal || sec.Access != access {
			continue
		}
		plain, err := capture.OpenSecret(s.cipher, sec.SecretSealed)
		if err != nil {
			return "", false, mapAreaSealErr(err)
		}
		if plain != "" {
			return plain, false, nil
		}
	}
	plain, err := compactRandomHexWithError(32)
	if err != nil {
		return "", false, err
	}
	sealed, err := capture.SealSecret(s.cipher, false, plain)
	if err != nil {
		return "", false, mapAreaSealErr(err)
	}
	sum := sha256.Sum256([]byte(plain))
	if err := s.fileAreas.PutFileAreaSecret(ctx, store.FileAreaSecret{
		AreaID: areaID, Principal: principal, Access: access, SecretSealed: sealed,
		SecretSHA256: hex.EncodeToString(sum[:]), CreatedAt: s.clock().UTC(),
	}); err != nil {
		return "", false, err
	}
	return plain, true, nil
}

// agentAreaTargets lists the direct ways from the workload server to the
// listener of storage server storageID, in the copyNetworkPath order: the
// NetBird mesh first (both servers mesh-ready), then the LAN (TLS, or both
// sides loopback). None (an empty list) when the listener is not reachable:
// the ServerAgent then syncs through the gateway relay.
func (s *Service) agentAreaTargets(ctx context.Context, storageID string, workload routing.AIServer) ([]AreaTargetDTO, error) {
	src, err := s.routes.AIServerByID(ctx, storageID)
	if err != nil {
		return nil, err
	}
	st, err := s.storageStatusErr(ctx, src)
	if err != nil {
		return nil, err
	}
	if storageListenerReachable(st) != nil {
		return []AreaTargetDTO{}, nil
	}
	serverName := ""
	if st.TLS {
		cert, err := s.agentCertRow(ctx, src.ID)
		if errors.Is(err, ErrCertificateNotFound) {
			return []AreaTargetDTO{}, nil
		}
		if err != nil {
			return nil, err
		}
		serverName = cert.Domain
	}
	scheme := "http"
	if st.TLS {
		scheme = "https"
	}
	target := func(host string) AreaTargetDTO {
		return AreaTargetDTO{BaseURL: scheme + "://" + net.JoinHostPort(host, strconv.Itoa(st.ListenPort)), ServerName: serverName, TLS: st.TLS}
	}
	out := []AreaTargetDTO{}
	if netbirdMeshReady(src) && netbirdMeshReady(workload) {
		out = append(out, target(src.NetbirdIP))
	}
	lan := copyPath{Port: st.ListenPort, TLS: st.TLS}
	if fillLANCopyPath(&lan, src, workload) {
		if t := target(lan.Host); len(out) == 0 || out[0].BaseURL != t.BaseURL {
			out = append(out, t)
		}
	}
	return out, nil
}

// RevokeAgentSessionAreas deletes every area secret of session sessionID
// (principal agent_session:<id>) and pushes the storage document of every
// server that held one, so the storage servers refuse the session's bearer
// from their next document on. The hub calls it once the router confirmed
// the session's instance stop, which is after the instance's final push. The
// rows are gone once the delete returned: an area that cannot be read then
// does not hold back the document of any other server; its error is
// returned joined with the others.
func (s *Service) RevokeAgentSessionAreas(ctx context.Context, sessionID string) error {
	if s.fileAreas == nil || sessionID == "" {
		return nil
	}
	ids, err := s.fileAreas.DeleteFileAreaSecretsByPrincipal(ctx, agentSessionAreaPrincipal(sessionID))
	if err != nil {
		return err
	}
	servers := map[string]bool{}
	var errs []error
	for _, id := range ids {
		area, err := s.fileAreas.FileAreaByID(ctx, id)
		switch {
		case errors.Is(err, storeerr.ErrNotFound):
		case err != nil:
			errs = append(errs, err)
		default:
			servers[area.StorageServerID] = true
		}
	}
	list := make([]string, 0, len(servers))
	for id := range servers {
		list = append(list, id)
	}
	sort.Strings(list)
	for _, id := range list {
		s.transferDocumentChanged(id)
	}
	return errors.Join(errs...)
}

// AgentSessionsWithAreaKeys lists the ids of the agent sessions that still
// hold area secrets (principal agent_session:<id>), sorted: the hub's
// area-key sweep settles those whose session ended.
func (s *Service) AgentSessionsWithAreaKeys(ctx context.Context) ([]string, error) {
	if s.fileAreas == nil {
		return nil, nil
	}
	principals, err := s.fileAreas.FileAreaSecretPrincipals(ctx, AreaPrincipalAgentSessionPrefix)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(principals))
	for _, p := range principals {
		if id := strings.TrimPrefix(p, AreaPrincipalAgentSessionPrefix); id != "" {
			out = append(out, id)
		}
	}
	return out, nil
}

// ProjectMemberAgentSessions lists the running agent sessions of userID
// whose chat belongs to project projectID, by id: the sessions a member
// removal (or the project's deletion) ends with member_removed, so their area
// keys are revoked by the normal stop. A session whose chat cannot be read is
// skipped, not guessed at: the list holds every session that was decided, and
// the error joins the row errors, so the caller acts on the list and reports
// the error (a failure of the session list itself returns no list). A context
// that ends stops the sweep: the rows decided so far come back joined with
// ctx.Err().
func (s *Service) ProjectMemberAgentSessions(ctx context.Context, projectID, userID string) ([]string, error) {
	if s.routes == nil || s.chats == nil || projectID == "" || userID == "" {
		return nil, nil
	}
	rows, err := s.routes.ActiveAgentSessions(ctx)
	if err != nil {
		return nil, err
	}
	var out []string
	var errs []error
	for _, row := range rows {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err) // stop: every further row would fail the same way
			break
		}
		if row.UserID != userID || row.ChatID == "" {
			continue
		}
		meta, err := s.chats.ChatMetaByID(ctx, row.ChatID)
		if errors.Is(err, storeerr.ErrNotFound) {
			continue
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("session %s: %w", row.ID, err))
			continue
		}
		if meta.ProjectID == projectID {
			out = append(out, row.ID)
		}
	}
	sort.Strings(out)
	return out, errors.Join(errs...)
}

// ProjectAccessLostAgentSessions lists, by id with the end reason, the active
// agent sessions bound to a project chat whose user lost the access the
// session's area keys were minted with: routing.AgentEndMemberRemoved when the
// user may not read the chat any more (no member of the live project, or the
// project is gone), routing.AgentEndRoleChanged when the user may still read
// but not write it while the session holds a writable key of one of the
// project's areas. It is the acphub sweep's re-check of the member hook
// (SetFileProjectMemberHook), which ends those sessions at the change but
// does not retry a failed end. A chat that is gone is left to the other
// sweeps; a row whose lookup fails is skipped and reported, so nothing ends on
// a guess: the map holds every row that was decided and the error joins the
// row errors (a failure of the session list itself returns no map); a
// context that ends stops the sweep, joining ctx.Err(). Callers act on the
// map even when the error is non-nil, and log the error.
func (s *Service) ProjectAccessLostAgentSessions(ctx context.Context) (map[string]string, error) {
	if s.routes == nil || s.chats == nil || s.fileProjects == nil {
		return nil, nil
	}
	rows, err := s.routes.ActiveAgentSessions(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	var errs []error
	for _, row := range rows {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err) // stop: every further row would fail the same way
			break
		}
		if row.ChatID == "" {
			continue
		}
		reason, err := s.agentSessionAccessLost(ctx, row)
		if err != nil {
			errs = append(errs, fmt.Errorf("session %s: %w", row.ID, err))
			continue
		}
		if reason != "" {
			out[row.ID] = reason
		}
	}
	return out, errors.Join(errs...)
}

// agentSessionAccessLost is the end reason of the active session row bound
// to a chat, or "" when its user keeps the access (or the chat is gone or
// no project chat).
func (s *Service) agentSessionAccessLost(ctx context.Context, row routing.AgentSession) (string, error) {
	meta, err := s.chats.ChatMetaByID(ctx, row.ChatID)
	if errors.Is(err, storeerr.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if meta.ProjectID == "" {
		return "", nil
	}
	read, write, err := s.chatAccess(ctx, row.UserID, meta)
	if err != nil {
		return "", err
	}
	switch {
	case !read:
		return routing.AgentEndMemberRemoved, nil
	case !write:
		rw, err := s.holdsProjectWriteKey(ctx, meta.ProjectID, agentSessionAreaPrincipal(row.ID))
		if err != nil {
			return "", err
		}
		if rw {
			return routing.AgentEndRoleChanged, nil
		}
	}
	return "", nil
}

// holdsProjectWriteKey reports whether principal holds a writable secret of
// one of project projectID's live areas.
func (s *Service) holdsProjectWriteKey(ctx context.Context, projectID, principal string) (bool, error) {
	if s.fileAreas == nil {
		return false, nil
	}
	areas, err := s.fileAreas.FileAreasByOwner(ctx, AreaOwnerProject, projectID)
	if err != nil {
		return false, err
	}
	for _, a := range areas {
		secrets, err := s.fileAreas.FileAreaSecrets(ctx, a.ID)
		if err != nil {
			return false, err
		}
		for _, sec := range secrets {
			if sec.Principal == principal && sec.Access == AreaAccessRW {
				return true, nil
			}
		}
	}
	return false, nil
}
