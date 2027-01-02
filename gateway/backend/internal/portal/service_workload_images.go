// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"maps"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/storeerr"
	"slices"
	"strings"
	"time"
)

// The Workload images catalog (spec §5.5): an image is a name, its versions
// are the image packages of that name on the storage servers the caller may
// read, merged by index digest. It is read-only; the packages stay the
// storage catalog's.

// ErrWorkloadImageNotFound is an image name the caller sees no version of.
var ErrWorkloadImageNotFound = errors.New("workload_image.not_found")

// WorkloadImageDTO is one image of the catalog list: its latest version
// (empty while none is ready), how many versions it has, the platforms of
// the latest version, how many of the definitions the caller manages run
// one of its versions and how many open problems of it the caller sees
// (WorkloadImageProblems; info rows do not count).
type WorkloadImageDTO struct {
	Name          string `json:"name"`
	LatestVersion string `json:"latest_version"`
	// LatestIndexDigest is the index digest of the latest version (empty
	// while none is ready or it has no metadata).
	LatestIndexDigest string   `json:"latest_index_digest"`
	Versions          int      `json:"versions"`
	Platforms         []string `json:"platforms"`
	InUse             int      `json:"in_use"`
	Problems          int      `json:"problems"`
}

// WorkloadImageDetailDTO is one image with its versions, newest first.
type WorkloadImageDetailDTO struct {
	Name          string                    `json:"name"`
	LatestVersion string                    `json:"latest_version"`
	Versions      []WorkloadImageVersionDTO `json:"versions"`
}

// WorkloadImageVersionDTO is one version of an image: its pinned reference
// and metadata, when it was first catalogued, its copies on the storage
// servers, the definitions the caller manages that run it and its state on
// each workload server the caller manages that has one (the matrix). A
// package without metadata (still ingesting, failed) is a version by itself
// with an empty digest and reference.
type WorkloadImageVersionDTO struct {
	Version     string                   `json:"version"`
	Reference   string                   `json:"reference"`
	IndexDigest string                   `json:"index_digest"`
	Image       StorageImageDTO          `json:"image"`
	CreatedAt   time.Time                `json:"created_at"`
	Storage     []WorkloadImageCopyDTO   `json:"storage"`
	UsedBy      []WorkloadImageUserDTO   `json:"used_by"`
	Servers     []WorkloadImageServerDTO `json:"servers"`
}

// WorkloadImageCopyDTO is one copy of a version: the image package on a
// storage server and its state.
type WorkloadImageCopyDTO struct {
	ServerID   string `json:"server_id"`
	ServerName string `json:"server_name"`
	PackageID  string `json:"package_id"`
	State      string `json:"state"`
}

// WorkloadImageUserDTO is a container definition that runs a version.
type WorkloadImageUserDTO struct {
	ContainerID  string `json:"container_id"`
	Name         string `json:"name"`
	WorkloadType string `json:"workload_type"`
	ServerID     string `json:"server_id"`
	ServerName   string `json:"server_name"`
	// ImageAutoUpdate and LatestAppliedSwitch are the definition's, as in
	// WorkloadContainerDTO; the detail view fills them, the catalog list
	// does not show the rows.
	ImageAutoUpdate     bool                       `json:"image_auto_update"`
	LatestAppliedSwitch *WorkloadImageSwitchRefDTO `json:"latest_applied_switch,omitempty"`
}

// workloadImageCatalogStates are the package states a catalog version is
// made of; missing and deleting packages are left out.
var workloadImageCatalogStates = []string{routing.StoragePackageReady, routing.StoragePackageIngesting, routing.StoragePackageFailed}

// workloadImageVersion is a version while the catalog is built: its copies
// and the definitions that run it. settle fills head, meta and newness
// once the copies are collected, so sorting parses nothing.
type workloadImageVersion struct {
	copies  []routing.StoragePackage
	users   []WorkloadImageUserDTO
	head    routing.StoragePackage
	meta    routing.StorageImageMeta
	hasMeta bool
	newness time.Time
}

