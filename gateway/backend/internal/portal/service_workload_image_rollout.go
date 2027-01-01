// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"cmp"
	"context"
	"maps"
	"op-ai-gateway/internal/routing"
	"slices"
	"strings"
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
// else when first catalogued). Every hold is next:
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
func (s *Service) heldImagesIn(ctx context.Context, serverID string, defs []routing.WorkloadContainer, named map[string]bool, versions map[string][]*workloadImageVersion) ([]AgentHeldImageDTO, error) {
	held := map[AgentHeldImageDTO]bool{}
	hold := func(ref string) { held[AgentHeldImageDTO{Image: ref, Reason: HeldReasonNext}] = true }
	pinned := map[string]bool{}
	// newestPin is, per image name, the rank of the newest catalogued version
	// a definition pins.
	newestPin := map[string]int{}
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
	jobs, err := s.routes.StorageCopyJobsByTarget(ctx, serverID, false, 0)
	if err != nil {
		return nil, err
	}
	// newestDone is, per image name, the rank of the newest catalogued
	// version a done copy delivered.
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
	for name, r := range newestDone {
		if pin, seen := newestPin[name]; seen && r >= pin {
			continue
		}
		hold(routing.ImageReference(name, versions[name][r].meta.IndexDigest))
	}
	out := slices.Collect(maps.Keys(held))
	slices.SortFunc(out, func(a, b AgentHeldImageDTO) int {
		return cmp.Or(strings.Compare(a.Image, b.Image), strings.Compare(a.Reason, b.Reason))
	})
	return out, nil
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
