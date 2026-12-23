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
)

// AreaRoot is one root a chat sees: its path in the file tree and the area behind
// it. AreaID is "" until the area is ensured.
type AreaRoot struct {
	Path     string
	Scope    string
	ScopeRef string
	AreaID   string
	Writable bool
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

// checkAreaScope proves that scope/scopeRef is a real thing the user owns.
func (s *Service) checkAreaScope(ctx context.Context, userID, scope, scopeRef string) error {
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
		if errors.Is(err, storeerr.ErrNotFound) || (err == nil && (g.OwnerKind != AreaOwnerUser || g.OwnerID != userID)) {
			return ErrFilesNotFound
		}
		return err
	case AreaScopeChat:
		return s.checkChatOwned(ctx, userID, scopeRef, ErrFilesNotFound)
	}
	return ErrFilesNotFound
}

// checkChatOwned is notFound unless chatID is one of userID's chats.
func (s *Service) checkChatOwned(ctx context.Context, userID, chatID string, notFound error) error {
	if s.chats == nil || chatID == "" {
		return notFound
	}
	owner, err := s.chats.ChatOwner(ctx, chatID)
	if errors.Is(err, storeerr.ErrNotFound) || (err == nil && owner != userID) {
		return notFound
	}
	return err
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

// EnsureUserArea returns the user's live area of scope/scopeRef, creating it on
// the default storage server when there is none.
func (s *Service) EnsureUserArea(ctx context.Context, userID, scope, scopeRef string) (store.FileArea, error) {
	if err := s.areasReady(ctx); err != nil {
		return store.FileArea{}, err
	}
	if err := s.checkAreaScope(ctx, userID, scope, scopeRef); err != nil {
		return store.FileArea{}, err
	}
	live, err := s.fileAreas.LiveFileAreaFor(ctx, AreaOwnerUser, userID, scope, scopeRef)
	if err == nil {
		return live, nil
	}
	if !errors.Is(err, storeerr.ErrNotFound) {
		return store.FileArea{}, err
	}
	settings, err := s.FilesSettings(ctx)
	if err != nil {
		return store.FileArea{}, err
	}
	srv, err := s.placementServer(ctx, settings)
	if err != nil {
		return store.FileArea{}, err
	}
	area, secret, err := s.newAreaRows(userID, scope, scopeRef, srv.ID, settings.UserAreaQuotaBytes)
	if err != nil {
		return store.FileArea{}, err
	}
	if err := s.fileAreas.CreateFileArea(ctx, area, secret); err != nil {
		if errors.Is(err, store.ErrConflict) {
			// A concurrent ensure won the slot; its row is the answer.
			return s.fileAreas.LiveFileAreaFor(ctx, AreaOwnerUser, userID, scope, scopeRef)
		}
		return store.FileArea{}, err
	}
	s.transferDocumentChanged(srv.ID)
	return area, nil
}

// newAreaRows builds a new user area with its sealed data key and gateway secret.
func (s *Service) newAreaRows(userID, scope, scopeRef, serverID string, quota int64) (store.FileArea, store.FileAreaSecret, error) {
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
		ID: "far_" + idHex, Name: areaDisplayName(scope), OwnerKind: AreaOwnerUser, OwnerID: userID,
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

// groupRootNames maps each of the user's groups to its root segment under
// /me/groups. It is derived from all of the user's groups, not from the groups of
// one chat, so a group has the same root in every chat and in ListMyAreas. Names
// are unique per owner, but safeGroupPathName can map two of them to one segment
// ("A/B" and "A_B"): the groups whose name is already safe claim theirs first,
// the others then take the first free "<segment> (n)", n ≥ 2, in name order.
func (s *Service) groupRootNames(ctx context.Context, userID string) (map[string]string, error) {
	groups, err := s.chatGroups.ChatGroupsByOwner(ctx, AreaOwnerUser, userID)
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

// ChatAreaRoots lists the roots a chat sees: /me, /me/groups/<name> for each group
// of the chat (named by groupRootNames, sorted by path), and /chat. AreaID is filled for the roots whose area already exists.
func (s *Service) ChatAreaRoots(ctx context.Context, userID, chatID string) ([]AreaRoot, error) {
	if err := s.RequireFilesModule(ctx); err != nil {
		return nil, err
	}
	if s.fileAreas == nil {
		return nil, ErrFilesModuleDisabled
	}
	if err := s.checkChatOwned(ctx, userID, chatID, ErrFilesNotFound); err != nil {
		return nil, err
	}
	roots := []AreaRoot{{Path: "/me", Scope: AreaScopeAll, Writable: true}}
	if s.chatGroups != nil {
		groupRoots, err := s.chatGroupRoots(ctx, userID, chatID)
		if err != nil {
			return nil, err
		}
		roots = append(roots, groupRoots...)
	}
	roots = append(roots, AreaRoot{Path: "/chat", Scope: AreaScopeChat, ScopeRef: chatID, Writable: true})
	if err := s.fillRootAreaIDs(ctx, userID, roots); err != nil {
		return nil, err
	}
	return roots, nil
}

// chatGroupRoots lists the /me/groups/<name> roots of the chat's groups,
// named by groupRootNames and sorted by path.
func (s *Service) chatGroupRoots(ctx context.Context, userID, chatID string) ([]AreaRoot, error) {
	ids, err := s.chatGroups.ChatGroupsOfChat(ctx, chatID)
	if err != nil {
		return nil, err
	}
	names, err := s.groupRootNames(ctx, userID)
	if err != nil {
		return nil, err
	}
	var groupRoots []AreaRoot
	for _, id := range ids {
		if name, ok := names[id]; ok {
			groupRoots = append(groupRoots, AreaRoot{Path: "/me/groups/" + name, Scope: AreaScopeGroup, ScopeRef: id, Writable: true})
		}
	}
	sort.Slice(groupRoots, func(i, j int) bool { return groupRoots[i].Path < groupRoots[j].Path })
	return groupRoots, nil
}

// fillRootAreaIDs sets the AreaID of every root whose live user area already
// exists.
func (s *Service) fillRootAreaIDs(ctx context.Context, userID string, roots []AreaRoot) error {
	for i := range roots {
		a, err := s.fileAreas.LiveFileAreaFor(ctx, AreaOwnerUser, userID, roots[i].Scope, roots[i].ScopeRef)
		if err == nil {
			roots[i].AreaID = a.ID
		} else if !errors.Is(err, storeerr.ErrNotFound) {
			return err
		}
	}
	return nil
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
		if groupNames, err = s.groupRootNames(ctx, userID); err != nil {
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
	ID                string     `json:"id"`
	OwnerKind         string     `json:"owner_kind"`
	OwnerID           string     `json:"owner_id"`
	OwnerName         string     `json:"owner_name"`
	Scope             string     `json:"scope"`
	StorageServerID   string     `json:"storage_server_id"`
	StorageServerName string     `json:"storage_server_name"`
	UsedBytes         int64      `json:"used_bytes"`
	QuotaBytes        int64      `json:"quota_bytes"`
	UsageAt           *time.Time `json:"usage_at,omitempty"`
	DeletedAt         *time.Time `json:"deleted_at,omitempty"`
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
	for _, a := range areas {
		dto := AdminFileAreaDTO{
			ID: a.ID, OwnerKind: a.OwnerKind, OwnerID: a.OwnerID, Scope: a.Scope, StorageServerID: a.StorageServerID,
			UsedBytes: a.UsedBytes, QuotaBytes: a.QuotaBytes, UsageAt: a.UsageAt, DeletedAt: a.DeletedAt,
		}
		if a.OwnerKind == AreaOwnerUser && s.users != nil {
			dto.OwnerName = s.adminUserName(ctx, userNames, a.OwnerID)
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
// new limit to its storage server.
func (s *Service) SetFileAreaQuota(ctx context.Context, principal auth.Token, id string, quota int64) error {
	if !isAdmin(principal) {
		return ErrPrincipalForbidden
	}
	if quota < 0 {
		return ErrFilesQuotaInvalid
	}
	if s.fileAreas == nil {
		return ErrFilesNotFound
	}
	area, err := s.fileAreas.FileAreaByID(ctx, id)
	if errors.Is(err, storeerr.ErrNotFound) {
		return ErrFilesNotFound
	}
	if err != nil {
		return err
	}
	if err := s.fileAreas.UpdateFileAreaQuota(ctx, id, quota); err != nil {
		if errors.Is(err, storeerr.ErrNotFound) {
			return ErrFilesNotFound
		}
		return err
	}
	s.transferDocumentChanged(area.StorageServerID)
	return nil
}
