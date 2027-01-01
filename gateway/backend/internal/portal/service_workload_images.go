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
// the latest version and how many of the definitions the caller manages run
// one of its versions.
type WorkloadImageDTO struct {
	Name          string   `json:"name"`
	LatestVersion string   `json:"latest_version"`
	Versions      int      `json:"versions"`
	Platforms     []string `json:"platforms"`
	InUse         int      `json:"in_use"`
}

// WorkloadImageDetailDTO is one image with its versions, newest first.
type WorkloadImageDetailDTO struct {
	Name          string                    `json:"name"`
	LatestVersion string                    `json:"latest_version"`
	Versions      []WorkloadImageVersionDTO `json:"versions"`
}

// WorkloadImageVersionDTO is one version of an image: its pinned reference
// and metadata, when it was first catalogued, its copies on the storage
// servers and the definitions the caller manages that run it. A package
// without metadata (still ingesting, failed) is a version by itself with an
// empty digest and reference.
type WorkloadImageVersionDTO struct {
	Version     string                 `json:"version"`
	Reference   string                 `json:"reference"`
	IndexDigest string                 `json:"index_digest"`
	Image       StorageImageDTO        `json:"image"`
	CreatedAt   time.Time              `json:"created_at"`
	Storage     []WorkloadImageCopyDTO `json:"storage"`
	UsedBy      []WorkloadImageUserDTO `json:"used_by"`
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
}

// workloadImageCatalogStates are the package states a catalog version is
// made of; missing and deleting packages are left out.
var workloadImageCatalogStates = []string{routing.StoragePackageReady, routing.StoragePackageIngesting, routing.StoragePackageFailed}

// workloadImageVersion is a version while the catalog is built: its copies
// and the definitions that run it.
type workloadImageVersion struct {
	copies []routing.StoragePackage
	users  []WorkloadImageUserDTO
}

// head is the copy that speaks for the version: a ready one before any
// other, then the earliest catalogued, then the smallest id.
func (v *workloadImageVersion) head() routing.StoragePackage {
	return slices.MinFunc(v.copies, func(a, b routing.StoragePackage) int {
		ar, br := a.State == routing.StoragePackageReady, b.State == routing.StoragePackageReady
		if ar != br {
			if ar {
				return -1
			}
			return 1
		}
		return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), cmp.Compare(a.ID, b.ID))
	})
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

// newness is what "newest" compares: the build time of a reference build,
// else when the version was first catalogued (spec §5.5). A later copy does
// not make a version newer.
func (v *workloadImageVersion) newness() time.Time {
	if meta, ok := routing.ParseStorageImageMeta(v.head().ImageJSON); ok && meta.BuiltAt != nil {
		return *meta.BuiltAt
	}
	return v.createdAt()
}

// newestImageVersionFirst orders versions newest first, then by version
// label (descending) and package id for a stable order.
func newestImageVersionFirst(a, b *workloadImageVersion) int {
	ha, hb := a.head(), b.head()
	return cmp.Or(b.newness().Compare(a.newness()), strings.Compare(hb.Version, ha.Version), cmp.Compare(ha.ID, hb.ID))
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
// (authorizeStorageCatalog), ordered by name.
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
	for _, name := range names {
		versions := cat.images[name]
		dto := WorkloadImageDTO{Name: name, Versions: len(versions), Platforms: []string{}}
		if latest := latestImageVersion(versions); latest != nil {
			dto.LatestVersion = latest.head().Version
			if meta, ok := routing.ParseStorageImageMeta(latest.head().ImageJSON); ok {
				for _, p := range meta.Platforms {
					dto.Platforms = append(dto.Platforms, p.Platform)
				}
			}
		}
		for _, v := range versions {
			dto.InUse += len(v.users)
		}
		out = append(out, dto)
	}
	return out, nil
}

// WorkloadImage is one image with its versions, newest first. An invalid or
// unknown name, and one the caller sees no version of, is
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
		dto.LatestVersion = latest.head().Version
	}
	for _, v := range versions {
		dto.Versions = append(dto.Versions, workloadImageVersionDTO(v, cat.serverNames))
	}
	return dto, nil
}

