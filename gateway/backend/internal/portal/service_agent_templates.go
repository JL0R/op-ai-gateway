// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"errors"
	"net/url"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/storeerr"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
)

// Agent template defaults and bounds (spec 2). Zero in an input means "the
// default" for the numeric fields.
const (
	defaultAgentMaxSessions        = 10
	maxAgentMaxSessions            = 200
	defaultAgentIdleSeconds        = 1800
	maxAgentIdleSeconds            = 7 * 24 * 3600
	defaultAgentMaxSessionSeconds  = 86400
	minAgentMaxSessionSeconds      = 60
	maxAgentMaxSessionSeconds      = 30 * 24 * 3600
	defaultAgentApprovalWait       = 3300
	minAgentApprovalWait           = 60
	maxAgentApprovalWait           = 3500
	defaultAgentTaskPermissionWait = 600
	maxAgentTaskPermissionWait     = 86400
	defaultAgentInitialMode        = "agent"
	maxAgentRepoHosts              = 50
	maxAgentNameBytes              = 120
	maxAgentDescriptionBytes       = 2000
	maxAgentShortFieldBytes        = 255
	minAgentSyncIntervalSeconds    = 5
	maxAgentSyncIntervalSeconds    = 86400
	maxAgentWorkspaceID            = 1<<31 - 1
	maxAgentStateDirBytes          = 1024

	// agentTemplateUnsupportedReason is the Reason of a template whose server's
	// agent does not declare workload_agent (State agent_unsupported).
	agentTemplateUnsupportedReason = "agents.agent_unsupported"
)

