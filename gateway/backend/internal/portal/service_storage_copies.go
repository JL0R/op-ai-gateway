// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Disk-telemetry directory kinds of a copy target's install directories.
const (
	storageDirInstallBinaries = "install_binaries"
	storageDirInstallModels   = "install_models"
)

// maxCopyTargets bounds the targets of one CreateCopyJobs call.
const maxCopyTargets = 32

// Reason codes of a target that cannot take a copy (CopyTargetDTO.Reason and
// CopyJobResultDTO.ErrorCode).
const (
	CopyReasonTargetNotConfigured = "copy.target_not_configured"
	CopyReasonKindNotConfigured   = "copy.kind_not_configured"
	CopyReasonNoNetworkPath       = "copy.no_network_path"
	CopyReasonSpaceUnknown        = "copy.space_unknown"
	CopyReasonSpaceInsufficient   = "copy.space_insufficient"
	CopyReasonAlreadyRunning      = "copy.already_running"
	// CopyReasonAlreadyPresent: the target already has this exact package
	// installed (same coordinates and digest). CopyReasonCollision: it has a
	// different package at the same kind, category, name and version. Both
	// only for a target that declares runtime_installed_binaries.
	CopyReasonAlreadyPresent = "copy.already_present"
	CopyReasonCollision      = "copy.collision"
	// CopyReasonInstalledEarlier: the target holds this very catalog package
	// as an earlier content of it (the package's files were replaced since,
	// e.g. by an extract into a shared package). Nothing is copied over it and
	// it is no collision.
	CopyReasonInstalledEarlier = "copy.installed_earlier"
	// CopyReasonPlatformMismatch: the package's platform is not the
	// target's (a legacy binary without a platform is offered to native
	// targets only, with a warning). CopyReasonHelperUnavailable: a WSL
	// target whose install helper is not usable (only ok, or stopped after a
	// last run that was ok, may take a copy; the copy then starts the
	// distro). CopyReasonScriptsUnsupported: a script package for an agent
	// that does not declare install_scripts. CopyReasonScriptsNotAllowed:
	// the target's script opt-in is off.
	CopyReasonPlatformMismatch   = "copy.platform_mismatch"
	CopyReasonHelperUnavailable  = "copy.helper_unavailable"
	CopyReasonScriptsUnsupported = "copy.scripts_unsupported"
	CopyReasonScriptsNotAllowed  = "copy.scripts_not_allowed"
	// CopyReasonAgentTooOld: a package with a variant, a versioned model or a
	// binary whose platform is not from a descriptor, for an agent that does
	// not declare storage_versions (needsStorageVersions).
	CopyReasonAgentTooOld = "copy.agent_too_old"
	// CopyReasonDependenciesUnsupported: a shared package, or a package with
	// dependencies, onto a WSL target (shared packages are native only).
	// CopyReasonDependencyFailed: the copy job of a dependency failed or was
	// cancelled, so the dependant's job fails with it.
	CopyReasonDependenciesUnsupported = "copy.dependencies_unsupported"
	CopyReasonDependencyFailed        = "copy.dependency_failed"
	// copyResultServerNotFound is the result code of a target the caller may
	// not copy onto (or that does not exist or lacks the role the copy
	// needs: workload for an image, else ai).
	copyResultServerNotFound = "server.not_found"
	// CopyResultFailed is the result code of a target whose job could not be
	// written (a store error); targets queued before it are kept.
	CopyResultFailed = "storage.copy_failed"
)

var (
	// ErrStoragePackageNotReady is a copy of a package that is not ready
	// (ingesting, failed, deleting or missing).
	ErrStoragePackageNotReady = errors.New("storage.package_not_ready")
	// ErrStorageCopyInvalid is a copy request that fails validation; the
	// wrapped message names the field.
	ErrStorageCopyInvalid = errors.New("storage.copy_invalid")
	// errCopyNoNetworkPath is a source/target pair without an allowed path.
	errCopyNoNetworkPath = errors.New("copy: no network path")
	// errImageCopyNotHere is a storage catalog copy of an image package:
	// images go to workload servers through WorkloadImageRollout only.
	errImageCopyNotHere = fmt.Errorf("%w: images are rolled out from the Workload images view", ErrStorageCopyInvalid)
)

func storageCopyInvalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrStorageCopyInvalid, fmt.Sprintf(format, args...))
}

// copyPath is how a target reaches a storage server's listener for one copy:
// the dial Host and Port (the listener's reported listen_port), whether the
// listener serves TLS and the name its certificate is verified against
// (ServerName, TLS only), the addresses the target will connect from
// (RequesterAddrs, which the listener checks) and whether it is a NetBird
// mesh path.
type copyPath struct {
	Host           string
	Port           int
	TLS            bool
	ServerName     string
	RequesterAddrs []string
	Mesh           bool
}

// copyNetworkPath decides the path of a copy from src (storage server) to dst
// (AI server). Mesh comes first: both servers NetBird-enabled with a tracking
// group and a known mesh address (the cluster rule, netbirdMeshReady). Else
// the LAN: the source's effective LAN address, the requester being the
// target's identity addresses, and only when the listener serves TLS or both
// sides are loopback. Anything else is errCopyNoNetworkPath.
func (s *Service) copyNetworkPath(ctx context.Context, src, dst routing.AIServer) (copyPath, error) {
	st, err := s.storageStatusErr(ctx, src)
	if err != nil {
		return copyPath{}, err
	}
	if storageListenerReachable(st) != nil {
		return copyPath{}, errCopyNoNetworkPath
	}
	p := copyPath{Port: st.ListenPort, TLS: st.TLS}
	if netbirdMeshReady(src) && netbirdMeshReady(dst) {
		p.Host, p.RequesterAddrs, p.Mesh = src.NetbirdIP, []string{dst.NetbirdIP}, true
	} else if !fillLANCopyPath(&p, src, dst) {
		return copyPath{}, errCopyNoNetworkPath
	}
	if p.TLS {
		cert, err := s.agentCertRow(ctx, src.ID)
		if errors.Is(err, ErrCertificateNotFound) {
			return copyPath{}, errCopyNoNetworkPath
		}
		if err != nil {
			return copyPath{}, err
		}
		p.ServerName = cert.Domain
	}
	return p, nil
}

// fillLANCopyPath sets the host and requester addresses of p from the LAN and
// reports whether the path is usable: it needs a host and requester addresses,
// and without TLS both sides must be loopback.
func fillLANCopyPath(p *copyPath, src, dst routing.AIServer) bool {
	res := LANResolutionOf(src)
	switch {
	case res.Address != "":
		p.Host = res.Address
	case res.Source == LANSourceDomain:
		p.Host = strings.TrimSpace(src.Domain)
	}
	p.RequesterAddrs = slices.Clone(LANResolutionOf(dst).IdentityIPs)
	if p.Host == "" || len(p.RequesterAddrs) == 0 {
		return false
	}
	return p.TLS || (loopbackHost(p.Host) && !slices.ContainsFunc(p.RequesterAddrs, func(a string) bool { return !loopbackHost(a) }))
}

// loopbackHost reports whether host is a loopback IP literal.
func loopbackHost(host string) bool {
	addr, err := netip.ParseAddr(host)
	return err == nil && addr.Unmap().IsLoopback()
}

// CopyTargetDTO is one copy target (an AI server the caller manages, and
// native or one of its WSL distros) and whether a package can be copied
// there. Reason (when not Eligible) is a Copy* reason code. Fits, FreeBytes
// and RequiredBytes are set once the space was judged (a WSL target whose
// space is not reported is eligible without Fits: its agent reserves the
// space at admission). TargetLabel is "native" or the distro name, Platform
// the target's package platform, and PlatformWarning marks a legacy binary
// (no platform) offered natively. DistroStopped marks a WSL target whose
// distro is stopped while its helper was ok when it last ran: a copy there
// starts the distro. Keep marks an eligible copy of a shared package the
// target holds, or is installing, only as a dependency (same key and
// digest): the copy transfers nothing new and keeps the package installed
// after its last dependant is gone (copyVerdict).
type CopyTargetDTO struct {
	ServerID        string `json:"server_id"`
	Name            string `json:"name"`
	Target          string `json:"target"`
	TargetLabel     string `json:"target_label"`
	Platform        string `json:"platform"`
	PlatformWarning bool   `json:"platform_warning"`
	Eligible        bool   `json:"eligible"`
	Reason          string `json:"reason,omitempty"`
	Fits            *bool  `json:"fits,omitempty"`
	FreeBytes       int64  `json:"free_bytes,omitempty"`
	RequiredBytes   int64  `json:"required_bytes,omitempty"`
	DistroStopped   bool   `json:"distro_stopped,omitempty"`
	Keep            bool   `json:"keep,omitempty"`
}

// CopyTargetRef names one copy target: an AI server and native (also when
// empty) or wsl:<distro>.
type CopyTargetRef struct {
	ServerID string `json:"server_id"`
	Target   string `json:"target"`
}

