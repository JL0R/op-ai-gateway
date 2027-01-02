// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"slices"
	"strings"
	"time"
)

// AgentFeatureWorkloadImages is the feature an agent declares (since agent
// 0.43.0) when it receives storage-delivered images onto a workload host:
// image copies, their local import, and the held_images and image_names of
// the workload document (spec §5.6, §5.7).
const AgentFeatureWorkloadImages = "workload_images"

// Reasons of a held image (AgentHeldImageDTO.Reason).
const (
	// HeldReasonNext is a version the host is about to run: the latest
	// version newer than a definition's, or one the gateway copied there.
	HeldReasonNext = "next"
	// HeldReasonRollback is the version a definition switched away from.
	HeldReasonRollback = "rollback"
)

// maxCatalogImageNames bounds the image_names of a workload document.
const maxCatalogImageNames = 64

// AgentHeldImageDTO is one held image of the workload document: a
// storage-delivered reference the agent keeps although no container entry
// names it, and why (the agent's wlrt.HeldImage).
type AgentHeldImageDTO struct {
	Image  string `json:"image"`
	Reason string `json:"reason"`
}

// heldImagesFor is the held images of serverID's workload document, sorted
// by image, then reason (heldImagesIn), as if the document named the image
// of every definition on serverID.
func (s *Service) heldImagesFor(ctx context.Context, serverID string) ([]AgentHeldImageDTO, error) {
	defs, err := s.routes.WorkloadContainersByServer(ctx, serverID)
	if err != nil {
		return nil, err
	}
	versions, err := s.allImageVersions(ctx)
	if err != nil {
		return nil, err
	}
	return s.heldImagesIn(ctx, serverID, defs, pinnedImageRefs(defs), versions)
}

// pinnedImageRefs are the storage-delivered references defs pin
// (routing.ParseImageReference), canonical.
func pinnedImageRefs(defs []routing.WorkloadContainer) map[string]bool {
	out := map[string]bool{}
	for _, c := range defs {
		if name, digest, ok := routing.ParseImageReference(c.Image); ok {
			out[routing.ImageReference(name, digest)] = true
		}
	}
	return out
}

// heldImagesIn is heldImagesFor for the definitions defs on serverID, of
// which the document's entries name the references in named, over the
// catalog versions (sorted newest first, the retention ranking: build time,
// else when first catalogued). The definitions and copies hold as next:
//   - a reference a definition pins that no entry names (the server runs no
//     kind, or the entry needs a feature the agent lacks): the agent keeps
//     only what the document names, so without it the image would be gone
//     once the definition runs again;
//   - for each pinned image, the latest version when it ranks newer than
//     the pinned one; a pin the catalog does not know holds nothing;
//   - every queued or running image copy onto serverID, unless a definition
//     pins its version;
//   - per image name, the single newest-ranked done copy onto serverID, when
//     its version is still catalogued and ranks newer than every catalogued
//     version of that name a definition pins. This bounds the holds, so the
//     agent collects superseded deliveries.
//
// Failed and cancelled copies are never held. The agent collects every
// image the document does not name, so without the copy holds a freshly
// delivered version would be removed before anything runs it.
//
// The switches add (heldSwitchImages), unless a definition pins the
// reference: the target of every open switch onto serverID as next, and as
// rollback the catalog reference each definition's latest applied switch
// left, while the definition still runs that switch's target.
func (s *Service) heldImagesIn(ctx context.Context, serverID string, defs []routing.WorkloadContainer, named map[string]bool, versions map[string][]*workloadImageVersion) ([]AgentHeldImageDTO, error) {
	held := map[AgentHeldImageDTO]bool{}
	hold := func(ref string) { held[AgentHeldImageDTO{Image: ref, Reason: HeldReasonNext}] = true }
	pinned, newestPin := heldByPins(defs, named, versions, hold)
	jobs, err := s.routes.StorageCopyJobsByTarget(ctx, serverID, false, 0)
	if err != nil {
		return nil, err
	}
	for name, r := range newestDoneCopies(jobs, pinned, versions, hold) {
		if pin, seen := newestPin[name]; seen && r >= pin {
			continue
		}
		hold(routing.ImageReference(name, versions[name][r].meta.IndexDigest))
	}
	if err := s.heldSwitchImages(ctx, serverID, defs, pinned, held); err != nil {
		return nil, err
	}
	out := slices.Collect(maps.Keys(held))
	slices.SortFunc(out, func(a, b AgentHeldImageDTO) int {
		return cmp.Or(strings.Compare(a.Image, b.Image), strings.Compare(a.Reason, b.Reason))
	})
	return out, nil
}

// heldByPins holds, through hold, the pinned references the document does
// not name and the latest version of each pinned image that ranks newer than
// the pin (see heldImagesIn). It returns the pinned references and, per
// image name, the rank of the newest catalogued version a definition pins.
func heldByPins(defs []routing.WorkloadContainer, named map[string]bool, versions map[string][]*workloadImageVersion, hold func(ref string)) (pinned map[string]bool, newestPin map[string]int) {
	pinned = map[string]bool{}
	newestPin = map[string]int{}
	for _, c := range defs {
		name, digest, ok := routing.ParseImageReference(c.Image)
		if !ok {
			continue
		}
		ref := routing.ImageReference(name, digest)
		pinned[ref] = true
		if !named[ref] {
			hold(ref)
		}
		if r := imageVersionRank(versions[name], digest); r >= 0 {
			if cur, seen := newestPin[name]; !seen || r < cur {
				newestPin[name] = r
			}
		}
		if next, ok := newerLatestImage(versions[name], digest); ok {
			hold(routing.ImageReference(name, next))
		}
	}
	return pinned, newestPin
}

// newestDoneCopies holds, through hold, every queued or running copy of jobs
// unless a definition pins its version (pinned). It returns, per image name,
// the rank of the newest catalogued version a done copy delivered.
func newestDoneCopies(jobs []routing.StorageJob, pinned map[string]bool, versions map[string][]*workloadImageVersion, hold func(ref string)) map[string]int {
	newestDone := map[string]int{}
	for _, j := range jobs {
		name, digest, ok := imageCopyVersion(j)
		if !ok {
			continue
		}
		switch j.State {
		case routing.StorageJobQueued, routing.StorageJobRunning:
			if ref := routing.ImageReference(name, digest); !pinned[ref] {
				hold(ref)
			}
		case routing.StorageJobDone:
			r := imageVersionRank(versions[name], digest)
			if cur, seen := newestDone[name]; r >= 0 && (!seen || r < cur) {
				newestDone[name] = r
			}
		}
	}
	return newestDone
}

// heldSwitchImages adds the holds of the image switches to held (see
// heldImagesIn): for every open (queued or waiting_idle) switch onto
// serverID next for its catalog target and rollback for its catalog
// from-image, and rollback for the catalog reference the latest applied
// switch of each of defs left while the definition still runs its target.
// So the previous version stays on the server from the moment a switch is
// recorded for as long as it can be rolled back to: a generic or MCP switch
// waiting for idle has written its target already, and the agent, which
// takes the new spec before the switch is confirmed, must not collect the
// version it replaces. A reference in pinned is kept through its pin and
// not held again.
func (s *Service) heldSwitchImages(ctx context.Context, serverID string, defs []routing.WorkloadContainer, pinned map[string]bool, held map[AgentHeldImageDTO]bool) error {
	hold := func(image, reason string) { holdCatalogImage(held, pinned, image, reason) }
	open, err := s.routes.OpenWorkloadImageSwitches(ctx)
	if err != nil {
		return err
	}
	holdOpenSwitchImages(open, serverID, hold)
	for _, c := range defs {
		sw, ok, err := s.rollbackableImageSwitch(ctx, c)
		if err != nil {
			return err
		}
		if ok {
			hold(sw.FromImage, HeldReasonRollback)
		}
	}
	return nil
}

