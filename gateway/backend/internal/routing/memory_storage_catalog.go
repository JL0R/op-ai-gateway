// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package routing

import (
	"context"
	"fmt"
	"op-ai-gateway/internal/storeerr"
	"slices"
	"strings"
	"time"
)

func cloneStoragePackage(p StoragePackage) StoragePackage {
	p.Files = slices.Clone(p.Files)
	p.Deps = slices.Clone(p.Deps)
	if p.GHPublishedAt != nil {
		t := p.GHPublishedAt.UTC()
		p.GHPublishedAt = &t
	}
	return p
}

func sortStorageFiles(files []StoragePackageFile) []StoragePackageFile {
	out := slices.Clone(files)
	SortStorageFiles(out)
	return out
}

func cloneStorageJob(j StorageJob) StorageJob {
	for _, p := range []**time.Time{&j.StartedAt, &j.FinishedAt, &j.ExpiresAt} {
		if *p != nil {
			v := **p
			*p = &v
		}
	}
	return j
}

// CreateStoragePackage mirrors the unique key (server, kind, category, name,
// version, variant, platform).
func (m *MemoryStore) CreateStoragePackage(_ context.Context, pkg StoragePackage) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, p := range m.storagePackages {
		if p.ID == pkg.ID || (p.ServerID == pkg.ServerID && p.Kind == pkg.Kind && p.Category == pkg.Category && p.Name == pkg.Name && p.Version == pkg.Version &&
			p.Variant == pkg.Variant && p.Platform == pkg.Platform) {
			return ErrStoragePackageExists
		}
	}
	pkg.Files = sortStorageFiles(pkg.Files)
	pkg.Deps = nil // only SetStoragePackageDeps writes dependencies
	m.storagePackages[pkg.ID] = cloneStoragePackage(pkg)
	return nil
}

func (m *MemoryStore) StoragePackage(_ context.Context, id string) (StoragePackage, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	p, ok := m.storagePackages[id]
	if !ok {
		return StoragePackage{}, ErrStoragePackageNotFound
	}
	return cloneStoragePackage(p), nil
}

func (m *MemoryStore) StoragePackagesByServer(_ context.Context, serverID string) ([]StoragePackage, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]StoragePackage, 0)
	for _, p := range m.storagePackages {
		if p.ServerID == serverID {
			out = append(out, cloneStoragePackage(p))
		}
	}
	SortStoragePackages(out)
	return out, nil
}

func (m *MemoryStore) SetStoragePackageReady(_ context.Context, id string, c StoragePackageContent) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.storagePackages[id]
	if !ok {
		return ErrStoragePackageNotFound
	}
	for _, o := range m.storagePackages {
		if o.ID != id && o.ServerID == p.ServerID && o.Kind == p.Kind && o.Category == p.Category && o.Name == p.Name &&
			o.Version == p.Version && o.Variant == p.Variant && o.Platform == c.Platform {
			return ErrStoragePackageExists
		}
	}
	p.State, p.Error = StoragePackageReady, ""
	p.Files = sortStorageFiles(c.Files)
	p.EntriesJSON, p.SizeBytes, p.UnpackedBytes = c.EntriesJSON, c.SizeBytes, c.UnpackedBytes
	p.DescriptorJSON, p.Platform = c.DescriptorJSON, c.Platform
	p.UpdatedAt = time.Now().UTC()
	m.storagePackages[id] = p
	if m.storageContents[id] == nil {
		m.storageContents[id] = map[string]struct{}{}
	}
	m.storageContents[id][StoragePackageDigest(c.Files)] = struct{}{}
	return nil
}

func (m *MemoryStore) SetStoragePackageState(_ context.Context, id, state, errMsg string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.storagePackages[id]
	if !ok {
		return ErrStoragePackageNotFound
	}
	p.State, p.Error = state, errMsg
	p.UpdatedAt = time.Now().UTC()
	m.storagePackages[id] = p
	return nil
}

