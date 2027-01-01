// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/capture"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/storeerr"
	"regexp"
	"slices"
	"strings"
	"time"
)

const (
	minContainerMemoryMB          = 16
	defaultContainerIdleSeconds   = 600
	defaultContainerStartupSecond = 120
	maxContainerStartupSeconds    = 3600

	// Size caps keep every server's workload document well inside the 1 MiB
	// the agent reads of one WebSocket frame or HTTP response (gwapi
	// MaxWSFrameBytes / MaxResponseBytes). A value over its cap, and a write
	// after which the server's document would exceed
	// workloadDocumentBudgetBytes, is ErrContainerDocumentTooLarge.
	maxContainerSecretValueBytes  = 64 << 10
	maxContainerEnvValueBytes     = 32 << 10
	maxContainerArgsBytes         = 32 << 10 // all arguments together
	maxContainerRegistryAuthBytes = 16 << 10
	workloadDocumentBudgetBytes   = 768 << 10
)

var (
	containerSlugPattern    = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,62}$`)
	containerImagePattern   = regexp.MustCompile(`@sha256:[0-9a-f]{64}$`)
	containerEnvNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)
)

// Gateway-side effective states of a container definition. The agent's runtime
// states are layered on top by the document-sync work; here the portal knows
// only what the gateway itself can tell.
const (
	containerStateServerMissingRole = "server_missing_role"
	containerStateDockerNotEnabled  = "docker_not_enabled"
	containerStateAgentOffline      = "agent_offline"
	containerStateAgentUnsupported  = "agent_unsupported"
	containerStateDockerNotUsable   = "docker_not_usable"
	containerStateUnknown           = "unknown"
	// containerStateReady is an instanced definition (an agent, a per-user
	// MCP server) that runs no container of its own and is fine: the agent
	// reports it stopped and lists the instances beside it.
	containerStateReady = "ready"
	// The vm counterparts, for an effective isolation of vm: the vm/qemu kind
	// is not enabled, or it is but the agent reports it not allowed or not
	// available (the reason is the agent's). vm_required is a container
	// definition on an agent whose workload_require_vm refuses containers.
	containerStateVMNotEnabled = "vm_not_enabled"
	containerStateVMNotUsable  = "vm_not_usable"
	containerStateVMRequired   = "vm_required"
)

// WorkloadContainerRequest is the create/update body of a container
// definition. Slug is read on create only. RegistryAuth is nil to keep the
// stored credential, "" to clear it, else the new value.
type WorkloadContainerRequest struct {
	Slug                  string            `json:"slug"`
	Name                  string            `json:"name"`
	ServerID              string            `json:"server_id"`
	Image                 string            `json:"image"`
	Port                  *int              `json:"port"`
	HealthPath            string            `json:"health_path"`
	Args                  []string          `json:"args"`
	Env                   map[string]string `json:"env"`
	MemoryMB              int               `json:"memory_mb"`
	CPUMillis             *int              `json:"cpu_millis"`
	Mode                  string            `json:"mode"`
	IdleTimeoutSeconds    int               `json:"idle_timeout_seconds"`
	StartupTimeoutSeconds int               `json:"startup_timeout_seconds"`
	RegistryAuth          *string           `json:"registry_auth"`
	// WorkloadType is generic (the default) or mcp; empty keeps the stored one
	// on update.
	WorkloadType string `json:"workload_type"`
	// Volumes are the persistent volumes; nil (absent) keeps the stored ones
	// on update, [] removes them (their areas are kept).
	Volumes []WorkloadVolumeRequest `json:"volumes"`
	// Isolation is container or vm; empty keeps the stored one on update and
	// is container on create.
	Isolation string `json:"isolation"`
	// ImageAutoUpdate (nil) keeps the stored setting on update; on create it
	// defaults to on for an agent definition on a catalog image, else off.
	ImageAutoUpdate *bool `json:"image_auto_update"`
}

// WorkloadContainerDTO is one container definition. Secret values and the
// registry credential are write-only: the DTO shows names and a boolean.
type WorkloadContainerDTO struct {
	ID                    string            `json:"id"`
	Slug                  string            `json:"slug"`
	Name                  string            `json:"name"`
	ServerID              string            `json:"server_id"`
	ServerName            string            `json:"server_name"`
	Image                 string            `json:"image"`
	Port                  *int              `json:"port"`
	HealthPath            string            `json:"health_path"`
	Args                  []string          `json:"args"`
	Env                   map[string]string `json:"env"`
	SecretNames           []string          `json:"secret_names"`
	RegistryAuthSet       bool              `json:"registry_auth_set"`
	MemoryMB              int               `json:"memory_mb"`
	CPUMillis             *int              `json:"cpu_millis"`
	Mode                  string            `json:"mode"`
	AdminState            string            `json:"admin_state"`
	IdleTimeoutSeconds    int               `json:"idle_timeout_seconds"`
	StartupTimeoutSeconds int               `json:"startup_timeout_seconds"`
	WorkloadType          string            `json:"workload_type"`
	// Volumes are the persistent volumes (never null).
	Volumes []WorkloadVolumeDTO `json:"volumes"`
	// Isolation is the definition's own setting; EffectiveIsolation is what it
	// runs with (vm on a vm-only server, whatever its own setting). VCPUs is
	// the VM's vCPU count, set only for an effective vm.
	Isolation          string `json:"isolation"`
	EffectiveIsolation string `json:"effective_isolation"`
	VCPUs              int    `json:"vcpus,omitempty"`
	// URLPath is "/containers/<slug>/", empty for a container without a port.
	URLPath string `json:"url_path"`
	// ImageAutoUpdate moves the definition to a newer catalog version of its
	// image automatically. ImageUpdate is the "new version" hint of a
	// definition on an older catalogued version, ImageMove the "move to the
	// catalog image" offer of one the catalog does not know, and
	// LatestAppliedSwitch the latest applied image switch while in effect,
	// the one a rollback reverses; each is omitted when it does not apply.
	ImageAutoUpdate     bool                       `json:"image_auto_update"`
	ImageUpdate         *WorkloadImageHintDTO      `json:"image_update,omitempty"`
	ImageMove           *WorkloadImageMoveDTO      `json:"image_move,omitempty"`
	LatestAppliedSwitch *WorkloadImageSwitchRefDTO `json:"latest_applied_switch,omitempty"`
	// State is the gateway-side part of the effective state (ready for an
	// instanced definition the agent reports idle); Reason refines it.
	State  string `json:"state"`
	Reason string `json:"reason,omitempty"`
	// Sync is the agent's sync code for the container's own volumes
	// (sync.final_push_failed while a volume's final push is failing).
	Sync string `json:"sync,omitempty"`
	// LeaseHolderKind and LeaseHolderServerName say, with reason
	// volume_leased, who holds the volume's lease. Kind server: a server the
	// caller may see, named by LeaseHolderServerName (typically the old server
	// of a moved container, whose final push is pending). Kind restore: an
	// admin restore of the volume (no name). Kind other: a server the caller
	// may not see, a holder the gateway does not know, or a holder whose
	// lookup failed; the name is empty, except that a system admin sees the
	// raw id of an unknown holder.
	LeaseHolderKind       string `json:"lease_holder_kind,omitempty"`
	LeaseHolderServerName string `json:"lease_holder_server_name,omitempty"`
	// Since, Restarts, ExitCode and MemoryBytes are the agent's report; they
	// are set only while the state itself comes from the agent.
	// InstancesRunning is the number of active instances of an instanced
	// definition (agent, per-user MCP); absent for a single-instance
	// container, 0 when none run or the agent has not reported.
	Since            *time.Time `json:"since,omitempty"`
	Restarts         int        `json:"restarts"`
	ExitCode         *int       `json:"exit_code,omitempty"`
	MemoryBytes      uint64     `json:"memory_bytes"`
	InstancesRunning *int       `json:"instances_running,omitempty"`
	ResourceGroupIDs []string   `json:"resource_group_ids"`
	CreatedAt        time.Time  `json:"created_at"`
	UpdatedAt        time.Time  `json:"updated_at"`
}

// validRegistryAuth reports whether a registry credential is the pull
// credential the agent accepts: a JSON object with a non-empty username and
// password (serveraddress optional). The agent refuses every pull with
// anything else, so the portal refuses to store it.
func validRegistryAuth(raw string) bool {
	var a struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if json.Unmarshal([]byte(raw), &a) != nil {
		return false
	}
	return strings.TrimSpace(a.Username) != "" && a.Password != ""
}

// validateContainerRequest normalizes req in place and checks it. The slug is
// validated only when checkSlug is set (create). An empty name becomes the
// slug (the caller of an update passes the stored slug).
func validateContainerRequest(req *WorkloadContainerRequest, checkSlug bool) error {
	req.Slug = strings.TrimSpace(req.Slug)
	req.Name = strings.TrimSpace(req.Name)
	req.Image = strings.TrimSpace(req.Image)
	req.HealthPath = strings.TrimSpace(req.HealthPath)
	switch req.WorkloadType {
	case "":
		req.WorkloadType = routing.WorkloadTypeGeneric
	case routing.WorkloadTypeGeneric, routing.WorkloadTypeMcp, routing.WorkloadTypeAgent:
	default:
		return ErrContainerWorkloadTypeInvalid
	}
	switch {
	case req.Isolation == "":
		req.Isolation = routing.WorkloadIsolationContainer
	case !routing.ValidWorkloadIsolation(req.Isolation):
		return ErrContainerIsolationInvalid
	}
	if err := validateContainerRun(req, checkSlug); err != nil {
		return err
	}
	if err := validateContainerLimits(req); err != nil {
		return err
	}
	if req.IdleTimeoutSeconds == 0 {
		req.IdleTimeoutSeconds = defaultContainerIdleSeconds
	}
	if req.StartupTimeoutSeconds == 0 {
		req.StartupTimeoutSeconds = defaultContainerStartupSecond
	}
	if err := validateContainerEnvArgs(req); err != nil {
		return err
	}
	if req.Name == "" {
		req.Name = req.Slug
	}
	return nil
}

// validateContainerRun checks what the container runs and how it is reached:
// the slug (when checkSlug is set), the pinned image, the mode and the port.
func validateContainerRun(req *WorkloadContainerRequest, checkSlug bool) error {
	if checkSlug && !containerSlugPattern.MatchString(req.Slug) {
		return ErrContainerSlugInvalid
	}
	if req.WorkloadType == routing.WorkloadTypeAgent {
		// An agent runs on demand, one instance per session, and publishes no
		// port; an unset mode is on_demand, any other is refused.
		if req.Mode == "" {
			req.Mode = routing.WorkloadModeOnDemand
		}
		if req.Mode != routing.WorkloadModeOnDemand || req.Port != nil {
			return ErrContainerAgentModeInvalid
		}
	}
	if !containerImagePattern.MatchString(req.Image) || strings.ContainsAny(req.Image, " \t\r\n") {
		return ErrContainerImageDigestRequired
	}
	if strings.HasPrefix(req.Image, routing.ImageRegistryHost+"/") {
		// A catalog image is written in its one canonical form, which the
		// catalog and the image retention read.
		if _, _, ok := routing.ParseImageReference(req.Image); !ok {
			return ErrContainerImageReferenceInvalid
		}
	}
	switch req.Mode {
	case routing.WorkloadModeOnDemand, routing.WorkloadModePinned, routing.WorkloadModeManual:
	default:
		return ErrContainerModeInvalid
	}
	if req.Port != nil && (*req.Port < 1 || *req.Port > 65535) {
		return ErrContainerPortInvalid
	}
	// An MCP container over stdio has no port, so on_demand needs none for it.
	if req.Mode == routing.WorkloadModeOnDemand && req.Port == nil && req.WorkloadType != routing.WorkloadTypeMcp && req.WorkloadType != routing.WorkloadTypeAgent {
		return ErrContainerPortRequiredForOnDemand
	}
	return nil
}

// validateContainerLimits checks the resource limits, the health path, the
// registry credential and the timeouts.
func validateContainerLimits(req *WorkloadContainerRequest) error {
	if req.MemoryMB < minContainerMemoryMB {
		return ErrContainerMemoryRequired
	}
	if req.CPUMillis != nil && *req.CPUMillis < 1 {
		return ErrContainerCPUInvalid
	}
	if req.HealthPath != "" && !strings.HasPrefix(req.HealthPath, "/") {
		return ErrContainerHealthPathInvalid
	}
	if req.RegistryAuth != nil && len(*req.RegistryAuth) > maxContainerRegistryAuthBytes {
		return ErrContainerDocumentTooLarge
	}
	if req.RegistryAuth != nil && *req.RegistryAuth != "" && !validRegistryAuth(*req.RegistryAuth) {
		return ErrContainerRegistryAuthInvalid
	}
	if req.IdleTimeoutSeconds < 0 || req.StartupTimeoutSeconds < 0 || req.StartupTimeoutSeconds > maxContainerStartupSeconds {
		return ErrContainerTimeoutInvalid
	}
	return nil
}

// validateContainerEnvArgs checks the plain env names and value sizes and the
// total size of the arguments.
func validateContainerEnvArgs(req *WorkloadContainerRequest) error {
	for name, value := range req.Env {
		if !containerEnvNamePattern.MatchString(name) {
			return ErrContainerEnvInvalid
		}
		if len(value) > maxContainerEnvValueBytes {
			return ErrContainerDocumentTooLarge
		}
	}
	argBytes := 0
	for _, a := range req.Args {
		argBytes += len(a)
	}
	if argBytes > maxContainerArgsBytes {
		return ErrContainerDocumentTooLarge
	}
	return nil
}

// authorizeContainer loads a definition the caller may manage. An unknown id,
// and a definition on a server the caller does not manage on the workload
// side, are both ErrContainerNotFound. System scope manages every definition,
// including one whose server lost the workload role.
func (s *Service) authorizeContainer(ctx context.Context, principal auth.Token, id string) (routing.WorkloadContainer, error) {
	c, err := s.routes.WorkloadContainer(ctx, id)
	if errors.Is(err, storeerr.ErrNotFound) {
		return routing.WorkloadContainer{}, ErrContainerNotFound
	}
	if err != nil {
		return routing.WorkloadContainer{}, err
	}
	if isSystem(principal) {
		return c, nil
	}
	if _, err := s.authorizeWorkloadServer(ctx, principal, c.ServerID); err != nil {
		if errors.Is(err, ErrServerNotFound) {
			return routing.WorkloadContainer{}, ErrContainerNotFound
		}
		return routing.WorkloadContainer{}, err
	}
	return c, nil
}

// AuthorizeWorkloadContainer reports the container the caller may manage (the
// right the log stream is gated by); every refusal is ErrContainerNotFound.
func (s *Service) AuthorizeWorkloadContainer(ctx context.Context, principal auth.Token, id string) (routing.WorkloadContainer, error) {
	if err := s.RequireWorkloadModule(ctx); err != nil {
		return routing.WorkloadContainer{}, err
	}
	return s.authorizeContainer(ctx, principal, id)
}

// containerSecretNames lists the names of the stored secrets, sorted.
func (s *Service) containerSecretNames(ctx context.Context, id string) ([]string, error) {
	secrets, err := s.routes.WorkloadContainerSecrets(ctx, id)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(secrets))
	for _, sec := range secrets {
		names = append(names, sec.Name)
	}
	return names, nil
}

// workloadContainerGatewayState is the gateway-side part of the effective
// state precedence (spec 9) of a definition whose effective isolation is
// isolation. For container: server_missing_role / docker_not_enabled,
// agent_offline, agent_unsupported (no workload_docker), vm_required (the
// agent's workload_require_vm), docker_not_usable. For vm: server_missing_role
// / vm_not_enabled, agent_offline, agent_unsupported (no workload_vm),
// vm_not_usable; the docker kind plays no part. Else unknown (the agent's own
// report refines it later). The reason is set for docker_not_usable and
// vm_not_usable.
func (s *Service) workloadContainerGatewayState(ctx context.Context, server routing.AIServer, isolation string, values map[string]string, settingsOK bool) (state, reason string, err error) {
	if !server.HasRole(routing.ServerRoleWorkload) {
		return containerStateServerMissingRole, "", nil
	}
	kinds, err := s.routes.WorkloadKinds(ctx, server.ID)
	if err != nil {
		return "", "", err
	}
	kind := routing.WorkloadKind{Kind: routing.WorkloadKindDocker}
	notEnabled, notUsable, feature := containerStateDockerNotEnabled, containerStateDockerNotUsable, AgentFeatureWorkloadDocker
	if isolation == routing.WorkloadIsolationVM {
		kind = routing.WorkloadKind{Kind: routing.WorkloadKindVM, Hypervisor: routing.HypervisorQEMU}
		notEnabled, notUsable, feature = containerStateVMNotEnabled, containerStateVMNotUsable, AgentFeatureWorkloadVM
	}
	if !slices.Contains(kinds, kind) {
		return notEnabled, "", nil
	}
	online := s.agentStatus(ctx, server, values, settingsOK) == "active"
	known, has := true, false
	if s.agentFeatures != nil {
		known, has = s.agentFeatures.Known(server.ID), s.agentFeatures.Has(server.ID, feature)
	}
	switch {
	case !online || !known:
		return containerStateAgentOffline, "", nil
	case !has:
		return containerStateAgentUnsupported, "", nil
	}
	all := s.workloadCapsOf(server.ID)
	// An agent that refuses containers outright refuses this one whatever its
	// Docker reports, so vm_required comes before docker_not_usable.
	if isolation != routing.WorkloadIsolationVM && all != nil && all.RequireVM {
		return containerStateVMRequired, "", nil
	}
	caps := workloadKindCapsFor(all, kind)
	switch {
	case caps == nil || !caps.Allowed:
		return notUsable, "not_allowed", nil
	case !caps.Available:
		reason = caps.Reason
		if reason == "" {
			reason = "unavailable"
		}
		return notUsable, reason, nil
	}
	return containerStateUnknown, "", nil
}

// vmVCPUs is the vCPU count of a VM instance: cpu_millis rounded up to whole
// CPUs, at least 1 (1 when unset). Fractional limits are not enforced.
func vmVCPUs(cpuMillis *int) int {
	if cpuMillis == nil || *cpuMillis <= 1000 {
		return 1
	}
	n := *cpuMillis / 1000
	if *cpuMillis%1000 != 0 {
		n++
	}
	return n
}

// instancedState is the state of an instanced definition (st is non-nil): it
// runs no container of its own, so the agent's stopped with no reason or idle
// means ready (its instances are listed beside it), unless an instance is
// failing: the agent keeps a start_failed, crashed or backoff instance listed
// until it is removed, and then the definition takes that instance's state,
// the most severe first, with no reason. Any other reported state or reason
// is kept as reported and wins over a failing instance (a deliberate stop
// stays stopped).
func instancedState(st *WorkloadContainerStatus) (state, reason string) {
	if st.State != "stopped" || (st.Reason != "" && st.Reason != "idle") {
		return st.State, st.Reason
	}
	for _, failing := range []string{"start_failed", "crashed", "backoff"} {
		for _, in := range st.Instances {
			if in.State == failing {
				return failing, ""
			}
		}
	}
	return containerStateReady, ""
}

// workloadInstanced reports whether c is an instanced definition: an agent
// definition, or an MCP definition whose server has the per_user identity.
func (s *Service) workloadInstanced(ctx context.Context, c routing.WorkloadContainer) (bool, error) {
	if c.WorkloadType == routing.WorkloadTypeAgent {
		return true, nil
	}
	return s.workloadPerUser(ctx, c)
}

// applyContainerStatus completes the last step of the effective-state
// precedence: with every gateway-side condition clear, the agent's own state
// (not_permitted included) is the state, and a container the agent has not
// reported stays unknown. For an instanced definition the DTO also carries the
// number of active instances, and a stopped definition without a reason
// reads ready unless an instance is failing (instancedState).
func applyContainerStatus(dto *WorkloadContainerDTO, st *WorkloadContainerStatus, instanced bool) {
	if instanced {
		n := WorkloadInstancesRunning(st)
		dto.InstancesRunning = &n
	}
	if st == nil {
		dto.State, dto.Reason = containerStateUnknown, ""
		return
	}
	dto.State, dto.Reason, dto.Sync = st.State, st.Reason, st.Sync
	if instanced {
		dto.State, dto.Reason = instancedState(st)
	}
	if !st.Since.IsZero() {
		since := st.Since
		dto.Since = &since
	}
	dto.Restarts, dto.MemoryBytes = st.Restarts, st.MemoryBytes
	if st.ExitCode != nil {
		code := *st.ExitCode
		dto.ExitCode = &code
	}
}

// workloadContainerDTO builds the DTO of c for principal; the principal only
// decides how much of a lease holder the DTO names (leaseHolder). hints gives
// the image hints and the latest applied switch.
func (s *Service) workloadContainerDTO(ctx context.Context, principal auth.Token, c routing.WorkloadContainer, values map[string]string, settingsOK bool, hints *imageHintSource) (WorkloadContainerDTO, error) {
	names, err := s.containerSecretNames(ctx, c.ID)
	if err != nil {
		return WorkloadContainerDTO{}, err
	}
	groupIDs, err := s.containerResourceGroupIDs(ctx, c.ID)
	if err != nil {
		return WorkloadContainerDTO{}, err
	}
	dto := WorkloadContainerDTO{
		ID: c.ID, Slug: c.Slug, Name: c.Name, ServerID: c.ServerID, Image: c.Image,
		Port: c.Port, HealthPath: c.HealthPath, Args: append([]string{}, c.Args...), Env: c.Env,
		SecretNames: names, RegistryAuthSet: c.RegistryAuth != "", MemoryMB: c.MemoryMB, CPUMillis: c.CPUMillis,
		Mode: c.Mode, AdminState: c.AdminState, IdleTimeoutSeconds: c.IdleTimeoutSeconds,
		StartupTimeoutSeconds: c.StartupTimeoutSeconds, ResourceGroupIDs: groupIDs,
		WorkloadType: routing.NormalizeWorkloadType(c.WorkloadType), CreatedAt: c.CreatedAt, UpdatedAt: c.UpdatedAt,
		Volumes: workloadVolumeDTOs(c.Volumes), Isolation: routing.NormalizeWorkloadIsolation(c.Isolation),
		ImageAutoUpdate: c.ImageAutoUpdate,
	}
	if dto.ImageUpdate, dto.ImageMove, err = hints.hints(ctx, c); err != nil {
		return WorkloadContainerDTO{}, err
	}
	if dto.LatestAppliedSwitch, err = hints.latestApplied(ctx, c); err != nil {
		return WorkloadContainerDTO{}, err
	}
	if dto.Env == nil {
		dto.Env = map[string]string{}
	}
	if c.Port != nil {
		dto.URLPath = "/containers/" + c.Slug + "/"
	}
	server, err := s.routes.AIServerByID(ctx, c.ServerID)
	if err != nil {
		return WorkloadContainerDTO{}, err
	}
	dto.ServerName = server.Name
	dto.EffectiveIsolation = routing.EffectiveWorkloadIsolation(c, server)
	if dto.EffectiveIsolation == routing.WorkloadIsolationVM {
		dto.VCPUs = vmVCPUs(c.CPUMillis)
	}
	dto.State, dto.Reason, err = s.workloadContainerGatewayState(ctx, server, dto.EffectiveIsolation, values, settingsOK)
	if err != nil {
		return WorkloadContainerDTO{}, err
	}
	if dto.State == containerStateUnknown {
		instanced, err := s.workloadInstanced(ctx, c)
		if err != nil {
			return WorkloadContainerDTO{}, err
		}
		st := reportedContainerStatus(s.workloadCapsOf(server.ID), c.ID)
		applyContainerStatus(&dto, st, instanced)
		if st != nil && st.LeaseHolderServer != "" {
			dto.LeaseHolderKind, dto.LeaseHolderServerName = s.leaseHolder(ctx, principal, st.LeaseHolderServer)
		}
	}
	return dto, nil
}

// The kinds of a volume lease's holder in WorkloadContainerDTO.
const (
	leaseHolderKindServer  = "server"
	leaseHolderKindRestore = "restore"
	leaseHolderKindOther   = "other"
)

// RestoreLeaseHolderServer is the holder's server part of a gateway restore's
// volume lease: the gateway holds it as "gateway-restore/<job>", and the
// agent reports only the part before the slash. Server ids are
// "srv_<hex>", so no server has this id.
const RestoreLeaseHolderServer = "gateway-restore"

// leaseHolder is the kind and the shown name of the holder id of a volume's
// lease (WorkloadContainerDTO.LeaseHolderKind). A server is named only when
// principal may see it (system, or authorizeServerView); an unknown id is
// shown as itself to system admins only. The lookup is best effort: a store
// error is logged and gives the neutral kind, so one bad lookup never fails a
// container list.
func (s *Service) leaseHolder(ctx context.Context, principal auth.Token, id string) (kind, name string) {
	if id == RestoreLeaseHolderServer {
		return leaseHolderKindRestore, ""
	}
	server, err := s.routes.AIServerByID(ctx, id)
	switch {
	case errors.Is(err, storeerr.ErrNotFound):
		if isSystem(principal) {
			return leaseHolderKindOther, id
		}
		return leaseHolderKindOther, ""
	case err != nil:
		slog.Warn("portal: lease holder lookup failed; the container shows a neutral holder", "server_id", id, "error", err)
		return leaseHolderKindOther, ""
	case isSystem(principal):
		return leaseHolderKindServer, server.Name
	}
	if _, err := s.authorizeServerView(ctx, principal, id); err != nil {
		if !errors.Is(err, ErrServerNotFound) {
			slog.Warn("portal: lease holder access check failed; the container shows a neutral holder", "server_id", id, "error", err)
		}
		return leaseHolderKindOther, ""
	}
	return leaseHolderKindServer, server.Name
}

// containerResourceGroupIDs lists the ids of the resource groups linked to a
// container.
func (s *Service) containerResourceGroupIDs(ctx context.Context, id string) ([]string, error) {
	groups, err := s.routes.ResourceGroupsByContainer(ctx, id)
	if err != nil {
		return nil, err
	}
	groupIDs := make([]string, 0, len(groups))
	for _, g := range groups {
		groupIDs = append(groupIDs, g.ID)
	}
	return groupIDs, nil
}

// reportedContainerStatus is the agent's last report on a container, nil
// when the agent has not reported it (or no sample is known).
func reportedContainerStatus(caps *WorkloadCaps, id string) *WorkloadContainerStatus {
	if caps == nil {
		return nil
	}
	for i := range caps.Containers {
		if caps.Containers[i].ID == id {
			return &caps.Containers[i]
		}
	}
	return nil
}

// ListWorkloadContainers returns the definitions on servers the caller manages
// on the workload side (system: every definition).
func (s *Service) ListWorkloadContainers(ctx context.Context, principal auth.Token) ([]WorkloadContainerDTO, error) {
	if err := s.RequireWorkloadModule(ctx); err != nil {
		return nil, err
	}
	containers, err := s.managedWorkloadContainers(ctx, principal)
	if err != nil {
		return nil, err
	}
	values, settingsOK := s.systemSettingsSnapshot(ctx)
	hints := s.newImageHintSource()
	out := make([]WorkloadContainerDTO, 0, len(containers))
	for _, c := range containers {
		dto, err := s.workloadContainerDTO(ctx, principal, c, values, settingsOK, hints)
		if err != nil {
			return nil, err
		}
		out = append(out, dto)
	}
	return out, nil
}

// managedWorkloadContainers is every definition for system scope, else the
// definitions on the workload servers the caller manages.
func (s *Service) managedWorkloadContainers(ctx context.Context, principal auth.Token) ([]routing.WorkloadContainer, error) {
	if isSystem(principal) {
		return s.routes.WorkloadContainers(ctx)
	}
	servers, err := s.workloadManagedServers(ctx, principal)
	if err != nil {
		return nil, err
	}
	var containers []routing.WorkloadContainer
	for _, srv := range servers {
		if !srv.HasRole(routing.ServerRoleWorkload) {
			continue
		}
		list, err := s.routes.WorkloadContainersByServer(ctx, srv.ID)
		if err != nil {
			return nil, err
		}
		containers = append(containers, list...)
	}
	return containers, nil
}

// CreateWorkloadContainer stores a new definition on a server the caller
// manages on the workload side.
func (s *Service) CreateWorkloadContainer(ctx context.Context, principal auth.Token, req WorkloadContainerRequest) (WorkloadContainerDTO, error) {
	if err := s.RequireWorkloadModule(ctx); err != nil {
		return WorkloadContainerDTO{}, err
	}
	server, err := s.authorizeWorkloadServer(ctx, principal, req.ServerID)
	if err != nil {
		return WorkloadContainerDTO{}, err
	}
	if err := validateContainerRequest(&req, true); err != nil {
		return WorkloadContainerDTO{}, err
	}
	if err := checkMcpReservedEnv(req.WorkloadType, req.Env); err != nil {
		return WorkloadContainerDTO{}, err
	}
	volumes, err := normalizeWorkloadVolumes(req.Volumes, req.WorkloadType)
	if err != nil {
		return WorkloadContainerDTO{}, err
	}
	if err := s.checkWorkloadVolumesAvailable(ctx, server.ID, volumes); err != nil {
		return WorkloadContainerDTO{}, err
	}
	sealed, err := s.sealRegistryAuth("", req.RegistryAuth)
	if err != nil {
		return WorkloadContainerDTO{}, err
	}
	now := s.clock().UTC()
	c := routing.WorkloadContainer{
		ID: "ctr_" + compactRandomHex(16), Slug: req.Slug, Name: req.Name, ServerID: server.ID, Image: req.Image,
		Port: req.Port, HealthPath: req.HealthPath, Args: req.Args, Env: req.Env, MemoryMB: req.MemoryMB,
		CPUMillis: req.CPUMillis, Mode: req.Mode, IdleTimeoutSeconds: req.IdleTimeoutSeconds,
		StartupTimeoutSeconds: req.StartupTimeoutSeconds, RegistryAuth: sealed, WorkloadType: req.WorkloadType,
		Volumes: volumes, Isolation: req.Isolation, CreatedBy: principal.UserID, CreatedAt: now, UpdatedAt: now,
		ImageAutoUpdate: defaultImageAutoUpdate(req.WorkloadType, req.Image),
	}
	if req.ImageAutoUpdate != nil {
		c.ImageAutoUpdate = *req.ImageAutoUpdate
	}
	if c.WorkloadType == routing.WorkloadTypeMcp && !s.mcpAgentSupported(server.ID) {
		return WorkloadContainerDTO{}, ErrMcpAgentUnsupported
	}
	if err := s.checkWorkloadDocumentBudget(ctx, server.ID, c, map[string]string{}); err != nil {
		return WorkloadContainerDTO{}, err
	}
	if err := s.routes.CreateWorkloadContainer(ctx, c); err != nil {
		if errors.Is(err, storeerr.ErrConflict) {
			return WorkloadContainerDTO{}, ErrContainerSlugTaken
		}
		if errors.Is(err, storeerr.ErrNotFound) {
			return WorkloadContainerDTO{}, ErrServerNotFound
		}
		return WorkloadContainerDTO{}, err
	}
	s.workloadDocumentChanged(server.ID)
	s.queueEditorImageCopies(ctx, principal, s.finishEditorImage(ctx, principal, c, editorImageChange{}, true))
	return s.reloadContainerDTO(ctx, principal, c.ID)
}

func (s *Service) reloadContainerDTO(ctx context.Context, principal auth.Token, id string) (WorkloadContainerDTO, error) {
	c, err := s.routes.WorkloadContainer(ctx, id)
	if err != nil {
		return WorkloadContainerDTO{}, err
	}
	values, settingsOK := s.systemSettingsSnapshot(ctx)
	return s.workloadContainerDTO(ctx, principal, c, values, settingsOK, s.newImageHintSource())
}

// UpdateWorkloadContainer replaces a definition's editable fields. The slug,
// the admin state, the secrets and (when RegistryAuth is nil) the registry
// credential are kept, and so is the isolation when Isolation is empty.
// Moving to another server needs the right on both. The read, the write and
// the image switch it records run under imageSwitchMu, so a switch applied
// at the same time neither reverts this save nor is reverted by it; the
// image copies it needs are queued once the lock is released.
func (s *Service) UpdateWorkloadContainer(ctx context.Context, principal auth.Token, id string, req WorkloadContainerRequest) (WorkloadContainerDTO, error) {
	if err := s.RequireWorkloadModule(ctx); err != nil {
		return WorkloadContainerDTO{}, err
	}
	var copies imageSwitchCopies
	s.imageSwitchMu.Lock()
	defer func() {
		s.imageSwitchMu.Unlock()
		s.queueEditorImageCopies(ctx, principal, copies)
	}()
	cur, err := s.authorizeContainer(ctx, principal, id)
	if err != nil {
		return WorkloadContainerDTO{}, err
	}
	server, err := s.authorizeWorkloadServer(ctx, principal, req.ServerID)
	if err != nil {
		return WorkloadContainerDTO{}, err
	}
	req.Slug = cur.Slug // the slug is kept; an empty name falls back to it as on create
	if req.WorkloadType == "" {
		req.WorkloadType = cur.WorkloadType
	}
	if req.Isolation == "" {
		req.Isolation = routing.NormalizeWorkloadIsolation(cur.Isolation)
	}
	if err := validateContainerRequest(&req, false); err != nil {
		return WorkloadContainerDTO{}, err
	}
	if err := s.checkEnvSecretClash(ctx, id, req.Env); err != nil {
		return WorkloadContainerDTO{}, err
	}
	if err := checkMcpReservedEnv(req.WorkloadType, req.Env); err != nil {
		return WorkloadContainerDTO{}, err
	}
	if req.WorkloadType == routing.WorkloadTypeMcp || req.WorkloadType == routing.WorkloadTypeAgent {
		names, err := s.containerSecretNames(ctx, id)
		if err != nil {
			return WorkloadContainerDTO{}, err
		}
		if slices.ContainsFunc(names, reservedMcpEnvName) {
			return WorkloadContainerDTO{}, ErrContainerEnvInvalid
		}
	}
	volumes := cur.Volumes
	if req.Volumes != nil {
		if volumes, err = normalizeWorkloadVolumes(req.Volumes, req.WorkloadType); err != nil {
			return WorkloadContainerDTO{}, err
		}
	} else if len(volumes) > 0 && req.WorkloadType == routing.WorkloadTypeAgent {
		return WorkloadContainerDTO{}, ErrWorkloadVolumeInvalid
	}
	// Only a change that needs volumes to run now is refused when they cannot:
	// an edit of something else keeps working while an agent is away.
	if !sameWorkloadVolumes(volumes, cur.Volumes) || server.ID != cur.ServerID {
		if err := s.checkWorkloadVolumesAvailable(ctx, server.ID, volumes); err != nil {
			return WorkloadContainerDTO{}, err
		}
	}
	registry, err := s.sealRegistryAuth(cur.RegistryAuth, req.RegistryAuth)
	if err != nil {
		return WorkloadContainerDTO{}, err
	}
	image, err := s.planEditorImage(ctx, server.ID, cur.Image, req.Image, server.ID != cur.ServerID)
	if err != nil {
		return WorkloadContainerDTO{}, err
	}
	drop := s.agentDropCheckOf(ctx, cur)
	previousServer := cur.ServerID
	cur.Name, cur.ServerID, cur.Image, cur.Port, cur.HealthPath = req.Name, server.ID, image.written(), req.Port, req.HealthPath
	cur.Args, cur.Env, cur.MemoryMB, cur.CPUMillis, cur.Mode = req.Args, req.Env, req.MemoryMB, req.CPUMillis, req.Mode
	cur.IdleTimeoutSeconds, cur.StartupTimeoutSeconds, cur.RegistryAuth = req.IdleTimeoutSeconds, req.StartupTimeoutSeconds, registry
	previousType := cur.WorkloadType
	cur.WorkloadType, cur.Volumes, cur.Isolation = req.WorkloadType, volumes, req.Isolation
	if req.ImageAutoUpdate != nil {
		cur.ImageAutoUpdate = *req.ImageAutoUpdate
	}
	cur.UpdatedAt = s.clock().UTC()
	if err := s.checkMcpContainerUpdate(ctx, previousType, previousServer, cur); err != nil {
		return WorkloadContainerDTO{}, err
	}
	if err := s.checkWorkloadDocumentBudget(ctx, server.ID, cur, nil); err != nil {
		return WorkloadContainerDTO{}, err
	}
	if err := s.routes.UpdateWorkloadContainer(ctx, cur); err != nil {
		if errors.Is(err, storeerr.ErrNotFound) {
			return WorkloadContainerDTO{}, ErrContainerNotFound
		}
		return WorkloadContainerDTO{}, err
	}
	s.dropIfChanged(ctx, drop, cur)
	s.workloadDocumentChanged(server.ID)
	if previousServer != server.ID {
		s.workloadDocumentChanged(previousServer)
	}
	copies = s.finishEditorImage(ctx, principal, cur, image, previousServer != server.ID)
	return s.reloadContainerDTO(ctx, principal, id)
}

// sealRegistryAuth is the stored registry credential after a request: cur
// when the request leaves it (nil), else the request's value sealed.
func (s *Service) sealRegistryAuth(cur string, req *string) (string, error) {
	if req == nil {
		return cur, nil
	}
	return capture.SealSecret(s.cipher, s.settingsVolatile, *req)
}

// mcpReservedEnvPrefix is the env namespace of an mcp or agent container that the gateway
// owns: OP_GATEWAY_* for a jwt server and OP_USER_* for a per_user one are
// injected, and the agent lets a secret win over env, so a definition may not
// declare any OP_ name (ErrContainerEnvInvalid) in either place.
const mcpReservedEnvPrefix = "OP_"

// reservedMcpEnvName reports a name of the gateway's injected namespace.
func reservedMcpEnvName(name string) bool { return strings.HasPrefix(name, mcpReservedEnvPrefix) }

// checkMcpReservedEnv refuses OP_ env names on an mcp or agent definition (the
// gateway injects the OP_ namespace into both).
func checkMcpReservedEnv(workloadType string, env map[string]string) error {
	if workloadType != routing.WorkloadTypeMcp && workloadType != routing.WorkloadTypeAgent {
		return nil
	}
	for name := range env {
		if reservedMcpEnvName(name) {
			return ErrContainerEnvInvalid
		}
	}
	return nil
}

// checkEnvSecretClash refuses plain env keys that are also a stored secret
// name of the container (ErrContainerEnvInvalid).
func (s *Service) checkEnvSecretClash(ctx context.Context, id string, env map[string]string) error {
	secretNames, err := s.containerSecretNames(ctx, id)
	if err != nil {
		return err
	}
	for _, name := range secretNames {
		if _, clash := env[name]; clash {
			return ErrContainerEnvInvalid
		}
	}
	return nil
}

// DeleteWorkloadContainer removes a definition with its secrets and links.
func (s *Service) DeleteWorkloadContainer(ctx context.Context, principal auth.Token, id string) error {
	if err := s.RequireWorkloadModule(ctx); err != nil {
		return err
	}
	c, err := s.authorizeContainer(ctx, principal, id)
	if err != nil {
		return err
	}
	// The store cascade removes the MCP server running in the container; its
	// token selections go first (the memory driver has no foreign keys).
	mcpServerID, err := s.dropContainerMcpServerRefs(ctx, id)
	if err != nil {
		return err
	}
	if err := s.routes.DeleteWorkloadContainer(ctx, id); err != nil {
		if errors.Is(err, storeerr.ErrNotFound) {
			return ErrContainerNotFound
		}
		return err
	}
	if mcpServerID != "" {
		s.mcpChange(McpChange{ServerIDs: []string{mcpServerID}})
	}
	s.cancelOpenImageSwitches(ctx, c.ID)
	s.dropAgentInstances(c)
	s.workloadDocumentChanged(c.ServerID)
	return nil
}

// SetWorkloadContainerSecrets sets (insert or overwrite) and clears secret env
// values by name. Values are sealed and never read back. A secret name may not
// also be a plain env key of the container. A value over
// maxContainerSecretValueBytes, and a set after which the server's document
// would exceed its budget, is ErrContainerDocumentTooLarge (a pure clear only
// shrinks the document and is never refused for size).
func (s *Service) SetWorkloadContainerSecrets(ctx context.Context, principal auth.Token, id string, set map[string]string, clearNames []string) (WorkloadContainerDTO, error) {
	if err := s.RequireWorkloadModule(ctx); err != nil {
		return WorkloadContainerDTO{}, err
	}
	c, err := s.authorizeContainer(ctx, principal, id)
	if err != nil {
		return WorkloadContainerDTO{}, err
	}
	if err := validateContainerSecrets(set, c.Env); err != nil {
		return WorkloadContainerDTO{}, err
	}
	if err := checkMcpReservedEnv(c.WorkloadType, mapKeysSet(set)); err != nil {
		return WorkloadContainerDTO{}, err
	}
	if err := s.checkMcpCredentialEnvClash(ctx, c.ID, slices.Collect(maps.Keys(set))); err != nil {
		return WorkloadContainerDTO{}, err
	}
	if len(set) > 0 {
		if err := s.checkSecretsBudget(ctx, c, set, clearNames); err != nil {
			return WorkloadContainerDTO{}, err
		}
	}
	sealed, err := s.sealContainerSecrets(set)
	if err != nil {
		return WorkloadContainerDTO{}, err
	}
	drop := s.agentDropCheckOf(ctx, c)
	if err := s.routes.ReplaceWorkloadContainerSecrets(ctx, id, sealed, clearNames); err != nil {
		if errors.Is(err, storeerr.ErrNotFound) {
			return WorkloadContainerDTO{}, ErrContainerNotFound
		}
		return WorkloadContainerDTO{}, err
	}
	s.dropIfChanged(ctx, drop, c)
	s.workloadDocumentChanged(c.ServerID)
	return s.reloadContainerDTO(ctx, principal, id)
}

// validateContainerSecrets checks the secrets to set: a valid env name, a
// non-empty value not over maxContainerSecretValueBytes, and no clash with a
// plain env key of the container.
func validateContainerSecrets(set, env map[string]string) error {
	for name, value := range set {
		if !containerEnvNamePattern.MatchString(name) || value == "" {
			return ErrContainerEnvInvalid
		}
		if _, clash := env[name]; clash {
			return ErrContainerEnvInvalid
		}
		if len(value) > maxContainerSecretValueBytes {
			return ErrContainerDocumentTooLarge
		}
	}
	return nil
}

// checkSecretsBudget checks the server's document budget with the
// container's secrets as they would be after clearing clearNames and setting
// set.
func (s *Service) checkSecretsBudget(ctx context.Context, c routing.WorkloadContainer, set map[string]string, clearNames []string) error {
	next, err := s.budgetSecrets(ctx, c.ID)
	if err != nil {
		return err
	}
	for _, name := range clearNames {
		delete(next, name)
	}
	maps.Copy(next, set)
	return s.checkWorkloadDocumentBudget(ctx, c.ServerID, c, next)
}

// sealContainerSecrets seals every value of set.
func (s *Service) sealContainerSecrets(set map[string]string) (map[string]string, error) {
	sealed := make(map[string]string, len(set))
	for name, value := range set {
		enc, err := capture.SealSecret(s.cipher, s.settingsVolatile, value)
		if err != nil {
			return nil, err
		}
		sealed[name] = enc
	}
	return sealed, nil
}

// SetWorkloadContainerAdminState applies start (force_running), stop
// (force_stopped) or reset (back to the mode's default). It writes the whole
// row, so it runs under imageSwitchMu like the image writers.
func (s *Service) SetWorkloadContainerAdminState(ctx context.Context, principal auth.Token, id, action string) (WorkloadContainerDTO, error) {
	if err := s.RequireWorkloadModule(ctx); err != nil {
		return WorkloadContainerDTO{}, err
	}
	s.imageSwitchMu.Lock()
	defer s.imageSwitchMu.Unlock()
	var state string
	switch action {
	case "start":
		state = routing.WorkloadAdminForceRunning
	case "stop":
		state = routing.WorkloadAdminForceStopped
	case "reset":
		state = ""
	default:
		return WorkloadContainerDTO{}, ErrContainerActionInvalid
	}
	c, err := s.authorizeContainer(ctx, principal, id)
	if err != nil {
		return WorkloadContainerDTO{}, err
	}
	c.AdminState = state
	c.UpdatedAt = s.clock().UTC()
	if err := s.routes.UpdateWorkloadContainer(ctx, c); err != nil {
		if errors.Is(err, storeerr.ErrNotFound) {
			return WorkloadContainerDTO{}, ErrContainerNotFound
		}
		return WorkloadContainerDTO{}, err
	}
	s.workloadDocumentChanged(c.ServerID)
	return s.reloadContainerDTO(ctx, principal, id)
}

// Bounds of the container energy read's days parameter.
const (
	DefaultContainerEnergyDays = 30
	maxContainerEnergyDays     = 90
)

// WorkloadContainerEnergyDayDTO is one UTC day of a container's energy.
// Source is the weakest of the day's buckets: measured, then estimated, then
// unpriced (a bucket not priced yet counts as unpriced).
type WorkloadContainerEnergyDayDTO struct {
	Date             string  `json:"date"` // UTC, YYYY-MM-DD
	EnergyWh         float64 `json:"energy_wh"`
	EnergyMarginalWh float64 `json:"energy_marginal_wh"`
	CostEUR          float64 `json:"cost_eur"`
	Source           string  `json:"source"`
}

// WorkloadContainerEnergyDTO is a container's energy history
// (GET /api/portal/workload-containers/{id}/energy?days=N). Days lists the
// last N UTC days, today included, oldest first, and only the days that have
// buckets (a day without container activity is absent, not zero).
// Last24hWh sums the buckets of the rolling [now−24h, now), Last30dWh those of
// [now−30d, now), whatever N is. Costs are Wh / 1000 × the price of the
// server the energy was used on (its PricePerKwh, else the system default,
// else 0), read at request time: each day at the server its buckets name (a
// container moved to another server costs its earlier days at the earlier
// server; a day it moved on is costed at one of the two), and the 24 h and
// 30 d costs are the sums of their days' costs.
type WorkloadContainerEnergyDTO struct {
	Days           []WorkloadContainerEnergyDayDTO `json:"days"`
	Last24hWh      float64                         `json:"last_24h_wh"`
	Last30dWh      float64                         `json:"last_30d_wh"`
	Last24hCostEUR float64                         `json:"last_24h_cost_eur"`
	Last30dCostEUR float64                         `json:"last_30d_cost_eur"`
}

// WorkloadContainerEnergy reads a container's energy for the caller who may
// manage it (every refusal is ErrContainerNotFound, like the other container
// reads). days must be in 1..90, else ErrContainerDaysInvalid.
func (s *Service) WorkloadContainerEnergy(ctx context.Context, principal auth.Token, id string, days int) (WorkloadContainerEnergyDTO, error) {
	if days < 1 || days > maxContainerEnergyDays {
		return WorkloadContainerEnergyDTO{}, ErrContainerDaysInvalid
	}
	c, err := s.AuthorizeWorkloadContainer(ctx, principal, id)
	if err != nil {
		return WorkloadContainerEnergyDTO{}, err
	}
	now := s.clock().UTC()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	daily, err := s.routes.WorkloadEnergyDaily(ctx, c.ID, today.AddDate(0, 0, -(days-1)), now)
	if err != nil {
		return WorkloadContainerEnergyDTO{}, err
	}
	last24h, err := s.routes.WorkloadEnergyDaily(ctx, c.ID, now.Add(-24*time.Hour), now)
	if err != nil {
		return WorkloadContainerEnergyDTO{}, err
	}
	last30d, err := s.routes.WorkloadEnergyDaily(ctx, c.ID, now.AddDate(0, 0, -30), now)
	if err != nil {
		return WorkloadContainerEnergyDTO{}, err
	}
	sysDefault := s.systemDefaultPricePerKwh(ctx)
	prices := map[string]float64{}
	cost := func(d routing.WorkloadEnergyBucket) float64 {
		serverID := d.ServerID
		if serverID == "" {
			serverID = c.ServerID
		}
		price, ok := prices[serverID]
		if !ok {
			price = s.resolveUsagePrice(ctx, serverID, sysDefault)
			prices[serverID] = price
		}
		return d.EnergyWh / 1000 * price
	}
	out := WorkloadContainerEnergyDTO{Days: make([]WorkloadContainerEnergyDayDTO, 0, len(daily))}
	for _, d := range daily {
		source := d.EnergySource
		if source == "" {
			source = routing.WorkloadEnergyUnpriced
		}
		out.Days = append(out.Days, WorkloadContainerEnergyDayDTO{
			Date: d.BucketStart.UTC().Format(time.DateOnly), EnergyWh: d.EnergyWh, EnergyMarginalWh: d.EnergyMarginalWh,
			CostEUR: cost(d), Source: source,
		})
	}
	for _, d := range last24h {
		out.Last24hWh += d.EnergyWh
		out.Last24hCostEUR += cost(d)
	}
	for _, d := range last30d {
		out.Last30dWh += d.EnergyWh
		out.Last30dCostEUR += cost(d)
	}
	return out, nil
}

// mapKeysSet is the keys of m as a set-shaped map (for checkMcpReservedEnv).
func mapKeysSet(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k := range m {
		out[k] = ""
	}
	return out
}
