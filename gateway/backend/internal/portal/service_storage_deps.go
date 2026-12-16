// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"errors"
	"fmt"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
)

// maxStorageDependencies bounds the dependencies of one package.
const maxStorageDependencies = 32

// ErrStorageInvalidDependency is a dependency set the rules refuse; the
// wrapped message names the reason (not shared, not ready, another server,
// another kind or platform, a shared package depending on anything).
var ErrStorageInvalidDependency = errors.New("storage.invalid_dependency")

func storageInvalidDependency(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrStorageInvalidDependency, fmt.Sprintf(format, args...))
}

// SetStoragePackageDependencies replaces the shared packages packageID depends
// on (manage gate). Every dependency must be a ready shared package of the
// same storage server and kind, and of the same platform when both packages
// state one; a shared package depends on nothing (shared packages are
// immutable, and a chain would need an install order the agent does not
// resolve). An unknown package or dependency is
// routing.ErrStoragePackageNotFound. A package being ingested, deleted or
// extracted from is busy. A refused call changes nothing.
func (s *Service) SetStoragePackageDependencies(ctx context.Context, principal auth.Token, serverID, packageID string, sharedIDs []string) (StoragePackageDTO, error) {
	srv, err := s.authorizeStorageManage(ctx, principal, serverID)
	if err != nil {
		return StoragePackageDTO{}, err
	}
	ids := routing.CleanStorageDepIDs(sharedIDs)
	if len(ids) > maxStorageDependencies {
		return StoragePackageDTO{}, storageInvalidDependency("a package has at most %d dependencies", maxStorageDependencies)
	}
	s.storage.catalogMu.Lock()
	defer s.storage.catalogMu.Unlock()
	pkg, err := s.routes.StoragePackage(ctx, packageID)
	if err != nil {
		return StoragePackageDTO{}, err
	}
	if pkg.ServerID != srv.ID {
		return StoragePackageDTO{}, routing.ErrStoragePackageNotFound
	}
	if err := s.checkDependenciesNotBusy(ctx, pkg); err != nil {
		return StoragePackageDTO{}, err
	}
	if pkg.Shared && len(ids) > 0 {
		return StoragePackageDTO{}, storageInvalidDependency("a shared package depends on nothing")
	}
	for _, id := range ids {
		dep, err := s.routes.StoragePackage(ctx, id)
		if err != nil {
			return StoragePackageDTO{}, err
		}
		if err := checkStorageDependency(pkg, dep); err != nil {
			return StoragePackageDTO{}, err
		}
	}
	if err := s.routes.SetStoragePackageDeps(ctx, pkg.ID, ids); err != nil {
		return StoragePackageDTO{}, mapStorageDepsError(err)
	}
	cur, err := s.routes.StoragePackage(ctx, pkg.ID)
	if err != nil {
		return StoragePackageDTO{}, err
	}
	dto := storagePackageDTO(cur)
	if dto.Dependants, err = s.routes.StoragePackageDependants(ctx, cur.ID); err != nil {
		return StoragePackageDTO{}, err
	}
	return dto, nil
}

// checkDependenciesNotBusy refuses, with ErrStoragePackageBusy, a package
// that is ingesting or deleting, or that an extract works on (the extract
// adds its own dependency when it finishes).
func (s *Service) checkDependenciesNotBusy(ctx context.Context, pkg routing.StoragePackage) error {
	if pkg.State == routing.StoragePackageIngesting || pkg.State == routing.StoragePackageDeleting {
		return ErrStoragePackageBusy
	}
	active, err := s.routes.ActiveStorageJobs(ctx)
	if err != nil {
		return err
	}
	if extractingPackage(active, pkg.ID) {
		return ErrStoragePackageBusy
	}
	return nil
}

// checkStorageDependency applies the service-level rules to one dependency of
// pkg (the store checks the self, shared and same-server rules itself, which
// are repeated here so every refusal has one code).
func checkStorageDependency(pkg, dep routing.StoragePackage) error {
	if err := routing.CheckStorageDep(pkg, dep); err != nil {
		return mapStorageDepsError(err)
	}
	switch {
	case dep.State != routing.StoragePackageReady:
		return storageInvalidDependency("the shared package is not ready")
	case dep.Kind != pkg.Kind:
		return storageInvalidDependency("the shared package is of another kind")
	case dep.Platform != "" && pkg.Platform != "" && dep.Platform != pkg.Platform:
		return storageInvalidDependency("the shared package is for another platform")
	}
	return nil
}

// mapStorageDepsError turns the store's dependency sentinels into
// ErrStorageInvalidDependency.
func mapStorageDepsError(err error) error {
	switch {
	case errors.Is(err, routing.ErrStoragePackageDepSelf):
		return storageInvalidDependency("a package cannot depend on itself")
	case errors.Is(err, routing.ErrStoragePackageDepNotShared):
		return storageInvalidDependency("the package is not shared")
	case errors.Is(err, routing.ErrStoragePackageDepOtherServer):
		return storageInvalidDependency("the package belongs to another storage server")
	}
	return err
}
