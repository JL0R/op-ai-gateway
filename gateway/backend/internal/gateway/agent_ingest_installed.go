// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"log/slog"
	"math"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/routing"
	"strings"
	"sync"
	"time"
)

// Bounds of the installed-package delta one sample may carry.
const (
	maxInstalledPackagesPerSample = 4096
	maxInstalledPathBytes         = 4096
	installedDigestHexLen         = 64
)

// agentInstalledPackage is one entry of the telemetry sample's
// installed_packages field (mirrors the agent's sample.InstalledPackage; the
// gateway does not import the agent module). JobID is the copy job that
// installed the package, the ledger key.
type agentInstalledPackage struct {
	JobID       string    `json:"job_id"`
	PackageID   string    `json:"package_id"`
	Kind        string    `json:"kind"`
	Category    string    `json:"category"`
	Name        string    `json:"name"`
	Version     string    `json:"version"`
	Variant     string    `json:"variant"`
	Digest      string    `json:"digest"`
	Path        string    `json:"path"`
	Files       int       `json:"files"`
	Bytes       int64     `json:"bytes"`
	InstalledAt time.Time `json:"installed_at"`
	// Target is "native" or "wsl:<distro>"; absent from older agents, which
	// install natively only.
	Target string `json:"target"`
	// SnapshotDigest is the snapshot digest the agent recomputed from the tree
	// on disk; empty for a package without a snapshot, before its first
	// re-verification, or after a failed WSL check.
	SnapshotDigest string `json:"snapshot_digest"`
	// Verification is a snapshot package's last verification result; nil
	// without one.
	Verification *agentInstalledVerification `json:"verification"`
	// Shared marks a shared package, AsDependency one installed only for a
	// dependant; Dependencies are the shared packages the package depends
	// on, by key and digest. Absent from agents that do not declare
	// storage_shared_packages.
	Shared       bool                          `json:"shared"`
	AsDependency bool                          `json:"as_dependency"`
	Dependencies []routing.InstalledDependency `json:"dependencies"`
}

// maxInstalledDependencies bounds the dependencies of one reported package
// (the catalog's cap).
const maxInstalledDependencies = 32

// agentInstalledVerification mirrors the agent's sample.Verification: State
// ok or failed, the allowlisted failure Class (only with failed) and At, since
// when this result holds (not the time of the last check).
type agentInstalledVerification struct {
	State string    `json:"state"`
	Class string    `json:"class"`
	At    time.Time `json:"at"`
}

// sanitizeInstalledPackages turns the reported entries into inventory rows. A
// list longer than maxInstalledPackagesPerSample is rejected as a whole (nil,
// false). An entry is dropped when its job id, package id, name, version or
// category is not a safe segment (as in the storage catalog), its kind is
// neither binary nor model, its digest or a non-empty snapshot digest is not
// 64 lowercase hex characters, its target is neither native nor
// wsl:<distro>, its verification is malformed (an unknown state, a class
// outside the allowlist, a class with ok, or no time), its path is not
// absolute for its target (POSIX, drive letter or UNC natively, POSIX only in
// a WSL distro) or too long, its shared-package fields are malformed
// (validInstalledSharedFields), or its job id repeats an earlier one (the stores
// themselves keep the last row of a repeated id; ingest never relies on
// that). Dropped entries are not logged, as before. A missing target becomes
// native, a negative count or size 0, a file count above int32 (the column is
// integer on Postgres) is clamped, a missing install time becomes the
// sample's.
func sanitizeInstalledPackages(in []agentInstalledPackage, serverID string, now time.Time) ([]routing.InstalledPackage, bool) {
	if len(in) > maxInstalledPackagesPerSample {
		return nil, false
	}
	out := make([]routing.InstalledPackage, 0, len(in))
	seen := make(map[string]struct{}, len(in))
	for _, p := range in {
		if !validInstalledPackage(p) {
			continue
		}
		if _, dup := seen[p.JobID]; dup {
			continue
		}
		seen[p.JobID] = struct{}{}
		at := p.InstalledAt.UTC()
		if p.InstalledAt.IsZero() {
			at = now.UTC()
		}
		row := routing.InstalledPackage{
			ServerID: serverID, InstallJobID: p.JobID, PackageID: p.PackageID, Kind: p.Kind, Category: p.Category,
			Name: p.Name, Version: p.Version, Variant: p.Variant, Digest: p.Digest, Path: p.Path,
			Files: min(max(p.Files, 0), math.MaxInt32), Bytes: max(p.Bytes, 0), InstalledAt: at,
			Target: routing.StorageJobInstallTarget(p.Target), SnapshotDigest: p.SnapshotDigest,
			Shared: p.Shared, AsDependency: p.AsDependency, Dependencies: p.Dependencies,
		}
		if v := p.Verification; v != nil {
			verifiedAt := v.At.UTC()
			row.VerificationState, row.VerificationClass, row.VerifiedAt = v.State, v.Class, &verifiedAt
		}
		out = append(out, row)
	}
	return out, true
}