// CreateCopyJobsRequest names the copy targets (1 to 32, distinct): Targets,
// or the older TargetServerIDs, which copy natively. Both at once is invalid.
type CreateCopyJobsRequest struct {
	Targets         []CopyTargetRef `json:"targets,omitempty"`
	TargetServerIDs []string        `json:"target_server_ids,omitempty"`
}

// CopyJobResultDTO is the outcome for one target: the queued job, or the
// reason code it was refused with.
type CopyJobResultDTO struct {
	TargetServerID string         `json:"target_server_id"`
	Target         string         `json:"target"`
	Job            *StorageJobDTO `json:"job,omitempty"`
	ErrorCode      string         `json:"error_code,omitempty"`
}

// copyTargetWSLPrefix starts the name of a WSL copy target, wsl:<distro>.
const copyTargetWSLPrefix = "wsl:"

// wslDistroName is the distro rule of a WSL copy target (the agent's).
var wslDistroName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// ValidCopyTarget reports whether t names a copy target: native or
// wsl:<distro>.
func ValidCopyTarget(t string) bool {
	if t == routing.StorageInstallTargetNative {
		return true
	}
	d, ok := strings.CutPrefix(t, copyTargetWSLPrefix)
	return ok && wslDistroName.MatchString(d)
}

// ValidPackagePlatform reports whether p is one of the package platforms.
func ValidPackagePlatform(p string) bool {
	return slices.Contains(descriptorPlatforms, p)
}

// copyTargetLabel is the display name of a copy target: native, or the
// distro of a WSL target.
func copyTargetLabel(target string) string {
	if d, ok := strings.CutPrefix(target, copyTargetWSLPrefix); ok {
		return d
	}
	return routing.StorageInstallTargetNative
}

// wslHelperUsable reports whether a WSL target may take a copy: its helper
// answered ok, or the distro is stopped and its helper was ok when it last
// ran (the copy may start the distro).
func wslHelperUsable(row InstallTarget) bool {
	return row.Helper == "ok" || (row.Helper == "stopped" && row.LastStatus == "ok")
}

// copyTargetView is what a copy verdict knows of one AI server's copy-target
// role: the declared features and the stored install capabilities (zero when
// none were reported or they cannot be read).
type copyTargetView struct {
	declared, scripts, wsl, versions, shared bool
	caps                                     InstallCaps
}

// copyTargetView reads dst's features and install capabilities. A read error
// counts as no capabilities.
func (s *Service) copyTargetView(ctx context.Context, dst routing.AIServer) copyTargetView {
	var v copyTargetView
	if f := s.agentFeatures; f != nil {
		v.declared = f.Has(dst.ID, AgentFeatureStorageTarget)
		v.scripts = f.Has(dst.ID, AgentFeatureInstallScripts)
		v.wsl = f.Has(dst.ID, AgentFeatureInstallWSLTargets)
		v.versions = f.Has(dst.ID, AgentFeatureStorageVersions)
		v.shared = f.Has(dst.ID, AgentFeatureSharedPackages)
	}
	caps, ok, err := s.routes.TransferCapabilities(ctx, dst.ID)
	if err != nil {
		// The error is not logged: it may carry store details beyond the id.
		slog.Warn("copy target: capabilities read failed", "server_id", dst.ID)
		return v
	}
	if ok && caps.InstallJSON != "" && json.Unmarshal([]byte(caps.InstallJSON), &v.caps) != nil {
		v.caps = InstallCaps{}
	}
	return v
}

// targets lists the copy targets of the view: native, then every WSL row of
// an agent that declares install_wsl_targets.
func (v copyTargetView) targets() []string {
	out := []string{routing.StorageInstallTargetNative}
	if !v.wsl {
		return out
	}
	for _, r := range v.caps.Targets {
		if strings.HasPrefix(r.Target, copyTargetWSLPrefix) {
			out = append(out, r.Target)
		}
	}
	return out
}

// row is the capability row of target: native from the top-level platform
// and script opt-in, a WSL target from its reported row (only for an agent
// that declares install_wsl_targets).
func (v copyTargetView) row(target string) (InstallTarget, bool) {
	if target == routing.StorageInstallTargetNative {
		return InstallTarget{Target: target, Platform: v.caps.Platform, AllowScripts: v.caps.AllowScripts}, true
	}
	if !v.wsl {
		return InstallTarget{}, false
	}
	for _, r := range v.caps.Targets {
		if r.Target == target {
			return r, true
		}
	}
	return InstallTarget{}, false
}

// copyPackage is the package of a copy request with its descriptor, parsed
// once per request (nil for a legacy package and a model).
type copyPackage struct {
	routing.StoragePackage
	desc *storageDescriptor
}

// copySource authorizes the catalog read of the source and loads the ready
// package: ErrServerNotFound for an invisible source,
// routing.ErrStoragePackageNotFound for another server's package,
// ErrStoragePackageNotReady for any state but ready and for a package whose
// manifest or descriptor is unusable (copyDescriptorOf).
func (s *Service) copySource(ctx context.Context, principal auth.Token, storageID, packageID string) (routing.AIServer, copyPackage, error) {
	src, _, err := s.authorizeStorageCatalog(ctx, principal, storageID)
	if err != nil {
		return routing.AIServer{}, copyPackage{}, err
	}
	pkg, err := s.routes.StoragePackage(ctx, packageID)
	if err != nil {
		return routing.AIServer{}, copyPackage{}, err
	}
	if pkg.ServerID != src.ID {
		return routing.AIServer{}, copyPackage{}, routing.ErrStoragePackageNotFound
	}
	desc, descOK := copyDescriptorOf(pkg)
	if pkg.State != routing.StoragePackageReady || !copyManifestUsable(pkg) || !descOK {
		return routing.AIServer{}, copyPackage{}, ErrStoragePackageNotReady
	}
	return src, copyPackage{StoragePackage: pkg, desc: desc}, nil
}

// copyDescriptorOf parses pkg's stored op-package.json: nil for none. A
// stored descriptor that no longer parses (it was validated at ingest, so
// only a changed parser or a damaged row gets here) is not usable: the
// package is refused for copying like one with an unusable manifest
// (ErrStoragePackageNotReady), failing closed, so it can never be copied as a
// legacy package past the script gates.
func copyDescriptorOf(pkg routing.StoragePackage) (*storageDescriptor, bool) {
	if pkg.DescriptorJSON == "" {
		return nil, true
	}
	d, err := parseStorageDescriptor([]byte(pkg.DescriptorJSON))
	if err != nil {
		return nil, false
	}
	return &d, true
}

// copyManifestUsable reports whether pkg can be copied: a binary needs a
// parseable entries manifest (the target's copy entry is built from the
// snapshot, which must never lack it). An unusable one is treated as not
// ready, for the whole call.
func copyManifestUsable(pkg routing.StoragePackage) bool {
	return pkg.Kind != routing.StorageKindBinary || json.Valid([]byte(pkg.EntriesJSON))
}

// copyRequiredBytes is what a target's volume must hold for pkg: the archive
// and its unpacked tree plus the safety margin.
func copyRequiredBytes(pkg routing.StoragePackage) int64 {
	need := pkg.SizeBytes + pkg.UnpackedBytes
	return need + storageSafetyMargin(need)
}

// CopyTargets lists every copy target of the AI servers the caller manages
// (one row per server and target: native, and each WSL distro of an agent
// that declares install_wsl_targets) with whether pkg can be copied there
// from the storage server. The source must be catalog visible to the caller.
func (s *Service) CopyTargets(ctx context.Context, principal auth.Token, storageID, packageID string) ([]CopyTargetDTO, error) {
	src, pkg, err := s.copySource(ctx, principal, storageID, packageID)
	if err != nil {
		return nil, err
	}
	if pkg.Kind == routing.StorageKindImage {
		return nil, errImageCopyNotHere
	}
	list, err := s.ListServers(ctx, principal)
	if err != nil {
		return nil, err
	}
	active, err := s.routes.ActiveStorageJobs(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]CopyTargetDTO, 0, len(list.Data))
	for _, d := range list.Data {
		if d.ID == src.ID {
			continue
		}
		dst, err := s.authorizeServer(ctx, principal, d.ID)
		if errors.Is(err, ErrServerNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		view := s.copyTargetView(ctx, dst)
		for _, target := range view.targets() {
			dto, err := s.copyVerdict(ctx, src, dst, view, target, pkg, active)
			if err != nil {
				return nil, err
			}
			dto.ServerID, dto.Name = dst.ID, dst.Name
			out = append(out, dto)
		}
	}
	return out, nil
}