// settle picks the head, the copy that speaks for the version (a ready one
// before any other, then the earliest catalogued, then the smallest id),
// parses its metadata and sets newness, what "newest" compares: the build
// time of a reference build, else when the version was first catalogued
// (spec §5.5). A later copy does not make a version newer.
func (v *workloadImageVersion) settle() {
	v.head = slices.MinFunc(v.copies, func(a, b routing.StoragePackage) int {
		ar, br := a.State == routing.StoragePackageReady, b.State == routing.StoragePackageReady
		if ar != br {
			if ar {
				return -1
			}
			return 1
		}
		return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), cmp.Compare(a.ID, b.ID))
	})
	v.meta, v.hasMeta = routing.ParseStorageImageMeta(v.head.ImageJSON)
	v.newness = v.createdAt()
	if v.hasMeta && v.meta.BuiltAt != nil {
		v.newness = *v.meta.BuiltAt
	}
}

// ready reports whether a copy of the version is ready.
func (v *workloadImageVersion) ready() bool {
	return slices.ContainsFunc(v.copies, func(p routing.StoragePackage) bool { return p.State == routing.StoragePackageReady })
}

// createdAt is when the version was first catalogued: its earliest copy.
func (v *workloadImageVersion) createdAt() time.Time {
	at := v.copies[0].CreatedAt
	for _, p := range v.copies[1:] {
		if p.CreatedAt.Before(at) {
			at = p.CreatedAt
		}
	}
	return at
}

// newestImageVersionFirst orders settled versions newest first, then by
// version label (descending) and package id for a stable order.
func newestImageVersionFirst(a, b *workloadImageVersion) int {
	return cmp.Or(b.newness.Compare(a.newness), strings.Compare(b.head.Version, a.head.Version), cmp.Compare(a.head.ID, b.head.ID))
}

// latestImageVersion is the newest ready version of versions (sorted newest
// first), nil when none is ready.
func latestImageVersion(versions []*workloadImageVersion) *workloadImageVersion {
	for _, v := range versions {
		if v.ready() {
			return v
		}
	}
	return nil
}

// imageVersionKey keys a version by name and index digest; a package without
// metadata is a version by itself.
func imageVersionKey(p routing.StoragePackage) string {
	if meta, ok := routing.ParseStorageImageMeta(p.ImageJSON); ok {
		return p.Name + "\x00" + meta.IndexDigest
	}
	return p.Name + "\x00" + p.ID
}

// workloadImageCatalog is the catalog as a caller sees it: the versions of
// each image by name, sorted newest first, and the name of every server.
type workloadImageCatalog struct {
	images      map[string][]*workloadImageVersion
	serverNames map[string]string
}

// requireWorkloadImageModules is the catalog's module gate: the workload
// module, then the storage module.
func (s *Service) requireWorkloadImageModules(ctx context.Context) error {
	if err := s.RequireWorkloadModule(ctx); err != nil {
		return err
	}
	return s.RequireStorageModule(ctx)
}

// WorkloadImages lists the images of the storage servers the caller may read
// (authorizeStorageCatalog), ordered by name, each with the count of its
// open problems the caller sees.
func (s *Service) WorkloadImages(ctx context.Context, principal auth.Token) ([]WorkloadImageDTO, error) {
	if err := s.requireWorkloadImageModules(ctx); err != nil {
		return nil, err
	}
	cat, err := s.loadWorkloadImageCatalog(ctx, principal, "")
	if err != nil {
		return nil, err
	}
	names := slices.Sorted(maps.Keys(cat.images))
	out := make([]WorkloadImageDTO, 0, len(names))
	if len(names) == 0 {
		return out, nil
	}
	problems, err := s.openImageProblems(ctx, principal)
	if err != nil {
		return nil, err
	}
	counts := map[string]int{}
	for _, p := range problems {
		if p.Severity == ProblemSeverityProblem {
			counts[p.Image]++
		}
	}
	for _, name := range names {
		out = append(out, workloadImageSummary(name, cat.images[name], counts[name]))
	}
	return out, nil
}

