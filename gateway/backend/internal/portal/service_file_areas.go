// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"op-ai-gateway/internal/areacrypt"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/capture"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"op-ai-gateway/internal/storeerr"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// File areas (phase 1). An area is an encrypted store on a storage server; the
// gateway owns its data key (sealed with the capture cipher) and one "gateway"
// secret with admin access. The storage server only ever sees the secret's hash.
const (
	AreaOwnerUser = "user"
	// AreaOwnerProject is the owner kind of a file project's areas (owner_id is
	// the project id). Its scopes are the same three: the project-wide area
	// (all), one project group's (group) and one project chat's (chat).
	AreaOwnerProject = "project"

	// AreaScopeAll is the user's whole area (/me), AreaScopeGroup the area of one
	// chat group and AreaScopeChat the scratch area of one chat (/chat).
	AreaScopeAll   = "all"
	AreaScopeGroup = "group"
	AreaScopeChat  = "chat"

	// AreaPrincipalGateway is the principal of the secret the gateway itself holds.
	AreaPrincipalGateway = "gateway"

	AreaAccessAdmin = "admin"
	AreaAccessRW    = "rw"
	AreaAccessRO    = "ro"

	areaModeShared = "shared"
	// AreaModeExclusive is an area with one writer at a time (agent state
	// areas, workload volumes): its storage grant is exclusive, so every
	// append needs the epoch of the area's current lease.
	AreaModeExclusive = "exclusive"
)

// AreaRoot is one root a chat sees: its path in the file tree and the area behind
// it. AreaID is "" until the area is ensured. OwnerKind and OwnerID name the
// owner of a project root's area; both are "" for the caller's own user areas.
type AreaRoot struct {
	Path      string
	Scope     string
	ScopeRef  string
	AreaID    string
	Writable  bool
	OwnerKind string
	OwnerID   string
}

// AreaAccess is everything the area client needs: the row, the derived keys and
// the listener to dial with the gateway secret.
type AreaAccess struct {
	Area   store.FileArea
	Keys   *areacrypt.Keys
	Target StorageListenerTarget
}

// MyAreaDTO is one of the caller's live areas.
type MyAreaDTO struct {
	ID         string `json:"id"`
	Root       string `json:"root"`
	Scope      string `json:"scope"`
	ScopeRef   string `json:"scope_ref"`
	UsedBytes  int64  `json:"used_bytes"`
	QuotaBytes int64  `json:"quota_bytes"`
}

// areasReady is the shared precondition of every area write: the module is on and
// the store can keep keys (a cipher on a non-volatile store).
func (s *Service) areasReady(ctx context.Context) error {
	if err := s.RequireFilesModule(ctx); err != nil {
		return err
	}
	if s.fileAreas == nil {
		return ErrFilesModuleDisabled
	}
	if s.cipher == nil || s.settingsVolatile {
		return ErrFilesKeyRequired
	}
	return nil
}

// checkAreaScope proves that scope/scopeRef is a real thing of the owner the
// caller acts for: the caller's own for a user area, a thing of the project for
// a project area (a group of the project, a chat of the project the caller may
// see).
func (s *Service) checkAreaScope(ctx context.Context, userID, ownerKind, ownerID, scope, scopeRef string) error {
	switch scope {
	case AreaScopeAll:
		if scopeRef != "" {
			return ErrFilesNotFound
		}
		return nil
	case AreaScopeGroup:
		if s.chatGroups == nil || scopeRef == "" {
			return ErrFilesNotFound
		}
		g, err := s.chatGroups.ChatGroupByID(ctx, scopeRef)
		if errors.Is(err, storeerr.ErrNotFound) || (err == nil && (g.OwnerKind != ownerKind || g.OwnerID != ownerID)) {
			return ErrFilesNotFound
		}
		return err
	case AreaScopeChat:
		if ownerKind == AreaOwnerProject {
			return s.checkProjectChat(ctx, userID, ownerID, scopeRef, ErrFilesNotFound)
		}
		return s.checkChatOwned(ctx, userID, scopeRef, ErrFilesNotFound)
	}
	return ErrFilesNotFound
}

