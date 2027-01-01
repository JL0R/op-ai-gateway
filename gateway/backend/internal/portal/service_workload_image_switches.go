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
	// ErrWorkloadImageSwitchNotReady is a "switch now" whose target is not
	// ready on the definition's server (ImageReasonNotReadyOnServer).
	ErrWorkloadImageSwitchNotReady = errors.New(ImageReasonNotReadyOnServer)
)

// ImageReasonNotReadyOnServer is the wait reason of a switch whose target is
// not ready on the definition's server yet.
const ImageReasonNotReadyOnServer = "image.not_ready_on_server"

// maxImageSwitchDefinitions bounds the definitions of one switch request.
const maxImageSwitchDefinitions = 64

// ImageSwitchRequest switches 1 to 64 definitions to version ToVersion of
// the image Name; an empty ToVersion means the latest. ImageAutoUpdate, when
// set, also sets the auto-update of every definition the apply does not
// refuse, together with its switch, so a move onto the catalog can put a
// definition on the automatic chain in one step; nil keeps each
// definition's setting. For a definition already on the target the request
// only sets the flag (the catalog's auto-update toggle): it ends no open
// switch and no refusal applies. The preview ignores it.
type ImageSwitchRequest struct {
	DefinitionIDs   []string `json:"definition_ids"`
	Name            string   `json:"name"`
	ToVersion       string   `json:"to_version"`
	ImageAutoUpdate *bool    `json:"image_auto_update,omitempty"`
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
	// WorkloadType is the definition's type: an agent definition waits for
	// idle, any other ends its live instances when the switch applies.
	WorkloadType  string `json:"workload_type"`
	ServerID      string `json:"server_id"`
	ServerName    string `json:"server_name"`
	FromImage     string `json:"from_image"`
	FromVersion   string `json:"from_version"`
	ToImage       string `json:"to_image"`
	ToVersion     string `json:"to_version"`
	ReadyOnServer bool   `json:"ready_on_server"`
	WaitReason    string `json:"wait_reason,omitempty"`
	LiveSessions  int    `json:"live_sessions"`
	LiveInstances int    `json:"live_instances"`
	Refusal       string `json:"refusal,omitempty"`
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
	// autoUpdate is the request's ImageAutoUpdate.
	autoUpdate *bool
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
	plan := imageSwitchPlan{rows: make([]imageSwitchRow, len(ids)), autoUpdate: req.ImageAutoUpdate}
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
	servers, err := s.imageSwitchServers(ctx, plan.rows)
	if err != nil {
		return err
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
		srv := servers[row.c.ServerID]
		ready := states[imageServerKey{IndexDigest: plan.target.digest, ServerID: srv.ID}].State == WorkloadImageStateReady
		row.preview = s.imageSwitchPreview(plan, row.c, srv, ready, refusals[srv.ID], templates, sessions)
	}
	return nil
}

// imageSwitchServers reads the server of each definition in rows, by id.
func (s *Service) imageSwitchServers(ctx context.Context, rows []imageSwitchRow) (map[string]routing.AIServer, error) {
	servers := map[string]routing.AIServer{}
	for _, row := range rows {
		if _, seen := servers[row.c.ServerID]; seen {
			continue
		}
		srv, err := s.routes.AIServerByID(ctx, row.c.ServerID)
		if err != nil {
			return nil, err
		}
		servers[srv.ID] = srv
	}
	return servers, nil
}