// holdCatalogImage adds image to held with reason when it is a catalog
// reference (canonical form) that pinned does not keep already.
func holdCatalogImage(held map[AgentHeldImageDTO]bool, pinned map[string]bool, image, reason string) {
	name, digest, ok := routing.ParseImageReference(image)
	if !ok {
		return
	}
	if ref := routing.ImageReference(name, digest); !pinned[ref] {
		held[AgentHeldImageDTO{Image: ref, Reason: reason}] = true
	}
}

// holdOpenSwitchImages holds, through hold, the images of the open switches
// of open onto serverID: next for each target, rollback for each from-image
// (see heldSwitchImages).
func holdOpenSwitchImages(open []routing.WorkloadImageSwitch, serverID string, hold func(image, reason string)) {
	for _, sw := range open {
		if sw.ServerID != serverID {
			continue
		}
		hold(sw.ToImage, HeldReasonNext)
		if sw.FromImage != sw.ToImage {
			hold(sw.FromImage, HeldReasonRollback)
		}
	}
}

// imageVersionRank is the position of the version with index digest in
// versions (sorted newest first), -1 when it is not catalogued.
func imageVersionRank(versions []*workloadImageVersion, digest string) int {
	return slices.IndexFunc(versions, func(v *workloadImageVersion) bool { return v.hasMeta && v.meta.IndexDigest == digest })
}

// newerLatestImage is the index digest of the latest version of versions
// (sorted newest first, latestImageVersion) when it ranks newer than the
// version with index digest pinned; ok is false when the latest is that
// version, has no metadata, or pinned is not catalogued.
func newerLatestImage(versions []*workloadImageVersion, pinned string) (digest string, ok bool) {
	latest := latestImageVersion(versions)
	if latest == nil || !latest.hasMeta {
		return "", false
	}
	at := imageVersionRank(versions, pinned)
	if at < 0 || slices.Index(versions, latest) >= at {
		return "", false
	}
	return latest.meta.IndexDigest, true
}

// imageCopyVersion is the image version a copy job sends: its snapshot's
// image name and index digest. ok is false for a copy of another kind or
// without a readable image.
func imageCopyVersion(j routing.StorageJob) (name, digest string, ok bool) {
	snap, ok := parseStorageSnapshot(j)
	if !ok || snap.Kind != routing.StorageKindImage || snap.Image == nil {
		return "", "", false
	}
	return routing.ParseImageReference(routing.ImageReference(snap.Name, snap.Image.IndexDigest))
}

// catalogImageNames is every image name of the catalog of all storage
// servers, sorted, at most maxCatalogImageNames.
func (s *Service) catalogImageNames(ctx context.Context) ([]string, error) {
	versions, err := s.allImageVersions(ctx)
	if err != nil {
		return nil, err
	}
	return catalogImageNamesIn(versions), nil
}

// catalogImageNamesIn is catalogImageNames over the catalog versions.
func catalogImageNamesIn(versions map[string][]*workloadImageVersion) []string {
	names := slices.Sorted(maps.Keys(versions))
	if len(names) > maxCatalogImageNames {
		names = names[:maxCatalogImageNames]
	}
	return names
}