// checkChatOwned is notFound unless chatID is one of userID's own personal
// chats. A project chat is never "owned": it belongs to its project and is
// checked by checkProjectChat.
func (s *Service) checkChatOwned(ctx context.Context, userID, chatID string, notFound error) error {
	if s.chats == nil || chatID == "" {
		return notFound
	}
	row, err := s.chats.ChatMetaByID(ctx, chatID)
	if errors.Is(err, storeerr.ErrNotFound) || (err == nil && (row.UserID != userID || row.ProjectID != "")) {
		return notFound
	}
	return err
}

// checkProjectChat is notFound unless chatID is a chat of project projectID that
// userID may see: a shared one, or one userID created.
func (s *Service) checkProjectChat(ctx context.Context, userID, projectID, chatID string, notFound error) error {
	if s.chats == nil || chatID == "" {
		return notFound
	}
	row, err := s.chats.ChatMetaByID(ctx, chatID)
	if errors.Is(err, storeerr.ErrNotFound) {
		return notFound
	}
	if err != nil {
		return err
	}
	if row.ProjectID != projectID || !(row.Shared || row.CreatorUserID == userID || row.UserID == userID) {
		return notFound
	}
	return nil
}

// projectRole loads the live project and userID's role in it. Every refusal --
// no project store, an unknown or soft-deleted project, a non-member -- is
// ErrFilesNotFound, so the answer does not tell whether the project exists.
func (s *Service) projectRole(ctx context.Context, userID, projectID string) (store.FileProject, string, error) {
	if s.fileProjects == nil || userID == "" {
		return store.FileProject{}, "", ErrFilesNotFound
	}
	p, role, err := s.memberProject(ctx, userID, projectID)
	if errors.Is(err, ErrFileProjectNotFound) {
		return store.FileProject{}, "", ErrFilesNotFound
	}
	return p, role, err
}

// canWriteProject reports whether role may change a project's files.
func canWriteProject(role string) bool {
	return role == FileProjectRoleWriter || role == FileProjectRoleOwner
}

// ProjectStorageServerError is ErrFilesNoStorageServer for a project whose own
// storage server (FileProject.StorageServerID) cannot take a new area now: an
// opt-out, a role removal, an agent without area_store, a deleted server. It
// names the server (its name, or its id once it is gone) so the members know
// which choice to change; there is no fallback to the default server.
type ProjectStorageServerError struct{ Server string }

func (e *ProjectStorageServerError) Error() string { return ErrFilesNoStorageServer.Error() }

func (e *ProjectStorageServerError) Unwrap() error { return ErrFilesNoStorageServer }

// projectServerError builds the ProjectStorageServerError of server id.
func (s *Service) projectServerError(ctx context.Context, id string) error {
	name := id
	if srv, err := s.routes.AIServerByID(ctx, id); err == nil && srv.Name != "" {
		name = srv.Name
	}
	return &ProjectStorageServerError{Server: name}
}

// placementServer returns the default storage server when it is eligible now.
// The setting can dangle after an opt-out, a role removal or a delete, so every
// check is repeated on use.
func (s *Service) placementServer(ctx context.Context, settings FilesSettings) (routing.AIServer, error) {
	id := settings.DefaultServerID
	if id == "" || s.routes == nil {
		return routing.AIServer{}, ErrFilesNoStorageServer
	}
	srv, err := s.routes.AIServerByID(ctx, id)
	if errors.Is(err, storeerr.ErrNotFound) {
		return routing.AIServer{}, ErrFilesNoStorageServer
	}
	if err != nil {
		return routing.AIServer{}, err
	}
	if !srv.HasRole(routing.ServerRoleStorage) || !srv.FilesAllowed || !s.agentHas(srv.ID, AgentFeatureAreaStore) {
		return routing.AIServer{}, ErrFilesNoStorageServer
	}
	return srv, nil
}

// EnsureUserArea is EnsureArea for one of the user's own areas.
func (s *Service) EnsureUserArea(ctx context.Context, userID, scope, scopeRef string) (store.FileArea, error) {
	return s.EnsureArea(ctx, AreaCaller{UserID: userID}, AreaOwnerUser, userID, scope, scopeRef)
}