// copyVerdict judges one copy target of dst (view is dst's); the returned DTO
// lacks ServerID and Name. An error is a store failure, never a verdict.
func (s *Service) copyVerdict(ctx context.Context, src, dst routing.AIServer, view copyTargetView, target string, pkg copyPackage, active []routing.StorageJob) (CopyTargetDTO, error) {
	dto := CopyTargetDTO{Target: target, TargetLabel: copyTargetLabel(target)}
	refuse := func(reason string) (CopyTargetDTO, error) {
		dto.Reason = reason
		return dto, nil
	}
	caps := view.caps
	if !view.declared || (!caps.BinariesDir && !caps.ModelsDir) {
		return refuse(CopyReasonTargetNotConfigured)
	}
	// A WSL copy stages on the native side, so it needs the native install
	// directory of its kind too.
	dirKind, hasDir := storageDirInstallModels, caps.ModelsDir
	if pkg.Kind == routing.StorageKindBinary {
		dirKind, hasDir = storageDirInstallBinaries, caps.BinariesDir
	}
	if !hasDir {
		return refuse(CopyReasonKindNotConfigured)
	}
	row, ok := view.row(target)
	if !ok {
		return refuse(CopyReasonTargetNotConfigured)
	}
	dto.Platform = row.Platform
	dto.DistroStopped = target != routing.StorageInstallTargetNative && row.Helper == "stopped" && wslHelperUsable(row)
	if reason := copyPackageVerdict(view, row, pkg, &dto); reason != "" {
		return refuse(reason)
	}
	// Authorization came first (the caller), then the configuration above; the
	// installed inventory is judged before a running copy, the network path and
	// the space, since none of those can make a present package copyable.
	reason, keep, err := s.installedCopyVerdict(ctx, dst, target, pkg.StoragePackage)
	if err != nil {
		return CopyTargetDTO{}, err
	} else if reason != "" {
		return refuse(reason)
	}
	blocking, depJobs := activeCopies(active, pkg.ID, dst.ID, target)
	if blocking {
		return refuse(CopyReasonAlreadyRunning)
	}
	keep = keep || len(depJobs) > 0
	if _, err := s.copyNetworkPath(ctx, src, dst); errors.Is(err, errCopyNoNetworkPath) {
		return refuse(CopyReasonNoNetworkPath)
	} else if err != nil {
		return CopyTargetDTO{}, err
	}
	if keep {
		// Nothing new lands on the target: no space is needed.
		dto.Eligible, dto.Keep = true, true
		return dto, nil
	}
	dto.RequiredBytes = copyRequiredBytes(pkg.StoragePackage)
	return s.copyTargetSpaceVerdict(ctx, dto, dst.ID, target, row, dirKind)
}

// copyTargetSpaceVerdict is copyVerdict's last step: the space check of the
// target (dto carries RequiredBytes). A WSL target is judged by its row's
// free bytes, a native one by the newest disk-free sample of the install
// directory dirKind. An error is a store failure, never a verdict.
func (s *Service) copyTargetSpaceVerdict(ctx context.Context, dto CopyTargetDTO, dstID, target string, row InstallTarget, dirKind string) (CopyTargetDTO, error) {
	if target != routing.StorageInstallTargetNative {
		// A WSL root's space comes from its last ok statfs; without one the
		// check is skipped (the agent reserves at admission and fails closed).
		if row.FreeBytes == nil {
			dto.Eligible = true
			return dto, nil
		}
		return copySpaceVerdict(dto, *row.FreeBytes), nil
	}
	free, known, err := s.newestDiskFree(ctx, dstID, dirKind)
	if err != nil {
		return CopyTargetDTO{}, err
	}
	if !known {
		dto.Reason = CopyReasonSpaceUnknown
		return dto, nil
	}
	return copySpaceVerdict(dto, free), nil
}

// copySpaceVerdict judges dto.RequiredBytes against the free bytes.
func copySpaceVerdict(dto CopyTargetDTO, free uint64) CopyTargetDTO {
	fits := free >= uint64(dto.RequiredBytes)
	dto.Fits, dto.FreeBytes = &fits, int64(min(free, uint64(1)<<62))
	if !fits {
		dto.Reason = CopyReasonSpaceInsufficient
		return dto
	}
	dto.Eligible = true
	return dto
}

// copyPackageVerdict judges pkg against one target row: a WSL helper that is
// not usable, then for a binary its descriptor. It returns the reason code, ""
// when the package may go there.
//
//   - A legacy binary (no descriptor) goes natively only, with
//     dto.PlatformWarning.
//   - A script package needs an agent that declares install_scripts (checked
//     first: an agent without it installs the archive and never runs the
//     script), the target's platform, and its script opt-in.
//   - A script-less descriptor package needs the target's platform, except
//     natively on a target that reports none (an agent before 0.29, or a host
//     that is none of the platforms): it is offered with dto.PlatformWarning,
//     like a legacy package. Such an agent installs it as a plain archive and
//     does not enforce the descriptor's entry-point limit.
func copyPackageVerdict(view copyTargetView, row InstallTarget, pkg copyPackage, dto *CopyTargetDTO) string {
	native := row.Target == routing.StorageInstallTargetNative
	if !native && !wslHelperUsable(row) {
		return CopyReasonHelperUnavailable
	}
	if reason := featureVerdict(view, native, pkg); reason != "" {
		return reason
	}
	if pkg.Kind != routing.StorageKindBinary {
		return ""
	}
	d := pkg.desc
	if d == nil {
		return noDescriptorPlatformVerdict(native, row, pkg, dto)
	}
	scripted := d.InstallScript != ""
	if scripted && !view.scripts {
		return CopyReasonScriptsUnsupported
	}
	if d.Platform != row.Platform {
		if !native || row.Platform != "" || scripted {
			return CopyReasonPlatformMismatch
		}
		dto.PlatformWarning = true
	}
	if scripted && !row.AllowScripts {
		return CopyReasonScriptsNotAllowed
	}
	return ""
}

// featureVerdict judges whether the target's agent can take pkg at all: a
// shared package or a dependant goes natively only and needs
// storage_shared_packages; a package at a path only storage_versions can
// represent needs that feature. It returns the reason code, "" when the agent
// can.
func featureVerdict(view copyTargetView, native bool, pkg copyPackage) string {
	if needsSharedPackages(pkg.StoragePackage) {
		if !native {
			return CopyReasonDependenciesUnsupported
		}
		if !view.shared {
			return CopyReasonAgentTooOld
		}
	}
	if needsStorageVersions(pkg.StoragePackage, pkg.desc) && !view.versions {
		return CopyReasonAgentTooOld
	}
	return ""
}

// noDescriptorPlatformVerdict judges a binary without a descriptor. It never
// goes to a WSL target (only a package with a descriptor can). Natively a
// package without a platform is offered with dto.PlatformWarning; one with a
// platform needs the target's, except that a target reporting none gets it
// with the warning.
func noDescriptorPlatformVerdict(native bool, row InstallTarget, pkg copyPackage, dto *CopyTargetDTO) string {
	if !native {
		return CopyReasonPlatformMismatch
	}
	if pkg.Platform != "" && row.Platform != "" {
		if pkg.Platform != row.Platform {
			return CopyReasonPlatformMismatch
		}
		return ""
	}
	dto.PlatformWarning = true
	return ""
}

// needsStorageVersions reports whether pkg lands at a path an agent without
// storage_versions cannot represent or check: a non-empty variant, a model
// with a non-empty version, or a binary whose platform did not come from a
// descriptor (desc is its parsed descriptor, nil for none).
func needsStorageVersions(pkg routing.StoragePackage, desc *storageDescriptor) bool {
	switch {
	case pkg.Variant != "":
		return true
	case pkg.Kind == routing.StorageKindModel:
		return pkg.Version != ""
	}
	return pkg.Platform != "" && (desc == nil || desc.Platform == "")
}

// needsSharedPackages reports whether pkg is a shared package or depends on
// one: only an agent declaring storage_shared_packages installs it.
func needsSharedPackages(pkg routing.StoragePackage) bool {
	return pkg.Shared || len(pkg.Deps) > 0
}

// activeCopies sorts the queued and running copies of packageID onto target
// of targetID: blocking is whether one of them is an explicit copy (or one
// whose snapshot does not read: fail closed), depJobs the ids of the others,
// copies the gateway created only for a dependant (as_dependency). An
// explicit copy while only dependency copies run is a keep copy ordered after
// them (copyVerdict). A copy natively and one into a WSL distro of the
// same server are independent.
func activeCopies(active []routing.StorageJob, packageID, targetID, target string) (blocking bool, depJobs []string) {
	for _, j := range active {
		if j.Kind != routing.StorageJobCopy || j.PackageID != packageID || j.TargetServerID != targetID ||
			routing.StorageJobInstallTarget(j.InstallTarget) != target {
			continue
		}
		if snap, ok := parseStorageSnapshot(j); ok && snap.AsDependency {
			depJobs = append(depJobs, j.ID)
			continue
		}
		blocking = true
	}
	return blocking, depJobs
}

// normalizeCopyTargets validates and deduplicates the requested targets,
// keeping the request order: Targets, or TargetServerIDs as native targets,
// never both. An empty target is native.
func normalizeCopyTargets(req CreateCopyJobsRequest) ([]CopyTargetRef, error) {
	if req.Targets != nil && req.TargetServerIDs != nil {
		return nil, storageCopyInvalid("give targets or target_server_ids, not both")
	}
	refs := req.Targets
	for _, id := range req.TargetServerIDs {
		refs = append(refs, CopyTargetRef{ServerID: id})
	}
	out := make([]CopyTargetRef, 0, len(refs))
	for _, r := range refs {
		r.ServerID = strings.TrimSpace(r.ServerID)
		if !routing.ValidStorageSegment(r.ServerID) {
			return nil, storageCopyInvalid("a target server id must be a safe segment of at most 128 characters")
		}
		r.Target = routing.StorageJobInstallTarget(r.Target)
		if !ValidCopyTarget(r.Target) {
			return nil, storageCopyInvalid("a target is native or wsl:<distro>")
		}
		if !slices.Contains(out, r) {
			out = append(out, r)
		}
	}
	if len(out) == 0 || len(out) > maxCopyTargets {
		return nil, storageCopyInvalid("a copy has 1 to %d targets", maxCopyTargets)
	}
	return out, nil
}

