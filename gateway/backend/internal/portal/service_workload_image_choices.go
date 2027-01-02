// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"maps"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"slices"
	"strings"
	"time"
)

// The image picker of the definition editors and the image hints on the
// definitions (spec §5.5, §5.8): image names, versions and references only,
// so no storage right is needed (spec §5.11).

// imageMovePrefix is the optional prefix of a registry repository's last
// path component that a move to the catalog drops (op-agent-codex matches
// agent-codex).
const imageMovePrefix = "op-"

// WorkloadImageChoiceDTO is one image of the picker with its ready
// versions, newest first.
type WorkloadImageChoiceDTO struct {
	Name     string                          `json:"name"`
	Versions []WorkloadImageChoiceVersionDTO `json:"versions"`
}

// WorkloadImageChoiceVersionDTO is a version the picker offers: its label,
// the reference an editor writes, what "newest" compares (the build time of
// a reference build, else when the version was first catalogued) and whether
// it is the latest.
type WorkloadImageChoiceVersionDTO struct {
	Version   string    `json:"version"`
	Reference string    `json:"reference"`
	BuiltAt   time.Time `json:"built_at"`
	Latest    bool      `json:"latest"`
}

// WorkloadImageHintDTO is the "new version available" hint of a definition
// on an older catalogued version: the image, its current and latest version,
// the latest reference, and whether the latest is ready on the definition's
// server.
type WorkloadImageHintDTO struct {
	Name            string `json:"name"`
	CurrentVersion  string `json:"current_version"`
	LatestVersion   string `json:"latest_version"`
	LatestReference string `json:"latest_reference"`
	ReadyOnServer   bool   `json:"ready_on_server"`
}

// WorkloadImageMoveDTO is the "move to the catalog image" offer of a
// definition whose image the catalog does not know (imageMoveCandidate).
type WorkloadImageMoveDTO struct {
	Name            string `json:"name"`
	LatestVersion   string `json:"latest_version"`
	LatestReference string `json:"latest_reference"`
}

// WorkloadImageChoices lists the catalog for the image picker of the
// definition editors: every image with its ready versions, newest first,
// the latest marked. It needs the workload module and no storage right: it
// shows only image names, versions and references (spec §5.11). With the
// storage module off the list is empty.
func (s *Service) WorkloadImageChoices(ctx context.Context, _ auth.Token) ([]WorkloadImageChoiceDTO, error) {
	if err := s.RequireWorkloadModule(ctx); err != nil {
		return nil, err
	}
	out := []WorkloadImageChoiceDTO{}
	if s.RequireStorageModule(ctx) != nil {
		return out, nil
	}
	versions, err := s.allImageVersions(ctx)
	if err != nil {
		return nil, err
	}
	for _, name := range slices.Sorted(maps.Keys(versions)) {
		latest := latestImageVersion(versions[name])
		choice := WorkloadImageChoiceDTO{Name: name, Versions: []WorkloadImageChoiceVersionDTO{}}
		for _, v := range versions[name] {
			if !v.ready() || !v.hasMeta {
				continue
			}
			choice.Versions = append(choice.Versions, WorkloadImageChoiceVersionDTO{
				Version: v.head.Version, Reference: routing.ImageReference(name, v.meta.IndexDigest), BuiltAt: v.newness, Latest: v == latest,
			})
		}
		if len(choice.Versions) > 0 {
			out = append(out, choice)
		}
	}
	return out, nil
}

// imageMoveCandidate is the catalog image of names a registry reference image
// can move to: the last path component of its repository (without tag and
// digest), or that component with an optional "op-" prefix dropped, equals
// a name. ok is false when none does.
func imageMoveCandidate(image string, names []string) (string, bool) {
	repo, _, _ := strings.Cut(image, "@")
	last := repo[strings.LastIndex(repo, "/")+1:]
	last, _, _ = strings.Cut(last, ":")
	for _, cand := range []string{last, strings.TrimPrefix(last, imageMovePrefix)} {
		if cand != "" && slices.Contains(names, cand) {
			return cand, true
		}
	}
	return "", false
}

// imageHintSource computes the image hints of definitions, reading the
// catalog once and each server's image states at most once.
type imageHintSource struct {
	s        *Service
	loaded   bool
	storage  bool // the storage module was on at load
	versions map[string][]*workloadImageVersion
	names    []string
	states   map[string]map[imageServerKey]WorkloadImageServerState
}

// newImageHintSource starts an empty hint source.
func (s *Service) newImageHintSource() *imageHintSource {
	return &imageHintSource{s: s, states: map[string]map[imageServerKey]WorkloadImageServerState{}}
}