// EnsureArea returns the live area of owner/scope/scopeRef that caller may
// reach, creating it on a storage server when there is none. A user area is
// only ever the caller's own. A project area needs a member: a reader gets an
// area that exists but never creates one (ErrFilesNotFound), a writer or the
// owner creates it, on the project's own storage server when it has one and
// otherwise on the default server. The caller is checked on every call.
func (s *Service) EnsureArea(ctx context.Context, caller AreaCaller, ownerKind, ownerID, scope, scopeRef string) (store.FileArea, error) {
	if err := s.areasReady(ctx); err != nil {
		return store.FileArea{}, err
	}
	if caller.UserID == "" {
		return store.FileArea{}, ErrFilesNotFound
	}
	settings, err := s.FilesSettings(ctx)
	if err != nil {
		return store.FileArea{}, err
	}
	plan, err := s.areaCreatePlan(ctx, caller, ownerKind, ownerID, settings)
	if err != nil {
		return store.FileArea{}, err
	}
	if err := s.checkAreaScope(ctx, caller.UserID, ownerKind, ownerID, scope, scopeRef); err != nil {
		return store.FileArea{}, err
	}
	live, err := s.fileAreas.LiveFileAreaFor(ctx, ownerKind, ownerID, scope, scopeRef)
	if err == nil {
		return live, nil
	}
	if !errors.Is(err, storeerr.ErrNotFound) {
		return store.FileArea{}, err
	}
	if !plan.canCreate {
		return store.FileArea{}, ErrFilesNotFound
	}
	return s.createPlannedArea(ctx, plan, ownerKind, ownerID, scope, scopeRef)
}

// createPlannedArea creates the area of ownerKind/ownerID/scope/scopeRef on
// the server plan places it on. When a concurrent ensure wins the slot, its
// row is the answer.
func (s *Service) createPlannedArea(ctx context.Context, plan areaCreatePlan, ownerKind, ownerID, scope, scopeRef string) (store.FileArea, error) {
	srv, err := s.placementServer(ctx, plan.settings)
	if err != nil {
		if plan.projectServer != "" && errors.Is(err, ErrFilesNoStorageServer) {
			return store.FileArea{}, s.projectServerError(ctx, plan.projectServer)
		}
		return store.FileArea{}, err
	}
	area, secret, err := s.newAreaRows(ownerKind, ownerID, scope, scopeRef, srv.ID, plan.quota)
	if err != nil {
		return store.FileArea{}, err
	}
	if err := s.fileAreas.CreateFileArea(ctx, area, secret); err != nil {
		if errors.Is(err, store.ErrConflict) {
			// A concurrent ensure won the slot; its row is the answer.
			return s.fileAreas.LiveFileAreaFor(ctx, ownerKind, ownerID, scope, scopeRef)
		}
		return store.FileArea{}, err
	}
	s.transferDocumentChanged(srv.ID)
	return area, nil
}

// areaCreatePlan is how EnsureArea creates a missing area: whether the
// caller may, with which quota, and the placement settings (a project's own
// storage server, when it has one, as projectServer and the default).
type areaCreatePlan struct {
	canCreate     bool
	quota         int64
	projectServer string
	settings      FilesSettings
}

// areaCreatePlan checks that caller may reach an area of ownerKind/ownerID
// and plans its creation from settings. A user area is only ever the
// caller's own; a project area needs a member, and a writer to create it.
func (s *Service) areaCreatePlan(ctx context.Context, caller AreaCaller, ownerKind, ownerID string, settings FilesSettings) (areaCreatePlan, error) {
	plan := areaCreatePlan{canCreate: true, quota: settings.UserAreaQuotaBytes, settings: settings}
	switch ownerKind {
	case AreaOwnerUser:
		if ownerID != caller.UserID {
			return areaCreatePlan{}, ErrFilesNotFound
		}
	case AreaOwnerProject:
		p, role, err := s.projectRole(ctx, caller.UserID, ownerID)
		if err != nil {
			return areaCreatePlan{}, err
		}
		plan.canCreate, plan.quota = canWriteProject(role), settings.ProjectAreaQuotaBytes
		if p.StorageServerID != "" {
			// The project's own server, without a fallback to the default:
			// its members chose where their files live.
			plan.settings.DefaultServerID, plan.projectServer = p.StorageServerID, p.StorageServerID
		}
	default:
		return areaCreatePlan{}, ErrFilesNotFound
	}
	return plan, nil
}