// copySnapshot is the package as a copy job keeps it. A binary also carries
// its archive manifest and unpacked size: the target's entry is built from
// the snapshot, never from the live row.
func copySnapshot(pkg routing.StoragePackage) (StorageJobSnapshot, error) {
	snap := storageDeleteSnapshot(pkg)
	snap.PreviousState = ""
	snap.Shared = pkg.Shared
	snap.NeedsSharedPackages = needsSharedPackages(pkg)
	snap.Dependencies = slices.Clone(pkg.Deps)
	if pkg.Kind == routing.StorageKindBinary {
		desc, descOK := copyDescriptorOf(pkg)
		if !copyManifestUsable(pkg) || !descOK {
			return snap, ErrStoragePackageNotReady
		}
		snap.Entries = json.RawMessage(pkg.EntriesJSON)
		snap.UnpackedBytes = pkg.UnpackedBytes
		snap.InstallScript = desc != nil && desc.InstallScript != ""
		snap.NeedsStorageVersions = needsStorageVersions(pkg, desc)
		return snap, nil
	}
	snap.NeedsStorageVersions = needsStorageVersions(pkg, nil)
	return snap, nil
}

// CreateCopyJobs queues a copy of a ready package of a storage server onto
// each requested copy target (an AI server and native or one of its WSL
// distros). Authorization: the source must be catalog-visible
// to the caller (else ErrServerNotFound); per target the caller must pass
// authorizeServer (an ai-role server they manage), else that target's result
// is server.not_found. A target the verdict refuses carries its reason code
// (the verdict re-checks the agent features and the reported targets);
// every other target gets a queued copy job recording the initiating user,
// the package snapshot, the byte total and a fresh sealed secret. The
// storage policy pass (a hook Task 8 fills) and the release of queued jobs
// of the source and every target follow. A package an extract works on is
// ErrStoragePackageBusy for the whole request. A package of kind image is
// ErrStorageCopyInvalid: images are rolled out from the Workload images view
// (WorkloadImageRollout), onto workload servers.
func (s *Service) CreateCopyJobs(ctx context.Context, principal auth.Token, storageID, packageID string, req CreateCopyJobsRequest) ([]CopyJobResultDTO, error) {
	refs, err := normalizeCopyTargets(req)
	if err != nil {
		return nil, err
	}
	src, pkg, err := s.copySource(ctx, principal, storageID, packageID)
	if err != nil {
		return nil, err
	}
	if pkg.Kind == routing.StorageKindImage {
		return nil, errImageCopyNotHere
	}
	deps, err := s.copyDependencies(ctx, pkg)
	if err != nil {
		return nil, err
	}
	active, err := s.routes.ActiveStorageJobs(ctx)
	if err != nil {
		return nil, err
	}
	if extractingPackage(active, pkg.ID) {
		// An extract is changing the package's files.
		return nil, ErrStoragePackageBusy
	}
	results := make([]CopyJobResultDTO, 0, len(refs))
	var created []routing.StorageJob
	for _, ref := range refs {
		res, jobs := s.copyTargetResult(ctx, principal, src, pkg, deps, ref, active)
		created = append(created, jobs...)
		active = append(active, jobs...)
		results = append(results, res)
	}
	if len(created) == 0 {
		return results, nil
	}
	s.reconcileStoragePoliciesForCopy(ctx)
	s.releaseCopyJobs(context.WithoutCancel(ctx), src.ID, created)
	s.attachCopyJobs(ctx, results, created)
	return results, nil
}

// copyTargetResult is the outcome for one target of CreateCopyJobs: the result
// row and, when a job was queued, that job. A store error fails only this
// target: the ones already queued keep their jobs and are released.
func (s *Service) copyTargetResult(ctx context.Context, principal auth.Token, src routing.AIServer, pkg copyPackage, deps []copyPackage, ref CopyTargetRef, active []routing.StorageJob) (CopyJobResultDTO, []routing.StorageJob) {
	res := CopyJobResultDTO{TargetServerID: ref.ServerID, Target: ref.Target}
	fail := func(err error) {
		slog.Warn("storage copy: target failed", "server_id", ref.ServerID, "err", err)
		res.ErrorCode = CopyResultFailed
	}
	dst, err := s.authorizeServer(ctx, principal, ref.ServerID)
	switch {
	case errors.Is(err, ErrServerNotFound) || (err == nil && dst.ID == src.ID):
		res.ErrorCode = copyResultServerNotFound
		return res, nil
	case err != nil:
		fail(err)
		return res, nil
	}
	view := s.copyTargetView(ctx, dst)
	verdict, err := s.copyVerdict(ctx, src, dst, view, ref.Target, pkg, active)
	switch {
	case err != nil:
		fail(err)
		return res, nil
	case !verdict.Eligible:
		res.ErrorCode = verdict.Reason
		return res, nil
	}
	links, depJobs, code, err := s.dependencyJobs(ctx, depRoute{principal, src, dst, view, ref.Target}, deps, active)
	if err != nil || code != "" {
		// The dependency jobs queued so far are kept and released.
		s.copyFailure(&res, code, err, fail)
		return res, depJobs
	}
	job, code, err := s.insertCopyJob(ctx, principal, src, dst, ref.Target, pkg.StoragePackage, links)
	if err != nil || code != "" {
		s.copyFailure(&res, code, err, fail)
		return res, depJobs
	}
	return res, append(depJobs, job)
}

// copyFailure records on res why a target got no job: the reason code, a
// package that is not ready any more, or (a store error) the generic failure.
func (s *Service) copyFailure(res *CopyJobResultDTO, code string, err error, fail func(error)) {
	switch {
	case errors.Is(err, ErrStoragePackageNotReady):
		res.ErrorCode = ErrStoragePackageNotReady.Error()
	case errors.Is(err, ErrStoragePackageBusy):
		res.ErrorCode = ErrStoragePackageBusy.Error()
	case err != nil:
		fail(err)
	default:
		res.ErrorCode = code
	}
}

// copyLinks are the dependencies of a copy job: the shared package ids it
// depends on and the jobs onto the same target that install the missing ones.
// asDependency marks the job itself as a dependency job (dependencyJobs): its
// snapshot and agent entry carry as_dependency. imagePlatform, set exactly
// for a copy of an image package (queueImageCopy), is the platform the copy
// delivers; reason is why the gateway queued it (an ImageCopyReason*).
type copyLinks struct {
	ids           []string
	jobs          []string
	refs          []AgentDependencyRef
	asDependency  bool
	imagePlatform string
	reason        string
	// retryOf is, on an image copy, the stalled copy it retries.
	retryOf string
}

// dependencyRef is the agent-facing reference to a shared package: its key and
// digest.
func dependencyRef(p routing.StoragePackage) AgentDependencyRef {
	return AgentDependencyRef{
		Kind: p.Kind, Category: p.Category, Name: p.Name, Version: p.Version, Variant: p.Variant,
		Digest: catalogPackageDigest(p.Files),
	}
}

// copyDependencies loads the shared packages pkg depends on, each of which
// must still be a usable ready package of the same server
// (ErrStoragePackageNotReady otherwise).
func (s *Service) copyDependencies(ctx context.Context, pkg copyPackage) ([]copyPackage, error) {
	out := make([]copyPackage, 0, len(pkg.Deps))
	for _, id := range pkg.Deps {
		dep, err := s.routes.StoragePackage(ctx, id)
		if errors.Is(err, routing.ErrStoragePackageNotFound) {
			return nil, ErrStoragePackageNotReady
		}
		if err != nil {
			return nil, err
		}
		desc, descOK := copyDescriptorOf(dep)
		if dep.ServerID != pkg.ServerID || dep.State != routing.StoragePackageReady || !copyManifestUsable(dep) || !descOK {
			return nil, ErrStoragePackageNotReady
		}
		out = append(out, copyPackage{StoragePackage: dep, desc: desc})
	}
	return out, nil
}

// depRoute is where dependencyJobs copies to: who asks, the source and target
// servers, the target's view and the target location.
type depRoute struct {
	principal auth.Token
	src, dst  routing.AIServer
	view      copyTargetView
	target    string
}