// SetStoragePackageExcluded mirrors the SQL update of exclude_from_cleanup.
func (m *MemoryStore) SetStoragePackageExcluded(_ context.Context, id string, excluded bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.storagePackages[id]
	if !ok {
		return ErrStoragePackageNotFound
	}
	p.ExcludeFromCleanup = excluded
	p.UpdatedAt = time.Now().UTC()
	m.storagePackages[id] = p
	return nil
}

func (m *MemoryStore) DeleteStoragePackage(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.storagePackages[id]; !ok {
		return ErrStoragePackageNotFound
	}
	if len(m.dependantsLocked(id)) > 0 {
		return ErrStoragePackageHasDependants
	}
	delete(m.storagePackages, id)
	delete(m.storageContents, id)
	return nil
}

// AddStoragePackageContent records one content digest of the package.
func (m *MemoryStore) AddStoragePackageContent(_ context.Context, packageID, digest string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.storagePackages[packageID]; !ok {
		return ErrStoragePackageNotFound
	}
	if m.storageContents[packageID] == nil {
		m.storageContents[packageID] = map[string]struct{}{}
	}
	m.storageContents[packageID][digest] = struct{}{}
	return nil
}

// StoragePackageContentDigests lists the package's recorded digests, sorted.
func (m *MemoryStore) StoragePackageContentDigests(_ context.Context, packageID string) ([]string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]string, 0, len(m.storageContents[packageID]))
	for d := range m.storageContents[packageID] {
		out = append(out, d)
	}
	slices.Sort(out)
	return out, nil
}

// SetStoragePackageDeps replaces the package's dependency set after checking
// every entry, so a refused call leaves the old set.
func (m *MemoryStore) SetStoragePackageDeps(_ context.Context, packageID string, sharedIDs []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.storagePackages[packageID]
	if !ok {
		return ErrStoragePackageNotFound
	}
	ids := CleanStorageDepIDs(sharedIDs)
	for _, id := range ids {
		dep, ok := m.storagePackages[id]
		if !ok {
			return ErrStoragePackageNotFound
		}
		if err := CheckStorageDep(p, dep); err != nil {
			return err
		}
	}
	p.Deps = ids
	m.storagePackages[packageID] = p
	return nil
}

func (m *MemoryStore) StoragePackageDependants(_ context.Context, sharedID string) ([]string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.dependantsLocked(sharedID), nil
}