// workloadImageSummary is the list row of the image name with its versions
// (newest first) and the count of its open problems.
func workloadImageSummary(name string, versions []*workloadImageVersion, problems int) WorkloadImageDTO {
	dto := WorkloadImageDTO{Name: name, Versions: len(versions), Platforms: []string{}, Problems: problems}
	if latest := latestImageVersion(versions); latest != nil {
		dto.LatestVersion = latest.head.Version
		if latest.hasMeta {
			dto.LatestIndexDigest = latest.meta.IndexDigest
			for _, p := range latest.meta.Platforms {
				dto.Platforms = append(dto.Platforms, p.Platform)
			}
		}
	}
	for _, v := range versions {
		dto.InUse += len(v.users)
	}
	return dto
}

// WorkloadImage is one image with its versions, newest first, each with its
// states on the workload servers the caller has the workload right on. An
// invalid or unknown name, and one the caller sees no version of, is
// ErrWorkloadImageNotFound.
func (s *Service) WorkloadImage(ctx context.Context, principal auth.Token, name string) (WorkloadImageDetailDTO, error) {
	if err := s.requireWorkloadImageModules(ctx); err != nil {
		return WorkloadImageDetailDTO{}, err
	}
	if !routing.ValidImageName(name) {
		return WorkloadImageDetailDTO{}, ErrWorkloadImageNotFound
	}
	cat, err := s.loadWorkloadImageCatalog(ctx, principal, name)
	if err != nil {
		return WorkloadImageDetailDTO{}, err
	}
	versions, ok := cat.images[name]
	if !ok {
		return WorkloadImageDetailDTO{}, ErrWorkloadImageNotFound
	}
	dto := WorkloadImageDetailDTO{Name: name, Versions: make([]WorkloadImageVersionDTO, 0, len(versions))}
	if latest := latestImageVersion(versions); latest != nil {
		dto.LatestVersion = latest.head.Version
	}
	servers, err := s.workloadManagedServers(ctx, principal)
	if err != nil {
		return WorkloadImageDetailDTO{}, err
	}
	servers = slices.DeleteFunc(servers, func(srv routing.AIServer) bool { return !srv.HasRole(routing.ServerRoleWorkload) })
	states, err := s.imageServerStatesFor(ctx, servers)
	if err != nil {
		return WorkloadImageDetailDTO{}, err
	}
	readable, err := s.readableImageSources(ctx, principal, states)
	if err != nil {
		return WorkloadImageDetailDTO{}, err
	}
	defs, err := s.imageManagedDefinitions(ctx, principal)
	if err != nil {
		return WorkloadImageDetailDTO{}, err
	}
	byID := make(map[string]routing.WorkloadContainer, len(defs))
	for _, c := range defs {
		byID[c.ID] = c
	}
	hints := s.newImageHintSource()
	for _, v := range versions {
		vdto := workloadImageVersionDTO(v, cat.serverNames)
		if err := hintImageUsers(ctx, hints, vdto.UsedBy, byID); err != nil {
			return WorkloadImageDetailDTO{}, err
		}
		vdto.Servers = imageMatrix(vdto.IndexDigest, servers, states, readable)
		dto.Versions = append(dto.Versions, vdto)
	}
	return dto, nil
}

// hintImageUsers sets the auto-update flag and the latest applied switch of
// each of users that is one of the definitions byID.
func hintImageUsers(ctx context.Context, hints *imageHintSource, users []WorkloadImageUserDTO, byID map[string]routing.WorkloadContainer) error {
	for i := range users {
		c, ok := byID[users[i].ContainerID]
		if !ok {
			continue
		}
		users[i].ImageAutoUpdate = c.ImageAutoUpdate
		var err error
		if users[i].LatestAppliedSwitch, err = hints.latestApplied(ctx, c); err != nil {
			return err
		}
	}
	return nil
}