// dependencyJobs makes sure every dependency is on its way to the target: one
// already installed there (same key and digest) needs nothing, one being
// copied is waited for, any other gets a copy job of its own, marked
// as_dependency (the agent removes such a shared package again with its last
// dependant). It returns the links for the dependant's job and the jobs it
// created (also when it stops early). A dependency the target cannot take
// refuses the dependant with that dependency's reason code.
func (s *Service) dependencyJobs(ctx context.Context, rt depRoute, deps []copyPackage, active []routing.StorageJob) (copyLinks, []routing.StorageJob, string, error) {
	var links copyLinks
	var created []routing.StorageJob
	for _, dep := range deps {
		links.ids = append(links.ids, dep.ID)
		links.refs = append(links.refs, dependencyRef(dep.StoragePackage))
		link, err := s.linkDependency(ctx, rt, dep, active)
		if link.created {
			created = append(created, link.job)
		}
		if link.jobID != "" {
			links.jobs = append(links.jobs, link.jobID)
		}
		if err != nil || link.code != "" {
			return links, created, link.code, err
		}
	}
	return links, created, "", nil
}

// dependencyLink is what linkDependency did for one dependency: the job the
// dependant waits for (jobID, "" for none), the job it created (created), or
// the reason code that refuses the dependant.
type dependencyLink struct {
	job     routing.StorageJob
	created bool
	jobID   string
	code    string
}

// linkDependency is dependencyJobs' step for one dependency. A shared package
// the target holds only as a dependency (verdict Keep) counts as absent while
// a delete of one of its dependants is active there: the agent removes it
// with its last dependant, so the dependant gets a copy job for it (which
// the agent reports done at once when the package is still installed).
func (s *Service) linkDependency(ctx context.Context, rt depRoute, dep copyPackage, active []routing.StorageJob) (dependencyLink, error) {
	principal, src, dst, view, target := rt.principal, rt.src, rt.dst, rt.view, rt.target
	verdict, err := s.copyVerdict(ctx, src, dst, view, target, dep, active)
	if err != nil {
		return dependencyLink{}, err
	}
	switch {
	case verdict.Reason == CopyReasonAlreadyPresent:
		return dependencyLink{}, nil
	case verdict.Reason == CopyReasonAlreadyRunning || verdict.Keep:
		// Being copied: wait for that copy. Installed only as a dependency:
		// nothing to wait for, unless a dependant delete may remove it.
		if j, ok := activeCopyJob(active, dep.ID, dst.ID, target); ok {
			return dependencyLink{jobID: j.ID}, nil
		}
		leaving, err := s.dependantDeleteActive(ctx, dst.ID, target, dep.StoragePackage, active)
		if err != nil || !leaving || !verdict.Keep {
			return dependencyLink{}, err
		}
	case !verdict.Eligible:
		return dependencyLink{code: verdict.Reason}, nil
	}
	job, code, err := s.insertCopyJob(ctx, principal, src, dst, target, dep.StoragePackage, copyLinks{asDependency: true})
	if code == CopyReasonAlreadyRunning && err == nil {
		// Another request queued the dependency since the verdict: wait for
		// that job like for one seen before.
		id, found, rerr := s.activeCopyJobID(ctx, dep.ID, dst.ID, target)
		if rerr != nil || !found {
			return dependencyLink{code: code}, rerr
		}
		return dependencyLink{jobID: id}, nil
	}
	if err != nil || code != "" {
		return dependencyLink{code: code}, err
	}
	return dependencyLink{job: job, created: true, jobID: job.ID}, nil
}

// dependantDeleteActive reports whether an active delete_installed job on
// dstID removes an installed package on target that depends on dep (same key
// and digest): the agent may then remove dep, installed only as a
// dependency, with that delete.
func (s *Service) dependantDeleteActive(ctx context.Context, dstID, target string, dep routing.StoragePackage, active []routing.StorageJob) (bool, error) {
	deleting := activeInstalledDeletes(active, dstID)
	if len(deleting) == 0 {
		return false, nil
	}
	rows, err := s.routes.InstalledPackages(ctx, dstID)
	if err != nil {
		return false, err
	}
	ref := dependencyRef(dep)
	for _, r := range rows {
		if _, ok := deleting[r.InstallJobID]; ok && routing.StorageJobInstallTarget(r.Target) == target &&
			slices.ContainsFunc(r.Dependencies, func(d routing.InstalledDependency) bool { return sameDependencyRef(d, ref) }) {
			return true, nil
		}
	}
	return false, nil
}

// activeInstalledDeletes is the set of install job ids an active
// delete_installed job on serverID removes.
func activeInstalledDeletes(active []routing.StorageJob, serverID string) map[string]struct{} {
	out := map[string]struct{}{}
	for _, j := range active {
		if j.Kind != routing.StorageJobInstalledDelete || j.TargetServerID != serverID {
			continue
		}
		if id := installedJobIDOf(j); id != "" {
			out[id] = struct{}{}
		}
	}
	return out
}

// sameDependencyRef reports whether the installed dependency d is ref: the
// same key and digest.
func sameDependencyRef(d routing.InstalledDependency, ref AgentDependencyRef) bool {
	return d.Kind == ref.Kind && d.Category == ref.Category && d.Name == ref.Name &&
		d.Version == ref.Version && d.Variant == ref.Variant && d.Digest == ref.Digest
}

// activeCopyJobID re-reads the active jobs and finds the id of the copy of
// packageID onto target of targetID.
func (s *Service) activeCopyJobID(ctx context.Context, packageID, targetID, target string) (string, bool, error) {
	active, err := s.routes.ActiveStorageJobs(ctx)
	if err != nil {
		return "", false, err
	}
	j, ok := activeCopyJob(active, packageID, targetID, target)
	return j.ID, ok, nil
}

// activeCopyJob finds the queued or running copy of packageID onto target of
// targetID.
func activeCopyJob(active []routing.StorageJob, packageID, targetID, target string) (routing.StorageJob, bool) {
	i := slices.IndexFunc(active, func(j routing.StorageJob) bool {
		return j.Kind == routing.StorageJobCopy && j.PackageID == packageID && j.TargetServerID == targetID &&
			routing.StorageJobInstallTarget(j.InstallTarget) == target
	})
	if i < 0 {
		return routing.StorageJob{}, false
	}
	return active[i], true
}

// releaseCopyJobs releases the queued jobs of the source and of every target
// of created, each server once. A failure is left to the sweeper's next pass.
func (s *Service) releaseCopyJobs(ctx context.Context, sourceID string, created []routing.StorageJob) {
	released := map[string]struct{}{}
	for _, srvID := range append([]string{sourceID}, copyTargetIDs(created)...) {
		if _, done := released[srvID]; done {
			continue
		}
		released[srvID] = struct{}{}
		if err := s.releaseQueuedStorageJobs(ctx, srvID); err != nil {
			// The sweeper releases them on its next pass.
			slog.Warn("storage copy: releasing queued jobs failed", "server_id", srvID, "err", err)
		}
	}
}

// attachCopyJobs sets the (re-read) job DTO on the result of its target.
func (s *Service) attachCopyJobs(ctx context.Context, results []CopyJobResultDTO, created []routing.StorageJob) {
	byTarget := make(map[CopyTargetRef]routing.StorageJob, len(created))
	for _, j := range created {
		if cur, err := s.routes.StorageJob(ctx, j.ID); err == nil {
			j = cur
		}
		byTarget[CopyTargetRef{ServerID: j.TargetServerID, Target: routing.StorageJobInstallTarget(j.InstallTarget)}] = j
	}
	for i := range results {
		if results[i].ErrorCode != "" {
			continue // a refused target keeps no job (its dependency jobs are not its result)
		}
		if j, ok := byTarget[CopyTargetRef{ServerID: results[i].TargetServerID, Target: results[i].Target}]; ok {
			dto := s.storageJobDTOs(ctx, []routing.StorageJob{j})[0]
			results[i].Job = &dto
		}
	}
}

func copyTargetIDs(jobs []routing.StorageJob) []string {
	out := make([]string, 0, len(jobs))
	for _, j := range jobs {
		out = append(out, j.TargetServerID)
	}
	return out
}