// validInstalledPackage reports whether p is an entry the inventory keeps:
// well-formed coordinates (validInstalledCoords) and a well-formed witness
// (validInstalledWitness).
func validInstalledPackage(p agentInstalledPackage) bool {
	return validInstalledCoords(p) && validInstalledWitness(p)
}

// validInstalledCoords reports whether p's identity is well-formed: a safe
// job id and name, an optional safe package id and version, a variant that is
// empty or a safe segment other than the reserved "_" (on a model only under
// a version, as the agent's paths require), an optional valid category and a
// known kind.
func validInstalledCoords(p agentInstalledPackage) bool {
	if !routing.ValidStorageSegment(p.JobID) || !routing.ValidStorageSegment(p.Name) {
		return false
	}
	if p.PackageID != "" && !routing.ValidStorageSegment(p.PackageID) {
		return false
	}
	if p.Version != "" && !routing.ValidStorageSegment(p.Version) {
		return false
	}
	if p.Variant != "" && (p.Variant == "_" || !routing.ValidStorageSegment(p.Variant)) {
		return false
	}
	if p.Category != "" && !routing.ValidStorageCategory(p.Category) {
		return false
	}
	switch p.Kind {
	case routing.StorageKindBinary:
		return true
	case routing.StorageKindModel:
		return p.Variant == "" || p.Version != ""
	}
	return false
}

// validInstalledWitness reports whether what p reports about its content is
// well-formed: 64-hex digests, a verification result from the allowlist with
// its time, a known install target with valid shared-package fields, and an
// absolute path of that target.
func validInstalledWitness(p agentInstalledPackage) bool {
	if !installedHexDigest(p.Digest) || (p.SnapshotDigest != "" && !installedHexDigest(p.SnapshotDigest)) {
		return false
	}
	if v := p.Verification; v != nil && (!routing.ValidInstalledVerification(v.State, v.Class) || v.At.IsZero()) {
		return false
	}
	target := routing.StorageJobInstallTarget(p.Target)
	if !portal.ValidCopyTarget(target) || !validInstalledSharedFields(p, target) {
		return false
	}
	return absoluteReportedPath(p.Path, target)
}

// validInstalledSharedFields reports whether p's shared-package fields are
// well-formed: none of them outside the native target (the agent installs
// shared packages and dependants natively only), as_dependency only on a
// shared package, no dependencies on a shared package, and at most
// maxInstalledDependencies distinct references, each valid
// (validInstalledDependency): the agent ledger's own rules.
func validInstalledSharedFields(p agentInstalledPackage, target string) bool {
	if !p.Shared && !p.AsDependency && len(p.Dependencies) == 0 {
		return true
	}
	if target != routing.StorageInstallTargetNative || (p.AsDependency && !p.Shared) ||
		(p.Shared && len(p.Dependencies) > 0) || len(p.Dependencies) > maxInstalledDependencies {
		return false
	}
	seen := make(map[routing.InstalledDependency]struct{}, len(p.Dependencies))
	for _, d := range p.Dependencies {
		if _, dup := seen[d]; dup || !validInstalledDependency(d) {
			return false
		}
		seen[d] = struct{}{}
	}
	return true
}