// load reads the catalog once: nothing while the storage module is off.
func (h *imageHintSource) load(ctx context.Context) error {
	if h.loaded {
		return nil
	}
	h.loaded = true
	if h.s.RequireStorageModule(ctx) != nil {
		return nil
	}
	h.storage = true
	versions, err := h.s.allImageVersions(ctx)
	if err != nil {
		return err
	}
	h.versions = versions
	for name, vs := range versions {
		if latest := latestImageVersion(vs); latest != nil && latest.hasMeta {
			h.names = append(h.names, name)
		}
	}
	slices.Sort(h.names)
	return nil
}

// hints are the "new version" hint (c runs an older catalogued version) and
// the "move to the catalog image" offer (the catalog does not know c's image
// and imageMoveCandidate matches) of c; at most one is set. A nil source
// gives none.
func (h *imageHintSource) hints(ctx context.Context, c routing.WorkloadContainer) (*WorkloadImageHintDTO, *WorkloadImageMoveDTO, error) {
	if h == nil {
		return nil, nil, nil
	}
	if err := h.load(ctx); err != nil || len(h.versions) == 0 {
		return nil, nil, err
	}
	if name, digest, ok := routing.ParseImageReference(c.Image); ok {
		vs := h.versions[name]
		if r := imageVersionRank(vs, digest); r >= 0 {
			next, newer := newerLatestImage(vs, digest)
			if !newer {
				return nil, nil, nil
			}
			ready, err := h.readyOn(ctx, c.ServerID, next)
			if err != nil {
				return nil, nil, err
			}
			return &WorkloadImageHintDTO{
				Name: name, CurrentVersion: vs[r].head.Version, LatestVersion: latestImageVersion(vs).head.Version,
				LatestReference: routing.ImageReference(name, next), ReadyOnServer: ready,
			}, nil, nil
		}
	}
	// A catalog reference whose version was pruned from the catalog is not
	// catalogued either: it matches its own image name here and gets the
	// move offer (and a move-mode switch) to the latest version rather than
	// an update hint. That is deliberate: it reaches the same target.
	name, ok := imageMoveCandidate(c.Image, h.names)
	if !ok {
		return nil, nil, nil
	}
	latest := latestImageVersion(h.versions[name])
	return nil, &WorkloadImageMoveDTO{Name: name, LatestVersion: latest.head.Version, LatestReference: routing.ImageReference(name, latest.meta.IndexDigest)}, nil
}

// WorkloadImageSwitchRefDTO is the definition's latest applied image switch
// while still in effect (rollbackableImageSwitch): the switch a portal
// rollback (POST …/switches/{id}/rollback) reverses.
type WorkloadImageSwitchRefDTO struct {
	ID          string     `json:"id"`
	Mode        string     `json:"mode"`
	FromVersion string     `json:"from_version,omitempty"`
	ToVersion   string     `json:"to_version,omitempty"`
	FromImage   string     `json:"from_image"`
	ToImage     string     `json:"to_image"`
	AppliedAt   *time.Time `json:"applied_at,omitempty"`
}

// latestApplied is c's latest applied switch while in effect, with the
// catalog versions of its images. A nil source, the storage module off (no
// rollback then) or no such switch gives nil.
func (h *imageHintSource) latestApplied(ctx context.Context, c routing.WorkloadContainer) (*WorkloadImageSwitchRefDTO, error) {
	if h == nil {
		return nil, nil
	}
	if err := h.load(ctx); err != nil || !h.storage {
		return nil, err
	}
	sw, ok, err := h.s.rollbackableImageSwitch(ctx, c)
	if err != nil || !ok {
		return nil, err
	}
	return &WorkloadImageSwitchRefDTO{
		ID: sw.ID, Mode: sw.Mode, FromImage: sw.FromImage, ToImage: sw.ToImage, AppliedAt: sw.AppliedAt,
		FromVersion: imageVersionLabel(h.versions, sw.FromImage), ToVersion: imageVersionLabel(h.versions, sw.ToImage),
	}, nil
}

// readyOn reports whether the version digest is ready on serverID.
func (h *imageHintSource) readyOn(ctx context.Context, serverID, digest string) (bool, error) {
	states, ok := h.states[serverID]
	if !ok {
		var err error
		if states, err = h.s.imageServerStatesFor(ctx, []routing.AIServer{{ID: serverID}}); err != nil {
			return false, err
		}
		h.states[serverID] = states
	}
	return states[imageServerKey{IndexDigest: digest, ServerID: serverID}].State == WorkloadImageStateReady, nil
}