// insertCopyJob writes the queued copy job under catalogMu, re-reading the
// package there: a delete takes the same lock, so a package that is still
// ready cannot start deleting before its job exists (the job is always
// written first). A
// concurrent copy to the same (server, target) answers copy.already_running; a
// package that changed meanwhile answers ErrStoragePackageNotReady, one an
// extract works on ErrStoragePackageBusy.
func (s *Service) insertCopyJob(ctx context.Context, principal auth.Token, src, dst routing.AIServer, target string, pkg routing.StoragePackage, links copyLinks) (routing.StorageJob, string, error) {
	secret, err := compactRandomHexWithError(storageUploadSecretBytes)
	if err != nil {
		return routing.StorageJob{}, "", err
	}
	sealed, err := s.sealSecret(secret)
	if err != nil {
		return routing.StorageJob{}, "", err
	}
	s.storage.catalogMu.Lock()
	defer s.storage.catalogMu.Unlock()
	cur, err := s.routes.StoragePackage(ctx, pkg.ID)
	if err != nil {
		return routing.StorageJob{}, "", err
	}
	if cur.State != routing.StoragePackageReady || !slices.Equal(cur.Deps, links.ids) {
		// Not ready, or its dependencies changed since the request was judged.
		return routing.StorageJob{}, "", ErrStoragePackageNotReady
	}
	active, err := s.routes.ActiveStorageJobs(ctx)
	if err != nil {
		return routing.StorageJob{}, "", err
	}
	if extractingPackage(active, cur.ID) {
		// An extract is changing the package's files: the copy's snapshot
		// would not match what the source serves.
		return routing.StorageJob{}, "", ErrStoragePackageBusy
	}
	blocking, depJobs := activeCopies(active, cur.ID, dst.ID, target)
	if blocking || (links.asDependency && len(depJobs) > 0) || (links.imagePlatform != "" && activeImageCopy(active, cur, dst.ID)) {
		return routing.StorageJob{}, CopyReasonAlreadyRunning, nil
	}
	snap, err := copySnapshot(cur)
	if err != nil {
		return routing.StorageJob{}, "", err
	}
	bytesTotal := cur.SizeBytes
	if links.imagePlatform != "" {
		if bytesTotal, err = imageCopySnapshot(&snap, cur, links.imagePlatform); err != nil {
			return routing.StorageJob{}, "", err
		}
		snap.Reason, snap.RetryOf = links.reason, links.retryOf
	}
	// An explicit copy of a package whose dependency copy onto the same
	// target is still active waits for it (it then only keeps the package).
	snap.DependencyJobs = append(slices.Clone(links.jobs), depJobs...)
	snap.DependencyRefs = slices.Clone(links.refs)
	snap.AsDependency = links.asDependency
	raw, err := json.Marshal(snap)
	if err != nil {
		return routing.StorageJob{}, "", err
	}
	job := routing.StorageJob{
		ID: "sjb_" + compactRandomHex(16), Kind: routing.StorageJobCopy, State: routing.StorageJobQueued,
		InitiatedBy: principal.UserID, SourceServerID: src.ID, TargetServerID: dst.ID, PackageID: cur.ID,
		PackageSnapshot: string(raw), SecretSealed: sealed, BytesTotal: bytesTotal, CreatedAt: s.clock().UTC(),
		InstallTarget: target,
	}
	if err := s.routes.CreateStorageJob(ctx, job); err != nil {
		return routing.StorageJob{}, "", err
	}
	return job, "", nil
}

// reconcileStoragePoliciesForCopy is the hook of the NetBird storage-policy
// pass: it runs once per CreateCopyJobs call that queued jobs, before they
// are released, so the mesh rule for a new copy exists when the target first
// connects. It runs the synchronous storage policy pass, which is gated on
// manage_policies and never fails the request.
func (s *Service) reconcileStoragePoliciesForCopy(ctx context.Context) {
	s.reconcileStoragePoliciesDetached(ctx)
}

// maxCopyResultPath bounds the installed path a done report may carry.
const maxCopyResultPath = 4096

// copyDelivery is everything a running copy contributes to the two documents,
// derived read-only from the job, the two servers and the sealed secret.
type copyDelivery struct {
	snap    StorageJobSnapshot
	path    copyPath
	secret  string
	expires time.Time
}

// withdrawnFeatureVerdict refuses a copy whose target agent no longer
// declares a feature the job needs (its install target, snapshot and the
// immutable flags snap carries). It returns the code and message, "" when
// every needed feature is still declared.
func (s *Service) withdrawnFeatureVerdict(dstID string, job routing.StorageJob, snap StorageJobSnapshot) (code, msg string) {
	switch {
	case routing.StorageJobInstallTarget(job.InstallTarget) != routing.StorageInstallTargetNative && s.featureWithdrawn(dstID, AgentFeatureInstallWSLTargets):
		// Never name a WSL target to an agent that does not declare it.
		return CopyReasonTargetNotConfigured, "the target agent no longer installs into WSL distros"
	case snap.InstallScript && s.featureWithdrawn(dstID, AgentFeatureInstallScripts):
		// An agent without install_scripts would install the archive and
		// never run its script.
		return CopyReasonScriptsUnsupported, "the target agent no longer runs install scripts"
	case snap.NeedsSharedPackages && s.featureWithdrawn(dstID, AgentFeatureSharedPackages):
		return CopyReasonAgentTooOld, "the target agent no longer installs shared packages"
	case snap.NeedsStorageVersions && s.featureWithdrawn(dstID, AgentFeatureStorageVersions):
		// An older agent would put the package at a path it cannot
		// represent.
		return CopyReasonAgentTooOld, "the target agent no longer stores versioned packages"
	case snap.Image != nil && s.featureWithdrawn(dstID, AgentFeatureWorkloadImages):
		// An agent without workload_images is never sent an image entry.
		return CopyReasonAgentTooOld, "the target agent no longer receives workload images"
	}
	return "", ""
}

// deriveCopy builds job's delivery. code is non-empty (with a message) when
// the job can never be delivered as it stands: a server is gone, the snapshot
// or the secret is unreadable, there is no network path any more, it has no
// expiry, or the target agent no longer declares a feature the copy needs
// (install_wsl_targets for a WSL target, install_scripts for a script
// package). Such a job is omitted from both documents and failed by the
// sweeper with code. sourceSide marks a failure that only concerns the pull
// (the source is gone, no network path, no secret): a copy past its pull
// survives it (deriveCopyGraced). err is a store failure, never a verdict. It
// writes nothing.
func (s *Service) deriveCopy(ctx context.Context, job routing.StorageJob) (d copyDelivery, code, msg string, sourceSide bool, err error) {
	snap, ok := parseStorageSnapshot(job)
	if !ok {
		return d, StorageErrSnapshotInvalid, msgSnapshotUnreadable, false, nil
	}
	if job.ExpiresAt == nil {
		return d, CopyErrGrantExpired, "the copy has no expiry", false, nil
	}
	dst, err := s.routes.AIServerByID(ctx, job.TargetServerID)
	if errors.Is(err, store.ErrNotFound) {
		return d, StorageErrServerDeleted, "the target server no longer exists", false, nil
	}
	if err != nil {
		return d, "", "", false, err
	}
	if code, msg := s.withdrawnFeatureVerdict(dst.ID, job, snap); code != "" {
		return d, code, msg, false, nil
	}
	src, err := s.routes.AIServerByID(ctx, job.SourceServerID)
	if errors.Is(err, store.ErrNotFound) {
		return d, StorageErrServerDeleted, "the source server no longer exists", true, nil
	}
	if err != nil {
		return d, "", "", false, err
	}
	path, err := s.copyNetworkPath(ctx, src, dst)
	if errors.Is(err, errCopyNoNetworkPath) {
		return d, CopyReasonNoNetworkPath, "no allowed network path from the target to the storage server", true, nil
	}
	if err != nil {
		return d, "", "", false, err
	}
	secret, err := s.openSecret(job.SecretSealed)
	if err != nil || secret == "" {
		return d, CopyErrSecretUnavailable, "the copy secret cannot be opened", true, nil
	}
	return copyDelivery{snap: snap, path: path, secret: secret, expires: job.ExpiresAt.UTC()}, "", "", false, nil
}

// featureWithdrawn reports whether the agent of serverID is known not to
// declare feature. An unknown declaration (after a gateway start) is not a
// withdrawal: the target's document is held until it is known.
func (s *Service) featureWithdrawn(serverID, feature string) bool {
	if s.agentFeatures == nil {
		return true
	}
	return s.agentFeatures.Known(serverID) && !s.agentFeatures.Has(serverID, feature)
}

// copyFiles is the snapshot's file list with the SHA-256 of each file: the
// gateway manifest, never the current package row.
func copyFiles(snap StorageJobSnapshot) []AgentFileSpecDTO {
	files := make([]AgentFileSpecDTO, 0, len(snap.Files))
	for _, f := range snap.Files {
		files = append(files, AgentFileSpecDTO(f))
	}
	return files
}

// grant is the source's entry: only the secret's hash travels there.
func (d copyDelivery) grant(job routing.StorageJob) AgentCopyGrantDTO {
	sum := sha256.Sum256([]byte(d.secret))
	id := d.snap.ID
	if id == "" {
		id = job.PackageID
	}
	return AgentCopyGrantDTO{
		JobID: job.ID, PackageID: id, Files: copyFiles(d.snap),
		RequesterAddrs: slices.Clone(d.path.RequesterAddrs),
		SecretSHA256:   hex.EncodeToString(sum[:]), ExpiresAt: d.expires,
	}
}

// copyEntry is the target's entry: the package spec, entries and unpacked
// size from the snapshot, the source endpoint, the opened secret, for a WSL
// copy only the target (a native entry omits it) and, for an image copy only,
// the platform variant it delivers.
func (d copyDelivery) copyEntry(job routing.StorageJob) AgentCopyJobDTO {
	spec := packageSpecOf(job, d.snap)
	spec.Files = copyFiles(d.snap)
	e := AgentCopyJobDTO{
		JobID: job.ID, Package: spec, Entries: d.snap.Entries, UnpackedBytes: d.snap.UnpackedBytes,
		Source: AgentSourceEndpointDTO{Host: d.path.Host, Port: d.path.Port, TLS: d.path.TLS, ServerName: d.path.ServerName},
		Secret: d.secret, ExpiresAt: d.expires, Dependencies: slices.Clone(d.snap.DependencyRefs),
		AsDependency: d.snap.AsDependency,
	}
	if img := d.snap.Image; img != nil {
		cp := *img
		e.Image = &cp
	}
	if t := routing.StorageJobInstallTarget(job.InstallTarget); t != routing.StorageInstallTargetNative {
		e.Target = t
	}
	return e
}