func (m *MemoryStore) dependantsLocked(sharedID string) []string {
	out := make([]string, 0)
	for id, p := range m.storagePackages {
		if slices.Contains(p.Deps, sharedID) {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out
}

func (m *MemoryStore) CreateStorageJob(_ context.Context, job StorageJob) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.storageJobs[job.ID]; ok {
		return storeerr.ErrConflict
	}
	job.InstallTarget = StorageJobInstallTarget(job.InstallTarget)
	m.storageJobs[job.ID] = cloneStorageJob(job)
	return nil
}

func (m *MemoryStore) StorageJob(_ context.Context, id string) (StorageJob, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	j, ok := m.storageJobs[id]
	if !ok {
		return StorageJob{}, ErrStorageJobNotFound
	}
	return cloneStorageJob(j), nil
}

func (m *MemoryStore) StartStorageJob(_ context.Context, id string, at time.Time, expiresAt *time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	j, ok := m.storageJobs[id]
	if !ok {
		return ErrStorageJobNotFound
	}
	if j.State != StorageJobQueued {
		return ErrStorageJobNotQueued
	}
	j.State = StorageJobRunning
	j.StartedAt = &at
	j.ExpiresAt = expiresAt
	m.storageJobs[id] = cloneStorageJob(j)
	return nil
}

func (m *MemoryStore) FinishStorageJob(ctx context.Context, id, state string, at time.Time, errCode, errMsg, resultJSON string) error {
	return m.FinishStorageCopyJob(ctx, id, StorageJobOutcome{State: state, At: at, ErrorCode: errCode, ErrorMessage: errMsg, ResultJSON: resultJSON})
}

func (m *MemoryStore) FinishStorageCopyJob(_ context.Context, id string, out StorageJobOutcome) error {
	if !IsTerminalStorageJobState(out.State) {
		return fmt.Errorf("finish storage job: %q is not a terminal state", out.State)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	j, ok := m.storageJobs[id]
	if !ok {
		return ErrStorageJobNotFound
	}
	if IsTerminalStorageJobState(j.State) {
		return ErrStorageJobFinished
	}
	at := out.At
	j.State, j.FinishedAt = out.State, &at
	j.ErrorCode, j.ErrorMessage, j.ResultJSON = out.ErrorCode, out.ErrorMessage, out.ResultJSON
	j.ScriptLog, j.SnapshotDigest = out.ScriptLog, out.SnapshotDigest
	j.SecretSealed = ""
	m.storageJobs[id] = cloneStorageJob(j)
	return nil
}

func (m *MemoryStore) SetStorageJobSecret(_ context.Context, id, sealed string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	j, ok := m.storageJobs[id]
	if !ok {
		return ErrStorageJobNotFound
	}
	j.SecretSealed = sealed
	m.storageJobs[id] = cloneStorageJob(j)
	return nil
}

func (m *MemoryStore) StorageJobsByServer(_ context.Context, serverID string, active bool, limit int) ([]StorageJob, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]StorageJob, 0)
	for _, j := range m.storageJobs {
		if j.SourceServerID != serverID && j.TargetServerID != serverID {
			continue
		}
		if active && j.State != StorageJobQueued && j.State != StorageJobRunning {
			continue
		}
		out = append(out, cloneStorageJob(j))
	}
	SortStorageJobsNewestFirst(out)
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (m *MemoryStore) StorageJobsBySource(_ context.Context, serverID string, active bool, limit int) ([]StorageJob, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]StorageJob, 0)
	if serverID == "" {
		return out, nil
	}
	for _, j := range m.storageJobs {
		if j.SourceServerID != serverID {
			continue
		}
		if active && j.State != StorageJobQueued && j.State != StorageJobRunning {
			continue
		}
		out = append(out, cloneStorageJob(j))
	}
	SortStorageJobsNewestFirst(out)
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (m *MemoryStore) StorageCopyJobsByTarget(ctx context.Context, serverID string, active bool, limit int) ([]StorageJob, error) {
	return m.StorageJobsByTargetKind(ctx, serverID, StorageJobCopy, active, limit)
}

func (m *MemoryStore) StorageJobsByTargetKind(_ context.Context, serverID, kind string, active bool, limit int) ([]StorageJob, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]StorageJob, 0)
	for _, j := range m.storageJobs {
		if j.Kind != kind || j.TargetServerID != serverID {
			continue
		}
		if active && j.State != StorageJobQueued && j.State != StorageJobRunning {
			continue
		}
		out = append(out, cloneStorageJob(j))
	}
	SortStorageJobsNewestFirst(out)
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (m *MemoryStore) ActiveStorageJobs(_ context.Context) ([]StorageJob, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]StorageJob, 0)
	for _, j := range m.storageJobs {
		if j.State == StorageJobQueued || j.State == StorageJobRunning {
			out = append(out, cloneStorageJob(j))
		}
	}
	SortStorageJobsOldestFirst(out)
	return out, nil
}