// workloadImageVersionDTO is v as the API shows it: its head copy speaks for
// the version label and metadata, copies and users sorted by server name.
func workloadImageVersionDTO(v *workloadImageVersion, serverNames map[string]string) WorkloadImageVersionDTO {
	head := v.head
	dto := WorkloadImageVersionDTO{
		Version: head.Version, CreatedAt: v.createdAt(),
		Image:   StorageImageDTO{Platforms: []StorageImagePlatformDTO{}},
		Storage: make([]WorkloadImageCopyDTO, 0, len(v.copies)), UsedBy: append([]WorkloadImageUserDTO{}, v.users...),
		Servers: []WorkloadImageServerDTO{},
	}
	if img := storageImageDTO(head); img != nil {
		dto.Image, dto.IndexDigest, dto.Reference = *img, img.IndexDigest, img.Reference
	}
	for _, p := range v.copies {
		dto.Storage = append(dto.Storage, WorkloadImageCopyDTO{ServerID: p.ServerID, ServerName: serverNames[p.ServerID], PackageID: p.ID, State: p.State})
	}
	slices.SortFunc(dto.Storage, func(a, b WorkloadImageCopyDTO) int {
		return cmp.Or(strings.Compare(a.ServerName, b.ServerName), strings.Compare(a.ServerID, b.ServerID), strings.Compare(a.PackageID, b.PackageID))
	})
	slices.SortFunc(dto.UsedBy, func(a, b WorkloadImageUserDTO) int {
		return cmp.Or(strings.Compare(a.ServerName, b.ServerName), strings.Compare(a.Name, b.Name), strings.Compare(a.ContainerID, b.ContainerID))
	})
	return dto
}

// loadWorkloadImageCatalog builds the catalog principal sees: the image
// packages in a catalog state on every storage server authorizeStorageCatalog
// admits, merged by (name, index digest), with the definitions the caller
// manages that pin a version by digest. only, when set, keeps that name.
func (s *Service) loadWorkloadImageCatalog(ctx context.Context, principal auth.Token, only string) (workloadImageCatalog, error) {
	servers, err := s.routes.AIServers(ctx)
	if err != nil {
		return workloadImageCatalog{}, err
	}
	cat := workloadImageCatalog{images: map[string][]*workloadImageVersion{}, serverNames: map[string]string{}}
	byKey := map[string]*workloadImageVersion{}
	for _, srv := range servers {
		cat.serverNames[srv.ID] = srv.Name
	}
	for _, srv := range servers {
		if !srv.HasRole(routing.ServerRoleStorage) {
			continue
		}
		if _, _, err := s.authorizeStorageCatalog(ctx, principal, srv.ID); errors.Is(err, ErrServerNotFound) {
			continue
		} else if err != nil {
			return workloadImageCatalog{}, err
		}
		if err := s.addCatalogImagePackages(ctx, srv.ID, only, cat.images, byKey); err != nil {
			return workloadImageCatalog{}, err
		}
	}
	if len(byKey) == 0 {
		return cat, nil
	}
	defs, err := s.imageManagedDefinitions(ctx, principal)
	if err != nil {
		return workloadImageCatalog{}, err
	}
	cat.addUsers(defs, byKey)
	settleImageVersions(cat.images)
	return cat, nil
}

// addUsers adds each of defs that pins a version of byKey (by digest) to
// that version's users.
func (cat workloadImageCatalog) addUsers(defs []routing.WorkloadContainer, byKey map[string]*workloadImageVersion) {
	for _, c := range defs {
		name, digest, ok := reservedImageDigest(c.Image)
		if !ok {
			continue
		}
		if v := byKey[name+"\x00"+digest]; v != nil {
			v.users = append(v.users, WorkloadImageUserDTO{
				ContainerID: c.ID, Name: c.Name, WorkloadType: routing.NormalizeWorkloadType(c.WorkloadType),
				ServerID: c.ServerID, ServerName: cat.serverNames[c.ServerID],
			})
		}
	}
}

// addCatalogImagePackages adds the image packages of the storage server
// serverID in a catalog state (of name only, when set) to images, merged
// into versions by imageVersionKey through byKey.
func (s *Service) addCatalogImagePackages(ctx context.Context, serverID, only string, images map[string][]*workloadImageVersion, byKey map[string]*workloadImageVersion) error {
	pkgs, err := s.routes.StoragePackagesByServer(ctx, serverID)
	if err != nil {
		return err
	}
	for _, p := range pkgs {
		if p.Kind != routing.StorageKindImage || !slices.Contains(workloadImageCatalogStates, p.State) || (only != "" && p.Name != only) {
			continue
		}
		key := imageVersionKey(p)
		v := byKey[key]
		if v == nil {
			v = &workloadImageVersion{}
			byKey[key] = v
			images[p.Name] = append(images[p.Name], v)
		}
		v.copies = append(v.copies, p)
	}
	return nil
}