// copyGoodEntry is what the last successful derivation of a copy produced
// and where the current run of failures began (zero when none).
type copyGoodEntry struct {
	path   copyPath
	secret string
}

// copyDerivation is the verdict of deriveCopyGraced: the delivery to serve
// (fresh, or the last good one while a failure is within its grace), held
// when the agents' documents must not be served at all (a failure with no
// last good derivation to fall back on, within the grace), or code when the
// job can no longer be delivered (the sweeper fails it with code).
type copyDerivation struct {
	d    copyDelivery
	held bool
	code string
	msg  string
}

// copyPastPull reports whether a copy in phase is past its pull: the target
// installs (runs the install script, or imports and prepares an image) and
// dials the source no more.
func copyPastPull(phase string) bool {
	switch phase {
	case "installing", "scripting", transferPhaseImporting, transferPhasePreparing:
		return true
	}
	return false
}

// noteCopyPhase records the newest phase the target reported for a running
// copy (copyPastPull reads it).
func (s *Service) noteCopyPhase(jobID, phase string) {
	if !ValidTransferPhase(phase) {
		return
	}
	s.storage.mu.Lock()
	defer s.storage.mu.Unlock()
	if s.storage.copyPhase == nil {
		s.storage.copyPhase = map[string]string{}
	}
	s.storage.copyPhase[jobID] = phase
}

// copyIsPastPull reports whether the target last reported jobID in a phase
// past its pull.
func (s *Service) copyIsPastPull(jobID string) bool {
	s.storage.mu.Lock()
	defer s.storage.mu.Unlock()
	return copyPastPull(s.storage.copyPhase[jobID])
}

// transientCopyCode reports whether code comes from a reported value that
// may heal: the listener not listening, a missing LAN address or certificate
// row, an unopenable secret (a wrong sealing key at start).
func transientCopyCode(code string) bool {
	return code == CopyErrNoNetworkPath || code == CopyErrSecretUnavailable
}

// deriveCopyGraced is deriveCopy with a grace for transient failures. A
// fresh derivation that succeeds is delivered and remembered (in memory
// only). One that fails
// on a transient condition keeps delivering the last good one until the
// failure has lasted CopyDerivationGrace; without a last good one (a gateway
// restart) the documents are held for the same time. Only then, and at once
// for a permanent condition (server deleted, snapshot invalid, no expiry),
// does it return the code the sweeper fails the job with. The first failure
// is measured in this process, so a restart restarts the grace. The
// secret is kept in memory only and never logged.
//
// A copy past its pull (copyPastPull, by the phase its target last reported)
// is exempt from the grace: on a failure that only concerns the pull (the
// source is gone, no network path, no secret) it keeps being delivered, with
// the last good derivation or else without a source (the target ignores the
// source of such a job, even an invalid one), and it is never failed for it.
// Cancelling its entry would kill a running install script.
func (s *Service) deriveCopyGraced(ctx context.Context, job routing.StorageJob, now time.Time) (copyDerivation, error) {
	d, code, msg, sourceSide, err := s.deriveCopy(ctx, job)
	if err != nil {
		return copyDerivation{}, err
	}
	if code != "" && sourceSide {
		if res, ok := s.pastPullDelivery(job); ok {
			return res, nil
		}
	}
	if code == "" {
		s.storage.mu.Lock()
		if s.storage.copyGood == nil {
			s.storage.copyGood = map[string]copyGoodEntry{}
		}
		s.storage.copyGood[job.ID] = copyGoodEntry{path: d.path, secret: d.secret}
		_, healed := s.storage.copyFailSince[job.ID]
		delete(s.storage.copyFailSince, job.ID)
		s.storage.mu.Unlock()
		if healed {
			// A derivation that failed before works again: the document a
			// held agent was refused (or served from the last good one) may
			// differ now, and nothing else would tell either agent. The hook
			// is non-blocking and runs outside the lock.
			s.transferDocumentChanged(job.SourceServerID)
			s.transferDocumentChanged(job.TargetServerID)
		}
		return copyDerivation{d: d}, nil
	}
	s.storage.mu.Lock()
	defer s.storage.mu.Unlock()
	if !transientCopyCode(code) {
		return copyDerivation{code: code, msg: msg}, nil
	}
	if s.storage.copyFailSince == nil {
		s.storage.copyFailSince = map[string]time.Time{}
	}
	since, ok := s.storage.copyFailSince[job.ID]
	if !ok {
		since = now
		s.storage.copyFailSince[job.ID] = since
	}
	if now.Sub(since) >= CopyDerivationGrace {
		return copyDerivation{code: code, msg: msg}, nil
	}
	good, ok := s.storage.copyGood[job.ID]
	if !ok {
		return copyDerivation{held: true}, nil
	}
	snap, _ := parseStorageSnapshot(job) // deriveCopy parsed it already
	return copyDerivation{d: copyDelivery{snap: snap, path: good.path, secret: good.secret, expires: job.ExpiresAt.UTC()}}, nil
}

// pastPullDelivery is the delivery of a copy past its pull whose derivation
// fails on the source side: the last good derivation, else one without
// a source endpoint and with the secret if it opens (the target needs
// neither once its pull is over). false when the copy is not past its pull.
func (s *Service) pastPullDelivery(job routing.StorageJob) (copyDerivation, bool) {
	past := s.copyIsPastPull(job.ID)
	s.storage.mu.Lock()
	good, haveGood := s.storage.copyGood[job.ID]
	s.storage.mu.Unlock()
	if !past {
		return copyDerivation{}, false
	}
	snap, _ := parseStorageSnapshot(job) // deriveCopy parsed it already
	d := copyDelivery{snap: snap, expires: job.ExpiresAt.UTC()}
	if haveGood {
		d.path, d.secret = good.path, good.secret
	} else if secret, err := s.openSecret(job.SecretSealed); err == nil {
		d.secret = secret
	}
	return copyDerivation{d: d}, true
}

// pruneCopyDerivations drops the remembered derivations of jobs that are no
// longer active.
func (s *Service) pruneCopyDerivations(active []routing.StorageJob) {
	live := make(map[string]struct{}, len(active))
	for _, j := range active {
		live[j.ID] = struct{}{}
	}
	s.storage.mu.Lock()
	defer s.storage.mu.Unlock()
	for id := range s.storage.copyGood {
		if _, ok := live[id]; !ok {
			delete(s.storage.copyGood, id)
		}
	}
	for id := range s.storage.copyFailSince {
		if _, ok := live[id]; !ok {
			delete(s.storage.copyFailSince, id)
		}
	}
	for id := range s.storage.copyPhase {
		if _, ok := live[id]; !ok {
			delete(s.storage.copyPhase, id)
		}
	}
}

// targetSection is what a copy target has to pull: its running copies (and
// its running installed-package deletes and verifies). A copy
// that cannot be derived is omitted (the sweeper fails it), unless its
// derivation is held (held: the whole document must not be served) or it is
// past its pull (deriveCopyGraced keeps it).
// Read-only apart from the in-memory derivation memory.
func (s *Service) targetSection(ctx context.Context, serverID string, now time.Time) (sec *AgentTargetSectionDTO, held bool, err error) {
	jobs, err := s.routes.ActiveStorageJobs(ctx)
	if err != nil {
		return nil, false, err
	}
	sec = &AgentTargetSectionDTO{Copies: []AgentCopyJobDTO{}, Deletes: installedDeletes(jobs, serverID), Verifies: installedVerifies(jobs, serverID)}
	for _, job := range jobs {
		if job.Kind != routing.StorageJobCopy || job.State != routing.StorageJobRunning || job.TargetServerID != serverID {
			continue
		}
		res, err := s.deriveCopyGraced(ctx, job, now)
		if err != nil {
			return nil, false, err
		}
		switch {
		case res.held:
			held = true
		case res.code != "":
		default:
			sec.Copies = append(sec.Copies, res.d.copyEntry(job))
		}
	}
	return sec, held, nil
}

// copyResultMismatch checks a target's done report against the job's
// snapshot (defence in depth, nothing else in the report is trusted): a
// non-empty bounded installed path, and the installed files. A model installs
// exactly the snapshot's files (size, SHA-256 equal to the snapshot's); a
// binary installs the files its archive manifest lists (the extracted tree),
// compared by path and size, and by SHA-256 where the manifest has one. An
// image copy installs a subset of the layout (imageCopyResultMismatch).
func copyResultMismatch(job routing.StorageJob, res *AgentTransferJobResult) string {
	snap, ok := parseStorageSnapshot(job)
	if !ok {
		return msgSnapshotUnreadable
	}
	if res == nil {
		return "the target reported no result"
	}
	if res.Path == "" || len(res.Path) > maxCopyResultPath || strings.ContainsRune(res.Path, 0) {
		return "the target reported no usable installed path"
	}
	if res.SnapshotDigest != "" && !validStorageSHA256(res.SnapshotDigest) {
		return "the target reported an invalid snapshot digest"
	}
	if snap.Kind == routing.StorageKindImage {
		return imageCopyResultMismatch(snap, res.Files)
	}
	wanted, msg := copyWantedFiles(snap)
	if msg != "" {
		return msg
	}
	return copyFilesMismatch(res.Files, wanted)
}

