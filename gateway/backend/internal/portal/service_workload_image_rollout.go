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
// by image, then reason (heldImagesIn).
func (s *Service) heldImagesFor(ctx context.Context, serverID string) ([]AgentHeldImageDTO, error) {
	versions, err := s.allImageVersions(ctx)
	if err != nil {
		return nil, err
	}
	return s.heldImagesIn(ctx, serverID, versions)
}

// heldImagesIn is heldImagesFor over the catalog versions:
//   - for each image a definition on serverID pins (routing.ParseImageReference),
//     the latest version as next when it ranks newer than the pinned one; a
//     pin the catalog does not know holds nothing;
//   - every image copy onto serverID that is neither failed nor cancelled
//     (queued, running and done alike) holds the version it sends as next,
//     unless a definition on serverID pins it. The agent collects every
//     image the document does not name, so without this a freshly delivered
//     version would be removed before anything runs it.
func (s *Service) heldImagesIn(ctx context.Context, serverID string, versions map[string][]*workloadImageVersion) ([]AgentHeldImageDTO, error) {
	defs, err := s.routes.WorkloadContainersByServer(ctx, serverID)
	if err != nil {
		return nil, err
	}
	held := map[AgentHeldImageDTO]bool{}
	pinned := map[string]bool{}
	for _, c := range defs {
		name, digest, ok := routing.ParseImageReference(c.Image)
		if !ok {
			continue
		}
		pinned[routing.ImageReference(name, digest)] = true
		if next, ok := newerLatestImage(versions[name], digest); ok {
			held[AgentHeldImageDTO{Image: routing.ImageReference(name, next), Reason: HeldReasonNext}] = true
		}
	}
	jobs, err := s.routes.StorageCopyJobsByTarget(ctx, serverID, false, 0)
	if err != nil {
		return nil, err
	}
	for _, j := range jobs {
		if j.State == routing.StorageJobFailed || j.State == routing.StorageJobCancelled {
			continue
		}
		ref, ok := imageCopyReference(j)
		if !ok || pinned[ref] {
			continue
		}
		held[AgentHeldImageDTO{Image: ref, Reason: HeldReasonNext}] = true
	}
	out := slices.Collect(maps.Keys(held))
	slices.SortFunc(out, func(a, b AgentHeldImageDTO) int {
		return cmp.Or(strings.Compare(a.Image, b.Image), strings.Compare(a.Reason, b.Reason))
	})
	return out, nil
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
	at := slices.IndexFunc(versions, func(v *workloadImageVersion) bool { return v.hasMeta && v.meta.IndexDigest == pinned })
	if at < 0 || slices.Index(versions, latest) >= at {
		return "", false
	}
	return latest.meta.IndexDigest, true
}

// imageCopyReference is the storage-delivered reference of the version a
// copy job sends: its snapshot's image name and index digest. ok is false
// for a copy of another kind or without a readable image.
func imageCopyReference(j routing.StorageJob) (string, bool) {
	snap, ok := parseStorageSnapshot(j)
	if !ok || snap.Kind != routing.StorageKindImage || snap.Image == nil {
		return "", false
	}
	ref := routing.ImageReference(snap.Name, snap.Image.IndexDigest)
	if _, _, ok := routing.ParseImageReference(ref); !ok {
		return "", false
	}
	return ref, true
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

// addWorkloadImageKeys sets the held_images and image_names of serverID's
// workload document, only for an agent declaring
// AgentFeatureWorkloadImages: any other agent's document stays byte for
// byte what it was before the feature. Neither key enters a spec_hash; both
// enter the ETag, so a change is pushed.
func (s *Service) addWorkloadImageKeys(ctx context.Context, serverID string, doc *AgentWorkloadDocumentDTO) error {
	if !s.agentHas(serverID, AgentFeatureWorkloadImages) {
		return nil
	}
	versions, err := s.allImageVersions(ctx)
	if err != nil {
		return err
	}
	held, err := s.heldImagesIn(ctx, serverID, versions)
	if err != nil {
		return err
	}
	if len(held) > 0 {
		doc.HeldImages = held
	}
	if names := catalogImageNamesIn(versions); len(names) > 0 {
		doc.ImageNames = names
	}
	return nil
}