// workloadImageVersionDTO is v as the API shows it: its head copy speaks for
// the version label and metadata, copies and users sorted by server name.
func workloadImageVersionDTO(v *workloadImageVersion, serverNames map[string]string) WorkloadImageVersionDTO {
	head := v.head()
	dto := WorkloadImageVersionDTO{
		Version: head.Version, CreatedAt: v.createdAt(),
		Image:   StorageImageDTO{Platforms: []StorageImagePlatformDTO{}},
		Storage: make([]WorkloadImageCopyDTO, 0, len(v.copies)), UsedBy: append([]WorkloadImageUserDTO{}, v.users...),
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
		pkgs, err := s.routes.StoragePackagesByServer(ctx, srv.ID)
		if err != nil {
			return workloadImageCatalog{}, err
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
				cat.images[p.Name] = append(cat.images[p.Name], v)
			}
			v.copies = append(v.copies, p)
		}
	}
	if len(byKey) == 0 {
		return cat, nil
	}
	defs, err := s.imageManagedDefinitions(ctx, principal)
	if err != nil {
		return workloadImageCatalog{}, err
	}
	for _, c := range defs {
		name, digest, ok := routing.ParseImageReference(c.Image)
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
	for _, versions := range cat.images {
		slices.SortFunc(versions, newestImageVersionFirst)
	}
	return cat, nil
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

// retainWorkloadImages applies the image retention of name on the storage
// server serverID after an ingest of it settled (spec §5.4): the newest
// WorkloadImagesRetention ready versions stay; an older one is deleted
// through the normal package delete, with reason retention and no
// initiating user, unless a definition of any owner pins its digest, a job
// works on it (a copy included) or it is excluded from clean-up. A refusal
// is logged and left for the next ingest of the name. Errors are logged:
// retention never fails the ingest.
func (s *Service) retainWorkloadImages(ctx context.Context, serverID, name string) {
	values, ok := s.systemSettingsSnapshot(ctx)
	if !ok && s.settings != nil {
		slog.Warn("workload image retention: the system settings cannot be read; nothing is deleted", "server_id", serverID)
		return
	}
	ids, err := s.workloadImageRetentionPlan(ctx, serverID, name, WorkloadImagesRetention(values))
	if err != nil {
		slog.Warn("workload image retention: planning failed", "server_id", serverID, "err", err)
		return
	}
	if len(ids) == 0 {
		return
	}
	srv, err := s.routes.AIServerByID(ctx, serverID)
	if err != nil {
		slog.Warn("workload image retention: the storage server cannot be read", "server_id", serverID, "err", err)
		return
	}
	for _, id := range ids {
		err := s.runStoragePackageDelete(ctx, func() ([]string, error) {
			return s.workloadImageRetentionDeleteLocked(ctx, srv, id)
		})
		switch {
		case err == nil:
			slog.Info("workload image retention: package deleted", "server_id", serverID, "package_id", id)
		case retentionRefusal(err) || errors.Is(err, errWorkloadImageReferenced):
			slog.Info("workload image retention: package skipped", "server_id", serverID, "package_id", id, "code", err.Error())
		default:
			slog.Warn("workload image retention: delete failed", "server_id", serverID, "package_id", id, "err", err)
		}
	}
}

// workloadImageRetentionPlan lists the ready image packages of name on
// serverID beyond the keep newest (newness, then creation, then id) that
// no definition pins, oldest first.
func (s *Service) workloadImageRetentionPlan(ctx context.Context, serverID, name string, keep int) ([]string, error) {
	pkgs, err := s.routes.StoragePackagesByServer(ctx, serverID)
	if err != nil {
		return nil, err
	}
	var ready []*workloadImageVersion
	for _, p := range pkgs {
		if p.Kind == routing.StorageKindImage && p.Name == name && p.State == routing.StoragePackageReady {
			ready = append(ready, &workloadImageVersion{copies: []routing.StoragePackage{p}})
		}
	}
	if len(ready) <= keep {
		return nil, nil
	}
	slices.SortFunc(ready, newestImageVersionFirst)
	pinned, err := s.pinnedImageDigests(ctx, name)
	if err != nil {
		return nil, err
	}
	var ids []string
	for i := len(ready) - 1; i >= keep; i-- {
		p := ready[i].copies[0]
		if meta, ok := routing.ParseStorageImageMeta(p.ImageJSON); ok && pinned[meta.IndexDigest] {
			slog.Info("workload image retention: package skipped", "server_id", serverID, "package_id", p.ID, "code", errWorkloadImageReferenced.Error())
			continue
		}
		ids = append(ids, p.ID)
	}
	return ids, nil
}

// pinnedImageDigests are the digests of name that a container definition of
// any owner pins (an agent template's through its definition): an
// unfiltered read, never the caller-scoped list.
func (s *Service) pinnedImageDigests(ctx context.Context, name string) (map[string]bool, error) {
	defs, err := s.routes.WorkloadContainers(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, c := range defs {
		if n, digest, ok := routing.ParseImageReference(c.Image); ok && n == name {
			out[digest] = true
		}
	}
	return out, nil
}

// workloadImageRetentionDeleteLocked re-checks a planned package under
// catalogMu (still a ready image, not excluded, pinned by no definition, no
// job on it, a copy included, which the normal delete would cancel) and
// deletes it with reason retention, like retentionDeleteLocked. The
// installed-inventory epoch that one checks does not apply: an image on a
// workload server is in use through the definition that pins it.
func (s *Service) workloadImageRetentionDeleteLocked(ctx context.Context, srv routing.AIServer, packageID string) ([]string, error) {
	pkg, err := s.routes.StoragePackage(ctx, packageID)
	if err != nil {
		return nil, err
	}
	if pkg.Kind != routing.StorageKindImage || pkg.State != routing.StoragePackageReady || pkg.ExcludeFromCleanup {
		return nil, errRetentionSkip
	}
	if meta, ok := routing.ParseStorageImageMeta(pkg.ImageJSON); ok {
		pinned, err := s.pinnedImageDigests(ctx, pkg.Name)
		if err != nil {
			return nil, err
		}
		if pinned[meta.IndexDigest] {
			return nil, errWorkloadImageReferenced
		}
	}
	busy, err := s.packageHasActiveJob(ctx, pkg.ID)
	if err != nil {
		return nil, err
	}
	if busy {
		return nil, ErrStoragePackageBusy
	}
	_, touched, err := s.deleteStoragePackageLocked(ctx, githubSchedulerPrincipal, srv, packageID, githubReasonRetention)
	return touched, err
}