// imageSwitchPreview is the preview row of the definition c on srv for plan:
// whether the target is ready there (ready) or else refused (refusal), and
// the live sessions (by agent template) and instances a switch ends.
func (s *Service) imageSwitchPreview(plan *imageSwitchPlan, c routing.WorkloadContainer, srv routing.AIServer, ready bool, refusal string, templates map[string]routing.AgentTemplate, sessions map[string]int) ImageSwitchPreviewDTO {
	p := ImageSwitchPreviewDTO{
		DefinitionID: c.ID, DefinitionName: c.Name, WorkloadType: routing.NormalizeWorkloadType(c.WorkloadType), ServerID: srv.ID, ServerName: srv.Name,
		FromImage: c.Image, FromVersion: imageVersionLabel(plan.versions, c.Image),
		ToImage: plan.target.ref, ToVersion: plan.target.version,
		ReadyOnServer: ready,
		LiveInstances: liveContainerInstances(reportedContainerStatus(s.workloadCapsOf(srv.ID), c.ID)),
		Refusal:       refusal,
	}
	if t, ok := templates[c.ID]; ok && routing.NormalizeWorkloadType(c.WorkloadType) == routing.WorkloadTypeAgent {
		p.LiveSessions = sessions[t.ID]
	}
	if !p.ReadyOnServer && p.Refusal == "" {
		p.WaitReason = ImageReasonNotReadyOnServer
	}
	return p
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
// report st. For an instanced definition it shares WorkloadInstancesRunning's
// definition (pulling, starting or running instances). It deliberately
// differs by counting a non-instanced container as 1 while its own state is
// live: a switch ends that container now.
func liveContainerInstances(st *WorkloadContainerStatus) int {
	if st == nil {
		return 0
	}
	if len(st.Instances) > 0 {
		return WorkloadInstancesRunning(st)
	}
	if workloadStateRunning(st.State) {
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
// Under imageSwitchMu each definition is read again: one that is gone or
// moved to another server since the preview is left out. The definition's
// open switches are superseded first, so the caller's latest choice wins,
// and one already on the target gets nothing more (endOpenImageSwitchesOffTarget:
// a switch whose image is written is kept, and a request with
// ImageAutoUpdate set ends none). Any other gets a switch
// initiated by the caller, manual, or move when the catalog does not know
// its image. A target ready on the server is applied at once; any other
// switch is queued, and its copy starts (as the image-rollout system, reason
// switch) once the lock is released (queueImageSwitchCopies). With the
// request's ImageAutoUpdate set, each definition's auto-update is set first,
// under the same lock. A definition the preview refuses gets nothing.
func (s *Service) ApplyWorkloadImageSwitch(ctx context.Context, principal auth.Token, req ImageSwitchRequest) ([]WorkloadImageSwitchDTO, error) {
	plan, err := s.planImageSwitch(ctx, principal, req)
	if err != nil {
		return nil, err
	}
	now := s.clock().UTC()
	var copies imageSwitchCopies
	recorded, err := s.recordImageSwitchRows(ctx, principal, plan, now, &copies)
	// The copies of the switches recorded are queued even after an error:
	// each is a queued switch waiting for it.
	if qerr := s.queueImageSwitchCopies(ctx, copies, now); err == nil {
		err = qerr
	}
	if err != nil {
		return nil, err
	}
	out := make([]WorkloadImageSwitchDTO, 0, len(recorded))
	for _, sw := range recorded {
		if fresh, err := s.routes.WorkloadImageSwitch(ctx, sw.ID); err == nil {
			sw = fresh
		}
		out = append(out, imageSwitchDTO(sw, plan.versions))
	}
	return out, nil
}

// recordImageSwitchRows records the switch of each row of plan at now under
// imageSwitchMu (switchImageRowLocked) and notes in copies the queued ones
// whose copy the caller queues once the lock is released. It returns the
// switches recorded, also when it stops at an error.
func (s *Service) recordImageSwitchRows(ctx context.Context, principal auth.Token, plan imageSwitchPlan, now time.Time, copies *imageSwitchCopies) ([]routing.WorkloadImageSwitch, error) {
	s.imageSwitchMu.Lock()
	defer s.imageSwitchMu.Unlock()
	var out []routing.WorkloadImageSwitch
	for _, row := range plan.rows {
		// A definition already on the target changes nothing on its
		// server when the request sets the flag: a refusal of the
		// target does not hold back the auto-update toggle.
		flagOnly := plan.autoUpdate != nil && row.c.Image == plan.target.ref
		if row.preview.Refusal != "" && !flagOnly {
			continue
		}
		sw, ok, err := s.switchImageRowLocked(ctx, principal, plan, row, now)
		if ok {
			out = append(out, sw)
			if sw.State == routing.WorkloadImageSwitchQueued && !row.preview.ReadyOnServer {
				copies.addSwitch(sw.ID)
			}
		}
		if err != nil {
			return out, err
		}
	}
	return out, nil
}

// switchImageRowLocked is ApplyWorkloadImageSwitch for one row at now; the
// caller holds imageSwitchMu. recorded is false when the row gets no switch.
// A switch whose target is not ready stays queued: the caller queues its
// copy once the lock is released.
func (s *Service) switchImageRowLocked(ctx context.Context, principal auth.Token, plan imageSwitchPlan, row imageSwitchRow, now time.Time) (sw routing.WorkloadImageSwitch, recorded bool, err error) {
	c, err := s.routes.WorkloadContainer(ctx, row.c.ID)
	if errors.Is(err, storeerr.ErrNotFound) {
		return routing.WorkloadImageSwitch{}, false, nil
	}
	if err != nil || c.ServerID != row.c.ServerID {
		return routing.WorkloadImageSwitch{}, false, err
	}
	if plan.autoUpdate != nil && c.ImageAutoUpdate != *plan.autoUpdate {
		c.ImageAutoUpdate, c.UpdatedAt = *plan.autoUpdate, s.clock().UTC()
		if err := s.routes.UpdateWorkloadContainer(ctx, c); err != nil {
			return routing.WorkloadImageSwitch{}, false, err
		}
	}
	if c.Image == plan.target.ref {
		return routing.WorkloadImageSwitch{}, false, s.endOpenImageSwitchesOffTarget(ctx, c, plan.autoUpdate != nil, now)
	}
	if err := s.endOpenImageSwitches(ctx, c.ID, "", routing.WorkloadImageSwitchSuperseded, now); err != nil {
		return routing.WorkloadImageSwitch{}, false, err
	}
	sw = routing.WorkloadImageSwitch{
		ID: "wis_" + compactRandomHex(16), ContainerID: c.ID, ServerID: c.ServerID, ImageName: plan.target.name,
		FromImage: c.Image, ToImage: plan.target.ref, Mode: imageSwitchMode(plan.versions, c.Image),
		State: routing.WorkloadImageSwitchQueued, InitiatedBy: principal.UserID, CreatedAt: now, UpdatedAt: now,
	}
	if err := s.routes.CreateWorkloadImageSwitch(ctx, sw); err != nil {
		return routing.WorkloadImageSwitch{}, false, err
	}
	logImageSwitch(ctx, "switch recorded", sw)
	if row.preview.ReadyOnServer {
		applied, _, err := s.applyImageSwitchLocked(ctx, sw.ID, routing.WorkloadImageSwitchQueued, now)
		if err != nil {
			return sw, true, err
		}
		return applied, true, nil
	}
	return sw, true, nil
}

// endOpenImageSwitchesOffTarget is switchImageRowLocked for a definition c
// that already runs the request's target; the caller holds imageSwitchMu.
// A request that sets the auto-update (flagOnly: the catalog's toggle sends
// the definition's current version) changes only the flag and ends no
// switch. Any other request is the caller choosing the running version
// again: it supersedes the open switches heading elsewhere, but never one
// whose image is already written (a generic or MCP switch waiting for idle
// with c.Image as its target), whose end would drop apply when_idle and
// restart the container at once.
func (s *Service) endOpenImageSwitchesOffTarget(ctx context.Context, c routing.WorkloadContainer, flagOnly bool, now time.Time) error {
	if flagOnly {
		return nil
	}
	list, err := s.routes.WorkloadImageSwitchesByContainer(ctx, c.ID)
	if err != nil {
		return err
	}
	for _, sw := range list {
		if sw.State != routing.WorkloadImageSwitchQueued && sw.State != routing.WorkloadImageSwitchWaitingIdle {
			continue
		}
		if sw.ToImage == c.Image {
			continue
		}
		if _, _, err := s.endImageSwitch(ctx, sw, routing.WorkloadImageSwitchSuperseded, now); err != nil {
			return err
		}
	}
	return nil
}

// errImageSwitchStale is a switch whose definition changed since it was
// recorded: it moved to another server, or runs an image other than the
// switch's from-image (or, for a switch waiting for idle, its target).
var errImageSwitchStale = errors.New("workload image: the definition changed since the switch was recorded")

// applyImageSwitchLocked applies switch id at now when it is still in state
// expect; the caller holds imageSwitchMu. The switch and its definition are
// read again: a switch in another state is left as it is, one whose
// definition is gone is cancelled, and one whose definition changed
// (errImageSwitchStale) is superseded; applied is false for all three. The
// image write and the applied record are two writes: a switch whose
// definition runs its target while it is still open (the gateway stopped,
// or the record failed, in between) is recorded applied by the next pass
// (openImageSwitchDefinitionLocked).
func (s *Service) applyImageSwitchLocked(ctx context.Context, id, expect string, now time.Time) (sw routing.WorkloadImageSwitch, applied bool, err error) {
	if sw, err = s.routes.WorkloadImageSwitch(ctx, id); err != nil || sw.State != expect {
		return sw, false, err
	}
	err = s.applyImageSwitch(ctx, sw)
	switch {
	case errors.Is(err, ErrContainerNotFound):
		return s.endImageSwitch(ctx, sw, routing.WorkloadImageSwitchCancelled, now)
	case errors.Is(err, errImageSwitchStale):
		return s.endImageSwitch(ctx, sw, routing.WorkloadImageSwitchSuperseded, now)
	case err != nil:
		return sw, false, err
	}
	if sw, err = s.recordImageSwitchAppliedLocked(ctx, sw, now); err != nil {
		return sw, false, err
	}
	logImageSwitch(ctx, "switch applied", sw)
	return sw, true, nil
}

// recordImageSwitchAppliedLocked records sw, whose target its definition
// runs, as applied at now; the caller holds imageSwitchMu. An applied
// rollback marks the switch it reverses (the definition's latest applied
// one, from its target back to its from-image) rolled_back. The switch's
// AppliedAt is after every earlier applied switch of the definition
// (nextImageSwitchAppliedAt).
func (s *Service) recordImageSwitchAppliedLocked(ctx context.Context, sw routing.WorkloadImageSwitch, now time.Time) (routing.WorkloadImageSwitch, error) {
	prev, hasPrev, err := s.latestAppliedImageSwitch(ctx, sw.ContainerID)
	if err != nil {
		return sw, err
	}
	if sw.Mode == routing.WorkloadImageSwitchRollback && hasPrev && prev.ToImage == sw.FromImage && prev.FromImage == sw.ToImage {
		if _, _, err := s.endImageSwitch(ctx, prev, routing.WorkloadImageSwitchRolledBack, now); err != nil {
			return sw, err
		}
	}
	at := nextImageSwitchAppliedAt(prev, hasPrev, now)
	sw.State, sw.ErrorCode, sw.UpdatedAt, sw.AppliedAt = routing.WorkloadImageSwitchApplied, "", now, &at
	if err := s.routes.UpdateWorkloadImageSwitch(ctx, sw); err != nil {
		return sw, err
	}
	return sw, nil
}

// nextImageSwitchAppliedAt is when a switch applied at now is recorded as
// applied: now, or a microsecond (the coarsest store precision) after the
// definition's latest applied switch prev when now is not after it, so the
// latest applied switch is always the one applied last
// (imageSwitchAppliedLater).
func nextImageSwitchAppliedAt(prev routing.WorkloadImageSwitch, hasPrev bool, now time.Time) time.Time {
	if hasPrev && prev.AppliedAt != nil && !now.After(*prev.AppliedAt) {
		return prev.AppliedAt.Add(time.Microsecond)
	}
	return now
}

// endImageSwitch moves sw to state at now; applied is always false.
func (s *Service) endImageSwitch(ctx context.Context, sw routing.WorkloadImageSwitch, state string, now time.Time) (routing.WorkloadImageSwitch, bool, error) {
	sw.State, sw.UpdatedAt = state, now
	if err := s.routes.UpdateWorkloadImageSwitch(ctx, sw); err != nil {
		return sw, false, err
	}
	logImageSwitch(ctx, "switch ended", sw)
	return sw, false, nil
}

// imageSwitchCopies are the image copies a holder of imageSwitchMu decided
// on. They are queued once the lock is released (queueImageSwitchCopies):
// queueImageCopy can run a NetBird policy pass of up to
// storagePolicyPassTimeout, which would hold every switch and editor save
// on the gateway behind it.
type imageSwitchCopies struct {
	// switches are the ids of queued switches whose target is to be copied
	// onto their server.
	switches []string
	// first are the first copies of editor saves (finishEditorImage).
	first []imageFirstCopy
}

// imageFirstCopy is the copy of the catalog image a definition runs onto
// its server.
type imageFirstCopy struct {
	definition, serverID, name, digest string
}

// addSwitch adds the copy of the queued switch id's target.
func (q *imageSwitchCopies) addSwitch(id string) { q.switches = append(q.switches, id) }

// queueImageSwitchCopies queues the copies of q at now; the caller does not
// hold imageSwitchMu. A switch whose copy could not be queued is failed
// (queueImageSwitchCopy) and its error returned, the errors joined; a first
// copy that is not queued is logged only.
func (s *Service) queueImageSwitchCopies(ctx context.Context, q imageSwitchCopies, now time.Time) error {
	var errs []error
	for _, id := range q.switches {
		if err := s.queueImageSwitchCopy(ctx, id, now); err != nil {
			errs = append(errs, err)
		}
	}
	for _, f := range q.first {
		_, code, err := s.queueImageCopy(ctx, imageRolloutPrincipal, f.name, f.digest, f.serverID, ImageCopyReasonSwitch)
		switch {
		case err != nil:
			logImageStep(ctx, slog.LevelWarn, "the first copy of a definition's image failed", imageLogFields{
				Actor: imageActorSystem,
				Image: f.name, Server: f.serverID, Definition: f.definition, Code: imageErrCode(err),
			})
		case code != "" && code != CopyReasonAlreadyPresent && code != CopyReasonAlreadyRunning:
			logImageStep(ctx, slog.LevelInfo, "the first copy of a definition's image was not queued", imageLogFields{
				Actor: imageActorSystem,
				Image: f.name, Server: f.serverID, Definition: f.definition, Code: code,
			})
		}
	}
	return errors.Join(errs...)
}

// queueImageSwitchCopy queues the copy of the queued switch id's catalog
// target onto its server as the image-rollout system (reason switch); the
// caller does not hold imageSwitchMu, which is taken only to write the
// outcome onto the switch, read again and still queued for the same target
// (else nothing is written). A copy on its way or done already is fine: the
// switch applies once the image is ready. Any other refusal is kept as the
// switch's error code and the switch stays queued (a later pass queues the
// copy again); a change of the code is written and logged. A copy that
// cannot be queued (a store failure) fails the switch with
// CopyResultFailed, so no later pass applies it behind its initiator's back,
// and its error is returned.
func (s *Service) queueImageSwitchCopy(ctx context.Context, id string, now time.Time) error {
	sw, err := s.routes.WorkloadImageSwitch(ctx, id)
	if err != nil || sw.State != routing.WorkloadImageSwitchQueued {
		return err
	}
	name, digest, ok := routing.ParseImageReference(sw.ToImage)
	if !ok {
		return nil
	}
	_, code, queueErr := s.queueImageCopy(ctx, imageRolloutPrincipal, name, digest, sw.ServerID, ImageCopyReasonSwitch)
	if code == CopyReasonAlreadyRunning || code == CopyReasonAlreadyPresent {
		code = ""
	}
	s.imageSwitchMu.Lock()
	defer s.imageSwitchMu.Unlock()
	cur, err := s.routes.WorkloadImageSwitch(ctx, id)
	if err != nil {
		return errors.Join(queueErr, err)
	}
	if cur.State != routing.WorkloadImageSwitchQueued || cur.ToImage != sw.ToImage {
		return queueErr
	}
	if queueErr != nil {
		cur.State, cur.ErrorCode, cur.UpdatedAt = routing.WorkloadImageSwitchFailed, CopyResultFailed, now
		if err := s.routes.UpdateWorkloadImageSwitch(ctx, cur); err != nil {
			return errors.Join(queueErr, err)
		}
		logImageSwitch(ctx, "switch failed, its copy could not be queued", cur)
		return queueErr
	}
	if code == cur.ErrorCode {
		return nil
	}
	cur.ErrorCode, cur.UpdatedAt = code, now
	if err := s.routes.UpdateWorkloadImageSwitch(ctx, cur); err != nil {
		return err
	}
	logImageSwitch(ctx, "switch waits for its copy", cur)
	return nil
}

// applyImageSwitch rewrites the image of sw's definition to sw.ToImage: the
// store update, dropIfChanged (an agent definition's sessions end) and the
// push of its server's workload document. The caller holds imageSwitchMu.
// The definition is read again and must still be on sw's server and run
// sw.FromImage (a switch waiting for idle may also find its target written
// already, which is pushed again), else errImageSwitchStale and nothing is
// written; a definition that is gone is ErrContainerNotFound.
func (s *Service) applyImageSwitch(ctx context.Context, sw routing.WorkloadImageSwitch) error {
	c, err := s.routes.WorkloadContainer(ctx, sw.ContainerID)
	if errors.Is(err, storeerr.ErrNotFound) {
		return ErrContainerNotFound
	}
	if err != nil {
		return err
	}
	expected := c.Image == sw.FromImage || (sw.State == routing.WorkloadImageSwitchWaitingIdle && c.Image == sw.ToImage)
	if c.ServerID != sw.ServerID || !expected {
		return errImageSwitchStale
	}
	if c.Image != sw.ToImage {
		drop := s.agentDropCheckOf(ctx, c)
		c.Image, c.UpdatedAt = sw.ToImage, s.clock().UTC()
		if err := s.routes.UpdateWorkloadContainer(ctx, c); err != nil {
			if errors.Is(err, storeerr.ErrNotFound) {
				return ErrContainerNotFound
			}
			return err
		}
		s.dropIfChanged(ctx, drop, c)
	}
	s.workloadDocumentChanged(c.ServerID)
	return nil
}

// endOpenImageSwitches moves every open (queued or waiting_idle) switch of
// the definition containerID but keep ("" for none) to state at now:
// superseded by a newer switch or an editor change of the image, cancelled
// by the definition's delete. The caller holds imageSwitchMu.
func (s *Service) endOpenImageSwitches(ctx context.Context, containerID, keep, state string, now time.Time) error {
	list, err := s.routes.WorkloadImageSwitchesByContainer(ctx, containerID)
	if err != nil {
		return err
	}
	for _, sw := range list {
		if sw.ID == keep || (sw.State != routing.WorkloadImageSwitchQueued && sw.State != routing.WorkloadImageSwitchWaitingIdle) {
			continue
		}
		if _, _, err := s.endImageSwitch(ctx, sw, state, now); err != nil {
			return err
		}
	}
	return nil
}

// cancelOpenImageSwitches cancels the open switches of a deleted definition;
// a failure is logged (the delete itself went through).
func (s *Service) cancelOpenImageSwitches(ctx context.Context, containerID string) {
	s.imageSwitchMu.Lock()
	defer s.imageSwitchMu.Unlock()
	if err := s.endOpenImageSwitches(ctx, containerID, "", routing.WorkloadImageSwitchCancelled, s.clock().UTC()); err != nil {
		logImageStep(ctx, slog.LevelWarn, "cancelling the switches of a deleted definition failed", imageLogFields{
			Actor:      imageActorSystem,
			Definition: containerID, Code: imageErrCode(err),
		})
	}
}

// logImageSwitch logs one state change of sw.
func logImageSwitch(ctx context.Context, step string, sw routing.WorkloadImageSwitch) {
	name, digest, _ := routing.ParseImageReference(sw.ToImage)
	if name == "" {
		name = sw.ImageName
	}
	logImageStep(ctx, slog.LevelInfo, step, imageLogFields{
		Image: name, Digest: digest, Server: sw.ServerID, Actor: sw.InitiatedBy,
		Definition: sw.ContainerID, Switch: sw.ID, State: sw.State, Code: sw.ErrorCode,
	})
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
		logImageStep(ctx, slog.LevelWarn, "reading the catalog for a switch failed", imageLogFields{
			Actor:  imageActorSystem,
			Switch: sw.ID, Code: imageErrCode(err),
		})
	}
	return imageSwitchDTO(sw, versions)
}

// --- rollback and force -----------------------------------------------------------

// RollbackWorkloadImageSwitch goes back from switch id to the image it left
// (spec §5.8): only the definition's latest applied switch, still in effect
// (the definition runs its target on its server), else
// ErrWorkloadImageRollbackNotLatest. It supersedes the definition's open
// switches and records a rollback switch from the target back to the
// switch's from-image. A registry reference, and a catalog version ready on
// the server, are applied at once, and the switch becomes rolled_back; a
// catalog version that is not ready there is queued, its copy queued (as the
// image-rollout system, reason switch) once imageSwitchMu is released, and
// applied by ApplyQueuedImageSwitches once ready. A rollback whose apply
// fails is cancelled, and one whose copy cannot be queued fails
// (queueImageSwitchCopy), so no later pass applies it behind the caller's
// back.
func (s *Service) RollbackWorkloadImageSwitch(ctx context.Context, principal auth.Token, id string) (WorkloadImageSwitchDTO, error) {
	if err := s.requireWorkloadImageModules(ctx); err != nil {
		return WorkloadImageSwitchDTO{}, err
	}
	now := s.clock().UTC()
	back, queued, err := s.rollbackImageSwitchLocked(ctx, principal, id, now)
	if err != nil {
		return WorkloadImageSwitchDTO{}, err
	}
	if queued {
		if err := s.queueImageSwitchCopy(ctx, back.ID, now); err != nil {
			return WorkloadImageSwitchDTO{}, err
		}
		if fresh, err := s.routes.WorkloadImageSwitch(ctx, back.ID); err == nil {
			back = fresh
		}
	}
	return s.imageSwitchDTOOf(ctx, back), nil
}

// rollbackImageSwitchLocked is RollbackWorkloadImageSwitch under
// imageSwitchMu: the rollback switch back, applied, or queued (queued true)
// when its target is not ready on the server and its copy is to be queued.
func (s *Service) rollbackImageSwitchLocked(ctx context.Context, principal auth.Token, id string, now time.Time) (back routing.WorkloadImageSwitch, queued bool, err error) {
	s.imageSwitchMu.Lock()
	defer s.imageSwitchMu.Unlock()
	sw, c, err := s.authorizedImageSwitch(ctx, principal, id)
	if err != nil {
		return routing.WorkloadImageSwitch{}, false, err
	}
	latest, ok, err := s.rollbackableImageSwitch(ctx, c)
	if err != nil {
		return routing.WorkloadImageSwitch{}, false, err
	}
	if !ok || latest.ID != sw.ID {
		return routing.WorkloadImageSwitch{}, false, ErrWorkloadImageRollbackNotLatest
	}
	return s.recordRollbackLocked(ctx, sw, principal.UserID, false, now)
}

// recordRollbackLocked records the rollback of the switch sw, initiated by
// initiatedBy, at now; the caller holds imageSwitchMu. sw is applied, or an
// auto switch waiting for idle whose image is written
// (rollBackAutoImageSwitchLocked). It supersedes the definition's other open
// switches (sw itself stays as it is). When its target (sw's from-image) is
// ready on the server it is applied: through the idle gate with gated (the
// auto-rollback of an agent definition, which waits in waiting_idle while a
// session is live: applyImageSwitchGatedLocked), else at once. Otherwise it
// stays queued (queued true) for the caller to queue its copy. A rollback
// whose apply fails is cancelled.
func (s *Service) recordRollbackLocked(ctx context.Context, sw routing.WorkloadImageSwitch, initiatedBy string, gated bool, now time.Time) (back routing.WorkloadImageSwitch, queued bool, err error) {
	ready, err := s.imageReadyOn(ctx, sw.ServerID, sw.FromImage)
	if err != nil {
		return routing.WorkloadImageSwitch{}, false, err
	}
	if err := s.endOpenImageSwitches(ctx, sw.ContainerID, sw.ID, routing.WorkloadImageSwitchSuperseded, now); err != nil {
		return routing.WorkloadImageSwitch{}, false, err
	}
	name := sw.ImageName
	if n, _, ok := routing.ParseImageReference(sw.FromImage); ok {
		name = n
	}
	back = routing.WorkloadImageSwitch{
		ID: "wis_" + compactRandomHex(16), ContainerID: sw.ContainerID, ServerID: sw.ServerID, ImageName: name,
		FromImage: sw.ToImage, ToImage: sw.FromImage, Mode: routing.WorkloadImageSwitchRollback,
		State: routing.WorkloadImageSwitchQueued, InitiatedBy: initiatedBy, CreatedAt: now, UpdatedAt: now,
	}
	if err := s.routes.CreateWorkloadImageSwitch(ctx, back); err != nil {
		return routing.WorkloadImageSwitch{}, false, err
	}
	logImageSwitch(ctx, "rollback recorded", back)
	if !ready {
		return back, true, nil
	}
	var applied routing.WorkloadImageSwitch
	if gated {
		applied, err = s.applyImageSwitchGatedLocked(ctx, back, now)
	} else {
		applied, _, err = s.applyImageSwitchLocked(ctx, back.ID, routing.WorkloadImageSwitchQueued, now)
	}
	if err != nil {
		if _, _, endErr := s.endImageSwitch(ctx, back, routing.WorkloadImageSwitchCancelled, now); endErr != nil {
			logImageStep(ctx, slog.LevelWarn, "cancelling a failed rollback failed", imageLogFields{
				Actor:  back.InitiatedBy,
				Switch: back.ID, Code: imageErrCode(endErr),
			})
		}
		return routing.WorkloadImageSwitch{}, false, err
	}
	return applied, false, nil
}

// imageReadyOn reports whether image can run on serverID without a copy: a
// registry reference always (Docker pulls it as before), a catalog reference
// when its version is ready there.
func (s *Service) imageReadyOn(ctx context.Context, serverID, image string) (bool, error) {
	_, digest, ok := routing.ParseImageReference(image)
	if !ok {
		return true, nil
	}
	states, err := s.imageServerStatesFor(ctx, []routing.AIServer{{ID: serverID}})
	if err != nil {
		return false, err
	}
	return states[imageServerKey{IndexDigest: digest, ServerID: serverID}].State == WorkloadImageStateReady, nil
}

// imageSwitchAppliedLater reports whether the applied switch a is later than
// b: the later AppliedAt wins, then the later UpdatedAt, then the later
// CreatedAt, and the greater id as the last resort. It is the one order of
// "the latest applied switch" (latestAppliedImageSwitch), which the
// rollback, its hold and the definition's DTO share.
func imageSwitchAppliedLater(a, b routing.WorkloadImageSwitch) bool {
	var at, bt time.Time
	if a.AppliedAt != nil {
		at = *a.AppliedAt
	}
	if b.AppliedAt != nil {
		bt = *b.AppliedAt
	}
	switch {
	case !at.Equal(bt):
		return at.After(bt)
	case !a.UpdatedAt.Equal(b.UpdatedAt):
		return a.UpdatedAt.After(b.UpdatedAt)
	case !a.CreatedAt.Equal(b.CreatedAt):
		return a.CreatedAt.After(b.CreatedAt)
	}
	return a.ID > b.ID
}

// latestAppliedImageSwitch is the latest applied switch of the definition
// containerID (imageSwitchAppliedLater); ok is false when it has none.
func (s *Service) latestAppliedImageSwitch(ctx context.Context, containerID string) (routing.WorkloadImageSwitch, bool, error) {
	list, err := s.routes.WorkloadImageSwitchesByContainer(ctx, containerID)
	if err != nil {
		return routing.WorkloadImageSwitch{}, false, err
	}
	var latest routing.WorkloadImageSwitch
	found := false
	for _, sw := range list {
		if sw.State == routing.WorkloadImageSwitchApplied && (!found || imageSwitchAppliedLater(sw, latest)) {
			latest, found = sw, true
		}
	}
	return latest, found, nil
}

// rollbackableImageSwitch is the switch a rollback of the definition c may
// reverse: its latest applied switch (latestAppliedImageSwitch) while still
// in effect, so c runs its target on its server. The rollback, the rollback
// hold of its from-image and the definition's latest_applied_switch share
// it. ok is false when there is none.
func (s *Service) rollbackableImageSwitch(ctx context.Context, c routing.WorkloadContainer) (routing.WorkloadImageSwitch, bool, error) {
	sw, ok, err := s.latestAppliedImageSwitch(ctx, c.ID)
	if err != nil || !ok || sw.ToImage != c.Image || sw.ServerID != c.ServerID {
		return routing.WorkloadImageSwitch{}, false, err
	}
	return sw, true, nil
}

// ForceWorkloadImageSwitch is "switch now" on a switch waiting for its
// definition to be idle: it is applied at once, which ends the live work the
// preview named. Any other state is ErrWorkloadImageSwitchNotWaiting. A
// switch whose definition changed since is superseded instead
// (openImageSwitchDefinitionLocked), and the answer shows it. A target that
// is not ready on the definition's server is ErrWorkloadImageSwitchNotReady:
// the switch keeps waiting.
func (s *Service) ForceWorkloadImageSwitch(ctx context.Context, principal auth.Token, id string) (WorkloadImageSwitchDTO, error) {
	if err := s.requireWorkloadImageModules(ctx); err != nil {
		return WorkloadImageSwitchDTO{}, err
	}
	s.imageSwitchMu.Lock()
	defer s.imageSwitchMu.Unlock()
	sw, _, err := s.authorizedImageSwitch(ctx, principal, id)
	if err != nil {
		return WorkloadImageSwitchDTO{}, err
	}
	if sw.State != routing.WorkloadImageSwitchWaitingIdle {
		return WorkloadImageSwitchDTO{}, ErrWorkloadImageSwitchNotWaiting
	}
	now := s.clock().UTC()
	sw, c, ok, err := s.openImageSwitchDefinitionLocked(ctx, sw, now)
	if err != nil {
		return WorkloadImageSwitchDTO{}, err
	}
	if !ok {
		return s.imageSwitchDTOOf(ctx, sw), nil
	}
	ready, err := s.imageReadyOn(ctx, c.ServerID, sw.ToImage)
	if err != nil {
		return WorkloadImageSwitchDTO{}, err
	}
	if !ready {
		return WorkloadImageSwitchDTO{}, ErrWorkloadImageSwitchNotReady
	}
	if sw, _, err = s.applyImageSwitchLocked(ctx, sw.ID, routing.WorkloadImageSwitchWaitingIdle, now); err != nil {
		return WorkloadImageSwitchDTO{}, err
	}
	return s.imageSwitchDTOOf(ctx, sw), nil
}

// openImageSwitchDefinitionLocked reads the definition of the open switch sw
// again; the caller holds imageSwitchMu. A definition that is gone cancels
// sw. One that runs sw's target on sw's server already had the switch's
// image written, and only the applied record was lost (the gateway stopped
// between the two writes of applyImageSwitchLocked, or the record failed):
// sw is recorded applied now, with nothing written again (a generic or MCP
// definition's switch waiting for idle runs its target by design, and is
// the confirmation's). One that moved to another server, or runs an image
// other than sw's from-image, supersedes it. ok is false then, and sw is
// returned as ended.
func (s *Service) openImageSwitchDefinitionLocked(ctx context.Context, sw routing.WorkloadImageSwitch, now time.Time) (routing.WorkloadImageSwitch, routing.WorkloadContainer, bool, error) {
	c, err := s.routes.WorkloadContainer(ctx, sw.ContainerID)
	switch {
	case errors.Is(err, storeerr.ErrNotFound):
		sw, _, err = s.endImageSwitch(ctx, sw, routing.WorkloadImageSwitchCancelled, now)
		return sw, c, false, err
	case err != nil:
		return sw, c, false, err
	}
	idleWrite := sw.State == routing.WorkloadImageSwitchWaitingIdle && !isAgentDefinition(c)
	if c.ServerID == sw.ServerID && c.Image == sw.ToImage && sw.FromImage != sw.ToImage && !idleWrite {
		if sw, err = s.recordImageSwitchAppliedLocked(ctx, sw, now); err != nil {
			return sw, c, false, err
		}
		logImageSwitch(ctx, "switch found written, recorded applied", sw)
		return sw, c, false, nil
	}
	expected := c.Image == sw.FromImage || (sw.State == routing.WorkloadImageSwitchWaitingIdle && c.Image == sw.ToImage)
	if c.ServerID != sw.ServerID || !expected {
		sw, _, err = s.endImageSwitch(ctx, sw, routing.WorkloadImageSwitchSuperseded, now)
		return sw, c, false, err
	}
	return sw, c, true, nil
}

// isAgentDefinition reports whether c is an agent definition, whose image
// switches a later pass applies only through the idle gate.
func isAgentDefinition(c routing.WorkloadContainer) bool {
	return routing.NormalizeWorkloadType(c.WorkloadType) == routing.WorkloadTypeAgent
}

// applyImageSwitchGatedLocked applies the open switch sw of an agent
// definition at now through the agent hub's idle gate
// (SetAgentIdleSwitchGate): at once while no session is live on the
// definition, a session start waiting meanwhile; else sw waits in
// waiting_idle, tried again by the next pass ("switch now" applies it at
// once). Without a gate it is applied at once. The caller holds
// imageSwitchMu.
func (s *Service) applyImageSwitchGatedLocked(ctx context.Context, sw routing.WorkloadImageSwitch, now time.Time) (routing.WorkloadImageSwitch, error) {
	out := sw
	apply := func() error {
		var err error
		out, _, err = s.applyImageSwitchLocked(ctx, sw.ID, sw.State, now)
		return err
	}
	if s.agentIdleSwitchGate == nil {
		return out, apply()
	}
	applied, err := s.agentIdleSwitchGate(sw.ContainerID, apply)
	if err != nil || applied || sw.State == routing.WorkloadImageSwitchWaitingIdle {
		return out, err
	}
	sw.State, sw.UpdatedAt = routing.WorkloadImageSwitchWaitingIdle, now
	if err := s.routes.UpdateWorkloadImageSwitch(ctx, sw); err != nil {
		return sw, err
	}
	logImageSwitch(ctx, "switch waits for the definition to be idle", sw)
	return sw, nil
}

// --- queued switches --------------------------------------------------------------

// ApplyQueuedImageSwitches is one pass over the open manual, rollback and
// move switches (auto switches are the auto-switch pass's): a switch whose
// catalog target is ready on its server is applied at now. An agent
// definition's switch is applied only through the idle gate
// (applyImageSwitchGatedLocked): it waits in waiting_idle while a session is
// live, and is tried again on every pass; a generic or MCP definition's is
// applied at once. A switch whose definition is gone is cancelled; one whose
// definition moved to another server or runs another image than the
// switch's from-image is superseded. A target with no state on the server
// (its copy was never queued, or was cancelled) gets its copy queued again,
// after imageSwitchMu is released; a failed copy is left. Each switch is
// handled under imageSwitchMu and read again there. Both modules must be on,
// else the pass does nothing. A failing switch is logged and left for the
// next pass; the errors are joined.
func (s *Service) ApplyQueuedImageSwitches(ctx context.Context, now time.Time) error {
	if s.requireWorkloadImageModules(ctx) != nil {
		return nil
	}
	open, err := s.routes.OpenWorkloadImageSwitches(ctx)
	if err != nil {
		return err
	}
	open = slices.DeleteFunc(open, func(sw routing.WorkloadImageSwitch) bool { return sw.Mode == routing.WorkloadImageSwitchAuto })
	return s.advanceImageSwitches(ctx, open, now, s.advanceQueuedImageSwitch)
}

// advanceImageSwitches runs advance for each switch of open at now, with the
// image states of their servers read once; a switch whose target is to be
// copied gets its copy queued once advance returned (imageSwitchMu
// released). A failing switch is logged and left for the next pass; the
// errors are joined.
func (s *Service) advanceImageSwitches(ctx context.Context, open []routing.WorkloadImageSwitch, now time.Time,
	advance func(ctx context.Context, id string, states map[imageServerKey]WorkloadImageServerState, now time.Time) (bool, error),
) error {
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
		copyTarget, err := advance(ctx, sw.ID, states, now)
		if err == nil && copyTarget {
			err = s.queueImageSwitchCopy(ctx, sw.ID, now)
		}
		if err != nil {
			logImageStep(ctx, slog.LevelWarn, "advancing a switch failed", imageLogFields{
				Actor:  imageActorSystem,
				Switch: sw.ID, Definition: sw.ContainerID, Code: imageErrCode(err),
			})
			errs = append(errs, fmt.Errorf("switch %s: %w", sw.ID, err))
		}
	}
	return errors.Join(errs...)
}

// imageSwitchTargetState reports whether sw's target is ready on its server
// in states, and whether the server has any state of it at all (a registry
// reference is always ready).
func imageSwitchTargetState(sw routing.WorkloadImageSwitch, states map[imageServerKey]WorkloadImageServerState) (ready, known bool) {
	_, digest, ok := routing.ParseImageReference(sw.ToImage)
	if !ok {
		return true, true
	}
	st, known := states[imageServerKey{IndexDigest: digest, ServerID: sw.ServerID}]
	return st.State == WorkloadImageStateReady, known
}

// advanceQueuedImageSwitch is ApplyQueuedImageSwitches for the switch id,
// under imageSwitchMu; copyTarget reports a target with no state on the
// server, whose copy the caller queues once the lock is released.
func (s *Service) advanceQueuedImageSwitch(ctx context.Context, id string, states map[imageServerKey]WorkloadImageServerState, now time.Time) (copyTarget bool, err error) {
	s.imageSwitchMu.Lock()
	defer s.imageSwitchMu.Unlock()
	sw, err := s.routes.WorkloadImageSwitch(ctx, id)
	if err != nil || (sw.State != routing.WorkloadImageSwitchQueued && sw.State != routing.WorkloadImageSwitchWaitingIdle) {
		return false, err
	}
	sw, c, ok, err := s.openImageSwitchDefinitionLocked(ctx, sw, now)
	if err != nil || !ok {
		return false, err
	}
	agent := isAgentDefinition(c)
	if sw.State == routing.WorkloadImageSwitchWaitingIdle && !agent {
		return false, nil // ConfirmIdleImageSwitches's
	}
	if ready, known := imageSwitchTargetState(sw, states); !ready {
		return !known && sw.State == routing.WorkloadImageSwitchQueued, nil
	}
	if agent {
		_, err = s.applyImageSwitchGatedLocked(ctx, sw, now)
		return false, err
	}
	_, _, err = s.applyImageSwitchLocked(ctx, sw.ID, routing.WorkloadImageSwitchQueued, now)
	return false, err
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
// the stored image from to the requested image to; moved reports a save
// that moves the definition onto serverID from another server. A changed
// catalog reference that is not ready on serverID is pending: the save keeps
// from and records a queued switch (finishEditorImage). A move whose from
// is a catalog reference not ready on serverID either is not pending: from
// would have to be copied there first as well, so the save writes to, whose
// copy the move queues (the definition's starts wait for it, reading
// image_not_delivered, as a move of an unchanged catalog image does).
func (s *Service) planEditorImage(ctx context.Context, serverID, from, to string, moved bool) (editorImageChange, error) {
	change := editorImageChange{from: from, to: to}
	_, digest, catalog := routing.ParseImageReference(to)
	if from == to || !catalog {
		return change, nil
	}
	states, err := s.imageServerStatesFor(ctx, []routing.AIServer{{ID: serverID}})
	if err != nil {
		return editorImageChange{}, err
	}
	ready := func(d string) bool {
		return states[imageServerKey{IndexDigest: d, ServerID: serverID}].State == WorkloadImageStateReady
	}
	change.pending = !ready(digest)
	if _, fromDigest, fromCatalog := routing.ParseImageReference(from); change.pending && moved && fromCatalog && !ready(fromDigest) {
		change.pending = false
	}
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
// create); the caller holds imageSwitchMu when change changes the image: a
// changed image supersedes the definition's open switches, and a
// change to a catalog image is recorded as a switch, applied when it was
// written, else queued. It returns the copies to queue once the lock is
// released (queueEditorImageCopies): a queued switch's, and with firstCopy
// (a create, or a move to another server) the copy of the catalog image c
// runs when it is not on its server, also when a pending switch kept it.
// Every failure is logged: the save itself went through.
func (s *Service) finishEditorImage(ctx context.Context, principal auth.Token, c routing.WorkloadContainer, change editorImageChange, firstCopy bool) imageSwitchCopies {
	var copies imageSwitchCopies
	warn := func(err error) {
		logImageStep(ctx, slog.LevelWarn, "recording an editor image change failed", imageLogFields{
			Actor:      principal.UserID,
			Definition: c.ID, Code: imageErrCode(err),
		})
	}
	if change.from != change.to {
		now := s.clock().UTC()
		if err := s.endOpenImageSwitches(ctx, c.ID, "", routing.WorkloadImageSwitchSuperseded, now); err != nil {
			warn(err)
			return copies
		}
		if name, _, catalog := routing.ParseImageReference(change.to); catalog {
			versions, err := s.allImageVersions(ctx)
			if err != nil {
				warn(err)
				return copies
			}
			sw := routing.WorkloadImageSwitch{
				ID: "wis_" + compactRandomHex(16), ContainerID: c.ID, ServerID: c.ServerID, ImageName: name,
				FromImage: change.from, ToImage: change.to, Mode: imageSwitchMode(versions, change.from),
				State: routing.WorkloadImageSwitchQueued, InitiatedBy: principal.UserID, CreatedAt: now, UpdatedAt: now,
			}
			if err := s.recordEditorImageSwitch(ctx, sw, !change.pending); err != nil {
				warn(err)
			} else if change.pending {
				copies.addSwitch(sw.ID)
			}
		}
	}
	if name, digest, catalog := routing.ParseImageReference(c.Image); catalog && firstCopy {
		copies.first = append(copies.first, imageFirstCopy{definition: c.ID, serverID: c.ServerID, name: name, digest: digest})
	}
	return copies
}

// queueEditorImageCopies queues the copies finishEditorImage returned for
// the save by principal; the caller does not hold imageSwitchMu. A failure
// is logged with principal as the actor: the save itself went through.
func (s *Service) queueEditorImageCopies(ctx context.Context, principal auth.Token, copies imageSwitchCopies) {
	if err := s.queueImageSwitchCopies(ctx, copies, s.clock().UTC()); err != nil {
		logImageStep(ctx, slog.LevelWarn, "queueing the copy of an editor image change failed", imageLogFields{
			Actor: principal.UserID, Code: imageErrCode(err),
		})
	}
}

// recordEditorImageSwitch stores the switch of an editor save: applied when
// the save wrote its target (after every earlier applied switch of the
// definition, nextImageSwitchAppliedAt), else queued (its copy is the
// caller's). The caller holds imageSwitchMu.
func (s *Service) recordEditorImageSwitch(ctx context.Context, sw routing.WorkloadImageSwitch, written bool) error {
	if written {
		prev, hasPrev, err := s.latestAppliedImageSwitch(ctx, sw.ContainerID)
		if err != nil {
			return err
		}
		at := nextImageSwitchAppliedAt(prev, hasPrev, sw.CreatedAt)
		sw.State, sw.AppliedAt = routing.WorkloadImageSwitchApplied, &at
	}
	if err := s.routes.CreateWorkloadImageSwitch(ctx, sw); err != nil {
		return err
	}
	logImageSwitch(ctx, "editor switch recorded", sw)
	return nil
}

// latestAgentCodexReference is the reference of the latest catalog version
// of agent-codex, the default image of a new agent template (spec §5.5); ok
// is false when the catalog has none, or the storage module is off (a
// catalog image cannot be copied to a server then).
func (s *Service) latestAgentCodexReference(ctx context.Context) (string, bool, error) {
	if s.RequireStorageModule(ctx) != nil {
		return "", false, nil
	}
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