// newAreaRows builds a new area with its sealed data key and gateway secret.
func (s *Service) newAreaRows(ownerKind, ownerID, scope, scopeRef, serverID string, quota int64) (store.FileArea, store.FileAreaSecret, error) {
	idHex, err := compactRandomHexWithError(16)
	if err != nil {
		return store.FileArea{}, store.FileAreaSecret{}, err
	}
	dek, err := areacrypt.NewDEK()
	if err != nil {
		return store.FileArea{}, store.FileAreaSecret{}, err
	}
	dekSealed, err := capture.SealSecret(s.cipher, false, hex.EncodeToString(dek))
	if err != nil {
		return store.FileArea{}, store.FileAreaSecret{}, mapAreaSealErr(err)
	}
	secretHex, err := compactRandomHexWithError(32)
	if err != nil {
		return store.FileArea{}, store.FileAreaSecret{}, err
	}
	secretSealed, err := capture.SealSecret(s.cipher, false, secretHex)
	if err != nil {
		return store.FileArea{}, store.FileAreaSecret{}, mapAreaSealErr(err)
	}
	now := s.clock().UTC()
	sum := sha256.Sum256([]byte(secretHex))
	area := store.FileArea{
		ID: "far_" + idHex, Name: areaDisplayName(scope), OwnerKind: ownerKind, OwnerID: ownerID,
		Scope: scope, ScopeRef: scopeRef, StorageServerID: serverID, Mode: areaModeShared,
		QuotaBytes: quota, DEKSealed: dekSealed, KeyVersion: capture.KeyVersion, CreatedAt: now, UpdatedAt: now,
	}
	secret := store.FileAreaSecret{
		AreaID: area.ID, Principal: AreaPrincipalGateway, Access: AreaAccessAdmin,
		SecretSealed: secretSealed, SecretSHA256: hex.EncodeToString(sum[:]), CreatedAt: now,
	}
	return area, secret, nil
}

// areaDisplayName is the generic row name: never a chat title or group name.
func areaDisplayName(scope string) string {
	switch scope {
	case AreaScopeGroup:
		return "Group files"
	case AreaScopeChat:
		return "Chat files"
	case AreaScopeState:
		return "Agent state"
	case AreaScopeVolume:
		return "Workload volume"
	}
	return "User files"
}

func mapAreaSealErr(err error) error {
	if errors.Is(err, capture.ErrKeyRequired) {
		return ErrFilesKeyRequired
	}
	return err
}

// safeGroupPathName makes a group name usable as one path segment: '/' and control
// characters become '_', and a name made only of dots cannot climb the tree.
func safeGroupPathName(name string) string {
	out := strings.Map(func(r rune) rune {
		if r == '/' || unicode.IsControl(r) {
			return '_'
		}
		return r
	}, name)
	if strings.Trim(out, ".") == "" {
		out = strings.Repeat("_", len(out))
	}
	return out
}