// imageCopyResultMismatch checks the files of a done image copy ("" when
// they hold): the target pulls only its platform, so it reports a subset of
// the snapshot's layout. Every reported file is a snapshot file of equal size
// and SHA-256, reported once; oci-layout, index.json, the index blob and the
// platform's manifest and config blobs are among them; and the other blobs
// are the platform's layers, none of them another platform's manifest or
// config. The layers are known only by their count, and a
// manifest may list one twice, so like an upload's (imageResultMismatch)
// they are bounded: at least one when the platform has layers, at most its
// layer count.
func imageCopyResultMismatch(snap StorageJobSnapshot, files []AgentFileSpecDTO) string {
	img := snap.Image
	if img == nil {
		return "the job's image is unreadable"
	}
	seen, msg := reportedSnapshotFiles(snap, files)
	if msg != "" {
		return msg
	}
	head := map[string]struct{}{}
	for _, rel := range []string{storageImageLayoutFile, storageImageIndexFile, imageBlobRel(img.IndexDigest), imageBlobRel(img.ManifestDigest), imageBlobRel(img.ConfigDigest)} {
		if _, ok := seen[rel]; !ok {
			return "the target reported no image layout, index, manifest or config"
		}
		head[rel] = struct{}{}
	}
	for _, d := range snap.ImageOtherBlobs {
		rel := imageBlobRel(d)
		if _, own := head[rel]; !own {
			if _, ok := seen[rel]; ok {
				return "the target reported another platform's manifest or config"
			}
		}
	}
	if layers := len(seen) - len(head); layers > snap.ImageLayers || (snap.ImageLayers > 0 && layers == 0) {
		return "the reported blobs are not the platform's layers"
	}
	return ""
}

// reportedSnapshotFiles checks that every reported file is a snapshot file
// of equal size and SHA-256, reported once. It returns the set of reported
// paths, or the mismatch message.
func reportedSnapshotFiles(snap StorageJobSnapshot, files []AgentFileSpecDTO) (map[string]struct{}, string) {
	want := make(map[string]StorageSnapshotFile, len(snap.Files))
	for _, f := range snap.Files {
		want[f.RelPath] = f
	}
	seen := make(map[string]struct{}, len(files))
	for _, f := range files {
		w, ok := want[f.RelPath]
		if !ok {
			return nil, "the target reported a file the job does not have"
		}
		if _, dup := seen[f.RelPath]; dup {
			return nil, "the target reported a file twice"
		}
		seen[f.RelPath] = struct{}{}
		if f.Size != w.Size {
			return nil, "the target reported a different file size"
		}
		if f.SHA256 != w.SHA256 {
			return nil, "the target reported a SHA-256 other than the manifest's"
		}
	}
	return seen, ""
}

// copyWantedFile is the size and SHA-256 a copied file must have.
type copyWantedFile struct {
	size   int64
	sha256 string
}

// copyWantedFiles lists the files a done copy must report, keyed by relative
// path: the snapshot's files for a model, the archive manifest's non-directory
// entries for a binary. A non-empty message means the manifest is unreadable.
func copyWantedFiles(snap StorageJobSnapshot) (map[string]copyWantedFile, string) {
	wanted := map[string]copyWantedFile{}
	if snap.Kind != routing.StorageKindBinary {
		for _, f := range snap.Files {
			wanted[f.RelPath] = copyWantedFile{f.Size, f.SHA256}
		}
		return wanted, ""
	}
	var entries []storageArchiveEntry
	if json.Unmarshal(snap.Entries, &entries) != nil {
		return nil, "the job's archive manifest is unreadable"
	}
	for _, e := range entries {
		if !e.Dir {
			wanted[e.Path] = copyWantedFile{e.Size, e.SHA256}
		}
	}
	return wanted, ""
}

// copyFilesMismatch compares the reported files with the wanted ones and
// returns the first mismatch ("" when they agree).
func copyFilesMismatch(files []AgentFileSpecDTO, wanted map[string]copyWantedFile) string {
	if len(files) != len(wanted) {
		return "the target reported a different number of files"
	}
	seen := make(map[string]struct{}, len(files))
	for _, f := range files {
		w, ok := wanted[f.RelPath]
		if !ok {
			return "the target reported a file the job does not have"
		}
		if _, dup := seen[f.RelPath]; dup {
			return "the target reported a file twice"
		}
		seen[f.RelPath] = struct{}{}
		if msg := copyFileMismatch(f, w); msg != "" {
			return msg
		}
	}
	return ""
}

// copyFileMismatch compares one reported file's size and SHA-256 with the
// wanted ones ("" when they agree).
func copyFileMismatch(f AgentFileSpecDTO, w copyWantedFile) string {
	if f.Size != w.size {
		return "the target reported a different file size"
	}
	if w.sha256 != "" && f.SHA256 != w.sha256 {
		return "the target reported a SHA-256 other than the manifest's"
	}
	if w.sha256 == "" && f.SHA256 != "" && !validStorageSHA256(f.SHA256) {
		return "the target reported an invalid SHA-256"
	}
	return ""
}

// recordCopyOutcome settles a copy job from an outcome the target reported
// (RecordTransferReport only passes a job's target through, StorageJobReportedBy)
// or the sweeper produced. A done outcome is validated first (copyResultMismatch)
// and stored as {path, files, snapshot_digest} only, the digest also in its
// own column; a mismatch fails the job with copy.result_invalid. The script
// log is kept either way. The job is finished under catalogMu (a cancel or sweep
// that already finished it is not an error), and the grant and copy entries
// leave both servers' documents, pushed after the lock is released.
func (s *Service) recordCopyOutcome(ctx context.Context, job routing.StorageJob, out storageOutcome) error {
	if out.State == routing.StorageJobDone {
		if msg := copyResultMismatch(job, out.Result); msg != "" {
			slog.Warn("storage copy: reported result does not match the job", "job_id", job.ID, "reason", msg)
			out = storageOutcome{State: routing.StorageJobFailed, ErrorCode: CopyErrResultInvalid, ErrorMessage: msg, ScriptLog: out.ScriptLog}
		} else {
			out.Result = &AgentTransferJobResult{Path: out.Result.Path, Files: out.Result.Files, SnapshotDigest: out.Result.SnapshotDigest}
			out.SnapshotDigest = out.Result.SnapshotDigest
		}
	}
	s.storage.catalogMu.Lock()
	err := s.finishStorageJobStore(ctx, job, out)
	s.storage.catalogMu.Unlock()
	if err != nil {
		return err
	}
	for _, id := range jobServerIDs(job) {
		s.transferDocumentChanged(id)
	}
	s.imageCopyEnded(job)
	return nil
}

// authorizeCopyCancel admits the cancel of a copy for the source's storage
// manager or a caller with the right on the target that the copy's target
// role asks for (copyTargetRole): authorizeWorkloadServer for an image copy
// onto a workload server (spec §5.11), authorizeServer for any other.
// Anyone else gets the source's error (ErrServerNotFound, or
// ErrStorageManageForbidden for a viewer).
func (s *Service) authorizeCopyCancel(ctx context.Context, principal auth.Token, job routing.StorageJob) error {
	_, err := s.authorizeStorageManage(ctx, principal, job.SourceServerID)
	if err == nil {
		return nil
	}
	target := s.authorizeServer
	if copyTargetRole(job) == routing.ServerRoleWorkload {
		target = s.authorizeWorkloadServer
	}
	if _, terr := target(ctx, principal, job.TargetServerID); terr == nil {
		return nil
	}
	return err
}

// cancelPackageCopiesLocked cancels the queued and running copies of
// packageID with copy.package_deleted (DeletePackage, spec §5.10) and returns
// the servers whose documents change. Call with catalogMu held; the caller
// pushes the documents and releases the freed slots after unlocking.
func (s *Service) cancelPackageCopiesLocked(ctx context.Context, packageID string) ([]string, error) {
	jobs, err := s.routes.ActiveStorageJobs(ctx)
	if err != nil {
		return nil, err
	}
	var touched []string
	for _, j := range jobs {
		if j.Kind != routing.StorageJobCopy || j.PackageID != packageID {
			continue
		}
		err := s.routes.FinishStorageJob(ctx, j.ID, routing.StorageJobCancelled, s.clock().UTC(), CopyErrPackageDeleted, "the package was deleted", "")
		if err != nil && !errors.Is(err, routing.ErrStorageJobFinished) {
			return touched, err
		}
		for _, id := range jobServerIDs(j) {
			if !slices.Contains(touched, id) {
				touched = append(touched, id)
			}
		}
		s.imageCopyEnded(j)
	}
	return touched, nil
}
