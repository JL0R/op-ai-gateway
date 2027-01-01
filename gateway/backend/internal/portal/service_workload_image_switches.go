// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/storeerr"
	"slices"
	"strings"
	"time"
)

// Switching definitions between image versions (spec §5.8): a switch is
// recorded in workload_image_switches and applied by rewriting the
// definition's image, the same update path as an editor save (the push, and
// dropIfChanged for an agent definition). A target that is not ready on the
// definition's server is queued: the copy starts, and ApplyQueuedImageSwitches
// applies the switch once the agent reports the image present. It never
// applies early, which would cause a start-time image_not_delivered.

// Errors of the image switches. None quotes a request value.
var (
	// ErrWorkloadImageSwitchInvalid is a switch request that fails validation;
	// the wrapped message names the field.
	ErrWorkloadImageSwitchInvalid = errors.New("workload_image.switch_invalid")
	// ErrWorkloadImageSwitchNotFound is an unknown switch id, and a switch of
	// a definition the caller does not manage.
	ErrWorkloadImageSwitchNotFound = errors.New("workload_image.switch_not_found")
	// ErrWorkloadImageSwitchNotWaiting is a "switch now" on a switch that is
	// not waiting for its definition to be idle.
	ErrWorkloadImageSwitchNotWaiting = errors.New("workload_image.switch_not_waiting")
	// ErrWorkloadImageRollbackNotLatest is a rollback of a switch that is not
	// its definition's latest applied switch still in effect.
	ErrWorkloadImageRollbackNotLatest = errors.New("workload_image.rollback_not_latest")
)

// ImageReasonNotReadyOnServer is the wait reason of a switch whose target is
// not ready on the definition's server yet.
const ImageReasonNotReadyOnServer = "image.not_ready_on_server"

// maxImageSwitchDefinitions bounds the definitions of one switch request.
const maxImageSwitchDefinitions = 64

// imageMovePrefix is the optional prefix of a registry repository's last
// path component that a move to the catalog drops (op-agent-codex matches
// agent-codex).
const imageMovePrefix = "op-"

// ImageSwitchRequest switches 1 to 64 definitions to version ToVersion of
// the image Name; an empty ToVersion means the latest.
type ImageSwitchRequest struct {
	DefinitionIDs []string `json:"definition_ids"`
	Name          string   `json:"name"`
	ToVersion     string   `json:"to_version"`
}

// ImageSwitchPreviewDTO is one definition of a switch preview: its server,
// the current and the target image and version (a version is empty for a
// reference the catalog does not know), whether the target is ready on the
// server (else WaitReason says the switch waits for the copy), the live
// agent sessions and instances that end when it applies, and the refusal
// code when the server can never take the target (image.no_platform,
// image.not_allowed).
type ImageSwitchPreviewDTO struct {
	DefinitionID   string `json:"definition_id"`
	DefinitionName string `json:"definition_name"`
	ServerID       string `json:"server_id"`
	ServerName     string `json:"server_name"`
	FromImage      string `json:"from_image"`
	FromVersion    string `json:"from_version"`
	ToImage        string `json:"to_image"`
	ToVersion      string `json:"to_version"`
	ReadyOnServer  bool   `json:"ready_on_server"`
	WaitReason     string `json:"wait_reason,omitempty"`
	LiveSessions   int    `json:"live_sessions"`
	LiveInstances  int    `json:"live_instances"`
	Refusal        string `json:"refusal,omitempty"`
}