// groupRootNames maps each group of an owner (a user, or a project) to its
// root segment under /me/groups or /project/<name>/groups. It is derived from
// all of the owner's groups, not from the groups of
// one chat, so a group has the same root in every chat and in ListMyAreas. Names
// are unique per owner, but safeGroupPathName can map two of them to one segment
// ("A/B" and "A_B"): the groups whose name is already safe claim theirs first,
// the others then take the first free "<segment> (n)", n ≥ 2, in name order.
func (s *Service) groupRootNames(ctx context.Context, ownerKind, ownerID string) (map[string]string, error) {
	groups, err := s.chatGroups.ChatGroupsByOwner(ctx, ownerKind, ownerID)
	if err != nil {
		return nil, err
	}
	sort.Slice(groups, func(i, j int) bool {
		if groups[i].Name != groups[j].Name {
			return groups[i].Name < groups[j].Name
		}
		return groups[i].ID < groups[j].ID
	})
	out := make(map[string]string, len(groups))
	taken := make(map[string]bool, len(groups))
	for _, g := range groups {
		if base := safeGroupPathName(g.Name); base == g.Name && !taken[base] {
			out[g.ID], taken[base] = base, true
		}
	}
	for _, g := range groups {
		if _, done := out[g.ID]; done {
			continue
		}
		base := safeGroupPathName(g.Name)
		name := base
		for n := 2; taken[name]; n++ {
			name = base + " (" + strconv.Itoa(n) + ")"
		}
		out[g.ID], taken[name] = name, true
	}
	return out, nil
}

// AreaAccess unseals the area's data key and gateway secret and resolves where to
// dial. It checks no caller: it is the system's resolution (AreaAccessFor with
// AreaCaller{System: true}). A soft-deleted area resolves too, so it can be
// purged.
func (s *Service) AreaAccess(ctx context.Context, areaID string) (AreaAccess, error) {
	area, err := s.fileAreaRow(ctx, areaID)
	if err != nil {
		return AreaAccess{}, err
	}
	return s.areaAccessOf(ctx, area)
}

// fileAreaRow returns the area row, soft-deleted or not; an unknown id is
// ErrFilesNotFound.
func (s *Service) fileAreaRow(ctx context.Context, areaID string) (store.FileArea, error) {
	if s.fileAreas == nil {
		return store.FileArea{}, ErrFilesModuleDisabled
	}
	area, err := s.fileAreas.FileAreaByID(ctx, areaID)
	if errors.Is(err, storeerr.ErrNotFound) {
		return store.FileArea{}, ErrFilesNotFound
	}
	return area, err
}

// areaAccessOf unseals the keys and the gateway secret of area and resolves
// its storage listener.
func (s *Service) areaAccessOf(ctx context.Context, area store.FileArea) (AreaAccess, error) {
	keys, err := s.areaKeys(area.ID, area.DEKSealed)
	if err != nil {
		return AreaAccess{}, err
	}
	secret, err := s.areaGatewaySecret(ctx, area.ID)
	if err != nil {
		return AreaAccess{}, err
	}
	if s.routes == nil {
		return AreaAccess{}, ErrStorageAgentUnreachable
	}
	srv, err := s.routes.AIServerByID(ctx, area.StorageServerID)
	if err != nil {
		return AreaAccess{}, err
	}
	st := s.storageStatus(ctx, srv)
	if err := storageListenerReachable(st); err != nil {
		return AreaAccess{}, err
	}
	target, err := s.storageListenerEndpoint(ctx, srv, st)
	if err != nil {
		return AreaAccess{}, err
	}
	target.Secret = secret
	return AreaAccess{Area: area, Keys: keys, Target: target}, nil
}

// areaKeys unseals an area's data key and derives its keys.
func (s *Service) areaKeys(areaID, dekSealed string) (*areacrypt.Keys, error) {
	dekHex, err := capture.OpenSecret(s.cipher, dekSealed)
	if err != nil {
		return nil, mapAreaSealErr(err)
	}
	dek, err := hex.DecodeString(dekHex)
	if err != nil {
		return nil, ErrFilesKeyRequired
	}
	return areacrypt.Derive(areaID, dek)
}

// areaGatewaySecret unseals the gateway's secret of an area; an area without
// one is ErrFilesNotFound.
func (s *Service) areaGatewaySecret(ctx context.Context, areaID string) (string, error) {
	secrets, err := s.fileAreas.FileAreaSecrets(ctx, areaID)
	if err != nil {
		return "", err
	}
	var sealed string
	for _, sec := range secrets {
		if sec.Principal == AreaPrincipalGateway {
			sealed = sec.SecretSealed
		}
	}
	secret, err := capture.OpenSecret(s.cipher, sealed)
	if err != nil {
		return "", mapAreaSealErr(err)
	}
	if secret == "" {
		return "", ErrFilesNotFound
	}
	return secret, nil
}