func (m *MemoryStore) StorageCopyJobsFinishedSince(_ context.Context, since time.Time) ([]StorageJob, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]StorageJob, 0)
	for _, j := range m.storageJobs {
		if j.Kind != StorageJobCopy || j.StartedAt == nil || j.FinishedAt == nil || j.FinishedAt.Before(since) {
			continue
		}
		started, finished := *j.StartedAt, *j.FinishedAt
		out = append(out, StorageJob{
			ID: j.ID, Kind: j.Kind, State: j.State, SourceServerID: j.SourceServerID, TargetServerID: j.TargetServerID,
			CreatedAt: j.CreatedAt, StartedAt: &started, FinishedAt: &finished,
		})
	}
	slices.SortFunc(out, func(a, b StorageJob) int {
		if c := a.FinishedAt.Compare(*b.FinishedAt); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	return out, nil
}

// UpsertTransferCapabilities mirrors the SQL foreign key: an unknown server
// is ErrNotFound and stores nothing.
func (m *MemoryStore) UpsertTransferCapabilities(_ context.Context, serverID string, storageJSON, installJSON, mirrorJSON, mirrorClientJSON *string, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.servers[serverID]; !ok {
		return storeerr.ErrNotFound
	}
	c := m.transferCaps[serverID]
	c.ServerID = serverID
	if storageJSON != nil {
		c.StorageJSON = *storageJSON
	}
	if installJSON != nil {
		c.InstallJSON = *installJSON
	}
	if mirrorJSON != nil {
		c.MirrorJSON = *mirrorJSON
	}
	if mirrorClientJSON != nil {
		c.MirrorClientJSON = *mirrorClientJSON
	}
	c.UpdatedAt = at
	m.transferCaps[serverID] = c
	return nil
}

func (m *MemoryStore) TransferCapabilities(_ context.Context, serverID string) (TransferCapabilities, bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	c, ok := m.transferCaps[serverID]
	return c, ok, nil
}

// deleteStorageForServerLocked mirrors the ON DELETE CASCADE of
// storage_packages (and its files) and server_transfer_capabilities. Jobs have
// no foreign key and stay as history.
func (m *MemoryStore) deleteStorageForServerLocked(serverID string) {
	for id, p := range m.storagePackages {
		if p.ServerID == serverID {
			delete(m.storagePackages, id)
			delete(m.storageContents, id)
		}
	}
	delete(m.transferCaps, serverID)
	for id, src := range m.githubSources {
		if src.ServerID == serverID {
			delete(m.githubSources, id)
		}
	}
}

// ReplaceInstalledPackages mirrors the SQL transaction: the server's rows
// become exactly pkgs (a repeated install job id keeps the last row; an empty
// target is stored as native, times in UTC).
func (m *MemoryStore) ReplaceInstalledPackages(_ context.Context, serverID string, pkgs []InstalledPackage) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.servers[serverID]; !ok {
		return storeerr.ErrNotFound
	}
	next := make(map[string]InstalledPackage, len(pkgs))
	for _, p := range pkgs {
		p.ServerID = serverID
		p.InstalledAt = p.InstalledAt.UTC()
		p.Target = StorageJobInstallTarget(p.Target)
		if p.VerifiedAt != nil {
			at := p.VerifiedAt.UTC()
			p.VerifiedAt = &at
		}
		p.Dependencies = cloneDependencies(p.Dependencies)
		next[p.InstallJobID] = p
	}
	m.installedPackages[serverID] = next
	return nil
}

// InstalledPackages lists serverID's inventory in SortInstalledPackages order.
func (m *MemoryStore) InstalledPackages(_ context.Context, serverID string) ([]InstalledPackage, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]InstalledPackage, 0, len(m.installedPackages[serverID]))
	for _, p := range m.installedPackages[serverID] {
		if p.VerifiedAt != nil {
			at := *p.VerifiedAt // the caller must not alias the stored time
			p.VerifiedAt = &at
		}
		p.Dependencies = cloneDependencies(p.Dependencies)
		out = append(out, p)
	}
	SortInstalledPackages(out)
	return out, nil
}

// cloneDependencies copies a dependency list (nil for none), so neither the
// caller nor a reader aliases the stored one.
func cloneDependencies(d []InstalledDependency) []InstalledDependency {
	if len(d) == 0 {
		return nil
	}
	return slices.Clone(d)
}