// settleImageVersions settles every version of images and sorts each
// image's versions newest first.
func settleImageVersions(images map[string][]*workloadImageVersion) {
	for _, versions := range images {
		for _, v := range versions {
			v.settle()
		}
		slices.SortFunc(versions, newestImageVersionFirst)
	}
}

// allImageVersions is the catalog of every storage server, unfiltered: the
// versions of each image by name, settled and sorted newest first. It is
// for the gateway's own decisions (the workload document), never shown to a
// caller, who sees loadWorkloadImageCatalog.
func (s *Service) allImageVersions(ctx context.Context) (map[string][]*workloadImageVersion, error) {
	servers, err := s.routes.AIServers(ctx)
	if err != nil {
		return nil, err
	}
	images := map[string][]*workloadImageVersion{}
	byKey := map[string]*workloadImageVersion{}
	for _, srv := range servers {
		if !srv.HasRole(routing.ServerRoleStorage) {
			continue
		}
		if err := s.addCatalogImagePackages(ctx, srv.ID, "", images, byKey); err != nil {
			return nil, err
		}
	}
	settleImageVersions(images)
	return images, nil
}

// imageManagedDefinitions are the container definitions the caller manages:
// the ones the workload container list shows (managedWorkloadContainers)
// plus the definitions behind the caller's own personal agent templates,
// which it manages through the template wherever they run. An agent
// template has no image of its own; its definition carries it.
func (s *Service) imageManagedDefinitions(ctx context.Context, principal auth.Token) ([]routing.WorkloadContainer, error) {
	defs, err := s.managedWorkloadContainers(ctx, principal)
	if err != nil {
		return nil, err
	}
	if principal.UserID == "" {
		return defs, nil
	}
	seen := map[string]bool{}
	for _, c := range defs {
		seen[c.ID] = true
	}
	templates, err := s.routes.AgentTemplates(ctx)
	if err != nil {
		return nil, err
	}
	for _, t := range templates {
		if t.OwnerUserID == nil || *t.OwnerUserID != principal.UserID || seen[t.ContainerID] {
			continue
		}
		c, err := s.routes.WorkloadContainer(ctx, t.ContainerID)
		if errors.Is(err, storeerr.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		seen[c.ID] = true
		defs = append(defs, c)
	}
	return defs, nil
}

// --- retention --------------------------------------------------------------

// errWorkloadImageReferenced is a version retention keeps because a
// definition pins it.
var errWorkloadImageReferenced = errors.New("retention: a definition runs the image")

// errWorkloadImageHeld is a version retention keeps because a workload
// server holds it (heldImagesIn: a pending switch or copy, or a rollback
// target).
var errWorkloadImageHeld = errors.New("retention: a workload server holds the image")

// retentionSkippedMsg is the log line of a package retention skips.
const retentionSkippedMsg = "retention: package skipped"

// The fixed codes of a package retention skips (the code of a
// "retention: package skipped" line).
const (
	RetentionCodeReferenced    = "retention.referenced"
	RetentionCodeHeld          = "retention.held"
	RetentionCodeBusy          = "retention.busy"
	RetentionCodeHasDependants = "retention.has_dependants"
	RetentionCodeNotFound      = "retention.not_found"
	RetentionCodeSkipped       = "retention.skipped"
)

// retentionSkipCode is the fixed code of a retention refusal: log filters
// match on it, never on the sentinel error's text.
func retentionSkipCode(err error) string {
	switch {
	case errors.Is(err, errWorkloadImageReferenced):
		return RetentionCodeReferenced
	case errors.Is(err, errWorkloadImageHeld):
		return RetentionCodeHeld
	case errors.Is(err, ErrStoragePackageBusy):
		return RetentionCodeBusy
	case errors.Is(err, routing.ErrStoragePackageHasDependants):
		return RetentionCodeHasDependants
	case errors.Is(err, routing.ErrStoragePackageNotFound):
		return RetentionCodeNotFound
	default:
		return RetentionCodeSkipped
	}
}

// retainWorkloadImages applies the image retention of name on the storage
// server serverID after an ingest of it settled (spec §5.4): the newest
// WorkloadImagesRetention ready versions stay (ranked like the catalog,
// imageRetentionRanking); an older one is deleted through the normal
// package delete, with reason retention and no initiating user, unless a
// definition of any owner pins its digest, the held images of a server name
// it (heldImageDigests, read once per pass), a job works on it (a copy
// included) or it is excluded from clean-up. A package whose metadata does
// not parse is never judged, so never deleted. A refusal is logged and left
// for the next ingest of the name. Errors are logged: retention never fails
// the ingest.
func (s *Service) retainWorkloadImages(ctx context.Context, serverID, name string) {
	values, ok := s.systemSettingsSnapshot(ctx)
	if !ok && s.settings != nil {
		logImageStep(ctx, slog.LevelWarn, "retention: the system settings cannot be read; nothing is deleted", imageLogFields{Actor: imageActorSystem, Image: name, Server: serverID, Code: "settings_unreadable"})
		return
	}
	keep := WorkloadImagesRetention(values)
	held, err := s.heldImageDigests(ctx, name)
	if err != nil {
		logImageStep(ctx, slog.LevelWarn, "retention: reading the held images failed; nothing is deleted", imageLogFields{Actor: imageActorSystem, Image: name, Server: serverID, Code: imageErrCode(err)})
		return
	}
	ids, err := s.workloadImageRetentionPlan(ctx, serverID, name, keep, held)
	if err != nil {
		logImageStep(ctx, slog.LevelWarn, "retention: planning failed", imageLogFields{Actor: imageActorSystem, Image: name, Server: serverID, Code: imageErrCode(err)})
		return
	}
	if len(ids) == 0 {
		return
	}
	srv, err := s.routes.AIServerByID(ctx, serverID)
	if err != nil {
		logImageStep(ctx, slog.LevelWarn, "retention: the storage server cannot be read", imageLogFields{Actor: imageActorSystem, Image: name, Server: serverID, Code: imageErrCode(err)})
		return
	}
	for _, id := range ids {
		err := s.runStoragePackageDelete(ctx, func() ([]string, error) {
			return s.workloadImageRetentionDeleteLocked(ctx, srv, id, name, keep, held)
		})
		switch {
		case err == nil:
			logImageStep(ctx, slog.LevelInfo, "retention: package deleted", imageLogFields{Actor: imageActorSystem, Image: name, Package: id, Server: serverID, Outcome: "deleted"})
		case retentionRefusal(err) || errors.Is(err, errWorkloadImageReferenced) || errors.Is(err, errWorkloadImageHeld):
			logImageStep(ctx, slog.LevelInfo, retentionSkippedMsg, imageLogFields{Actor: imageActorSystem, Image: name, Package: id, Server: serverID, Outcome: "skipped", Code: retentionSkipCode(err)})
		default:
			logImageStep(ctx, slog.LevelWarn, "retention: delete failed", imageLogFields{Actor: imageActorSystem, Image: name, Package: id, Server: serverID, Outcome: "failed", Code: imageErrCode(err)})
		}
	}
}

// imageRetentionEntry is a ready image package of the retained server with
// its parsed digest and its version's newness.
type imageRetentionEntry struct {
	pkg     routing.StoragePackage
	digest  string
	newness time.Time
}

// imageRetentionRanking ranks the ready image packages of name on serverID
// newest first, the way the catalog ranks versions: by build time when
// set, else by when the version (its index digest) was first catalogued on
// any storage server, so an older version that arrives later by copy never
// outranks a newer one. A ready package whose metadata does not parse is
// left out (it can be neither ranked nor checked for pins) and logged.
func (s *Service) imageRetentionRanking(ctx context.Context, serverID, name string) ([]imageRetentionEntry, error) {
	servers, err := s.routes.AIServers(ctx)
	if err != nil {
		return nil, err
	}
	first := map[string]time.Time{}
	var out []imageRetentionEntry
	for _, srv := range servers {
		if !srv.HasRole(routing.ServerRoleStorage) {
			continue
		}
		pkgs, err := s.routes.StoragePackagesByServer(ctx, srv.ID)
		if err != nil {
			return nil, err
		}
		out = append(out, retentionEntriesOf(ctx, pkgs, serverID, name, first)...)
	}
	for i := range out {
		if out[i].newness.IsZero() {
			out[i].newness = first[out[i].digest]
		}
	}
	slices.SortFunc(out, func(a, b imageRetentionEntry) int {
		return cmp.Or(b.newness.Compare(a.newness), strings.Compare(b.pkg.Version, a.pkg.Version), cmp.Compare(a.pkg.ID, b.pkg.ID))
	})
	return out, nil
}

// retentionEntriesOf notes in first, per index digest, the earliest creation
// of any catalogued image package of name in pkgs and returns the ready ones
// on serverID as retention entries (imageRetentionRanking).
func retentionEntriesOf(ctx context.Context, pkgs []routing.StoragePackage, serverID, name string, first map[string]time.Time) []imageRetentionEntry {
	var out []imageRetentionEntry
	for _, p := range pkgs {
		if p.Kind != routing.StorageKindImage || p.Name != name || !slices.Contains(workloadImageCatalogStates, p.State) {
			continue
		}
		meta, ok := retentionMeta(ctx, p, serverID)
		if !ok {
			continue
		}
		if at, seen := first[meta.IndexDigest]; !seen || p.CreatedAt.Before(at) {
			first[meta.IndexDigest] = p.CreatedAt
		}
		if p.ServerID != serverID || p.State != routing.StoragePackageReady {
			continue
		}
		e := imageRetentionEntry{pkg: p, digest: meta.IndexDigest}
		if meta.BuiltAt != nil {
			e.newness = *meta.BuiltAt
		}
		out = append(out, e)
	}
	return out
}

// retentionMeta reads the metadata of the image package p; ok is false for
// one that does not parse, which is logged when it is a ready package of
// serverID (it is kept).
func retentionMeta(ctx context.Context, p routing.StoragePackage, serverID string) (routing.StorageImageMeta, bool) {
	meta, ok := routing.ParseStorageImageMeta(p.ImageJSON)
	if !ok && p.ServerID == serverID && p.State == routing.StoragePackageReady {
		logImageStep(ctx, slog.LevelWarn, "retention: a ready image has no readable metadata; it is kept", imageLogFields{Actor: imageActorSystem, Image: p.Name, Package: p.ID, Version: p.Version, Server: serverID, Outcome: "kept"})
	}
	return meta, ok
}

// workloadImageRetentionPlan lists the ranked ready image packages of name
// on serverID beyond the keep newest that no definition pins and held does
// not name, oldest first.
func (s *Service) workloadImageRetentionPlan(ctx context.Context, serverID, name string, keep int, held map[string]bool) ([]string, error) {
	ranked, err := s.imageRetentionRanking(ctx, serverID, name)
	if err != nil || len(ranked) <= keep {
		return nil, err
	}
	pinned, err := s.pinnedImageDigests(ctx, name)
	if err != nil {
		return nil, err
	}
	var ids []string
	for i := len(ranked) - 1; i >= keep; i-- {
		e := ranked[i]
		if pinned[e.digest] {
			logImageStep(ctx, slog.LevelInfo, retentionSkippedMsg, imageLogFields{Actor: imageActorSystem, Image: name, Package: e.pkg.ID, Version: e.pkg.Version, Digest: e.digest, Server: serverID, Outcome: "skipped", Code: retentionSkipCode(errWorkloadImageReferenced)})
			continue
		}
		if held[e.digest] {
			logImageStep(ctx, slog.LevelInfo, retentionSkippedMsg, imageLogFields{Actor: imageActorSystem, Image: name, Package: e.pkg.ID, Version: e.pkg.Version, Digest: e.digest, Server: serverID, Outcome: "skipped", Code: retentionSkipCode(errWorkloadImageHeld)})
			continue
		}
		ids = append(ids, e.pkg.ID)
	}
	return ids, nil
}

// pinnedImageDigests are the digests of name that a container definition of
// any owner pins (an agent template's through its definition): an
// unfiltered read, never the caller-scoped list. Any reference on the
// reserved host that ends in @sha256:<d> pins d, tagged or not
// (reservedImageDigest), although a definition save only accepts the
// canonical form.
func (s *Service) pinnedImageDigests(ctx context.Context, name string) (map[string]bool, error) {
	defs, err := s.routes.WorkloadContainers(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, c := range defs {
		if n, digest, ok := reservedImageDigest(c.Image); ok && n == name {
			out[digest] = true
		}
	}
	return out, nil
}

// heldImageDigests are the digests of name that the held images of any
// server's workload document name (heldImagesIn over the definitions on the
// server), read once for a retention pass: the catalog once, then the
// definitions, copies and switches per server.
func (s *Service) heldImageDigests(ctx context.Context, name string) (map[string]bool, error) {
	servers, err := s.routes.AIServers(ctx)
	if err != nil {
		return nil, err
	}
	versions, err := s.allImageVersions(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, srv := range servers {
		defs, err := s.routes.WorkloadContainersByServer(ctx, srv.ID)
		if err != nil {
			return nil, err
		}
		held, err := s.heldImagesIn(ctx, srv.ID, defs, pinnedImageRefs(defs), versions)
		if err != nil {
			return nil, err
		}
		for _, h := range held {
			if n, digest, ok := routing.ParseImageReference(h.Image); ok && n == name {
				out[digest] = true
			}
		}
	}
	return out, nil
}

// reservedImageDigest reads a reference on the reserved image host leniently:
// the repository name (up to a tag) and the sha256 digest after the last
// '@'. ok is false for another host or a reference without such a digest.
func reservedImageDigest(ref string) (name, digest string, ok bool) {
	rest, found := strings.CutPrefix(ref, routing.ImageRegistryHost+"/")
	if !found {
		return "", "", false
	}
	at := strings.LastIndex(rest, "@")
	if at < 0 || !containerImagePattern.MatchString(rest[at:]) {
		return "", "", false
	}
	name, _, _ = strings.Cut(rest[:at], ":")
	return name, rest[at+1:], true
}

// workloadImageRetentionDeleteLocked re-checks a planned package under
// catalogMu against a fresh ranking (it is still a ready image with
// readable metadata and still beyond the keep newest, so the delete leaves
// at least keep ready versions; it is not excluded, pinned by no
// definition, not in held (the pass's held digests), and no job works on
// it, a copy included, which the normal delete would cancel) and deletes it
// with reason retention, like
// retentionDeleteLocked. The installed-inventory epoch that one checks does
// not apply: an image on a workload server is in use through the
// definition that pins it.
func (s *Service) workloadImageRetentionDeleteLocked(ctx context.Context, srv routing.AIServer, packageID, name string, keep int, held map[string]bool) ([]string, error) {
	ranked, err := s.imageRetentionRanking(ctx, srv.ID, name)
	if err != nil {
		return nil, err
	}
	idx := slices.IndexFunc(ranked, func(e imageRetentionEntry) bool { return e.pkg.ID == packageID })
	if idx < keep {
		// Gone, no longer ready, or within the keep newest now (idx -1
		// included).
		return nil, errRetentionSkip
	}
	e := ranked[idx]
	if e.pkg.ExcludeFromCleanup {
		return nil, errRetentionSkip
	}
	pinned, err := s.pinnedImageDigests(ctx, name)
	if err != nil {
		return nil, err
	}
	if pinned[e.digest] {
		return nil, errWorkloadImageReferenced
	}
	if held[e.digest] {
		return nil, errWorkloadImageHeld
	}
	busy, err := s.packageHasActiveJob(ctx, packageID)
	if err != nil {
		return nil, err
	}
	if busy {
		return nil, ErrStoragePackageBusy
	}
	_, touched, err := s.deleteStoragePackageLocked(ctx, githubSchedulerPrincipal, srv, packageID, githubReasonRetention)
	return touched, err
}