// ListMyAreas lists the caller's live areas with their usage.
func (s *Service) ListMyAreas(ctx context.Context, userID string) ([]MyAreaDTO, error) {
	if err := s.RequireFilesModule(ctx); err != nil {
		return nil, err
	}
	if s.fileAreas == nil {
		return nil, ErrFilesModuleDisabled
	}
	areas, err := s.fileAreas.FileAreasByOwner(ctx, AreaOwnerUser, userID)
	if err != nil {
		return nil, err
	}
	var groupNames map[string]string
	if s.chatGroups != nil {
		if groupNames, err = s.groupRootNames(ctx, AreaOwnerUser, userID); err != nil {
			return nil, err
		}
	}
	out := make([]MyAreaDTO, 0, len(areas))
	for _, a := range areas {
		root := ""
		switch a.Scope {
		case AreaScopeAll:
			root = "/me"
		case AreaScopeChat:
			root = "/chat"
		case AreaScopeGroup:
			name, ok := groupNames[a.ScopeRef]
			if !ok {
				continue // orphaned; the sweep soft-deletes it
			}
			root = "/me/groups/" + name
		default:
			continue
		}
		out = append(out, MyAreaDTO{ID: a.ID, Root: root, Scope: a.Scope, ScopeRef: a.ScopeRef, UsedBytes: a.UsedBytes, QuotaBytes: a.QuotaBytes})
	}
	return out, nil
}

// AdminFileAreaDTO is one area in the admin list. It carries no group or chat
// title and no file name: the admin sees owners, servers and sizes only.
type AdminFileAreaDTO struct {
	ID        string `json:"id"`
	OwnerKind string `json:"owner_kind"`
	OwnerID   string `json:"owner_id"`
	OwnerName string `json:"owner_name"`
	Scope     string `json:"scope"`
	// ScopeRef is the volume's name, set for a workload volume area only (the
	// others' refs are opaque ids of chats and groups).
	ScopeRef          string     `json:"scope_ref,omitempty"`
	StorageServerID   string     `json:"storage_server_id"`
	StorageServerName string     `json:"storage_server_name"`
	UsedBytes         int64      `json:"used_bytes"`
	QuotaBytes        int64      `json:"quota_bytes"`
	UsageAt           *time.Time `json:"usage_at,omitempty"`
	DeletedAt         *time.Time `json:"deleted_at,omitempty"`
	FileAreaRetention
}

// ListFileAreasAdmin lists every area, soft-deleted ones included (admin scope).
func (s *Service) ListFileAreasAdmin(ctx context.Context, principal auth.Token) ([]AdminFileAreaDTO, error) {
	if !isAdmin(principal) {
		return nil, ErrPrincipalForbidden
	}
	if s.fileAreas == nil {
		return []AdminFileAreaDTO{}, nil
	}
	areas, err := s.fileAreas.AllFileAreas(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]AdminFileAreaDTO, 0, len(areas))
	userNames := map[string]string{}
	serverNames := map[string]string{}
	containerNames := map[string]string{}
	for _, a := range areas {
		dto := AdminFileAreaDTO{
			ID: a.ID, OwnerKind: a.OwnerKind, OwnerID: a.OwnerID, Scope: a.Scope, StorageServerID: a.StorageServerID,
			UsedBytes: a.UsedBytes, QuotaBytes: a.QuotaBytes, UsageAt: a.UsageAt, DeletedAt: a.DeletedAt,
			FileAreaRetention: FileAreaRetentionOf(a),
		}
		if a.OwnerKind == AreaOwnerUser && s.users != nil {
			dto.OwnerName = s.adminUserName(ctx, userNames, a.OwnerID)
		}
		if a.OwnerKind == AreaOwnerWorkload && a.Scope == AreaScopeVolume {
			dto.ScopeRef = a.ScopeRef
			if s.routes != nil {
				dto.OwnerName = s.adminContainerName(ctx, containerNames, a.OwnerID)
			}
		}
		if s.routes != nil {
			dto.StorageServerName = s.adminServerName(ctx, serverNames, a.StorageServerID)
		}
		out = append(out, dto)
	}
	return out, nil
}