// workloadImageNames is the image_names of a document for the definitions
// defs: the names they pin first, sorted, then every other catalogued name,
// sorted, at most maxCatalogImageNames in all.
func workloadImageNames(defs []routing.WorkloadContainer, versions map[string][]*workloadImageVersion) []string {
	var names []string
	for ref := range pinnedImageRefs(defs) {
		name, _, _ := routing.ParseImageReference(ref)
		names = append(names, name)
	}
	slices.Sort(names)
	names = slices.Compact(names)
	for _, name := range slices.Sorted(maps.Keys(versions)) {
		if !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	if len(names) > maxCatalogImageNames {
		names = names[:maxCatalogImageNames]
	}
	return names
}

// addWorkloadImageKeys sets the held_images and image_names of serverID's
// workload document doc, for the definitions defs on serverID (read when
// nil), only for an agent declaring AgentFeatureWorkloadImages: any other
// agent's document stays byte for byte what it was before the feature. The
// references doc's entries name are kept by the agent anyway and are not
// held. Neither key enters a spec_hash; both enter the ETag, so a change is
// pushed.
func (s *Service) addWorkloadImageKeys(ctx context.Context, serverID string, defs []routing.WorkloadContainer, doc *AgentWorkloadDocumentDTO) error {
	if !s.agentHas(serverID, AgentFeatureWorkloadImages) {
		return nil
	}
	var err error
	if defs == nil {
		if defs, err = s.routes.WorkloadContainersByServer(ctx, serverID); err != nil {
			return err
		}
	}
	versions, err := s.allImageVersions(ctx)
	if err != nil {
		return err
	}
	named := map[string]bool{}
	for _, e := range doc.Containers {
		if name, digest, ok := routing.ParseImageReference(e.Image); ok {
			named[routing.ImageReference(name, digest)] = true
		}
	}
	held, err := s.heldImagesIn(ctx, serverID, defs, named, versions)
	if err != nil {
		return err
	}
	if len(held) > 0 {
		doc.HeldImages = held
	}
	if names := workloadImageNames(defs, versions); len(names) > 0 {
		doc.ImageNames = names
	}
	return nil
}

// --- rollout ----------------------------------------------------------------

// imageRolloutPrincipal is who the gateway's automatic image steps act as
// (pre-copy, switch copies, self-heal): system scope, recorded as the
// initiator of their jobs (spec §5.11). It is never taken from a request.
var imageRolloutPrincipal = auth.Token{UserID: imageActorSystem, Scopes: []string{"system"}}

// Reasons of an image copy (the snapshot's Reason): why it was queued.
const (
	ImageCopyReasonRollout  = "rollout"
	ImageCopyReasonSwitch   = "switch"
	ImageCopyReasonPreCopy  = "pre_copy"
	ImageCopyReasonSelfHeal = "self_heal"
)

// Codes a workload server would refuse an image copy with (imageCopyVerdict)
// beside the copy.* codes it shares with the storage catalog copy.
const (
	ImageReasonServerOffline = "image.server_offline"
	ImageReasonNoPlatform    = "image.no_platform"
	ImageReasonNotAllowed    = "image.not_allowed"
	ImageReasonNoSource      = "image.no_source"
	ImageReasonNoSpace       = "install.no_space"
)

// storageDirWorkloadImages is the disk-telemetry directory kind of a
// workload server's image root.
const storageDirWorkloadImages = "workload_images"

// imageSpaceFactor is how many times a platform's bytes the image root must
// have free: the staged blobs plus Docker's unpacked estimate (spec §5.6).
const imageSpaceFactor = 3

// maxImageRolloutTargets bounds the servers of one rollout.
const maxImageRolloutTargets = 32

// ErrWorkloadImageRolloutInvalid is a rollout request that fails validation;
// the wrapped message names the field.
var ErrWorkloadImageRolloutInvalid = errors.New("workload_image.rollout_invalid")

// ImageRolloutRequest names the workload servers of a rollout (1 to 32).
type ImageRolloutRequest struct {
	ServerIDs []string `json:"server_ids"`
}

// ImageRolloutTargetDTO is one server of a rollout: the image platform it
// would receive (empty when its host platform is unknown), that platform's
// bytes, and whether it can take the copy. Reason is the refusal code when
// it cannot, Remedy what an operator does about it (the exact allowlist
// entry). JobID is the queued copy of a confirmed rollout.
type ImageRolloutTargetDTO struct {
	ServerID   string `json:"server_id"`
	ServerName string `json:"server_name"`
	Platform   string `json:"platform"`
	Bytes      int64  `json:"bytes"`
	Eligible   bool   `json:"eligible"`
	Reason     string `json:"reason,omitempty"`
	Remedy     string `json:"remedy,omitempty"`
	JobID      string `json:"job_id,omitempty"`
}

// imageHostPlatform is the image platform of a host package platform
// (InstallCaps.Platform), "" for a host no image platform runs on.
func imageHostPlatform(p string) string {
	switch p {
	case "linux-x86_64":
		return "linux/amd64"
	case "linux-aarch64":
		return "linux/arm64"
	}
	return ""
}

// imageSource is a ready image package a copy can pull from, with its
// storage server.
type imageSource struct {
	srv routing.AIServer
	pkg routing.StoragePackage
}

// imagePlanInput is what every verdict on one image version shares: the
// version's metadata (metaOK false when no copy of it is catalogued), its
// ready sources the principal may read, sorted by server id, and the system
// settings the agent presence is judged with.
type imagePlanInput struct {
	name, digest string
	meta         routing.StorageImageMeta
	metaOK       bool
	sources      []imageSource
	values       map[string]string
	settingsOK   bool
}

// imagePlanInput collects the input of the verdicts on version digest of
// name, for principal (authorizeStorageCatalog picks the storage servers the
// sources may come from).
func (s *Service) imagePlanInput(ctx context.Context, principal auth.Token, name, digest string) (imagePlanInput, error) {
	in := imagePlanInput{name: name, digest: digest}
	in.values, in.settingsOK = s.systemSettingsSnapshot(ctx)
	servers, err := s.routes.AIServers(ctx)
	if err != nil {
		return imagePlanInput{}, err
	}
	slices.SortFunc(servers, func(a, b routing.AIServer) int { return strings.Compare(a.ID, b.ID) })
	for _, srv := range servers {
		if !srv.HasRole(routing.ServerRoleStorage) {
			continue
		}
		if _, _, err := s.authorizeStorageCatalog(ctx, principal, srv.ID); errors.Is(err, ErrServerNotFound) {
			continue
		} else if err != nil {
			return imagePlanInput{}, err
		}
		pkgs, err := s.routes.StoragePackagesByServer(ctx, srv.ID)
		if err != nil {
			return imagePlanInput{}, err
		}
		slices.SortFunc(pkgs, func(a, b routing.StoragePackage) int { return strings.Compare(a.ID, b.ID) })
		in.addPackages(srv, pkgs)
	}
	return in, nil
}

// addPackages takes the metadata and the ready sources of in's version from
// the packages pkgs of the storage server srv.
func (in *imagePlanInput) addPackages(srv routing.AIServer, pkgs []routing.StoragePackage) {
	for _, p := range pkgs {
		if p.Kind != routing.StorageKindImage || p.Name != in.name || !slices.Contains(workloadImageCatalogStates, p.State) {
			continue
		}
		meta, ok := routing.ParseStorageImageMeta(p.ImageJSON)
		if !ok || meta.IndexDigest != in.digest {
			continue
		}
		if p.State == routing.StoragePackageReady {
			if len(in.sources) == 0 {
				// A ready copy speaks for the version.
				in.meta, in.metaOK = meta, true
			}
			in.sources = append(in.sources, imageSource{srv: srv, pkg: p})
		} else if !in.metaOK {
			in.meta, in.metaOK = meta, true
		}
	}
}

// imageCopyPlan is a verdict on one server: the refusal code (and remedy),
// else the source to copy from. hostPlatform is the server's image platform
// and platform its row of the metadata (offered false when the image lacks
// it or the host platform is unknown).
type imageCopyPlan struct {
	code, remedy string
	hostPlatform string
	platform     routing.StorageImagePlatform
	offered      bool
	src          imageSource
}

// planImageCopy judges a copy of in's version onto dst, whose current state
// of the version is st; the first refusal that applies wins:
//  1. the agent is not online (or its features are unknown):
//     image.server_offline;
//  2. it does not declare workload_images: copy.agent_too_old;
//  3. it has no image root: copy.kind_not_configured;
//  4. the image does not offer its host platform: image.no_platform;
//  5. its allowlist verdict for the name is false: image.not_allowed, with
//     the allowlist entry to add (an unknown verdict refuses nothing);
//  6. the known free space of its image root is below imageSpaceFactor times
//     the platform's bytes: install.no_space;
//  7. no ready source has a network path to it: image.no_source;
//  8. the version is ready there: copy.already_present; a copy is active:
//     copy.already_running.
//
// Without metadata (the version is not catalogued) steps 4 and 6 cannot be
// judged and are skipped; step 5 needs only the name and still applies. An error is a store failure, never a verdict.
func (s *Service) planImageCopy(ctx context.Context, in imagePlanInput, dst routing.AIServer, st WorkloadImageServerState) (imageCopyPlan, error) {
	var plan imageCopyPlan
	refuse := func(code string) (imageCopyPlan, error) {
		plan.code = code
		return plan, nil
	}
	view := s.copyTargetView(ctx, dst)
	plan.hostPlatform = imageHostPlatform(view.caps.Platform)
	plan.platform, plan.offered = offeredImagePlatform(in, plan.hostPlatform)
	online, known, _ := s.workloadAgentState(ctx, dst, in.values, in.settingsOK)
	switch {
	case !online || !known:
		return refuse(ImageReasonServerOffline)
	case !s.agentHas(dst.ID, AgentFeatureWorkloadImages):
		return refuse(CopyReasonAgentTooOld)
	case !view.caps.ImagesDir:
		return refuse(CopyReasonKindNotConfigured)
	case in.metaOK && !plan.offered:
		return refuse(ImageReasonNoPlatform)
	}
	if s.imageNotAllowed(dst.ID, in.name) {
		plan.remedy = "add " + routing.ImageRegistryHost + "/" + in.name + " to workload_docker_allowed_images"
		return refuse(ImageReasonNotAllowed)
	}
	if plan.offered {
		free, known, err := s.newestDiskFree(ctx, dst.ID, storageDirWorkloadImages)
		if err != nil {
			return imageCopyPlan{}, err
		}
		if known && free < imageSpaceFactor*uint64(max(plan.platform.Bytes, 0)) {
			return refuse(ImageReasonNoSpace)
		}
	}
	src, ok, err := s.imageCopySource(ctx, in.sources, dst)
	if err != nil {
		return imageCopyPlan{}, err
	}
	if !ok {
		return refuse(ImageReasonNoSource)
	}
	plan.src = src
	switch {
	case st.State == WorkloadImageStateReady:
		return refuse(CopyReasonAlreadyPresent)
	case imageStateActive(st.State):
		return refuse(CopyReasonAlreadyRunning)
	}
	return plan, nil
}

// offeredImagePlatform is the row of in's metadata for hostPlatform; offered
// is false when the metadata is unknown, the host platform is unknown or the
// image lacks it.
func offeredImagePlatform(in imagePlanInput, hostPlatform string) (platform routing.StorageImagePlatform, offered bool) {
	if !in.metaOK || hostPlatform == "" {
		return platform, false
	}
	i := slices.IndexFunc(in.meta.Platforms, func(p routing.StorageImagePlatform) bool { return p.Platform == hostPlatform })
	if i < 0 {
		return platform, false
	}
	return in.meta.Platforms[i], true
}

// imageNotAllowed reports whether the allowlist verdict of the server
// serverID for the image name is known and false.
func (s *Service) imageNotAllowed(serverID, name string) bool {
	caps := s.workloadCapsOf(serverID)
	if caps == nil || caps.Images == nil {
		return false
	}
	allowed, ok := caps.Images.Verdicts[name]
	return ok && !allowed
}

// imageCopySource is the first of sources (sorted by server id) with a
// network path to dst; a storage server is never its own source.
func (s *Service) imageCopySource(ctx context.Context, sources []imageSource, dst routing.AIServer) (imageSource, bool, error) {
	for _, src := range sources {
		if src.srv.ID == dst.ID {
			continue
		}
		_, err := s.copyNetworkPath(ctx, src.srv, dst)
		if errors.Is(err, errCopyNoNetworkPath) {
			continue
		}
		if err != nil {
			return imageSource{}, false, err
		}
		return src, true, nil
	}
	return imageSource{}, false, nil
}

// imageCopyVerdict is the refusal code (and remedy) a copy of the version
// indexDigest of name onto dst would meet, "" when it would be queued, as
// the gateway's automatic steps see it (imageRolloutPrincipal: every storage
// server may be the source). An error is a store failure, never a verdict.
func (s *Service) imageCopyVerdict(ctx context.Context, name, indexDigest string, dst routing.AIServer) (code, remedy string, err error) {
	in, err := s.imagePlanInput(ctx, imageRolloutPrincipal, name, indexDigest)
	if err != nil {
		return "", "", err
	}
	states, err := s.imageServerStatesFor(ctx, []routing.AIServer{dst})
	if err != nil {
		return "", "", err
	}
	plan, err := s.planImageCopy(ctx, in, dst, states[imageServerKey{IndexDigest: indexDigest, ServerID: dst.ID}])
	if err != nil {
		return "", "", err
	}
	return plan.code, plan.remedy, nil
}

// queueImageCopy queues a copy of the version indexDigest of name onto the
// workload server serverID for principal (initiated_by), for reason (an
// ImageCopyReason*). The target needs the workload right
// (authorizeWorkloadServer, else server.not_found) and the verdict
// (planImageCopy) must admit it, else its code is returned and nothing is
// queued. The job is released at once and the target's workload document
// pushed, so the copy is held before its import ends.
func (s *Service) queueImageCopy(ctx context.Context, principal auth.Token, name, indexDigest, serverID, reason string) (jobID, code string, err error) {
	dst, plan, err := s.planCallerImageCopy(ctx, principal, name, indexDigest, serverID, "")
	if err != nil || plan.code != "" {
		return "", plan.code, err
	}
	job, code, err := s.insertImageCopy(ctx, principal, plan, dst, reason, "")
	if err != nil || code != "" {
		return "", code, err
	}
	s.startImageCopies(ctx, []routing.StorageJob{job})
	return job.ID, "", nil
}

// planCallerImageCopy is the verdict on a copy of the version indexDigest
// of name onto serverID for principal (queueImageCopy): server.not_found
// without the workload right on the target, else planImageCopy's on the
// version's state there, where the copy ignoreJobID ("" for none: a stalled
// copy the caller's retry is about to end) counts as no copy.
func (s *Service) planCallerImageCopy(ctx context.Context, principal auth.Token, name, indexDigest, serverID, ignoreJobID string) (routing.AIServer, imageCopyPlan, error) {
	dst, err := s.authorizeWorkloadServer(ctx, principal, serverID)
	if errors.Is(err, ErrServerNotFound) {
		return routing.AIServer{}, imageCopyPlan{code: copyResultServerNotFound}, nil
	}
	if err != nil {
		return routing.AIServer{}, imageCopyPlan{}, err
	}
	in, err := s.imagePlanInput(ctx, principal, name, indexDigest)
	if err != nil {
		return routing.AIServer{}, imageCopyPlan{}, err
	}
	states, err := s.imageServerStatesFor(ctx, []routing.AIServer{dst})
	if err != nil {
		return routing.AIServer{}, imageCopyPlan{}, err
	}
	st := states[imageServerKey{IndexDigest: indexDigest, ServerID: dst.ID}]
	if ignoreJobID != "" && st.JobID == ignoreJobID {
		st = WorkloadImageServerState{}
	}
	plan, err := s.planImageCopy(ctx, in, dst, st)
	if err != nil {
		return routing.AIServer{}, imageCopyPlan{}, err
	}
	return dst, plan, nil
}

// insertImageCopy writes the queued copy plan admits (insertCopyJob), for
// reason; retryOf is the stalled copy a stall retry replaces ("" for any
// other copy). A package that changed or is busy since the verdict is its
// code, as for a storage catalog copy.
func (s *Service) insertImageCopy(ctx context.Context, principal auth.Token, plan imageCopyPlan, dst routing.AIServer, reason, retryOf string) (routing.StorageJob, string, error) {
	job, code, err := s.insertCopyJob(ctx, principal, plan.src.srv, dst, routing.StorageInstallTargetNative, plan.src.pkg,
		copyLinks{imagePlatform: plan.platform.Platform, reason: reason, retryOf: retryOf})
	switch {
	case errors.Is(err, ErrStoragePackageNotReady), errors.Is(err, ErrStoragePackageBusy):
		return routing.StorageJob{}, err.Error(), nil
	case err != nil:
		return routing.StorageJob{}, "", err
	}
	if code == "" {
		logImageStep(ctx, slog.LevelInfo, "copy queued", imageLogFields{
			Actor: principal.UserID,
			Image: plan.src.pkg.Name, Version: plan.src.pkg.Version, Server: dst.ID, Job: job.ID, Reason: reason,
		})
	}
	return job, code, nil
}

// startImageCopies runs what follows queued image copies: the storage policy
// pass, the release of each source's and target's queued jobs, and a push of
// every target's workload document (its held images now name the copy).
func (s *Service) startImageCopies(ctx context.Context, created []routing.StorageJob) {
	if len(created) == 0 {
		return
	}
	s.reconcileStoragePoliciesForCopy(ctx)
	bySource := map[string][]routing.StorageJob{}
	for _, j := range created {
		bySource[j.SourceServerID] = append(bySource[j.SourceServerID], j)
	}
	for _, src := range slices.Sorted(maps.Keys(bySource)) {
		s.releaseCopyJobs(context.WithoutCancel(ctx), src, bySource[src])
	}
	for _, j := range created {
		s.workloadDocumentChanged(j.TargetServerID)
	}
}

// imageCopySnapshot gives the snapshot of a copy of the image package pkg
// the platform variant it delivers: the platform's row of the metadata as
// Image, its layer count, and the platform as the package platform (the
// agent requires them equal). It returns the job's byte total: the
// platform's bytes plus oci-layout, index.json and the index blob. Metadata
// that does not parse, lacks the platform, or a layout without those files
// is ErrStoragePackageNotReady.
func imageCopySnapshot(snap *StorageJobSnapshot, pkg routing.StoragePackage, platform string) (int64, error) {
	meta, ok := routing.ParseStorageImageMeta(pkg.ImageJSON)
	if !ok || pkg.Kind != routing.StorageKindImage {
		return 0, ErrStoragePackageNotReady
	}
	i := slices.IndexFunc(meta.Platforms, func(p routing.StorageImagePlatform) bool { return p.Platform == platform })
	if i < 0 {
		return 0, ErrStoragePackageNotReady
	}
	p := meta.Platforms[i]
	snap.Image = &AgentImageCopyDTO{
		IndexDigest: meta.IndexDigest, Platform: p.Platform, ManifestDigest: p.ManifestDigest, ConfigDigest: p.ConfigDigest, Bytes: p.Bytes,
	}
	snap.ImageLayers = p.Layers
	snap.Platform = p.Platform
	for _, o := range meta.Platforms {
		if o.Platform != p.Platform {
			snap.ImageOtherBlobs = append(snap.ImageOtherBlobs, o.ManifestDigest, o.ConfigDigest)
		}
	}
	head := map[string]bool{storageImageLayoutFile: false, storageImageIndexFile: false, imageBlobRel(meta.IndexDigest): false}
	total := p.Bytes
	for _, f := range snap.Files {
		if seen, ok := head[f.RelPath]; ok && !seen {
			head[f.RelPath] = true
			total += f.Size
		}
	}
	for _, seen := range head {
		if !seen {
			return 0, ErrStoragePackageNotReady
		}
	}
	return total, nil
}

// imageBlobRel is the layout rel_path of the blob with digest
// sha256:<hex>.
func imageBlobRel(digest string) string {
	return storageImageBlobsDir + strings.TrimPrefix(digest, "sha256:")
}

// activeImageCopy reports whether a queued or running copy onto dstID sends
// the same image version as the image package pkg, from any source.
func activeImageCopy(active []routing.StorageJob, pkg routing.StoragePackage, dstID string) bool {
	meta, ok := routing.ParseStorageImageMeta(pkg.ImageJSON)
	if !ok {
		return false
	}
	return slices.ContainsFunc(active, func(j routing.StorageJob) bool {
		if j.Kind != routing.StorageJobCopy || j.TargetServerID != dstID {
			return false
		}
		name, digest, ok := imageCopyVersion(j)
		return ok && name == pkg.Name && digest == meta.IndexDigest
	})
}

// imageCopyEnded pushes the target's workload document when job, a copy
// that just ended (done, failed or cancelled), sent an image: its held
// images follow at once, not at the agent's next poll.
func (s *Service) imageCopyEnded(job routing.StorageJob) {
	if job.Kind != routing.StorageJobCopy {
		return
	}
	if _, _, ok := imageCopyVersion(job); ok {
		s.workloadDocumentChanged(job.TargetServerID)
	}
}

// imageCatalogChanged pushes the workload document of every server whose
// agent declares workload_images: a new catalog version changes their
// image_names and held images.
func (s *Service) imageCatalogChanged(ctx context.Context) {
	if s.workloadChanged == nil {
		return
	}
	servers, err := s.routes.AIServers(ctx)
	if err != nil {
		logImageStep(ctx, slog.LevelWarn, "listing servers for the document push failed", imageLogFields{
			Actor: imageActorSystem,
			Code:  imageErrCode(err),
		})
		return
	}
	for _, srv := range servers {
		if s.agentHas(srv.ID, AgentFeatureWorkloadImages) {
			s.workloadDocumentChanged(srv.ID)
		}
	}
}

// normalizeImageRolloutTargets validates and deduplicates the requested
// servers, keeping the request order.
func normalizeImageRolloutTargets(req ImageRolloutRequest) ([]string, error) {
	invalid := func(msg string) error { return fmt.Errorf("%w: %s", ErrWorkloadImageRolloutInvalid, msg) }
	if len(req.ServerIDs) > maxImageRolloutTargets {
		return nil, invalid(fmt.Sprintf("a rollout has 1 to %d servers", maxImageRolloutTargets))
	}
	out := make([]string, 0, len(req.ServerIDs))
	for _, id := range req.ServerIDs {
		id = strings.TrimSpace(id)
		if !routing.ValidStorageSegment(id) {
			return nil, invalid("a server id must be a safe segment of at most 128 characters")
		}
		if !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	if len(out) == 0 {
		return nil, invalid(fmt.Sprintf("a rollout has 1 to %d servers", maxImageRolloutTargets))
	}
	return out, nil
}

// WorkloadImageRollout previews (confirm false) or queues (confirm true) the
// copies of version of the image name onto the requested workload servers
// (spec §5.6, §5.10). The version must be one the caller sees in the catalog
// (else ErrWorkloadImageNotFound); each source is the first ready package of
// the version, by server id, on a storage server the caller may read with a
// network path to the target. Each target needs the workload right
// (authorizeWorkloadServer, never the AI right: a workload-only server has
// no ai role), else its row is server.not_found. Every other row carries the
// verdict (planImageCopy); with confirm an eligible row gets its queued job,
// reason rollout, initiated by the caller.
func (s *Service) WorkloadImageRollout(ctx context.Context, principal auth.Token, name, version string, req ImageRolloutRequest, confirm bool) ([]ImageRolloutTargetDTO, error) {
	if err := s.requireWorkloadImageModules(ctx); err != nil {
		return nil, err
	}
	ids, err := normalizeImageRolloutTargets(req)
	if err != nil {
		return nil, err
	}
	if !routing.ValidImageName(name) || !routing.ValidStorageSegment(version) {
		return nil, ErrWorkloadImageNotFound
	}
	digest, err := s.rolloutVersionDigest(ctx, principal, name, version)
	if err != nil {
		return nil, err
	}
	in, err := s.imagePlanInput(ctx, principal, name, digest)
	if err != nil {
		return nil, err
	}
	rows, dsts, targets, err := s.authorizeRolloutTargets(ctx, principal, ids)
	if err != nil {
		return nil, err
	}
	states, err := s.imageServerStatesFor(ctx, targets)
	if err != nil {
		return nil, err
	}
	created, err := s.planRolloutRows(ctx, principal, in, dsts, states, rows, confirm)
	if err != nil {
		return nil, err
	}
	s.startImageCopies(ctx, created)
	return rows, nil
}

// planRolloutRows fills the row of each authorized target dsts (by index)
// with the verdict on in's version there and, with confirm, queues the copy
// of each eligible row. It returns the queued copies for the caller to start.
func (s *Service) planRolloutRows(ctx context.Context, principal auth.Token, in imagePlanInput, dsts []*routing.AIServer, states map[imageServerKey]WorkloadImageServerState, rows []ImageRolloutTargetDTO, confirm bool) ([]routing.StorageJob, error) {
	var created []routing.StorageJob
	for k, dst := range dsts {
		if dst == nil {
			continue
		}
		plan, err := s.planImageCopy(ctx, in, *dst, states[imageServerKey{IndexDigest: in.digest, ServerID: dst.ID}])
		if err != nil {
			return nil, err
		}
		row := &rows[k]
		row.ServerName, row.Platform, row.Bytes = dst.Name, plan.hostPlatform, plan.platform.Bytes
		row.Reason, row.Remedy, row.Eligible = plan.code, plan.remedy, plan.code == ""
		if !confirm || !row.Eligible {
			continue
		}
		if job, ok := s.queueRolloutRow(ctx, principal, plan, *dst, row); ok {
			created = append(created, job)
		}
	}
	return created, nil
}

// rolloutVersionDigest is the index digest of the version of the image name
// the caller sees in the catalog, else ErrWorkloadImageNotFound.
func (s *Service) rolloutVersionDigest(ctx context.Context, principal auth.Token, name, version string) (string, error) {
	cat, err := s.loadWorkloadImageCatalog(ctx, principal, name)
	if err != nil {
		return "", err
	}
	i := slices.IndexFunc(cat.images[name], func(v *workloadImageVersion) bool {
		return v.hasMeta && slices.ContainsFunc(v.copies, func(p routing.StoragePackage) bool { return p.Version == version })
	})
	if i < 0 {
		return "", ErrWorkloadImageNotFound
	}
	return cat.images[name][i].meta.IndexDigest, nil
}

// authorizeRolloutTargets prepares the rows of a rollout onto the servers
// ids: the row of each (server.not_found without the workload right), the
// authorized target of each by index (nil for one refused) and the
// authorized targets in order.
func (s *Service) authorizeRolloutTargets(ctx context.Context, principal auth.Token, ids []string) ([]ImageRolloutTargetDTO, []*routing.AIServer, []routing.AIServer, error) {
	rows := make([]ImageRolloutTargetDTO, len(ids))
	var targets []routing.AIServer
	dsts := make([]*routing.AIServer, len(ids))
	for k, id := range ids {
		rows[k].ServerID = id
		dst, err := s.authorizeWorkloadServer(ctx, principal, id)
		if errors.Is(err, ErrServerNotFound) {
			rows[k].Reason = copyResultServerNotFound
			continue
		}
		if err != nil {
			return nil, nil, nil, err
		}
		dsts[k] = &dst
		targets = append(targets, dst)
	}
	return rows, dsts, targets, nil
}

// queueRolloutRow queues the copy plan admits onto dst for the eligible row
// of a confirmed rollout and sets the row's job id, or its refusal. ok is
// true when a copy was queued, for the caller to start. A failure ends this
// target only: the ones queued before it keep their jobs.
func (s *Service) queueRolloutRow(ctx context.Context, principal auth.Token, plan imageCopyPlan, dst routing.AIServer, row *ImageRolloutTargetDTO) (job routing.StorageJob, ok bool) {
	job, code, err := s.insertImageCopy(ctx, principal, plan, dst, ImageCopyReasonRollout, "")
	switch {
	case err != nil:
		logImageStep(ctx, slog.LevelWarn, "queueing a rollout copy failed", imageLogFields{
			Actor:  principal.UserID,
			Server: dst.ID, Code: imageErrCode(err),
		})
		row.Eligible, row.Reason = false, CopyResultFailed
	case code != "":
		row.Eligible, row.Reason = false, code
	default:
		row.JobID = job.ID
		return job, true
	}
	return job, false
}

// --- pre-copy -----------------------------------------------------------------

// preCopyRetryAfterFailure is how long after a pre-copy job of a version onto
// a server failed the pre-copy pass leaves that server without a new one.
const preCopyRetryAfterFailure = time.Hour

// imageCopyTarget is one copy the gateway queues by itself (pre-copy, drift
// self-heal, stall retry): the version digest (labelled version) of the
// image name onto the workload server serverID; retryOf is the stalled copy
// a stall retry replaces, "" for any other.
type imageCopyTarget struct{ name, version, digest, serverID, retryOf string }

// PreCopyWorkloadImages is one pass of the pre-copy at now (spec §5.1,
// §5.9): for each image name, L is its latest version ready on a storage
// server (latestImageVersion). Every server with a definition pinning a
// catalogued version of that name older than L (newerLatestImage) gets a
// copy of L queued as the image-rollout system, reason pre_copy, so a later
// switch finds it ready; the copy is held as next meanwhile
// (heldImagesIn). Uploaded images and reference builds alike; a definition
// on a registry image takes no part. The pre-copy delivers a version to a
// server once (preCopyBlocked); a server is skipped when
//   - L is ready there or a copy of it is on its way;
//   - a copy of L onto it is done, whatever its reason: a version the agent
//     then reports failed is not retried automatically, and one it no
//     longer reports is the drift self-heal's to deliver again, within its
//     bound (spec §5.10);
//   - a copy of L onto it failed with image.copy_stalled, however long ago:
//     the stall detection's retry stalled as well, and an operator decides;
//   - a pre-copy job of L onto it failed less than preCopyRetryAfterFailure
//     before now;
//   - the verdict refuses the copy (planImageCopy): the refusal is left to
//     the monitoring, and the next pass judges again.
//
// Each target server's copy history is read once per pass, each version's
// plan input once, and the queued copies are started together
// (startImageCopies). It takes no image switch lock: a copy changes no
// definition. Both modules must be on, else the pass does nothing. A failing
// target is logged and left for the next pass; the errors are joined.
func (s *Service) PreCopyWorkloadImages(ctx context.Context, now time.Time) error {
	if s.requireWorkloadImageModules(ctx) != nil {
		return nil
	}
	targets, err := s.preCopyTargets(ctx)
	if err != nil || len(targets) == 0 {
		return err
	}
	history := map[string][]routing.StorageJob{}
	states := map[imageServerKey]WorkloadImageServerState{}
	desire := s.newImageDesire()
	for _, t := range targets {
		if _, read := history[t.serverID]; read {
			continue
		}
		jobs, err := s.routes.StorageCopyJobsByTarget(ctx, t.serverID, false, 0)
		if err != nil {
			return err
		}
		history[t.serverID] = jobs
		if err := s.addImageServerStates(ctx, t.serverID, jobs, now, desire, states); err != nil {
			return err
		}
	}
	inputs := map[[2]string]imagePlanInput{}
	var created []routing.StorageJob
	var errs []error
	for _, t := range targets {
		if preCopyBlocked(t, history[t.serverID], now) {
			continue
		}
		job, _, err := s.autoImageCopy(ctx, t, states[imageServerKey{IndexDigest: t.digest, ServerID: t.serverID}], inputs, ImageCopyReasonPreCopy)
		switch {
		case err != nil:
			logImageStep(ctx, slog.LevelWarn, "pre-copying a version failed", imageLogFields{
				Actor: imageActorSystem,
				Image: t.name, Version: t.version, Server: t.serverID, Code: imageErrCode(err),
			})
			errs = append(errs, err)
		case job != nil:
			created = append(created, *job)
		}
	}
	s.startImageCopies(ctx, created)
	return errors.Join(errs...)
}

// preCopyTargets are the pre-copies PreCopyWorkloadImages considers, one per
// (image name, latest version, server), sorted by server, name and digest.
func (s *Service) preCopyTargets(ctx context.Context) ([]imageCopyTarget, error) {
	defs, err := s.routes.WorkloadContainers(ctx)
	if err != nil {
		return nil, err
	}
	versions, err := s.allImageVersions(ctx)
	if err != nil {
		return nil, err
	}
	set := map[imageCopyTarget]bool{}
	for _, c := range defs {
		name, digest, ok := routing.ParseImageReference(c.Image)
		if !ok {
			continue
		}
		if latest, newer := newerLatestImage(versions[name], digest); newer {
			version := latestImageVersion(versions[name]).head.Version
			set[imageCopyTarget{name: name, version: version, digest: latest, serverID: c.ServerID}] = true
		}
	}
	return slices.SortedFunc(maps.Keys(set), func(a, b imageCopyTarget) int {
		return cmp.Or(strings.Compare(a.serverID, b.serverID), strings.Compare(a.name, b.name), strings.Compare(a.digest, b.digest))
	}), nil
}

// preCopyBlocked reports whether the copy history jobs of t's server (newest
// first) hold the pre-copy t back at now: a done copy of its version (any
// reason: the pre-copy delivers once), a copy of it that failed with
// image.copy_stalled (any reason and age: a stalled retry waits for an
// operator, DetectWorkloadImageStalls), or a pre-copy of it that failed less
// than preCopyRetryAfterFailure before now.
func preCopyBlocked(t imageCopyTarget, jobs []routing.StorageJob, now time.Time) bool {
	return slices.ContainsFunc(jobs, func(j routing.StorageJob) bool { return preCopyHeldBy(t, j, now) })
}

// preCopyHeldBy reports whether the copy j holds the pre-copy t back at now
// (preCopyBlocked).
func preCopyHeldBy(t imageCopyTarget, j routing.StorageJob, now time.Time) bool {
	if j.State != routing.StorageJobDone && j.State != routing.StorageJobFailed {
		return false
	}
	if name, digest, ok := imageCopyVersion(j); !ok || name != t.name || digest != t.digest {
		return false
	}
	if j.State == routing.StorageJobDone || j.ErrorCode == CodeImageCopyStalled {
		return true
	}
	if j.FinishedAt == nil || now.Sub(*j.FinishedAt) >= preCopyRetryAfterFailure {
		return false
	}
	snap, ok := parseStorageSnapshot(j)
	return ok && snap.Reason == ImageCopyReasonPreCopy
}

// autoImageCopy inserts the copy t for reason as the image-rollout system
// (insertImageCopy) when its verdict admits it (planAutoImageCopy); job is
// nil otherwise, and code the refusal. inputs caches the plan input of each
// version for the pass. The caller starts the inserted copies
// (startImageCopies), so a pass runs one storage policy pass.
func (s *Service) autoImageCopy(ctx context.Context, t imageCopyTarget, st WorkloadImageServerState, inputs map[[2]string]imagePlanInput, reason string) (job *routing.StorageJob, code string, err error) {
	refused := func(code string) (*routing.StorageJob, string, error) {
		logImageStep(ctx, slog.LevelDebug, "automatic copy refused", imageLogFields{
			Actor: imageActorSystem,
			Image: t.name, Version: t.version, Digest: t.digest, Server: t.serverID, State: reason, Code: code, Outcome: "refused",
		})
		return nil, code, nil
	}
	dst, plan, err := s.planAutoImageCopy(ctx, t, st, inputs)
	if err != nil {
		return nil, "", err
	}
	if plan.code != "" {
		return refused(plan.code)
	}
	inserted, code, err := s.insertImageCopy(ctx, imageRolloutPrincipal, plan, dst, reason, t.retryOf)
	if err != nil {
		return nil, "", err
	}
	if code != "" {
		return refused(code)
	}
	return &inserted, "", nil
}

// planAutoImageCopy is the verdict on the automatic copy t, whose
// version's state on the server is st: copy.already_present when it is
// ready there, copy.already_running when it is on its way,
// server.not_found when the target is not a workload server the
// image-rollout system may serve, else planImageCopy's. dst is the target
// when the verdict got that far. inputs caches the plan input of each
// version.
func (s *Service) planAutoImageCopy(ctx context.Context, t imageCopyTarget, st WorkloadImageServerState, inputs map[[2]string]imagePlanInput) (routing.AIServer, imageCopyPlan, error) {
	switch {
	case st.State == WorkloadImageStateReady:
		return routing.AIServer{}, imageCopyPlan{code: CopyReasonAlreadyPresent}, nil
	case imageStateActive(st.State):
		return routing.AIServer{}, imageCopyPlan{code: CopyReasonAlreadyRunning}, nil
	}
	dst, err := s.authorizeWorkloadServer(ctx, imageRolloutPrincipal, t.serverID)
	if errors.Is(err, ErrServerNotFound) {
		return routing.AIServer{}, imageCopyPlan{code: copyResultServerNotFound}, nil
	}
	if err != nil {
		return routing.AIServer{}, imageCopyPlan{}, err
	}
	key := [2]string{t.name, t.digest}
	in, cached := inputs[key]
	if !cached {
		if in, err = s.imagePlanInput(ctx, imageRolloutPrincipal, t.name, t.digest); err != nil {
			return routing.AIServer{}, imageCopyPlan{}, err
		}
		inputs[key] = in
	}
	plan, err := s.planImageCopy(ctx, in, dst, st)
	if err != nil {
		return routing.AIServer{}, imageCopyPlan{}, err
	}
	return dst, plan, nil
}

// --- per-server states --------------------------------------------------------

// States of an image version on a workload server (WorkloadImageServerState).
const (
	WorkloadImageStateQueued    = "queued"
	WorkloadImageStateCopying   = "copying"
	WorkloadImageStateVerifying = "verifying"
	WorkloadImageStateImporting = "importing"
	WorkloadImageStatePreparing = "preparing"
	WorkloadImageStateReady     = "ready"
	WorkloadImageStateFailed    = "failed"
	// WorkloadImageStateMissing is a delivered version the server no longer
	// holds although the gateway wants it there (imageDrifted); the drift
	// self-heal copies it again (HealWorkloadImageDrift).
	WorkloadImageStateMissing = "missing"
	// WorkloadImageStateStalled is a running copy whose progress has not
	// changed for imageCopyStallAfter (DetectWorkloadImageStalls).
	WorkloadImageStateStalled = "stalled"
)

// imageServerKey keys the state of an image version (its index digest) on a
// server.
type imageServerKey struct{ IndexDigest, ServerID string }

// WorkloadImageServerState is the state of an image version on a workload
// server: one of the WorkloadImageState* constants, the failure code, the
// copy job it comes from and that job's source storage server, the bytes
// moved and to move, and since when it holds (the job's creation, start or
// end).
type WorkloadImageServerState struct {
	State, Code, JobID    string
	SourceServerID        string
	BytesDone, BytesTotal int64
	Since                 time.Time
}

// WorkloadImageServerDTO is one cell of an image's matrix: a version's state
// on one workload server. SourceServerID is the storage server of the cell's
// copy job, where the job is listed; it is set only when the caller may read
// that storage server (authorizeStorageCatalog).
type WorkloadImageServerDTO struct {
	ServerID       string    `json:"server_id"`
	ServerName     string    `json:"server_name"`
	SourceServerID string    `json:"source_server_id,omitempty"`
	State          string    `json:"state"`
	Code           string    `json:"code"`
	JobID          string    `json:"job_id"`
	BytesDone      int64     `json:"bytes_done"`
	BytesTotal     int64     `json:"bytes_total"`
	Since          time.Time `json:"since"`
}

// SetStorageJobProgressLookup sets (or replaces) how the live progress of a
// running storage job is read (the gateway's progress registry); nil reads
// none. A setter for the same construction-order reason as
// SetTransferDocumentChangedHook.
func (s *Service) SetStorageJobProgressLookup(fn func(jobID string) (StorageJobProgressDTO, bool)) {
	s.storageJobProgress = fn
}

// imageStateActive reports whether state is a copy on its way (a stalled
// copy still runs until the stall detection ends it).
func imageStateActive(state string) bool {
	switch state {
	case WorkloadImageStateQueued, WorkloadImageStateCopying, WorkloadImageStateVerifying,
		WorkloadImageStateImporting, WorkloadImageStatePreparing, WorkloadImageStateStalled:
		return true
	}
	return false
}

// imageServerStates is the state of every image version on every workload
// server that has one (imageServerStatesFor).
func (s *Service) imageServerStates(ctx context.Context) (map[imageServerKey]WorkloadImageServerState, error) {
	servers, err := s.routes.AIServers(ctx)
	if err != nil {
		return nil, err
	}
	servers = slices.DeleteFunc(servers, func(srv routing.AIServer) bool { return !srv.HasRole(routing.ServerRoleWorkload) })
	return s.imageServerStatesFor(ctx, servers)
}

// imageServerStatesFor is the state of every image version on servers that
// has one, from the newest image copy job per (version, server) that was
// not cancelled (a cancelled copy leaves what was there):
//   - queued is queued;
//   - running follows the phase the agent last reported: transferring is
//     copying, verifying and installing (the verified files committed) are
//     verifying, importing and preparing are themselves, queued is queued,
//     and no known phase is copying; a copy the stall detection saw frozen
//     for imageCopyStallAfter is stalled (copyStalled);
//   - failed is failed with the job's code;
//   - done is ready while the agent reports the image present, failed with
//     the agent's code while it reports it failed, and importing or
//     preparing while it reports that. Reported missing, or not reported at
//     all, it is importing until a sample of the server arrives more than
//     imageDriftGrace after the job finished: the agent reports the image's
//     status only once its document holds it, and until then the copy counts
//     as on its way (imageCopyVerdict refuses a second one). After that it is
//     missing when it drifted (imageDrifted), else it has no state;
//   - a failed copy that drifted (any reason but a stall, imageDrifted) is
//     missing as well, so the self-heal delivers it.
//
// Missing is failed with image.drift_retries_exhausted once
// imageSelfHealLimit self-heal copies of the version onto the server were
// created in the imageSelfHealWindow before now, at or after the bound's
// reset point (selfHealAttempts, imageDesire.healReset). So is
// a version the agent reports missing whose only copies are cancelled,
// once they reach that bound (addExhaustedUncopied); below it such a
// version has no state.
func (s *Service) imageServerStatesFor(ctx context.Context, servers []routing.AIServer) (map[imageServerKey]WorkloadImageServerState, error) {
	out := map[imageServerKey]WorkloadImageServerState{}
	now := s.clock()
	desire := s.newImageDesire()
	for _, srv := range servers {
		jobs, err := s.routes.StorageJobsByTargetKind(ctx, srv.ID, routing.StorageJobCopy, false, 0)
		if err != nil {
			return nil, err
		}
		if err := s.addImageServerStates(ctx, srv.ID, jobs, now, desire, out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// addImageServerStates adds to out the state of every image version on
// serverID that has one at now, from its copy jobs (newest first), as
// imageServerStatesFor describes; desire answers which versions the gateway
// wants there.
func (s *Service) addImageServerStates(ctx context.Context, serverID string, jobs []routing.StorageJob, now time.Time, desire *imageDesire, out map[imageServerKey]WorkloadImageServerState) error {
	return s.addImageServerStatesFrom(ctx, s.imageServerViewOf(serverID), jobs, now, desire, out)
}

// addImageServerStatesFrom is addImageServerStates for the server of the
// view v.
func (s *Service) addImageServerStatesFrom(ctx context.Context, v imageServerView, jobs []routing.StorageJob, now time.Time, desire *imageDesire, out map[imageServerKey]WorkloadImageServerState) error {
	seen := map[string]bool{}
	for _, j := range jobs { // newest first
		if j.State == routing.StorageJobCancelled {
			continue
		}
		name, digest, ok := imageCopyVersion(j)
		if !ok || seen[digest] {
			continue
		}
		seen[digest] = true
		key := imageServerKey{IndexDigest: digest, ServerID: v.serverID}
		drifted, err := imageDrifted(ctx, desire, v, j, routing.ImageReference(name, digest))
		if err != nil {
			return err
		}
		if drifted {
			reset, err := desire.healReset(ctx, v.serverID, digest)
			if err != nil {
				return err
			}
			out[key] = driftedImageState(j, jobs, digest, now, reset)
			continue
		}
		if st, ok := s.imageJobState(j, v.entries[digest], now, v); ok {
			out[key] = st
		}
	}
	return addExhaustedUncopied(ctx, desire, v, jobs, seen, now, out)
}

// reportedImageEntries is the entries of report by index digest (none for
// a nil report).
func reportedImageEntries(report *WorkloadImageReport) map[string]WorkloadImageEntry {
	out := map[string]WorkloadImageEntry{}
	if report == nil {
		return out
	}
	for _, e := range report.Entries {
		if _, digest, ok := routing.ParseImageReference(e.Image); ok {
			out[digest] = e
		}
	}
	return out
}

// imageJobState maps one image copy job, with entry the agent's entry for
// its version in the view v (zero when it reports none), to a state at now
// (imageServerStatesFor), for a copy that did not drift; ok is false for
// none.
func (s *Service) imageJobState(j routing.StorageJob, entry WorkloadImageEntry, now time.Time, v imageServerView) (WorkloadImageServerState, bool) {
	st := WorkloadImageServerState{JobID: j.ID, SourceServerID: j.SourceServerID, BytesTotal: j.BytesTotal, Since: j.CreatedAt}
	if j.FinishedAt != nil {
		st.Since = *j.FinishedAt
	}
	switch j.State {
	case routing.StorageJobQueued:
		st.State = WorkloadImageStateQueued
	case routing.StorageJobRunning:
		if j.StartedAt != nil {
			st.Since = *j.StartedAt
		}
		phase := s.copyPhaseOf(j.ID, &st)
		st.State = imageStateOfPhase(phase)
		if s.copyStalled(j.ID, phase, st.BytesDone, now) {
			st.State = WorkloadImageStateStalled
		}
	case routing.StorageJobFailed:
		st.State, st.Code = WorkloadImageStateFailed, j.ErrorCode
	case routing.StorageJobDone:
		switch {
		case entry.State == "present":
			st.State, st.BytesDone = WorkloadImageStateReady, j.BytesTotal
		case entry.State == "failed":
			st.State, st.Code = WorkloadImageStateFailed, entry.Code
		case entry.State == transferPhaseImporting:
			// The transfer is over: every byte arrived.
			st.State, st.BytesDone = WorkloadImageStateImporting, j.BytesTotal
		case entry.State == transferPhasePreparing:
			st.State, st.BytesDone = WorkloadImageStatePreparing, j.BytesTotal
		case !v.judges(j):
			// Not reported yet, or reported missing before its import began
			// (the agent keeps and reports the version only once its
			// document names it): no sample received more than
			// imageDriftGrace after the job finished judges it yet.
			st.State, st.BytesDone = WorkloadImageStateImporting, j.BytesTotal
		default:
			return WorkloadImageServerState{}, false
		}
	default:
		return WorkloadImageServerState{}, false
	}
	return st, true
}

// copyPhaseOf is the phase the target last reported for the running copy
// jobID, from the live progress (which also sets st's bytes) or else the
// phase the portal noted; "" when neither knows one.
func (s *Service) copyPhaseOf(jobID string, st *WorkloadImageServerState) string {
	if s.storageJobProgress != nil {
		if p, ok := s.storageJobProgress(jobID); ok {
			st.BytesDone = p.BytesDone
			if p.BytesTotal > 0 {
				st.BytesTotal = p.BytesTotal
			}
			return p.Phase
		}
	}
	s.storage.mu.Lock()
	defer s.storage.mu.Unlock()
	return s.storage.copyPhase[jobID]
}

// imageStateOfPhase maps a running image copy's reported phase to its state.
func imageStateOfPhase(phase string) string {
	switch phase {
	case "queued":
		return WorkloadImageStateQueued
	case "verifying", "installing":
		return WorkloadImageStateVerifying
	case transferPhaseImporting:
		return WorkloadImageStateImporting
	case transferPhasePreparing:
		return WorkloadImageStatePreparing
	}
	return WorkloadImageStateCopying
}

// imageMatrix is the matrix row of the version digest: its state on each of
// servers that has one, sorted by server name, then id. A cell names its
// job's source storage server only when readable says the caller may read
// it.
func imageMatrix(digest string, servers []routing.AIServer, states map[imageServerKey]WorkloadImageServerState, readable map[string]bool) []WorkloadImageServerDTO {
	out := []WorkloadImageServerDTO{}
	if digest == "" {
		return out
	}
	for _, srv := range servers {
		st, ok := states[imageServerKey{IndexDigest: digest, ServerID: srv.ID}]
		if !ok {
			continue
		}
		dto := WorkloadImageServerDTO{
			ServerID: srv.ID, ServerName: srv.Name, State: st.State, Code: st.Code, JobID: st.JobID,
			BytesDone: st.BytesDone, BytesTotal: st.BytesTotal, Since: st.Since,
		}
		if readable[st.SourceServerID] {
			dto.SourceServerID = st.SourceServerID
		}
		out = append(out, dto)
	}
	slices.SortFunc(out, func(a, b WorkloadImageServerDTO) int {
		return cmp.Or(strings.Compare(a.ServerName, b.ServerName), strings.Compare(a.ServerID, b.ServerID))
	})
	return out
}

// readableImageSources is, of the source storage servers states name, those
// principal may read (authorizeStorageCatalog).
func (s *Service) readableImageSources(ctx context.Context, principal auth.Token, states map[imageServerKey]WorkloadImageServerState) (map[string]bool, error) {
	out := map[string]bool{}
	for _, st := range states {
		id := st.SourceServerID
		if _, known := out[id]; known || id == "" {
			continue
		}
		_, _, err := s.authorizeStorageCatalog(ctx, principal, id)
		switch {
		case errors.Is(err, ErrServerNotFound):
			out[id] = false
		case err != nil:
			return nil, err
		default:
			out[id] = true
		}
	}
	return out, nil
}