var (
	agentSlugPattern     = regexp.MustCompile(`^[a-z0-9-]{2,63}$`)
	agentRepoHostPattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)*$`)
)

// Errors of the agent template service. The validation ones are 400, the slug
// clash a 409, ErrAgentNotFound a 404 (an unknown id, and a template the
// caller may not see, are not told apart) and ErrAgentOwnNotAllowed a 403.
var (
	ErrAgentNotFound = errors.New("agents.not_found")
	// ErrAgentOwnNotAllowed: a personal template needs the own-agents right and
	// a server whose owner opted in (user_agents_allowed).
	ErrAgentOwnNotAllowed = errors.New("agents.own_not_allowed")
	// ErrAgentPersonalNotLinkable: a personal template is visible to its creator
	// only, so it is never provisioned into a resource group.
	ErrAgentPersonalNotLinkable = errors.New("agents.personal_not_linkable")
	ErrAgentSlugInvalid         = errors.New("agents.slug_invalid")
	ErrAgentSlugTaken           = errors.New("agents.slug_taken")
	ErrAgentRepoURLInvalid      = errors.New("agents.repo_url_invalid")
	ErrAgentRepoHostsInvalid    = errors.New("agents.repo_hosts_invalid")
	ErrAgentMaxSessionsInvalid  = errors.New("agents.max_sessions_invalid")
	ErrAgentTimeoutInvalid      = errors.New("agents.timeout_invalid")
	ErrAgentApprovalInvalid     = errors.New("agents.approval_invalid")
	// ErrAgentSyncInvalid: an unknown sync_mode, a sync_interval_seconds out
	// of 5..86400, a negative workspace_uid/gid or a state_dir that is not an
	// absolute clean path.
	ErrAgentSyncInvalid = errors.New("agents.sync_invalid")
	// ErrAgentFieldInvalid covers the free-text fields: name, description, ref,
	// initial mode and default model.
	ErrAgentFieldInvalid = errors.New("agents.field_invalid")
)

// AgentTemplateInput is the create/update body of an agent template: the
// template settings (spec 2) plus the fields of the agent container definition
// it creates. Slug and Personal are read on create only. On update the
// container fields ServerID and Isolation (empty), Args, Env and RepoHosts
// (nil) and RegistryAuth (nil) keep the stored value; every other field
// replaces it, with the same defaults for a zero number as on create.
type AgentTemplateInput struct {
	Slug                string   `json:"slug"`
	Personal            bool     `json:"personal"`
	Name                string   `json:"name"`
	Description         string   `json:"description"`
	RepoURL             string   `json:"repo_url"`
	RepoRef             string   `json:"repo_ref"`
	RepoUserEditable    *bool    `json:"repo_user_editable"`
	RepoHosts           []string `json:"repo_hosts"`
	MaxSessions         int      `json:"max_sessions"`
	IdleTimeoutSeconds  int      `json:"idle_timeout_seconds"`
	MaxSessionSeconds   int      `json:"max_session_seconds"`
	Approval            string   `json:"approval"`
	BindRunTokenAddress *bool    `json:"bind_run_token_address"`
	// CatalogAllowHTTP (nil = false) lets the container fetch the model
	// catalog over plain http from a non-loopback gateway.
	CatalogAllowHTTP          *bool  `json:"catalog_allow_http"`
	ApprovalWaitSeconds       int    `json:"approval_wait_seconds"`
	TaskPermissionWaitSeconds int    `json:"task_permission_wait_seconds"`
	InitialMode               string `json:"initial_mode"`
	DefaultModel              string `json:"default_model"`
	// The area working copies of the template's sessions: SyncMode ("" =
	// auto), SyncIntervalSeconds (0 = 30), WorkspaceUID and WorkspaceGID
	// (nil = 1000; 0 is root and allowed) and StateDir ("" = none, else an
	// absolute container path).
	SyncMode            string `json:"sync_mode"`
	SyncIntervalSeconds int    `json:"sync_interval_seconds"`
	WorkspaceUID        *int   `json:"workspace_uid"`
	WorkspaceGID        *int   `json:"workspace_gid"`
	StateDir            string `json:"state_dir"`

	// The embedded container definition.
	ServerID              string            `json:"server_id"`
	Image                 string            `json:"image"`
	Args                  []string          `json:"args"`
	Env                   map[string]string `json:"env"`
	MemoryMB              int               `json:"memory_mb"`
	CPUMillis             *int              `json:"cpu_millis"`
	StartupTimeoutSeconds int               `json:"startup_timeout_seconds"`
	RegistryAuth          *string           `json:"registry_auth"`
	// Isolation is container or vm (empty: container on create).
	Isolation string `json:"isolation"`
	// ImageAutoUpdate (nil) keeps the stored setting on update; on create it
	// defaults to on when the image is a catalog image, else off.
	ImageAutoUpdate *bool `json:"image_auto_update"`
}

// AgentTemplateContainerDTO is the container definition behind a template,
// shown to whoever manages the template. Secrets and the registry credential
// are write-only.
type AgentTemplateContainerDTO struct {
	ServerID              string            `json:"server_id"`
	ServerName            string            `json:"server_name"`
	Image                 string            `json:"image"`
	Args                  []string          `json:"args"`
	Env                   map[string]string `json:"env"`
	SecretNames           []string          `json:"secret_names"`
	RegistryAuthSet       bool              `json:"registry_auth_set"`
	MemoryMB              int               `json:"memory_mb"`
	CPUMillis             *int              `json:"cpu_millis"`
	StartupTimeoutSeconds int               `json:"startup_timeout_seconds"`
	// Isolation is the definition's own setting, EffectiveIsolation what it
	// runs with (vm on a vm-only server, a personal template's included).
	Isolation          string `json:"isolation"`
	EffectiveIsolation string `json:"effective_isolation"`
	// ImageAutoUpdate, ImageUpdate, ImageMove and LatestAppliedSwitch are
	// the definition's, as in WorkloadContainerDTO.
	ImageAutoUpdate     bool                       `json:"image_auto_update"`
	ImageUpdate         *WorkloadImageHintDTO      `json:"image_update,omitempty"`
	ImageMove           *WorkloadImageMoveDTO      `json:"image_move,omitempty"`
	LatestAppliedSwitch *WorkloadImageSwitchRefDTO `json:"latest_applied_switch,omitempty"`
}

// AgentTemplateDTO is one agent template. State is the gateway-side effective
// state of the container (the container states, so a server without the
// workload role or an offline agent shows up), with agent_unsupported and the
// Reason agents.agent_unsupported when the server's agent does not declare
// workload_agent. Container, ResourceGroupIDs and InstancesRunning (the number
// of active session instances: pulling, starting or running) are set only for
// a caller who manages the template, InstancesRunning only while the state
// comes from the agent; the usable list shows neither the image nor the
// environment.
type AgentTemplateDTO struct {
	ID                        string                     `json:"id"`
	Slug                      string                     `json:"slug"`
	Name                      string                     `json:"name"`
	Description               string                     `json:"description"`
	ContainerID               string                     `json:"container_id"`
	OwnerUserID               *string                    `json:"owner_user_id"`
	Personal                  bool                       `json:"personal"`
	RepoURL                   string                     `json:"repo_url"`
	RepoRef                   string                     `json:"repo_ref"`
	RepoUserEditable          bool                       `json:"repo_user_editable"`
	RepoHosts                 []string                   `json:"repo_hosts"`
	MaxSessions               int                        `json:"max_sessions"`
	IdleTimeoutSeconds        int                        `json:"idle_timeout_seconds"`
	MaxSessionSeconds         int                        `json:"max_session_seconds"`
	Approval                  string                     `json:"approval"`
	BindRunTokenAddress       bool                       `json:"bind_run_token_address"`
	CatalogAllowHTTP          bool                       `json:"catalog_allow_http"`
	ApprovalWaitSeconds       int                        `json:"approval_wait_seconds"`
	TaskPermissionWaitSeconds int                        `json:"task_permission_wait_seconds"`
	InitialMode               string                     `json:"initial_mode"`
	DefaultModel              string                     `json:"default_model"`
	SyncMode                  string                     `json:"sync_mode"`
	SyncIntervalSeconds       int                        `json:"sync_interval_seconds"`
	WorkspaceUID              int                        `json:"workspace_uid"`
	WorkspaceGID              int                        `json:"workspace_gid"`
	StateDir                  string                     `json:"state_dir"`
	State                     string                     `json:"state"`
	Reason                    string                     `json:"reason,omitempty"`
	InstancesRunning          *int                       `json:"instances_running,omitempty"`
	Container                 *AgentTemplateContainerDTO `json:"container,omitempty"`
	ResourceGroupIDs          []string                   `json:"resource_group_ids"`
	CreatedAt                 time.Time                  `json:"created_at"`
	UpdatedAt                 time.Time                  `json:"updated_at"`
}

// Input is the template as an update body: the template fields and the
// container fields that are readable. Env, Args and RepoHosts stay nil (keep
// the stored value), so a PATCH handler can decode a partial body over it.
func (d AgentTemplateDTO) Input() AgentTemplateInput {
	editable, bind, catalog, uid, gid := d.RepoUserEditable, d.BindRunTokenAddress, d.CatalogAllowHTTP, d.WorkspaceUID, d.WorkspaceGID
	in := AgentTemplateInput{
		Name: d.Name, Description: d.Description, RepoURL: d.RepoURL, RepoRef: d.RepoRef, RepoUserEditable: &editable,
		MaxSessions: d.MaxSessions, IdleTimeoutSeconds: d.IdleTimeoutSeconds, MaxSessionSeconds: d.MaxSessionSeconds,
		Approval: d.Approval, BindRunTokenAddress: &bind, CatalogAllowHTTP: &catalog, ApprovalWaitSeconds: d.ApprovalWaitSeconds,
		TaskPermissionWaitSeconds: d.TaskPermissionWaitSeconds, InitialMode: d.InitialMode, DefaultModel: d.DefaultModel,
		SyncMode: d.SyncMode, SyncIntervalSeconds: d.SyncIntervalSeconds, WorkspaceUID: &uid, WorkspaceGID: &gid, StateDir: d.StateDir,
	}
	if c := d.Container; c != nil {
		in.ServerID, in.Image, in.MemoryMB, in.CPUMillis, in.StartupTimeoutSeconds = c.ServerID, c.Image, c.MemoryMB, c.CPUMillis, c.StartupTimeoutSeconds
		in.Isolation = c.Isolation
		auto := c.ImageAutoUpdate
		in.ImageAutoUpdate = &auto
	}
	return in
}

// validateAgentRepoURL accepts an empty URL or an https URL with a host and
// without a port, credentials, query or fragment. A port is refused, not
// dropped: the git broker is host-only and builds its URL from the host name,
// so a port would silently clone from port 443 instead.
func validateAgentRepoURL(raw string) error {
	if raw == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.Port() != "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
		u.ForceQuery || strings.Contains(raw, "#") || strings.ContainsFunc(raw, unicode.IsSpace) {
		return ErrAgentRepoURLInvalid
	}
	return nil
}

// normalizeAgentRepoHosts lowercases, trims and de-duplicates the allowed
// hosts. A host is an exact host name: no scheme, port, path or wildcard.
func normalizeAgentRepoHosts(hosts []string) ([]string, error) {
	if len(hosts) > maxAgentRepoHosts {
		return nil, ErrAgentRepoHostsInvalid
	}
	var out []string
	for _, h := range hosts {
		h = strings.ToLower(strings.TrimSpace(h))
		if len(h) > 253 || !agentRepoHostPattern.MatchString(h) {
			return nil, ErrAgentRepoHostsInvalid
		}
		if !slices.Contains(out, h) {
			out = append(out, h)
		}
	}
	return out, nil
}

// validAgentRef reports whether ref is a usable git ref: short, without
// control characters or whitespace, and not beginning with "-", so the image's
// git can never read it as an option (--upload-pack=...).
func validAgentRef(ref string) bool {
	return validAgentText(ref, maxAgentShortFieldBytes, false) && !strings.ContainsFunc(ref, unicode.IsSpace) &&
		!strings.HasPrefix(ref, "-")
}

// validAgentText reports whether s is at most limit bytes without control
// characters (newline and tab allowed when multiline).
func validAgentText(s string, limit int, multiline bool) bool {
	if len(s) > limit {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) && !(multiline && (r == '\n' || r == '\t' || r == '\r')) {
			return false
		}
	}
	return true
}

// agentTemplateFromInput validates the template settings of in and applies
// them (defaults included) to t. Slug and ownership are the caller's.
func agentTemplateFromInput(t *routing.AgentTemplate, in AgentTemplateInput) error {
	t.Name, t.Description = strings.TrimSpace(in.Name), strings.TrimSpace(in.Description)
	if t.Name == "" {
		t.Name = t.Slug
	}
	t.RepoURL, t.RepoRef = strings.TrimSpace(in.RepoURL), strings.TrimSpace(in.RepoRef)
	t.InitialMode, t.DefaultModel = strings.TrimSpace(in.InitialMode), strings.TrimSpace(in.DefaultModel)
	if t.InitialMode == "" {
		t.InitialMode = defaultAgentInitialMode
	}
	if !validAgentText(t.Name, maxAgentNameBytes, false) || !validAgentText(t.Description, maxAgentDescriptionBytes, true) ||
		!validAgentRef(t.RepoRef) ||
		!validAgentText(t.InitialMode, maxAgentShortFieldBytes, false) || !validAgentText(t.DefaultModel, maxAgentShortFieldBytes, false) {
		return ErrAgentFieldInvalid
	}
	if err := validateAgentRepoURL(t.RepoURL); err != nil {
		return err
	}
	if in.RepoHosts != nil {
		hosts, err := normalizeAgentRepoHosts(in.RepoHosts)
		if err != nil {
			return err
		}
		t.RepoHosts = hosts
	}
	t.RepoUserEditable = in.RepoUserEditable == nil || *in.RepoUserEditable
	t.BindRunTokenAddress = in.BindRunTokenAddress == nil || *in.BindRunTokenAddress
	t.CatalogAllowHTTP = in.CatalogAllowHTTP != nil && *in.CatalogAllowHTTP
	if err := agentTemplateSyncFromInput(t, in); err != nil {
		return err
	}
	return agentTemplateLimitsFromInput(t, in)
}

// agentTemplateSyncFromInput validates the area sync settings of in and
// applies them (defaults included) to t: a known sync mode, an interval
// within bounds, a workspace owner that is a valid id, and a state directory
// that is empty or an absolute, clean container path.
func agentTemplateSyncFromInput(t *routing.AgentTemplate, in AgentTemplateInput) error {
	switch mode := strings.TrimSpace(in.SyncMode); mode {
	case "":
		t.SyncMode = routing.AgentSyncAuto
	case routing.AgentSyncAuto, routing.AgentSyncLive, routing.AgentSyncInterval, routing.AgentSyncStartEnd:
		t.SyncMode = mode
	default:
		return ErrAgentSyncInvalid
	}
	t.SyncIntervalSeconds = orDefault(in.SyncIntervalSeconds, routing.DefaultAgentSyncIntervalSeconds)
	if t.SyncIntervalSeconds < minAgentSyncIntervalSeconds || t.SyncIntervalSeconds > maxAgentSyncIntervalSeconds {
		return ErrAgentSyncInvalid
	}
	t.WorkspaceUID, t.WorkspaceGID = routing.DefaultAgentWorkspaceID, routing.DefaultAgentWorkspaceID
	if in.WorkspaceUID != nil {
		t.WorkspaceUID = *in.WorkspaceUID
	}
	if in.WorkspaceGID != nil {
		t.WorkspaceGID = *in.WorkspaceGID
	}
	if t.WorkspaceUID < 0 || t.WorkspaceUID > maxAgentWorkspaceID || t.WorkspaceGID < 0 || t.WorkspaceGID > maxAgentWorkspaceID {
		return ErrAgentSyncInvalid
	}
	t.StateDir = strings.TrimSpace(in.StateDir)
	if t.StateDir != "" && (!validAgentText(t.StateDir, maxAgentStateDirBytes, false) || !strings.HasPrefix(t.StateDir, "/") ||
		t.StateDir == "/" || path.Clean(t.StateDir) != t.StateDir || strings.Contains(t.StateDir, "\\") || reservedStateDir(t.StateDir)) {
		return ErrAgentSyncInvalid
	}
	return nil
}

// reservedStateDir: a state_dir the ServerAgent refuses to mount the state
// area at (server-agent wlrt.validStateDir): in /workspace, where the roots
// are mounted, or in the kernel's file systems.
func reservedStateDir(dir string) bool {
	for _, reserved := range []string{AgentWorkspaceDir, "/proc", "/sys", "/dev"} {
		if dir == reserved || strings.HasPrefix(dir, reserved+"/") {
			return true
		}
	}
	return false
}

// agentTemplateLimitsFromInput validates the numeric limits and the approval
// mode of in, zero numbers becoming their defaults.
func agentTemplateLimitsFromInput(t *routing.AgentTemplate, in AgentTemplateInput) error {
	t.MaxSessions = orDefault(in.MaxSessions, defaultAgentMaxSessions)
	if t.MaxSessions < 1 || t.MaxSessions > maxAgentMaxSessions {
		return ErrAgentMaxSessionsInvalid
	}
	t.IdleTimeoutSeconds = orDefault(in.IdleTimeoutSeconds, defaultAgentIdleSeconds)
	t.MaxSessionSeconds = orDefault(in.MaxSessionSeconds, defaultAgentMaxSessionSeconds)
	t.ApprovalWaitSeconds = orDefault(in.ApprovalWaitSeconds, defaultAgentApprovalWait)
	t.TaskPermissionWaitSeconds = orDefault(in.TaskPermissionWaitSeconds, defaultAgentTaskPermissionWait)
	if t.IdleTimeoutSeconds < 1 || t.IdleTimeoutSeconds > maxAgentIdleSeconds ||
		t.MaxSessionSeconds < minAgentMaxSessionSeconds || t.MaxSessionSeconds > maxAgentMaxSessionSeconds ||
		t.ApprovalWaitSeconds < minAgentApprovalWait || t.ApprovalWaitSeconds > maxAgentApprovalWait ||
		t.TaskPermissionWaitSeconds < 1 || t.TaskPermissionWaitSeconds > maxAgentTaskPermissionWait {
		return ErrAgentTimeoutInvalid
	}
	switch in.Approval {
	case "":
		t.Approval = routing.AgentApprovalAgent
	case routing.AgentApprovalAgent, routing.AgentApprovalAutoReject:
		t.Approval = in.Approval
	default:
		return ErrAgentApprovalInvalid
	}
	return nil
}

// orDefault is v, or def when v is zero (a negative v stays negative so the
// range check refuses it).
func orDefault(v, def int) int {
	if v == 0 {
		return def
	}
	return v
}

// reservedAgentEnv refuses env names of the gateway-owned OP_ namespace on an
// agent definition: the instance environment is injected by the gateway.
func reservedAgentEnv(env map[string]string) error {
	for name := range env {
		if reservedMcpEnvName(name) {
			return ErrContainerEnvInvalid
		}
	}
	return nil
}

// authorizeOwnAgentServer is the gate of a personal template on serverID: the
// own-agents right and the server's opt-in, both else ErrAgentOwnNotAllowed.
// The server must exist and carry the workload role (ErrServerNotFound).
func (s *Service) authorizeOwnAgentServer(ctx context.Context, principal auth.Token, serverID string) (routing.AIServer, error) {
	if principal.UserID == "" {
		return routing.AIServer{}, ErrAgentOwnNotAllowed
	}
	allowed, err := s.CanCreateOwnAgents(ctx, principal.UserID)
	if err != nil {
		return routing.AIServer{}, err
	}
	if !allowed {
		return routing.AIServer{}, ErrAgentOwnNotAllowed
	}
	server, err := s.routes.AIServerByID(ctx, serverID)
	if errors.Is(err, storeerr.ErrNotFound) {
		return routing.AIServer{}, ErrServerNotFound
	}
	if err != nil {
		return routing.AIServer{}, err
	}
	if !server.HasRole(routing.ServerRoleWorkload) {
		return routing.AIServer{}, ErrServerNotFound
	}
	if !server.UserAgentsAllowed {
		return routing.AIServer{}, ErrAgentOwnNotAllowed
	}
	return server, nil
}

// reservedAgentSlugs are path segments under /api/portal/agents that a
// template slug must not shadow (/agents/sessions/... is the session API).
var reservedAgentSlugs = map[string]bool{"sessions": true}

// authorizeAgentTemplate loads a template the caller manages and its
// container. An operator template is managed with the workload right on its
// server (system scope: every one); a personal template only by its creator.
// Anything else, and an unknown id, is ErrAgentNotFound.
func (s *Service) authorizeAgentTemplate(ctx context.Context, principal auth.Token, id string) (routing.AgentTemplate, routing.WorkloadContainer, error) {
	t, err := s.routes.AgentTemplateByID(ctx, id)
	if errors.Is(err, storeerr.ErrNotFound) {
		return routing.AgentTemplate{}, routing.WorkloadContainer{}, ErrAgentNotFound
	}
	if err != nil {
		return routing.AgentTemplate{}, routing.WorkloadContainer{}, err
	}
	c, err := s.routes.WorkloadContainer(ctx, t.ContainerID)
	if errors.Is(err, storeerr.ErrNotFound) {
		return routing.AgentTemplate{}, routing.WorkloadContainer{}, ErrAgentNotFound
	}
	if err != nil {
		return routing.AgentTemplate{}, routing.WorkloadContainer{}, err
	}
	if t.OwnerUserID != nil {
		if principal.UserID == "" || *t.OwnerUserID != principal.UserID {
			return routing.AgentTemplate{}, routing.WorkloadContainer{}, ErrAgentNotFound
		}
		return t, c, nil
	}
	if isSystem(principal) {
		return t, c, nil
	}
	if _, err := s.authorizeWorkloadServer(ctx, principal, c.ServerID); err != nil {
		if errors.Is(err, ErrServerNotFound) {
			return routing.AgentTemplate{}, routing.WorkloadContainer{}, ErrAgentNotFound
		}
		return routing.AgentTemplate{}, routing.WorkloadContainer{}, err
	}
	return t, c, nil
}

// agentTemplateState is the gateway-side effective state of a template: the
// state of its container definition, where an agent that does not declare
// workload_agent is agent_unsupported (Reason agents.agent_unsupported). A
// refusal earlier in the precedence (missing role, docker, offline) wins, like
// for a container. Past those the agent's report decides: an agent container is
// always instanced, so an idle one reads ready (instancedState), and running is
// the number of its active session instances, non-nil only while the state comes
// from the agent (0 without a report), like for a container. Without a report
// the state stays unknown.
func (s *Service) agentTemplateState(ctx context.Context, c routing.WorkloadContainer, values map[string]string, settingsOK bool) (state, reason string, running *int, err error) {
	server, err := s.routes.AIServerByID(ctx, c.ServerID)
	if err != nil {
		return "", "", nil, err
	}
	state, reason, err = s.workloadContainerGatewayState(ctx, server, routing.EffectiveWorkloadIsolation(c, server), values, settingsOK)
	if err != nil {
		return "", "", nil, err
	}
	if state == containerStateUnknown && !s.agentWorkloadSupported(server.ID) {
		state = containerStateAgentUnsupported
	}
	if state == containerStateAgentUnsupported {
		reason = agentTemplateUnsupportedReason
	}
	if state == containerStateUnknown {
		st := reportedContainerStatus(s.workloadCapsOf(server.ID), c.ID)
		n := WorkloadInstancesRunning(st)
		running = &n
		if st != nil {
			state, reason = instancedState(st)
		}
	}
	return state, reason, running, nil
}

// agentTemplateDetail is what the manager view of an agent template adds to
// the list view: the ids of the resource groups it is linked into and the
// image hints source of its container definition.
type agentTemplateDetail struct {
	groupIDs []string
	hints    *imageHintSource
}

// agentTemplateDTO renders t. With detail the container definition (with the
// image hints of detail.hints) and the resource groups (detail.groupIDs) are
// included; nil renders the list view.
func (s *Service) agentTemplateDTO(ctx context.Context, t routing.AgentTemplate, c routing.WorkloadContainer, detail *agentTemplateDetail, values map[string]string, settingsOK bool) (AgentTemplateDTO, error) {
	state, reason, running, err := s.agentTemplateState(ctx, c, values, settingsOK)
	if err != nil {
		return AgentTemplateDTO{}, err
	}
	dto := AgentTemplateDTO{
		ID: t.ID, Slug: t.Slug, Name: t.Name, Description: t.Description, ContainerID: t.ContainerID,
		OwnerUserID: t.OwnerUserID, Personal: t.OwnerUserID != nil, RepoURL: t.RepoURL, RepoRef: t.RepoRef,
		RepoUserEditable: t.RepoUserEditable, RepoHosts: append([]string{}, t.RepoHosts...), MaxSessions: t.MaxSessions,
		IdleTimeoutSeconds: t.IdleTimeoutSeconds, MaxSessionSeconds: t.MaxSessionSeconds, Approval: t.Approval,
		BindRunTokenAddress: t.BindRunTokenAddress, CatalogAllowHTTP: t.CatalogAllowHTTP, ApprovalWaitSeconds: t.ApprovalWaitSeconds,
		TaskPermissionWaitSeconds: t.TaskPermissionWaitSeconds, InitialMode: t.InitialMode, DefaultModel: t.DefaultModel,
		SyncMode: t.SyncMode, SyncIntervalSeconds: t.SyncIntervalSeconds, WorkspaceUID: t.WorkspaceUID, WorkspaceGID: t.WorkspaceGID, StateDir: t.StateDir,
		State: state, Reason: reason, ResourceGroupIDs: []string{}, CreatedAt: t.CreatedAt, UpdatedAt: t.UpdatedAt,
	}
	if detail == nil {
		return dto, nil
	}
	dto.InstancesRunning = running
	names, err := s.containerSecretNames(ctx, c.ID)
	if err != nil {
		return AgentTemplateDTO{}, err
	}
	server, err := s.routes.AIServerByID(ctx, c.ServerID)
	if err != nil {
		return AgentTemplateDTO{}, err
	}
	env := c.Env
	if env == nil {
		env = map[string]string{}
	}
	dto.Container = &AgentTemplateContainerDTO{
		ServerID: c.ServerID, ServerName: server.Name, Image: c.Image, Args: append([]string{}, c.Args...), Env: env,
		SecretNames: names, RegistryAuthSet: c.RegistryAuth != "", MemoryMB: c.MemoryMB, CPUMillis: c.CPUMillis,
		StartupTimeoutSeconds: c.StartupTimeoutSeconds, Isolation: routing.NormalizeWorkloadIsolation(c.Isolation),
		EffectiveIsolation: routing.EffectiveWorkloadIsolation(c, server), ImageAutoUpdate: c.ImageAutoUpdate,
	}
	if dto.Container.ImageUpdate, dto.Container.ImageMove, err = detail.hints.hints(ctx, c); err != nil {
		return AgentTemplateDTO{}, err
	}
	if dto.Container.LatestAppliedSwitch, err = detail.hints.latestApplied(ctx, c); err != nil {
		return AgentTemplateDTO{}, err
	}
	if detail.groupIDs != nil {
		dto.ResourceGroupIDs = detail.groupIDs
	}
	return dto, nil
}

// agentTemplateGroups maps template id to the ids of the resource groups it is
// linked into, one store read per group.
func (s *Service) agentTemplateGroups(ctx context.Context) (map[string][]string, error) {
	groups, err := s.routes.ResourceGroups(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string][]string{}
	for _, g := range groups {
		ids, err := s.routes.AgentTemplateIDsInResourceGroups(ctx, []string{g.ID})
		if err != nil {
			return nil, err
		}
		for _, id := range ids {
			out[id] = append(out[id], g.ID)
		}
	}
	return out, nil
}

// reloadAgentTemplateDTO is the manager view of template id.
func (s *Service) reloadAgentTemplateDTO(ctx context.Context, id string) (AgentTemplateDTO, error) {
	t, err := s.routes.AgentTemplateByID(ctx, id)
	if err != nil {
		return AgentTemplateDTO{}, err
	}
	c, err := s.routes.WorkloadContainer(ctx, t.ContainerID)
	if err != nil {
		return AgentTemplateDTO{}, err
	}
	groups, err := s.agentTemplateGroups(ctx)
	if err != nil {
		return AgentTemplateDTO{}, err
	}
	values, settingsOK := s.systemSettingsSnapshot(ctx)
	return s.agentTemplateDTO(ctx, t, c, &agentTemplateDetail{groupIDs: groups[t.ID], hints: s.newImageHintSource()}, values, settingsOK)
}

// agentContainerRequest is the container definition of a template: stdio (no
// port), on demand, with the template's idle timeout.
func agentContainerRequest(slug, name string, in AgentTemplateInput, idleSeconds int) WorkloadContainerRequest {
	return WorkloadContainerRequest{
		Slug: slug, Name: name, ServerID: in.ServerID, Image: in.Image, Args: in.Args, Env: in.Env,
		MemoryMB: in.MemoryMB, CPUMillis: in.CPUMillis, Mode: routing.WorkloadModeOnDemand,
		IdleTimeoutSeconds: idleSeconds, StartupTimeoutSeconds: in.StartupTimeoutSeconds, RegistryAuth: in.RegistryAuth,
		WorkloadType: routing.WorkloadTypeAgent, Isolation: in.Isolation,
	}
}

// CreateAgentTemplate creates the agent container definition and the template
// behind it. An operator template needs the workload right on the server; a
// personal one (in.Personal) the own-agents right and the server's opt-in
// (ErrAgentOwnNotAllowed). The container is removed again when the template
// cannot be stored, so a failed create leaves nothing behind.
func (s *Service) CreateAgentTemplate(ctx context.Context, principal auth.Token, in AgentTemplateInput) (AgentTemplateDTO, error) {
	if err := s.RequireAgentsModule(ctx); err != nil {
		return AgentTemplateDTO{}, err
	}
	server, err := s.authorizeAgentTemplateServer(ctx, principal, in.Personal, in.ServerID)
	if err != nil {
		return AgentTemplateDTO{}, err
	}
	in.Slug = strings.TrimSpace(in.Slug)
	if !agentSlugPattern.MatchString(in.Slug) || reservedAgentSlugs[in.Slug] {
		return AgentTemplateDTO{}, ErrAgentSlugInvalid
	}
	now := s.clock().UTC()
	t := routing.AgentTemplate{ID: "agt_" + compactRandomHex(16), Slug: in.Slug, CreatedAt: now, UpdatedAt: now}
	if in.Personal {
		owner := principal.UserID
		t.OwnerUserID = &owner
	}
	if err := agentTemplateFromInput(&t, in); err != nil {
		return AgentTemplateDTO{}, err
	}
	if err := s.requireAgentSlugFree(ctx, t.Slug); err != nil {
		return AgentTemplateDTO{}, err
	}
	if strings.TrimSpace(in.Image) == "" {
		// A new template defaults to the latest agent-codex of the catalog.
		ref, ok, err := s.latestAgentCodexReference(ctx)
		if err != nil {
			return AgentTemplateDTO{}, err
		}
		if ok {
			in.Image = ref
		}
	}
	// The container slug is derived from the template id: unique, and never
	// shown (an agent definition has no container URL).
	req := agentContainerRequest("agt-"+strings.TrimPrefix(t.ID, "agt_"), t.Name, in, t.IdleTimeoutSeconds)
	req.ServerID = server.ID
	if err := validateContainerRequest(&req, true); err != nil {
		return AgentTemplateDTO{}, err
	}
	if err := reservedAgentEnv(req.Env); err != nil {
		return AgentTemplateDTO{}, err
	}
	sealed, err := s.sealRegistryAuth("", req.RegistryAuth)
	if err != nil {
		return AgentTemplateDTO{}, err
	}
	c := routing.WorkloadContainer{
		ID: "ctr_" + compactRandomHex(16), Slug: req.Slug, Name: req.Name, ServerID: server.ID, Image: req.Image,
		Args: req.Args, Env: req.Env, MemoryMB: req.MemoryMB, CPUMillis: req.CPUMillis, Mode: req.Mode,
		IdleTimeoutSeconds: req.IdleTimeoutSeconds, StartupTimeoutSeconds: req.StartupTimeoutSeconds, RegistryAuth: sealed,
		WorkloadType: routing.WorkloadTypeAgent, Isolation: req.Isolation, CreatedBy: principal.UserID, CreatedAt: now, UpdatedAt: now,
		ImageAutoUpdate: defaultImageAutoUpdate(routing.WorkloadTypeAgent, req.Image),
	}
	if in.ImageAutoUpdate != nil {
		c.ImageAutoUpdate = *in.ImageAutoUpdate
	}
	if err := s.checkWorkloadDocumentBudget(ctx, server.ID, c, map[string]string{}); err != nil {
		return AgentTemplateDTO{}, err
	}
	if err := s.routes.CreateWorkloadContainer(ctx, c); err != nil {
		return AgentTemplateDTO{}, agentContainerCreateErr(err)
	}
	t.ContainerID = c.ID
	if _, err := s.routes.CreateAgentTemplate(ctx, t); err != nil {
		// Best effort: the definition has no template and no user, so removing
		// it is safe; the original error is what the caller needs.
		_ = s.routes.DeleteWorkloadContainer(ctx, c.ID)
		return AgentTemplateDTO{}, agentTemplateCreateErr(err)
	}
	s.workloadDocumentChanged(server.ID)
	s.queueEditorImageCopies(ctx, principal, s.finishEditorImage(ctx, principal, c, editorImageChange{}, true))
	return s.reloadAgentTemplateDTO(ctx, t.ID)
}

// authorizeAgentTemplateServer checks the right to put a template on the
// server: a personal template needs the own-agents right and the server's
// opt-in, an operator template the workload right.
func (s *Service) authorizeAgentTemplateServer(ctx context.Context, principal auth.Token, personal bool, serverID string) (routing.AIServer, error) {
	if personal {
		return s.authorizeOwnAgentServer(ctx, principal, serverID)
	}
	return s.authorizeWorkloadServer(ctx, principal, serverID)
}

// requireAgentSlugFree is ErrAgentSlugTaken when a template has the slug
// already, nil when none has.
func (s *Service) requireAgentSlugFree(ctx context.Context, slug string) error {
	_, err := s.routes.AgentTemplateBySlug(ctx, slug)
	if err == nil {
		return ErrAgentSlugTaken
	}
	if errors.Is(err, storeerr.ErrNotFound) {
		return nil
	}
	return err
}

// agentContainerCreateErr maps a failed insert of a template's container: a
// taken slug is ErrContainerSlugTaken, a vanished server ErrServerNotFound.
func agentContainerCreateErr(err error) error {
	switch {
	case errors.Is(err, storeerr.ErrConflict):
		return ErrContainerSlugTaken
	case errors.Is(err, storeerr.ErrNotFound):
		return ErrServerNotFound
	}
	return err
}

// agentTemplateCreateErr maps a failed template insert: a taken slug is
// ErrAgentSlugTaken, a vanished server ErrServerNotFound.
func agentTemplateCreateErr(err error) error {
	switch {
	case errors.Is(err, routing.ErrSlugTaken):
		return ErrAgentSlugTaken
	case errors.Is(err, storeerr.ErrNotFound):
		return ErrServerNotFound
	}
	return err
}

// GetAgentTemplate is the manager view of one template; a caller who can only
// use it gets the template without its container; anyone else
// ErrAgentNotFound.
func (s *Service) GetAgentTemplate(ctx context.Context, principal auth.Token, id string) (AgentTemplateDTO, error) {
	if err := s.RequireAgentsModule(ctx); err != nil {
		return AgentTemplateDTO{}, err
	}
	if _, _, err := s.authorizeAgentTemplate(ctx, principal, id); err == nil {
		return s.reloadAgentTemplateDTO(ctx, id)
	} else if !errors.Is(err, ErrAgentNotFound) {
		return AgentTemplateDTO{}, err
	}
	t, err := s.AgentTemplateUsable(ctx, principal, id)
	if err != nil {
		return AgentTemplateDTO{}, err
	}
	c, err := s.routes.WorkloadContainer(ctx, t.ContainerID)
	if err != nil {
		return AgentTemplateDTO{}, err
	}
	values, settingsOK := s.systemSettingsSnapshot(ctx)
	return s.agentTemplateDTO(ctx, t, c, nil, values, settingsOK)
}

// AgentTemplatesForManager lists what the caller manages: the operator
// templates on the workload servers it manages (system: all of them) and its
// own personal templates, ordered by slug.
func (s *Service) AgentTemplatesForManager(ctx context.Context, principal auth.Token) ([]AgentTemplateDTO, error) {
	if err := s.RequireAgentsModule(ctx); err != nil {
		return nil, err
	}
	templates, err := s.routes.AgentTemplates(ctx)
	if err != nil {
		return nil, err
	}
	managed, err := s.managedWorkloadServerSet(ctx, principal)
	if err != nil {
		return nil, err
	}
	groups, err := s.agentTemplateGroups(ctx)
	if err != nil {
		return nil, err
	}
	values, settingsOK := s.systemSettingsSnapshot(ctx)
	hints := s.newImageHintSource()
	out := []AgentTemplateDTO{}
	for _, t := range templates {
		c, err := s.routes.WorkloadContainer(ctx, t.ContainerID)
		if errors.Is(err, storeerr.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if !managerListsTemplate(principal, t, c, managed) {
			continue
		}
		dto, err := s.agentTemplateDTO(ctx, t, c, &agentTemplateDetail{groupIDs: groups[t.ID], hints: hints}, values, settingsOK)
		if err != nil {
			return nil, err
		}
		out = append(out, dto)
	}
	slices.SortFunc(out, func(a, b AgentTemplateDTO) int { return strings.Compare(a.Slug, b.Slug) })
	return out, nil
}

// managerListsTemplate reports whether the manager list shows t (container c)
// to principal: a personal template to its owner only, an operator template to
// a system principal or a manager of its workload server (managed, from
// managedWorkloadServerSet).
func managerListsTemplate(principal auth.Token, t routing.AgentTemplate, c routing.WorkloadContainer, managed map[string]bool) bool {
	if t.OwnerUserID != nil {
		return principal.UserID != "" && *t.OwnerUserID == principal.UserID
	}
	return isSystem(principal) || managed[c.ServerID]
}

// UpdateAgentTemplate replaces the editable fields of a template and of its
// container definition (see AgentTemplateInput for what a nil or empty field
// keeps). The slug, the owner and the container stay. Moving to another server
// needs the same right there that creating would. It runs under
// imageSwitchMu like UpdateWorkloadContainer.
func (s *Service) UpdateAgentTemplate(ctx context.Context, principal auth.Token, id string, in AgentTemplateInput) (AgentTemplateDTO, error) {
	if err := s.RequireAgentsModule(ctx); err != nil {
		return AgentTemplateDTO{}, err
	}
	var copies imageSwitchCopies
	s.imageSwitchMu.Lock()
	defer func() {
		s.imageSwitchMu.Unlock()
		s.queueEditorImageCopies(ctx, principal, copies)
	}()
	t, c, err := s.authorizeAgentTemplate(ctx, principal, id)
	if err != nil {
		return AgentTemplateDTO{}, err
	}
	serverID := in.ServerID
	if serverID == "" {
		serverID = c.ServerID
	}
	server, err := s.authorizeAgentTemplateServer(ctx, principal, t.OwnerUserID != nil, serverID)
	if err != nil {
		return AgentTemplateDTO{}, err
	}
	in.ServerID = server.ID
	keepAgentTemplateFields(&in, t, c)
	if err := agentTemplateFromInput(&t, in); err != nil {
		return AgentTemplateDTO{}, err
	}
	req := agentContainerRequest(c.Slug, t.Name, in, t.IdleTimeoutSeconds)
	if err := validateContainerRequest(&req, false); err != nil {
		return AgentTemplateDTO{}, err
	}
	if err := reservedAgentEnv(req.Env); err != nil {
		return AgentTemplateDTO{}, err
	}
	if err := s.checkEnvSecretClash(ctx, c.ID, req.Env); err != nil {
		return AgentTemplateDTO{}, err
	}
	registry, err := s.sealRegistryAuth(c.RegistryAuth, req.RegistryAuth)
	if err != nil {
		return AgentTemplateDTO{}, err
	}
	image, err := s.planEditorImage(ctx, server.ID, c.Image, req.Image, server.ID != c.ServerID)
	if err != nil {
		return AgentTemplateDTO{}, err
	}
	drop := s.agentDropCheckOf(ctx, c)
	previousServer := c.ServerID
	c.Name, c.ServerID, c.Image, c.Args, c.Env = t.Name, server.ID, image.written(), req.Args, req.Env
	c.MemoryMB, c.CPUMillis, c.IdleTimeoutSeconds = req.MemoryMB, req.CPUMillis, req.IdleTimeoutSeconds
	c.StartupTimeoutSeconds, c.RegistryAuth, c.UpdatedAt = req.StartupTimeoutSeconds, registry, s.clock().UTC()
	c.Isolation = req.Isolation
	if in.ImageAutoUpdate != nil {
		c.ImageAutoUpdate = *in.ImageAutoUpdate
	}
	if err := s.checkWorkloadDocumentBudget(ctx, server.ID, c, nil); err != nil {
		return AgentTemplateDTO{}, err
	}
	if err := s.routes.UpdateWorkloadContainer(ctx, c); err != nil {
		return AgentTemplateDTO{}, agentNotFoundErr(err)
	}
	t.UpdatedAt = c.UpdatedAt
	if _, err := s.routes.UpdateAgentTemplate(ctx, t); err != nil {
		return AgentTemplateDTO{}, agentNotFoundErr(err)
	}
	s.dropIfChanged(ctx, drop, c)
	s.workloadDocumentChanged(server.ID)
	if previousServer != server.ID {
		s.workloadDocumentChanged(previousServer)
	}
	copies = s.finishEditorImage(ctx, principal, c, image, previousServer != server.ID)
	return s.reloadAgentTemplateDTO(ctx, id)
}

// keepAgentTemplateFields fills the fields an update leaves empty (nil, zero
// or "", see AgentTemplateInput) from the stored container c and template t.
func keepAgentTemplateFields(in *AgentTemplateInput, t routing.AgentTemplate, c routing.WorkloadContainer) {
	if in.Image == "" {
		in.Image = c.Image
	}
	if in.MemoryMB == 0 {
		in.MemoryMB = c.MemoryMB
	}
	if in.CPUMillis == nil {
		in.CPUMillis = c.CPUMillis
	}
	if in.StartupTimeoutSeconds == 0 {
		in.StartupTimeoutSeconds = c.StartupTimeoutSeconds
	}
	if in.Args == nil {
		in.Args = c.Args
	}
	if in.Env == nil {
		in.Env = c.Env
	}
	if in.RepoHosts == nil {
		in.RepoHosts = t.RepoHosts
	}
	if in.Isolation == "" {
		in.Isolation = routing.NormalizeWorkloadIsolation(c.Isolation)
	}
}

// agentNotFoundErr maps a write that found no row (the template or its
// container vanished meanwhile) to ErrAgentNotFound.
func agentNotFoundErr(err error) error {
	if errors.Is(err, storeerr.ErrNotFound) {
		return ErrAgentNotFound
	}
	return err
}

// DeleteAgentTemplate removes the template together with its container
// definition (one delete: the template row cascades from the container).
// A personal template can always be deleted by its creator, whatever happened
// to the own-agents right since.
func (s *Service) DeleteAgentTemplate(ctx context.Context, principal auth.Token, id string) error {
	if err := s.RequireAgentsModule(ctx); err != nil {
		return err
	}
	_, c, err := s.authorizeAgentTemplate(ctx, principal, id)
	if err != nil {
		return err
	}
	if err := s.routes.DeleteWorkloadContainer(ctx, c.ID); err != nil {
		if errors.Is(err, storeerr.ErrNotFound) {
			return ErrAgentNotFound
		}
		return err
	}
	s.cancelOpenImageSwitches(ctx, c.ID)
	s.dropAgentInstances(c)
	s.workloadDocumentChanged(c.ServerID)
	return nil
}

// SetAgentTemplateResourceGroups replaces the set of resource groups an
// operator template is provisioned into. The template right is needed and, for
// every group added or removed, the manage right on that group (404 without a
// leak); every check runs before the write. A personal template is never
// provisioned (ErrAgentPersonalNotLinkable).
func (s *Service) SetAgentTemplateResourceGroups(ctx context.Context, principal auth.Token, id string, rgIDs []string) (AgentTemplateDTO, error) {
	if err := s.RequireAgentsModule(ctx); err != nil {
		return AgentTemplateDTO{}, err
	}
	t, _, err := s.authorizeAgentTemplate(ctx, principal, id)
	if err != nil {
		return AgentTemplateDTO{}, err
	}
	if t.OwnerUserID != nil {
		return AgentTemplateDTO{}, ErrAgentPersonalNotLinkable
	}
	groups, err := s.agentTemplateGroups(ctx)
	if err != nil {
		return AgentTemplateDTO{}, err
	}
	desired := trimmedUniqueIDs(rgIDs)
	add, remove := idSetDelta(groups[id], desired)
	for _, rgID := range slices.Concat(add, remove) {
		if _, err := s.authorizeResourceGroup(ctx, principal, rgID); err != nil {
			return AgentTemplateDTO{}, err
		}
	}
	if err := s.routes.SetAgentTemplateResourceGroups(ctx, id, desired); err != nil {
		if errors.Is(err, storeerr.ErrNotFound) {
			return AgentTemplateDTO{}, ErrResourceGroupNotFound
		}
		return AgentTemplateDTO{}, err
	}
	return s.reloadAgentTemplateDTO(ctx, id)
}