// adminUserName returns the display name of user id, looked up once per
// list through names; a failed lookup is "".
func (s *Service) adminUserName(ctx context.Context, names map[string]string, id string) string {
	name, ok := names[id]
	if !ok {
		if u, err := s.users.UserByID(ctx, id); err == nil {
			name = u.DisplayName
		}
		names[id] = name
	}
	return name
}

// adminContainerName returns the name of the container of volume owner
// ownerID ("<container id>" or "<container id>/<user id>") with the user id
// kept, looked up once per list through names; a container that is gone or a
// failed lookup shows the owner id.
func (s *Service) adminContainerName(ctx context.Context, names map[string]string, ownerID string) string {
	containerID, user, perUser := strings.Cut(ownerID, "/")
	name, ok := names[containerID]
	if !ok {
		if c, err := s.routes.WorkloadContainer(ctx, containerID); err == nil {
			name = c.Name
			if name == "" {
				name = c.Slug
			}
		}
		names[containerID] = name
	}
	switch {
	case name == "":
		return ownerID
	case perUser:
		return name + "/" + user
	}
	return name
}

// adminServerName returns the name of server id, looked up once per list
// through names; a failed lookup is "".
func (s *Service) adminServerName(ctx context.Context, names map[string]string, id string) string {
	name, ok := names[id]
	if !ok {
		if srv, err := s.routes.AIServerByID(ctx, id); err == nil {
			name = srv.Name
		}
		names[id] = name
	}
	return name
}

// SetFileAreaQuota sets an area's quota (0 = unlimited; admin scope) and pushes the
// owning storage server a new transfer document. It is PatchFileArea with the
// quota alone.
func (s *Service) SetFileAreaQuota(ctx context.Context, principal auth.Token, id string, quota int64) error {
	return s.PatchFileArea(ctx, principal, id, FileAreaPatch{QuotaBytes: &quota})
}

// The default retention of an area, in seconds: every state for 24 h, then
// one per UTC hour back to 7 days, then one per UTC day back to 30 days. It
// equals the area client's areas.DefaultRetention.
const (
	DefaultAreaRetentionAllSeconds    int64 = 24 * 3600
	DefaultAreaRetentionHourlySeconds int64 = 7 * 24 * 3600
	DefaultAreaRetentionDailySeconds  int64 = 30 * 24 * 3600
)

// maxAreaRetentionSeconds bounds a retention band (100 years), so it always
// fits a time.Duration.
const maxAreaRetentionSeconds int64 = 100 * 365 * 24 * 3600

// FileAreaRetention is an area's retention per band in seconds; nil (JSON
// null) is the band's default.
type FileAreaRetention struct {
	AllSeconds    *int64 `json:"retention_all_seconds"`
	HourlySeconds *int64 `json:"retention_hourly_seconds"`
	DailySeconds  *int64 `json:"retention_daily_seconds"`
}

// FileAreaRetentionOf returns the retention stored on an area.
func FileAreaRetentionOf(a store.FileArea) FileAreaRetention {
	return FileAreaRetention{AllSeconds: a.RetentionAllSeconds, HourlySeconds: a.RetentionHourlySeconds, DailySeconds: a.RetentionDailySeconds}
}

// Effective returns the bands in seconds with the defaults filled in.
func (r FileAreaRetention) Effective() (all, hourly, daily int64) {
	pick := func(v *int64, def int64) int64 {
		if v == nil {
			return def
		}
		return *v
	}
	return pick(r.AllSeconds, DefaultAreaRetentionAllSeconds),
		pick(r.HourlySeconds, DefaultAreaRetentionHourlySeconds),
		pick(r.DailySeconds, DefaultAreaRetentionDailySeconds)
}

// valid reports whether every band is between 0 and 100 years and, with the
// defaults filled in, hourly >= all and daily >= hourly.
func (r FileAreaRetention) valid() bool {
	for _, v := range []*int64{r.AllSeconds, r.HourlySeconds, r.DailySeconds} {
		if v != nil && (*v < 0 || *v > maxAreaRetentionSeconds) {
			return false
		}
	}
	all, hourly, daily := r.Effective()
	return hourly >= all && daily >= hourly
}