// WorkloadImageSwitchDTO is one recorded switch with the catalog versions of
// its images (empty for a reference the catalog does not know).
type WorkloadImageSwitchDTO struct {
	ID          string     `json:"id"`
	ContainerID string     `json:"container_id"`
	ServerID    string     `json:"server_id"`
	ImageName   string     `json:"image_name"`
	FromImage   string     `json:"from_image"`
	FromVersion string     `json:"from_version"`
	ToImage     string     `json:"to_image"`
	ToVersion   string     `json:"to_version"`
	Mode        string     `json:"mode"`
	State       string     `json:"state"`
	InitiatedBy string     `json:"initiated_by"`
	ErrorCode   string     `json:"error_code"`
	CreatedAt   time.Time  `json:"created_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
	AppliedAt   *time.Time `json:"applied_at"`
}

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

// --- rights -------------------------------------------------------------------

// authorizeImageDefinition loads a definition whose image principal may
// switch: an agent definition through template management
// (authorizeAgentTemplate), any other through the workload right on its
// server (authorizeContainer). Every refusal is ErrContainerNotFound.
func (s *Service) authorizeImageDefinition(ctx context.Context, principal auth.Token, containerID string) (routing.WorkloadContainer, error) {
	templates, err := s.agentTemplatesByContainer(ctx)
	if err != nil {
		return routing.WorkloadContainer{}, err
	}
	return s.authorizeImageDefinitionIn(ctx, principal, containerID, templates)
}

// authorizeImageDefinitionIn is authorizeImageDefinition with the agent
// templates by container id read already.
func (s *Service) authorizeImageDefinitionIn(ctx context.Context, principal auth.Token, containerID string, templates map[string]routing.AgentTemplate) (routing.WorkloadContainer, error) {
	c, err := s.routes.WorkloadContainer(ctx, containerID)
	if errors.Is(err, storeerr.ErrNotFound) {
		return routing.WorkloadContainer{}, ErrContainerNotFound
	}
	if err != nil {
		return routing.WorkloadContainer{}, err
	}
	t, isTemplate := templates[c.ID]
	if routing.NormalizeWorkloadType(c.WorkloadType) != routing.WorkloadTypeAgent || !isTemplate {
		return s.authorizeContainer(ctx, principal, containerID)
	}
	if _, _, err := s.authorizeAgentTemplate(ctx, principal, t.ID); err != nil {
		if errors.Is(err, ErrAgentNotFound) {
			return routing.WorkloadContainer{}, ErrContainerNotFound
		}
		return routing.WorkloadContainer{}, err
	}
	return c, nil
}

// agentTemplatesByContainer maps a container id to the agent template
// behind it.
func (s *Service) agentTemplatesByContainer(ctx context.Context) (map[string]routing.AgentTemplate, error) {
	templates, err := s.routes.AgentTemplates(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[string]routing.AgentTemplate, len(templates))
	for _, t := range templates {
		out[t.ContainerID] = t
	}
	return out, nil
}

// authorizedImageSwitch loads switch id when principal may switch its
// definition (authorizeImageDefinition); an unknown id, a deleted definition
// and a refusal are all ErrWorkloadImageSwitchNotFound, so a switch's
// existence does not leak.
func (s *Service) authorizedImageSwitch(ctx context.Context, principal auth.Token, id string) (routing.WorkloadImageSwitch, routing.WorkloadContainer, error) {
	sw, err := s.routes.WorkloadImageSwitch(ctx, id)
	if errors.Is(err, routing.ErrWorkloadImageSwitchNotFound) {
		return routing.WorkloadImageSwitch{}, routing.WorkloadContainer{}, ErrWorkloadImageSwitchNotFound
	}
	if err != nil {
		return routing.WorkloadImageSwitch{}, routing.WorkloadContainer{}, err
	}
	c, err := s.authorizeImageDefinition(ctx, principal, sw.ContainerID)
	if errors.Is(err, ErrContainerNotFound) {
		return routing.WorkloadImageSwitch{}, routing.WorkloadContainer{}, ErrWorkloadImageSwitchNotFound
	}
	if err != nil {
		return routing.WorkloadImageSwitch{}, routing.WorkloadContainer{}, err
	}
	return sw, c, nil
}

// --- preview and apply ----------------------------------------------------------

// imageSwitchTarget is the version a switch goes to.
type imageSwitchTarget struct {
	name, digest, ref, version string
}

// imageSwitchRow is one definition of a switch request with its preview.
type imageSwitchRow struct {
	c       routing.WorkloadContainer
	preview ImageSwitchPreviewDTO
}

// imageSwitchPlan is a checked switch request: its target, the catalog it
// was resolved in and one row per definition, in request order.
type imageSwitchPlan struct {
	target   imageSwitchTarget
	versions map[string][]*workloadImageVersion
	rows     []imageSwitchRow
}

// normalizeImageSwitchRequest validates and deduplicates req, keeping the
// request order of the definitions.
func normalizeImageSwitchRequest(req ImageSwitchRequest) ([]string, error) {
	invalid := func(msg string) error { return fmt.Errorf("%w: %s", ErrWorkloadImageSwitchInvalid, msg) }
	count := fmt.Sprintf("a switch has 1 to %d definitions", maxImageSwitchDefinitions)
	if len(req.DefinitionIDs) > maxImageSwitchDefinitions {
		return nil, invalid(count)
	}
	ids := make([]string, 0, len(req.DefinitionIDs))
	for _, id := range req.DefinitionIDs {
		id = strings.TrimSpace(id)
		if !routing.ValidStorageSegment(id) {
			return nil, invalid("a definition id must be a safe segment of at most 128 characters")
		}
		if !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	switch {
	case len(ids) == 0:
		return nil, invalid(count)
	case !routing.ValidImageName(req.Name):
		return nil, invalid("the image name is not a valid image name")
	case req.ToVersion != "" && !routing.ValidStorageSegment(req.ToVersion):
		return nil, invalid("the version must be empty or a safe segment of at most 128 characters")
	}
	return ids, nil
}

// resolveImageSwitchTarget is version (the latest when empty) of the image
// name in versions: a ready version with metadata, else
// ErrWorkloadImageNotFound.
func resolveImageSwitchTarget(versions map[string][]*workloadImageVersion, name, version string) (imageSwitchTarget, error) {
	var v *workloadImageVersion
	if version == "" {
		v = latestImageVersion(versions[name])
	} else if i := slices.IndexFunc(versions[name], func(v *workloadImageVersion) bool {
		return v.ready() && slices.ContainsFunc(v.copies, func(p routing.StoragePackage) bool { return p.Version == version })
	}); i >= 0 {
		v = versions[name][i]
	}
	if v == nil || !v.hasMeta {
		return imageSwitchTarget{}, ErrWorkloadImageNotFound
	}
	return imageSwitchTarget{name: name, digest: v.meta.IndexDigest, ref: routing.ImageReference(name, v.meta.IndexDigest), version: v.head.Version}, nil
}

// imageVersionLabel is the catalog version of ref, "" for a reference the
// catalog does not know.
func imageVersionLabel(versions map[string][]*workloadImageVersion, ref string) string {
	name, digest, ok := routing.ParseImageReference(ref)
	if !ok {
		return ""
	}
	if r := imageVersionRank(versions[name], digest); r >= 0 {
		return versions[name][r].head.Version
	}
	return ""
}

// imageSwitchMode is how a switch away from image is recorded: a move when
// the catalog does not know image (a registry reference included), else
// manual.
func imageSwitchMode(versions map[string][]*workloadImageVersion, image string) string {
	if imageVersionLabel(versions, image) == "" {
		return routing.WorkloadImageSwitchMove
	}
	return routing.WorkloadImageSwitchManual
}

// planImageSwitch checks req for principal and previews it: every
// definition must be one principal may switch (authorizeImageDefinition,
// else ErrContainerNotFound) and the target a ready catalog version.
func (s *Service) planImageSwitch(ctx context.Context, principal auth.Token, req ImageSwitchRequest) (imageSwitchPlan, error) {
	if err := s.requireWorkloadImageModules(ctx); err != nil {
		return imageSwitchPlan{}, err
	}
	ids, err := normalizeImageSwitchRequest(req)
	if err != nil {
		return imageSwitchPlan{}, err
	}
	templates, err := s.agentTemplatesByContainer(ctx)
	if err != nil {
		return imageSwitchPlan{}, err
	}
	plan := imageSwitchPlan{rows: make([]imageSwitchRow, len(ids))}
	for i, id := range ids {
		if plan.rows[i].c, err = s.authorizeImageDefinitionIn(ctx, principal, id, templates); err != nil {
			return imageSwitchPlan{}, err
		}
	}
	if plan.versions, err = s.allImageVersions(ctx); err != nil {
		return imageSwitchPlan{}, err
	}
	if plan.target, err = resolveImageSwitchTarget(plan.versions, req.Name, req.ToVersion); err != nil {
		return imageSwitchPlan{}, err
	}
	if err := s.previewImageSwitchRows(ctx, &plan, templates); err != nil {
		return imageSwitchPlan{}, err
	}
	return plan, nil
}

// previewImageSwitchRows fills the preview of every row of plan: one verdict
// per server (planImageCopy, as the automatic steps see it) and the live
// sessions of the agent templates.
func (s *Service) previewImageSwitchRows(ctx context.Context, plan *imageSwitchPlan, templates map[string]routing.AgentTemplate) error {
	servers := map[string]routing.AIServer{}
	for _, row := range plan.rows {
		if _, seen := servers[row.c.ServerID]; seen {
			continue
		}
		srv, err := s.routes.AIServerByID(ctx, row.c.ServerID)
		if err != nil {
			return err
		}
		servers[srv.ID] = srv
	}
	list := slices.Collect(maps.Values(servers))
	states, err := s.imageServerStatesFor(ctx, list)
	if err != nil {
		return err
	}
	in, err := s.imagePlanInput(ctx, imageRolloutPrincipal, plan.target.name, plan.target.digest)
	if err != nil {
		return err
	}
	refusals := map[string]string{}
	for _, srv := range list {
		verdict, err := s.planImageCopy(ctx, in, srv, states[imageServerKey{IndexDigest: plan.target.digest, ServerID: srv.ID}])
		if err != nil {
			return err
		}
		if verdict.code == ImageReasonNoPlatform || verdict.code == ImageReasonNotAllowed {
			refusals[srv.ID] = verdict.code
		}
	}
	sessions, err := s.liveSessionsByTemplate(ctx, plan.rows, templates)
	if err != nil {
		return err
	}
	for i := range plan.rows {
		row := &plan.rows[i]
		c, srv := row.c, servers[row.c.ServerID]
		p := ImageSwitchPreviewDTO{
			DefinitionID: c.ID, DefinitionName: c.Name, ServerID: srv.ID, ServerName: srv.Name,
			FromImage: c.Image, FromVersion: imageVersionLabel(plan.versions, c.Image),
			ToImage: plan.target.ref, ToVersion: plan.target.version,
			ReadyOnServer: states[imageServerKey{IndexDigest: plan.target.digest, ServerID: srv.ID}].State == WorkloadImageStateReady,
			LiveInstances: liveContainerInstances(reportedContainerStatus(s.workloadCapsOf(srv.ID), c.ID)),
			Refusal:       refusals[srv.ID],
		}
		if t, ok := templates[c.ID]; ok && routing.NormalizeWorkloadType(c.WorkloadType) == routing.WorkloadTypeAgent {
			p.LiveSessions = sessions[t.ID]
		}
		if !p.ReadyOnServer && p.Refusal == "" {
			p.WaitReason = ImageReasonNotReadyOnServer
		}
		row.preview = p
	}
	return nil
}

// liveSessionsByTemplate counts the live agent sessions per template, read
// only when rows has an agent definition.
func (s *Service) liveSessionsByTemplate(ctx context.Context, rows []imageSwitchRow, templates map[string]routing.AgentTemplate) (map[string]int, error) {
	out := map[string]int{}
	if !slices.ContainsFunc(rows, func(r imageSwitchRow) bool {
		_, ok := templates[r.c.ID]
		return ok && routing.NormalizeWorkloadType(r.c.WorkloadType) == routing.WorkloadTypeAgent
	}) {
		return out, nil
	}
	live, err := s.routes.ActiveAgentSessions(ctx)
	if err != nil {
		return nil, err
	}
	for _, a := range live {
		out[a.TemplateID]++
	}
	return out, nil
}

// liveContainerInstances counts what a new spec ends now in the agent's
// report st: the instances that are pulling, starting or running, else the
// container itself when it is.
func liveContainerInstances(st *WorkloadContainerStatus) int {
	if st == nil {
		return 0
	}
	live := func(state string) bool { return state == "pulling" || state == "starting" || state == "running" }
	if len(st.Instances) > 0 {
		n := 0
		for _, in := range st.Instances {
			if live(in.State) {
				n++
			}
		}
		return n
	}
	if live(st.State) {
		return 1
	}
	return 0
}

// PreviewWorkloadImageSwitch previews a switch of the requested definitions
// to a version of an image (spec §5.8): per definition its server, the
// current and the target version, whether the target is ready there (else
// the switch waits for the copy), the live sessions or instances that end
// when it applies, and a refusal when the server can never take the target.
// Nothing is written.
func (s *Service) PreviewWorkloadImageSwitch(ctx context.Context, principal auth.Token, req ImageSwitchRequest) ([]ImageSwitchPreviewDTO, error) {
	plan, err := s.planImageSwitch(ctx, principal, req)
	if err != nil {
		return nil, err
	}
	out := make([]ImageSwitchPreviewDTO, 0, len(plan.rows))
	for _, row := range plan.rows {
		out = append(out, row.preview)
	}
	return out, nil
}

// ApplyWorkloadImageSwitch switches the requested definitions (spec §5.8).
// Each one gets a switch initiated by the caller, manual, or move when the
// catalog does not know its image; an open switch of the same definition is
// superseded. A target ready on the definition's server is applied at once;
// any other switch is queued and its copy starts (as the image-rollout
// system, reason switch). A definition the preview refuses, and one already
// on the target, get no switch.
func (s *Service) ApplyWorkloadImageSwitch(ctx context.Context, principal auth.Token, req ImageSwitchRequest) ([]WorkloadImageSwitchDTO, error) {
	plan, err := s.planImageSwitch(ctx, principal, req)
	if err != nil {
		return nil, err
	}
	out := []WorkloadImageSwitchDTO{}
	for _, row := range plan.rows {
		if row.preview.Refusal != "" || row.c.Image == plan.target.ref {
			continue
		}
		now := s.clock().UTC()
		sw := routing.WorkloadImageSwitch{
			ID: "wis_" + compactRandomHex(16), ContainerID: row.c.ID, ServerID: row.c.ServerID, ImageName: plan.target.name,
			FromImage: row.c.Image, ToImage: plan.target.ref, Mode: imageSwitchMode(plan.versions, row.c.Image),
			State: routing.WorkloadImageSwitchQueued, InitiatedBy: principal.UserID, CreatedAt: now, UpdatedAt: now,
		}
		if sw, err = s.recordImageSwitch(ctx, sw, row.preview.ReadyOnServer); err != nil {
			return nil, err
		}
		out = append(out, imageSwitchDTO(sw, plan.versions))
	}
	return out, nil
}

// recordImageSwitch stores sw (queued) after superseding its definition's
// open switches, then applies it when ready, else queues the copy of its
// target. It returns the switch as stored.
func (s *Service) recordImageSwitch(ctx context.Context, sw routing.WorkloadImageSwitch, ready bool) (routing.WorkloadImageSwitch, error) {
	if err := s.endOpenImageSwitches(ctx, sw.ContainerID, routing.WorkloadImageSwitchSuperseded, sw.CreatedAt); err != nil {
		return routing.WorkloadImageSwitch{}, err
	}
	if err := s.routes.CreateWorkloadImageSwitch(ctx, sw); err != nil {
		return routing.WorkloadImageSwitch{}, err
	}
	logImageSwitch("workload image: switch recorded", sw)
	if ready {
		return s.applyAndMarkImageSwitch(ctx, sw, sw.CreatedAt)
	}
	return sw, s.queueImageSwitchCopy(ctx, &sw, sw.CreatedAt)
}

// applyAndMarkImageSwitch applies sw and records it applied at now.
func (s *Service) applyAndMarkImageSwitch(ctx context.Context, sw routing.WorkloadImageSwitch, now time.Time) (routing.WorkloadImageSwitch, error) {
	if err := s.applyImageSwitch(ctx, sw); err != nil {
		return routing.WorkloadImageSwitch{}, err
	}
	at := now
	sw.State, sw.ErrorCode, sw.UpdatedAt, sw.AppliedAt = routing.WorkloadImageSwitchApplied, "", now, &at
	if err := s.routes.UpdateWorkloadImageSwitch(ctx, sw); err != nil {
		return routing.WorkloadImageSwitch{}, err
	}
	logImageSwitch("workload image: switch applied", sw)
	return sw, nil
}

// queueImageSwitchCopy queues the copy of sw's catalog target onto its
// server as the image-rollout system (reason switch). A copy on its way or
// done already is fine: the switch applies once the image is ready. Any
// other refusal is kept as the switch's error code (the switch stays
// queued); a change of the code is written and logged.
func (s *Service) queueImageSwitchCopy(ctx context.Context, sw *routing.WorkloadImageSwitch, now time.Time) error {
	name, digest, ok := routing.ParseImageReference(sw.ToImage)
	if !ok {
		return nil
	}
	_, code, err := s.queueImageCopy(ctx, imageRolloutPrincipal, name, digest, sw.ServerID, ImageCopyReasonSwitch)
	if err != nil {
		return err
	}
	if code == CopyReasonAlreadyRunning || code == CopyReasonAlreadyPresent {
		code = ""
	}
	if code == sw.ErrorCode {
		return nil
	}
	sw.ErrorCode, sw.UpdatedAt = code, now
	if err := s.routes.UpdateWorkloadImageSwitch(ctx, *sw); err != nil {
		return err
	}
	logImageSwitch("workload image: switch waits for its copy", *sw)
	return nil
}

// applyImageSwitch rewrites the image of sw's definition to sw.ToImage: the
// store update, dropIfChanged (an agent definition's sessions end) and the
// push of its server's workload document. A definition that is gone is
// ErrContainerNotFound.
func (s *Service) applyImageSwitch(ctx context.Context, sw routing.WorkloadImageSwitch) error {
	c, err := s.routes.WorkloadContainer(ctx, sw.ContainerID)
	if errors.Is(err, storeerr.ErrNotFound) {
		return ErrContainerNotFound
	}
	if err != nil {
		return err
	}
	drop := s.agentDropCheckOf(ctx, c)
	c.Image, c.UpdatedAt = sw.ToImage, s.clock().UTC()
	if err := s.routes.UpdateWorkloadContainer(ctx, c); err != nil {
		if errors.Is(err, storeerr.ErrNotFound) {
			return ErrContainerNotFound
		}
		return err
	}
	s.dropIfChanged(ctx, drop, c)
	s.workloadDocumentChanged(c.ServerID)
	return nil
}

// endOpenImageSwitches moves every open (queued or waiting_idle) switch of
// the definition containerID to state at now: superseded by a newer switch
// or an editor change of the image, cancelled by the definition's delete.
func (s *Service) endOpenImageSwitches(ctx context.Context, containerID, state string, now time.Time) error {
	list, err := s.routes.WorkloadImageSwitchesByContainer(ctx, containerID)
	if err != nil {
		return err
	}
	for _, sw := range list {
		if sw.State != routing.WorkloadImageSwitchQueued && sw.State != routing.WorkloadImageSwitchWaitingIdle {
			continue
		}
		sw.State, sw.UpdatedAt = state, now
		if err := s.routes.UpdateWorkloadImageSwitch(ctx, sw); err != nil {
			return err
		}
		logImageSwitch("workload image: switch ended", sw)
	}
	return nil
}

// cancelOpenImageSwitches cancels the open switches of a deleted definition;
// a failure is logged (the delete itself went through).
func (s *Service) cancelOpenImageSwitches(ctx context.Context, containerID string) {
	if err := s.endOpenImageSwitches(ctx, containerID, routing.WorkloadImageSwitchCancelled, s.clock().UTC()); err != nil {
		slog.Warn("workload image: cancelling the switches of a deleted definition failed", "definition", containerID, "err", err)
	}
}

// logImageSwitch logs one state change of sw.
func logImageSwitch(msg string, sw routing.WorkloadImageSwitch) {
	name, digest, _ := routing.ParseImageReference(sw.ToImage)
	if name == "" {
		name = sw.ImageName
	}
	slog.Info(msg, "image", name, "version", digest, "server", sw.ServerID, "definition", sw.ContainerID,
		"switch", sw.ID, "state", sw.State, "code", sw.ErrorCode)
}

// imageSwitchDTO is sw with the catalog versions of its images.
func imageSwitchDTO(sw routing.WorkloadImageSwitch, versions map[string][]*workloadImageVersion) WorkloadImageSwitchDTO {
	return WorkloadImageSwitchDTO{
		ID: sw.ID, ContainerID: sw.ContainerID, ServerID: sw.ServerID, ImageName: sw.ImageName,
		FromImage: sw.FromImage, FromVersion: imageVersionLabel(versions, sw.FromImage),
		ToImage: sw.ToImage, ToVersion: imageVersionLabel(versions, sw.ToImage),
		Mode: sw.Mode, State: sw.State, InitiatedBy: sw.InitiatedBy, ErrorCode: sw.ErrorCode,
		CreatedAt: sw.CreatedAt, UpdatedAt: sw.UpdatedAt, AppliedAt: sw.AppliedAt,
	}
}

// imageSwitchDTOOf is imageSwitchDTO over the whole catalog; a catalog that
// cannot be read leaves the versions empty.
func (s *Service) imageSwitchDTOOf(ctx context.Context, sw routing.WorkloadImageSwitch) WorkloadImageSwitchDTO {
	versions, err := s.allImageVersions(ctx)
	if err != nil {
		slog.Warn("workload image: reading the catalog for a switch failed", "switch", sw.ID, "err", err)
	}
	return imageSwitchDTO(sw, versions)
}

// --- rollback and force -----------------------------------------------------------

// RollbackWorkloadImageSwitch goes back from switch id to the image it left
// (spec §5.8): only the definition's latest applied switch, still in effect
// (the definition runs its target on its server), else
// ErrWorkloadImageRollbackNotLatest. It records a rollback switch from the
// target back to the switch's from-image and applies it at once, with no
// copy: the held rollback version is on the server, and a registry
// reference is written as is. The switch becomes rolled_back.
func (s *Service) RollbackWorkloadImageSwitch(ctx context.Context, principal auth.Token, id string) (WorkloadImageSwitchDTO, error) {
	if err := s.requireWorkloadImageModules(ctx); err != nil {
		return WorkloadImageSwitchDTO{}, err
	}
	sw, c, err := s.authorizedImageSwitch(ctx, principal, id)
	if err != nil {
		return WorkloadImageSwitchDTO{}, err
	}
	latest, ok, err := s.latestAppliedImageSwitch(ctx, sw.ContainerID)
	if err != nil {
		return WorkloadImageSwitchDTO{}, err
	}
	if !ok || latest.ID != sw.ID || c.Image != sw.ToImage || c.ServerID != sw.ServerID {
		return WorkloadImageSwitchDTO{}, ErrWorkloadImageRollbackNotLatest
	}
	now := s.clock().UTC()
	if err := s.endOpenImageSwitches(ctx, c.ID, routing.WorkloadImageSwitchSuperseded, now); err != nil {
		return WorkloadImageSwitchDTO{}, err
	}
	name := sw.ImageName
	if n, _, ok := routing.ParseImageReference(sw.FromImage); ok {
		name = n
	}
	back := routing.WorkloadImageSwitch{
		ID: "wis_" + compactRandomHex(16), ContainerID: c.ID, ServerID: c.ServerID, ImageName: name,
		FromImage: sw.ToImage, ToImage: sw.FromImage, Mode: routing.WorkloadImageSwitchRollback,
		State: routing.WorkloadImageSwitchQueued, InitiatedBy: principal.UserID, CreatedAt: now, UpdatedAt: now,
	}
	if err := s.routes.CreateWorkloadImageSwitch(ctx, back); err != nil {
		return WorkloadImageSwitchDTO{}, err
	}
	if back, err = s.applyAndMarkImageSwitch(ctx, back, now); err != nil {
		return WorkloadImageSwitchDTO{}, err
	}
	sw.State, sw.UpdatedAt = routing.WorkloadImageSwitchRolledBack, now
	if err := s.routes.UpdateWorkloadImageSwitch(ctx, sw); err != nil {
		return WorkloadImageSwitchDTO{}, err
	}
	logImageSwitch("workload image: switch rolled back", sw)
	return s.imageSwitchDTOOf(ctx, back), nil
}

// latestAppliedImageSwitch is the newest applied switch of the definition
// containerID; ok is false when it has none.
func (s *Service) latestAppliedImageSwitch(ctx context.Context, containerID string) (routing.WorkloadImageSwitch, bool, error) {
	list, err := s.routes.WorkloadImageSwitchesByContainer(ctx, containerID)
	if err != nil {
		return routing.WorkloadImageSwitch{}, false, err
	}
	for _, sw := range list { // newest first
		if sw.State == routing.WorkloadImageSwitchApplied {
			return sw, true, nil
		}
	}
	return routing.WorkloadImageSwitch{}, false, nil
}

// ForceWorkloadImageSwitch is "switch now" on a switch waiting for its
// definition to be idle: it is applied at once, which ends the live work the
// preview named. Any other state is ErrWorkloadImageSwitchNotWaiting.
func (s *Service) ForceWorkloadImageSwitch(ctx context.Context, principal auth.Token, id string) (WorkloadImageSwitchDTO, error) {
	if err := s.requireWorkloadImageModules(ctx); err != nil {
		return WorkloadImageSwitchDTO{}, err
	}
	sw, _, err := s.authorizedImageSwitch(ctx, principal, id)
	if err != nil {
		return WorkloadImageSwitchDTO{}, err
	}
	if sw.State != routing.WorkloadImageSwitchWaitingIdle {
		return WorkloadImageSwitchDTO{}, ErrWorkloadImageSwitchNotWaiting
	}
	if sw, err = s.applyAndMarkImageSwitch(ctx, sw, s.clock().UTC()); err != nil {
		return WorkloadImageSwitchDTO{}, err
	}
	return s.imageSwitchDTOOf(ctx, sw), nil
}

// --- queued switches --------------------------------------------------------------

// ApplyQueuedImageSwitches is one pass over the queued manual, rollback and
// move switches (auto switches are the auto-switch pass's): a switch whose
// catalog target is ready on its server is applied at now. A switch whose
// definition is gone or moved to another server is cancelled; one whose
// definition's image changed since it was recorded is superseded. A target
// with no state on the server (its copy was never queued, or was cancelled)
// gets its copy queued again. Both modules must be on, else the pass does
// nothing. A failing switch is logged and left for the next pass; the
// errors are joined.
func (s *Service) ApplyQueuedImageSwitches(ctx context.Context, now time.Time) error {
	if s.requireWorkloadImageModules(ctx) != nil {
		return nil
	}
	open, err := s.routes.OpenWorkloadImageSwitches(ctx)
	if err != nil {
		return err
	}
	open = slices.DeleteFunc(open, func(sw routing.WorkloadImageSwitch) bool {
		return sw.State != routing.WorkloadImageSwitchQueued || sw.Mode == routing.WorkloadImageSwitchAuto
	})
	if len(open) == 0 {
		return nil
	}
	var servers []routing.AIServer
	for _, sw := range open {
		if !slices.ContainsFunc(servers, func(srv routing.AIServer) bool { return srv.ID == sw.ServerID }) {
			servers = append(servers, routing.AIServer{ID: sw.ServerID})
		}
	}
	states, err := s.imageServerStatesFor(ctx, servers)
	if err != nil {
		return err
	}
	var errs []error
	for _, sw := range open {
		if err := s.applyQueuedImageSwitch(ctx, sw, states, now); err != nil {
			slog.Warn("workload image: applying a queued switch failed", "switch", sw.ID, "definition", sw.ContainerID, "err", err)
			errs = append(errs, fmt.Errorf("switch %s: %w", sw.ID, err))
		}
	}
	return errors.Join(errs...)
}

// applyQueuedImageSwitch is ApplyQueuedImageSwitches for one switch.
func (s *Service) applyQueuedImageSwitch(ctx context.Context, sw routing.WorkloadImageSwitch, states map[imageServerKey]WorkloadImageServerState, now time.Time) error {
	end := func(state string) error {
		sw.State, sw.UpdatedAt = state, now
		if err := s.routes.UpdateWorkloadImageSwitch(ctx, sw); err != nil {
			return err
		}
		logImageSwitch("workload image: switch ended", sw)
		return nil
	}
	c, err := s.routes.WorkloadContainer(ctx, sw.ContainerID)
	switch {
	case errors.Is(err, storeerr.ErrNotFound):
		return end(routing.WorkloadImageSwitchCancelled)
	case err != nil:
		return err
	case c.ServerID != sw.ServerID:
		return end(routing.WorkloadImageSwitchCancelled)
	case c.Image != sw.FromImage:
		return end(routing.WorkloadImageSwitchSuperseded)
	}
	if _, digest, ok := routing.ParseImageReference(sw.ToImage); ok {
		st, known := states[imageServerKey{IndexDigest: digest, ServerID: sw.ServerID}]
		if st.State != WorkloadImageStateReady {
			if known {
				return nil
			}
			return s.queueImageSwitchCopy(ctx, &sw, now)
		}
	}
	_, err = s.applyAndMarkImageSwitch(ctx, sw, now)
	return err
}

// --- editors ----------------------------------------------------------------------

// defaultImageAutoUpdate is image_auto_update of a new definition that does
// not set it (spec §5.8): on for an agent definition on a catalog image, off
// for every other.
func defaultImageAutoUpdate(workloadType, image string) bool {
	_, _, catalog := routing.ParseImageReference(image)
	return catalog && routing.NormalizeWorkloadType(workloadType) == routing.WorkloadTypeAgent
}

// editorImageChange is what an editor save does with the image it asks for
// (planEditorImage): from is the stored image, to the requested one, and
// pending reports a catalog image that is not ready on the definition's
// server yet, which the save does not write.
type editorImageChange struct {
	from, to string
	pending  bool
}

// planEditorImage judges an editor save of a definition on serverID from
// the stored image from to the requested image to. A changed catalog
// reference that is not ready on serverID is pending: the save keeps from
// and records a queued switch (finishEditorImage).
func (s *Service) planEditorImage(ctx context.Context, serverID, from, to string) (editorImageChange, error) {
	change := editorImageChange{from: from, to: to}
	_, digest, catalog := routing.ParseImageReference(to)
	if from == to || !catalog {
		return change, nil
	}
	states, err := s.imageServerStatesFor(ctx, []routing.AIServer{{ID: serverID}})
	if err != nil {
		return editorImageChange{}, err
	}
	change.pending = states[imageServerKey{IndexDigest: digest, ServerID: serverID}].State != WorkloadImageStateReady
	return change, nil
}

// written is the image the save writes.
func (e editorImageChange) written() string {
	if e.pending {
		return e.from
	}
	return e.to
}

// finishEditorImage runs what follows an editor save of c (as stored) by
// principal that changed the image as change says (the zero change for a
// create): a changed image supersedes the definition's open switches, and a
// change to a catalog image is recorded as a switch, applied when it was
// written, else queued with its copy. With firstCopy (a create, or a move to
// another server) the copy of the catalog image c runs is queued when it is
// not on its server. Every failure is logged: the save itself went through.
func (s *Service) finishEditorImage(ctx context.Context, principal auth.Token, c routing.WorkloadContainer, change editorImageChange, firstCopy bool) {
	warn := func(err error) {
		slog.Warn("workload image: recording an editor image change failed", "definition", c.ID, "err", err)
	}
	if change.from != change.to {
		now := s.clock().UTC()
		if err := s.endOpenImageSwitches(ctx, c.ID, routing.WorkloadImageSwitchSuperseded, now); err != nil {
			warn(err)
			return
		}
		if name, _, catalog := routing.ParseImageReference(change.to); catalog {
			versions, err := s.allImageVersions(ctx)
			if err != nil {
				warn(err)
				return
			}
			sw := routing.WorkloadImageSwitch{
				ID: "wis_" + compactRandomHex(16), ContainerID: c.ID, ServerID: c.ServerID, ImageName: name,
				FromImage: change.from, ToImage: change.to, Mode: imageSwitchMode(versions, change.from),
				State: routing.WorkloadImageSwitchQueued, InitiatedBy: principal.UserID, CreatedAt: now, UpdatedAt: now,
			}
			if err := s.recordEditorImageSwitch(ctx, sw, !change.pending); err != nil {
				warn(err)
			}
		}
	}
	if name, digest, catalog := routing.ParseImageReference(c.Image); catalog && firstCopy {
		if _, code, err := s.queueImageCopy(ctx, imageRolloutPrincipal, name, digest, c.ServerID, ImageCopyReasonSwitch); err != nil {
			warn(err)
		} else if code != "" && code != CopyReasonAlreadyPresent && code != CopyReasonAlreadyRunning {
			slog.Info("workload image: the first copy of a definition's image was not queued", "definition", c.ID, "server", c.ServerID, "code", code)
		}
	}
}

// recordEditorImageSwitch stores the switch of an editor save: applied when
// the save wrote its target, else queued with its copy.
func (s *Service) recordEditorImageSwitch(ctx context.Context, sw routing.WorkloadImageSwitch, written bool) error {
	if written {
		at := sw.CreatedAt
		sw.State, sw.AppliedAt = routing.WorkloadImageSwitchApplied, &at
	}
	if err := s.routes.CreateWorkloadImageSwitch(ctx, sw); err != nil {
		return err
	}
	logImageSwitch("workload image: editor switch recorded", sw)
	if written {
		return nil
	}
	return s.queueImageSwitchCopy(ctx, &sw, sw.CreatedAt)
}

// latestAgentCodexReference is the reference of the latest catalog version
// of agent-codex, the default image of a new agent template (spec §5.5); ok
// is false when the catalog has none.
func (s *Service) latestAgentCodexReference(ctx context.Context) (string, bool, error) {
	versions, err := s.allImageVersions(ctx)
	if err != nil {
		return "", false, err
	}
	t, err := resolveImageSwitchTarget(versions, defaultAgentImageName, "")
	if errors.Is(err, ErrWorkloadImageNotFound) {
		return "", false, nil
	}
	return t.ref, err == nil, err
}

// defaultAgentImageName is the catalog image a new agent template defaults
// to.
const defaultAgentImageName = "agent-codex"

// --- picker and hints -------------------------------------------------------------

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
	name, ok := imageMoveCandidate(c.Image, h.names)
	if !ok {
		return nil, nil, nil
	}
	latest := latestImageVersion(h.versions[name])
	return nil, &WorkloadImageMoveDTO{Name: name, LatestVersion: latest.head.Version, LatestReference: routing.ImageReference(name, latest.meta.IndexDigest)}, nil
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