// validInstalledDependency reports whether d is a reference the agent's
// ledger accepts: a known kind, a safe name, a 64-hex-digit digest and a
// variant that is empty or a safe segment other than the reserved "_"; a
// binary has no category and a version, a model a valid category and, under
// a variant, a version.
func validInstalledDependency(d routing.InstalledDependency) bool {
	if !routing.ValidStorageSegment(d.Name) || !installedHexDigest(d.Digest) ||
		(d.Variant != "" && (d.Variant == "_" || !routing.ValidStorageSegment(d.Variant))) {
		return false
	}
	switch d.Kind {
	case routing.StorageKindBinary:
		return d.Category == "" && routing.ValidStorageSegment(d.Version)
	case routing.StorageKindModel:
		if d.Version == "" {
			return d.Variant == "" && routing.ValidStorageCategory(d.Category)
		}
		return routing.ValidStorageSegment(d.Version) && routing.ValidStorageCategory(d.Category)
	}
	return false
}

// installedHexDigest reports whether d is 64 lowercase hex characters.
func installedHexDigest(d string) bool {
	return len(d) == installedDigestHexLen && strings.Trim(d, "0123456789abcdef") == ""
}

// absoluteReportedPath reports whether p is an absolute path of target,
// without NUL and at most maxInstalledPathBytes: natively the agent's host
// path, POSIX ("/..."), a drive letter ("C:\..." or "C:/...") or UNC
// ("\\host\..."); in a WSL distro a POSIX path only.
func absoluteReportedPath(p, target string) bool {
	if p == "" || len(p) > maxInstalledPathBytes || strings.ContainsRune(p, 0) {
		return false
	}
	if target != routing.StorageInstallTargetNative {
		return p[0] == '/'
	}
	switch {
	case p[0] == '/':
		return true
	case strings.HasPrefix(p, `\\`):
		return len(p) > 2
	case len(p) >= 3 && p[1] == ':' && (p[2] == '\\' || p[2] == '/'):
		c := p[0] | 0x20
		return c >= 'a' && c <= 'z'
	}
	return false
}

// writeBackInstalledPackages replaces the server's installed-package inventory
// with the sample's list. Same three states as the binaries delta: absent keeps
// the stored inventory, an empty array records "none installed". Best-effort: a
// store failure or an oversized list is logged and never rejects the sample.
// A stored inventory is noted with the portal (its time decides whether the
// retention of GitHub sources may trust it). The replace and the note run
// under the server's installedWrite lock, and a report received before the
// newest stored one is dropped: otherwise older rows could land behind a
// newer report time and retention would trust an inventory that misses a
// package. now is the receive time with its monotonic reading, so the order
// survives a wall-clock step; it holds within one gateway process (the
// marks are not persisted).
func (s *Server) writeBackInstalledPackages(ctx context.Context, serverID string, reported *[]agentInstalledPackage, now time.Time) {
	if reported == nil || s.Routes == nil {
		return
	}
	rows, ok := sanitizeInstalledPackages(*reported, serverID, now)
	if !ok {
		slog.Debug("agent telemetry: oversized installed packages list ignored", "server_id", serverID)
		return
	}
	w := s.lockInstalledWrite(serverID)
	defer w.mu.Unlock()
	if now.Before(w.at) {
		slog.Debug("agent telemetry: installed packages older than the stored inventory ignored", "server_id", serverID)
		return
	}
	if err := s.Routes.ReplaceInstalledPackages(ctx, serverID, rows); err != nil {
		slog.Warn("agent installed packages write failed", "server_id", serverID, "err", err)
		return
	}
	w.at = now
	// The retention of GitHub sources trusts only an inventory it knows to
	// be fresh.
	if s.Portal != nil {
		s.Portal.NoteInstalledPackagesReported(serverID, now)
	}
}

// installedWrite is one AI server's inventory write lock and the receive
// time (with its monotonic reading) of its newest stored inventory (zero
// before the first in this process).
type installedWrite struct {
	mu sync.Mutex
	at time.Time
}

// lockInstalledWrite returns serverID's installedWrite, locked.
func (s *Server) lockInstalledWrite(serverID string) *installedWrite {
	s.installedWritesMu.Lock()
	if s.installedWrites == nil {
		s.installedWrites = map[string]*installedWrite{}
	}
	w := s.installedWrites[serverID]
	if w == nil {
		w = &installedWrite{}
		s.installedWrites[serverID] = w
	}
	s.installedWritesMu.Unlock()
	w.mu.Lock()
	return w
}