// RetentionBandPatch is one retention band of an area patch: Set false
// leaves the band unchanged; Set true stores Seconds, nil resetting the band
// to its default.
type RetentionBandPatch struct {
	Set     bool
	Seconds *int64
}

// FileAreaPatch is an admin change of an area: its quota (nil: unchanged)
// and its retention bands, each merged into the stored ones.
type FileAreaPatch struct {
	QuotaBytes                              *int64
	AllSeconds, HourlySeconds, DailySeconds RetentionBandPatch
}

func (p FileAreaPatch) changesRetention() bool {
	return p.AllSeconds.Set || p.HourlySeconds.Set || p.DailySeconds.Set
}

// PatchFileArea applies an admin change of an area's quota and/or retention
// (admin scope). The retention bands are merged into the stored ones and the
// merged triple is validated: a band that is negative or beyond 100 years, or
// bands that would make the hourly band shorter than the all band or the
// daily band shorter than the hourly one (defaults filled in), are
// ErrFilesRetentionInvalid; a negative quota, or a patch that changes
// nothing, is ErrFilesQuotaInvalid. Everything is checked before anything is
// stored, and quota and retention are stored in one store call, so a refused
// or failed patch changes nothing. The store call is conditional on the
// settings the merge read; a patch that loses twice to concurrent ones is
// ErrFilesConflict. A changed quota pushes the owning storage
// server a new transfer document; the files loop's next compaction of the
// area uses the retention.
func (s *Service) PatchFileArea(ctx context.Context, principal auth.Token, id string, p FileAreaPatch) error {
	if !isAdmin(principal) {
		return ErrPrincipalForbidden
	}
	if (p.QuotaBytes == nil && !p.changesRetention()) || (p.QuotaBytes != nil && *p.QuotaBytes < 0) {
		return ErrFilesQuotaInvalid
	}
	if s.fileAreas == nil {
		return ErrFilesNotFound
	}
	// The change is merged into the settings it read and stored only while
	// they are unchanged: a concurrent patch in between is merged again
	// once, then reported as ErrFilesConflict.
	for range 2 {
		area, err := s.patchFileAreaOnce(ctx, id, p)
		if errors.Is(err, storeerr.ErrConflict) {
			continue
		}
		if err != nil {
			return err
		}
		if p.QuotaBytes != nil {
			s.transferDocumentChanged(area.StorageServerID)
		}
		return nil
	}
	return ErrFilesConflict
}

// patchFileAreaOnce reads the area, merges and validates p and stores it
// unless the area's settings changed since the read (storeerr.ErrConflict).
func (s *Service) patchFileAreaOnce(ctx context.Context, id string, p FileAreaPatch) (store.FileArea, error) {
	area, err := s.fileAreas.FileAreaByID(ctx, id)
	if errors.Is(err, storeerr.ErrNotFound) {
		return area, ErrFilesNotFound
	}
	if err != nil {
		return area, err
	}
	read := store.FileAreaSettingsOf(area)
	change := store.FileAreaSettings{QuotaBytes: p.QuotaBytes, Expect: &read}
	if p.changesRetention() {
		r := FileAreaRetentionOf(area)
		for _, b := range []struct {
			patch RetentionBandPatch
			band  **int64
		}{{p.AllSeconds, &r.AllSeconds}, {p.HourlySeconds, &r.HourlySeconds}, {p.DailySeconds, &r.DailySeconds}} {
			if b.patch.Set {
				*b.band = b.patch.Seconds
			}
		}
		if !r.valid() {
			return area, ErrFilesRetentionInvalid
		}
		change.Retention = &store.FileAreaRetentionBands{AllSeconds: r.AllSeconds, HourlySeconds: r.HourlySeconds, DailySeconds: r.DailySeconds}
	}
	err = s.fileAreas.UpdateFileAreaSettings(ctx, id, change)
	if errors.Is(err, storeerr.ErrNotFound) {
		return area, ErrFilesNotFound
	}
	return area, err
}
