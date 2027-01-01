// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/capture"
	"op-ai-gateway/internal/mcpconf"
	"op-ai-gateway/internal/netbird"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/storeerr"
	"slices"
	"strconv"
	"strings"
	"time"
)

// ErrWorkloadRouterPortInvalid is a router port below 1024, above 65535 or
// (also for the default that 0 selects) already opened by the server's access
// policy for something else.
var ErrWorkloadRouterPortInvalid = errors.New("workload router port must be 0 (default) or between 1024 and 65535 and not used by another port of the server")

// AgentWorkloadContainerDTO is one container of the workload document: every
// runtime field of the definition with the secrets and the registry
// credential decrypted. SpecHash covers what the container's Docker config is
// built from (secret values included), so the agent recreates a container
// exactly when it changes.
type AgentWorkloadContainerDTO struct {
	ID                    string            `json:"id"`
	Slug                  string            `json:"slug"`
	Name                  string            `json:"name"`
	Image                 string            `json:"image"`
	Port                  *int              `json:"port"`
	HealthPath            string            `json:"health_path"`
	Args                  []string          `json:"args"`
	Env                   map[string]string `json:"env"`
	Secrets               map[string]string `json:"secrets"`
	RegistryAuth          string            `json:"registry_auth"`
	MemoryMB              int               `json:"memory_mb"`
	CPUMillis             *int              `json:"cpu_millis"`
	Mode                  string            `json:"mode"`
	AdminState            string            `json:"admin_state"`
	IdleTimeoutSeconds    int               `json:"idle_timeout_seconds"`
	StartupTimeoutSeconds int               `json:"startup_timeout_seconds"`
	SpecHash              string            `json:"spec_hash"`
	// The MCP fields (MCP Gateway §14.1): WorkloadType is generic, mcp or agent; for
	// an mcp container Transport is http or stdio, PerUser says the agent
	// creates one instance per user on demand, and MaxInstances (per_user only,
	// else 0) bounds them. All four are part of SpecHash for an mcp container.
	WorkloadType string `json:"workload_type"`
	Transport    string `json:"transport"`
	PerUser      bool   `json:"per_user"`
	MaxInstances int    `json:"max_instances"`
	// Volumes are the container's persistent volumes (documentVolumes);
	// omitted when it has none. Part of SpecHash (settings and area id).
	Volumes []AgentWorkloadVolumeDTO `json:"volumes,omitempty"`
	// VolumeAreaIDs are the live volume areas of a container: its own and,
	// for a per_user server, its users' (volumeAreaIndex), also once its
	// volumes were removed. The agent deletes a kept volume working copy
	// whose area is not among them. Omitted when the gateway does not list
	// them (file areas unusable or unreadable, or more than
	// maxDocumentVolumeAreaIDs): the agent then
	// keeps such a copy by age only; a listed empty set is []. Not part of
	// SpecHash: a user's new volume restarts nothing.
	VolumeAreaIDs *[]string `json:"volume_area_ids,omitempty"`
	// Isolation is "vm" for an entry the agent runs in a VM (its effective
	// isolation: its own setting or the server's policy) and omitted for a
	// container. Part of SpecHash only when set, so a container keeps its hash.
	Isolation string `json:"isolation,omitempty"`
	// Apply is "when_idle" while an image switch of a generic or MCP
	// definition waits for the container's first quiet moment
	// (waitingIdleImageSwitches): the agent keeps the running container on
	// the old spec until then. It is set only for an agent declaring
	// AgentFeatureWorkloadImageApplyWhenIdle and omitted otherwise, so any
	// other agent's document is unchanged. Not part of SpecHash.
	Apply string `json:"apply,omitempty"`
	// credentialEnvs is a per_user server's credential declarations as sorted
	// "name=env" pairs. It is not sent (the agent learns the values from the
	// request that creates an instance) but is part of SpecHash: a field
	// added, removed or moved to another env name changes every instance's
	// environment, so the agent drops the running instances.
	credentialEnvs []string
}

// AgentWorkloadDocumentDTO is the desired state of one server's workload
// containers (GET /api/agent/v1/workload-config and the workload_config
// frame), plus the router's port and bearer token. RouterPort is 0 (no
// router), RouterToken empty and Containers empty while the server lacks the
// workload role or docker is not enabled on it.
type AgentWorkloadDocumentDTO struct {
	ETag        string                      `json:"etag"`
	RouterPort  int                         `json:"router_port"`
	RouterToken string                      `json:"router_token"`
	Containers  []AgentWorkloadContainerDTO `json:"containers"`
	// IsolationPolicy is "vm" while the server's policy is vm only (the agent
	// refuses any entry that is not vm), omitted for the default container.
	IsolationPolicy string `json:"isolation_policy,omitempty"`
	// HeldImages are the storage-delivered images the agent keeps beyond
	// the containers' own (heldImagesFor), ImageNames the catalogued image
	// names it reports an allowlist verdict for (catalogImageNames). Both
	// are set only for an agent declaring AgentFeatureWorkloadImages and
	// omitted when empty, so any other agent's document is unchanged; they
	// enter the ETag, never a spec_hash.
	HeldImages []AgentHeldImageDTO `json:"held_images,omitempty"`
	ImageNames []string            `json:"image_names,omitempty"`
	// AwaitsAgentFeatures marks a document derived while the agent's feature
	// declaration is unknown (after a gateway start): it is held (503), never
	// served, and never part of the wire form.
	AwaitsAgentFeatures bool `json:"-"`
}

// SetWorkloadContainerDocumentChangedHook sets (or replaces) the best-effort
// callback run after a write that changes serverID's workload document. The
// hook must be fast and non-blocking (the gateway's PushWorkloadDocument is).
// A setter for the same construction-order reason as
// SetTransferDocumentChangedHook.
func (s *Service) SetWorkloadContainerDocumentChangedHook(fn func(serverID string)) {
	s.workloadChanged = fn
}

// workloadDocumentChanged runs the hook; nil-safe.
func (s *Service) workloadDocumentChanged(serverID string) {
	if s.workloadChanged != nil && serverID != "" {
		s.workloadChanged(serverID)
	}
}

// reconcilePolicyAsync reconciles the server's NetBird access policy in the
// background (it gates on the module itself), tracked like the other policy
// side effects.
func (s *Service) reconcilePolicyAsync(serverID string) {
	s.netbird.policySideEffectWG.Add(1)
	go func() {
		defer s.netbird.policySideEffectWG.Done()
		s.reconcileServerPolicy(context.Background(), serverID)
	}()
}

// ReconcileWorkloadRouterPolicy reconciles the server's access policy after
// its workload_docker declaration changed (the router port opens or closes
// with it). Returns at once.
func (s *Service) ReconcileWorkloadRouterPolicy(serverID string) {
	if serverID != "" {
		s.reconcilePolicyAsync(serverID)
	}
}

// workloadRuntimeKinds reports which container runtimes are enabled on the
// server: the docker kind and the vm/qemu kind, each only while the server
// carries the workload role.
func (s *Service) workloadRuntimeKinds(ctx context.Context, srv routing.AIServer) (docker, vm bool, err error) {
	if !srv.HasRole(routing.ServerRoleWorkload) {
		return false, false, nil
	}
	kinds, err := s.routes.WorkloadKinds(ctx, srv.ID)
	if err != nil {
		return false, false, err
	}
	docker, vm = runtimeKindsIn(kinds)
	return docker, vm, nil
}

// runtimeKindsIn reports whether kinds holds the docker kind and the vm/qemu
// kind.
func runtimeKindsIn(kinds []routing.WorkloadKind) (docker, vm bool) {
	return slices.Contains(kinds, routing.WorkloadKind{Kind: routing.WorkloadKindDocker}),
		slices.Contains(kinds, routing.WorkloadKind{Kind: routing.WorkloadKindVM, Hypervisor: routing.HypervisorQEMU})
}

// workloadRouterEnabled reports whether the agent's container router runs on
// the server: the workload role with the docker or the vm/qemu kind enabled.
func (s *Service) workloadRouterEnabled(ctx context.Context, srv routing.AIServer) (bool, error) {
	docker, vm, err := s.workloadRuntimeKinds(ctx, srv)
	return docker || vm, err
}

// documentIncludes reports whether an entry whose effective isolation is
// effective goes into the workload document: a container needs the docker
// kind, a vm the vm/qemu kind and an agent that declares workload_vm (an older
// one would run it as a container).
func documentIncludes(effective string, docker, vm, vmDeclared bool) bool {
	if effective == routing.WorkloadIsolationVM {
		return vm && vmDeclared
	}
	return docker
}

// workloadRouterPortInUse returns the server's effective workload router port
// (AIServer.EffectiveWorkloadRouterPort) and whether it is in use: the server
// carries the workload role with the docker or the vm/qemu kind enabled, so
// the agent's container router listens there. Application ports and
// auto-assigned proxy ports must avoid it.
func (s *Service) workloadRouterPortInUse(ctx context.Context, srv routing.AIServer) (int, bool, error) {
	enabled, err := s.workloadRouterEnabled(ctx, srv)
	if err != nil || !enabled {
		return 0, false, err
	}
	return srv.EffectiveWorkloadRouterPort(), true, nil
}

// workloadFeatureState reads the agent's workload_docker declaration. A nil
// feature reader counts every agent as known without any feature
// (AgentFeatureReader), for the document and the access policy alike: the
// document is derived (it is served only to an agent that asks for it), the
// router port is not opened (nothing declared it).
func (s *Service) workloadFeatureState(serverID string) (known, declared bool) {
	if s.agentFeatures == nil {
		return true, false
	}
	return s.agentFeatures.Known(serverID), s.agentFeatures.Has(serverID, AgentFeatureWorkloadDocker)
}

// workloadRouterPolicyStartupGrace bounds how long after this process started
// an unknown workload_docker declaration keeps a router port the access policy
// already opens (activeAppPortsKeeping).
const workloadRouterPolicyStartupGrace = 10 * time.Minute

// workloadRouterPolicyPort is the router port the server's access policy must
// open: the effective port while the server has the workload role with the
// docker or the vm/qemu kind enabled and its agent declares workload_docker
// (the router's feature, declared by every agent that has one). While the
// declaration is not known in this process (a gateway restart, an unreadable
// sample) the port is closed: an agent that never declares must not keep it
// open. It reopens on the first sample that declares workload_docker
// (ReconcileWorkloadRouterPolicy).
// 0 = closed. The one exception is the startup grace of workloadRouterHeldPort,
// which keeps (never opens) the port across a gateway restart.
func (s *Service) workloadRouterPolicyPort(ctx context.Context, srv routing.AIServer) (int, error) {
	if !srv.HasRole(routing.ServerRoleWorkload) {
		return 0, nil
	}
	if known, declared := s.workloadFeatureState(srv.ID); !known || !declared {
		return 0, nil
	}
	enabled, err := s.workloadRouterEnabled(ctx, srv)
	if err != nil || !enabled {
		return 0, err
	}
	return srv.EffectiveWorkloadRouterPort(), nil
}

// workloadRouterHeldPort is the effective router port a reconcile keeps open
// although the agent's workload_docker declaration is unknown: within
// workloadRouterPolicyStartupGrace of this process's start, for a server with
// the workload role and the docker or vm/qemu kind enabled. After a gateway
// restart every declaration is unknown until the agent's first sample, while
// the NetBird reconcile loop runs at once; closing the port there only to
// reopen it on that sample would churn the policy of every workload server.
// It only keeps: a port the policy does not already open is not opened
// (activeAppPortsKeeping), and past the grace an agent that never declared
// loses it. 0 = nothing held.
func (s *Service) workloadRouterHeldPort(ctx context.Context, srv routing.AIServer) (int, error) {
	if !srv.HasRole(routing.ServerRoleWorkload) {
		return 0, nil
	}
	if known, _ := s.workloadFeatureState(srv.ID); known {
		return 0, nil
	}
	if s.workload.processStart.IsZero() || s.clock().Sub(s.workload.processStart) >= workloadRouterPolicyStartupGrace {
		return 0, nil
	}
	enabled, err := s.workloadRouterEnabled(ctx, srv)
	if err != nil || !enabled {
		return 0, err
	}
	return srv.EffectiveWorkloadRouterPort(), nil
}

// activeAppPortsKeeping is activeAppPorts plus the held router port
// (workloadRouterHeldPort) when the existing policy already opens it.
func (s *Service) activeAppPortsKeeping(ctx context.Context, server routing.AIServer, existing *netbird.Policy) ([]string, bool) {
	ports, ok := s.activeAppPorts(ctx, server)
	if !ok || existing == nil {
		return ports, ok
	}
	held, err := s.workloadRouterHeldPort(ctx, server)
	if err != nil {
		slog.Debug("policy reconcile: held workload router port", "server_id", server.ID, "error", err)
		return nil, false
	}
	p := strconv.Itoa(held)
	if held == 0 || slices.Contains(ports, p) || !policyOpensPort(*existing, p) {
		return ports, true
	}
	ports = append(ports, p)
	slices.SortFunc(ports, func(a, b string) int {
		x, _ := strconv.Atoi(a)
		y, _ := strconv.Atoi(b)
		return x - y
	})
	return ports, true
}

// policyOpensPort reports whether any rule of p lists port.
func policyOpensPort(p netbird.Policy, port string) bool {
	for _, r := range p.Rules {
		if slices.Contains(r.Ports, port) {
			return true
		}
	}
	return false
}

// checkWorkloadRouterPort refuses a configured port below 1024 or above 65535,
// and refuses the effective port (0 selects routing.DefaultWorkloadRouterPort)
// when the server's access policy already opens it for something else (an
// application, its HTTPS proxy or the storage listener).
func (s *Service) checkWorkloadRouterPort(ctx context.Context, srv routing.AIServer, port int) error {
	if port != 0 && (port < 1024 || port > 65535) {
		return ErrWorkloadRouterPortInvalid
	}
	effective := port
	if effective == 0 {
		effective = routing.DefaultWorkloadRouterPort
	}
	used, ok := s.policyPorts(ctx, srv, 0)
	if !ok {
		return errors.New("workload router port: could not read the server's ports")
	}
	if slices.Contains(used, strconv.Itoa(effective)) {
		return ErrWorkloadRouterPortInvalid
	}
	return nil
}

// checkEnabledWorkloadRouterPort checks the server's effective router port
// (checkWorkloadRouterPort) when kindsAfter turns the router on (the first of
// the docker and vm/qemu kinds) for a server with the workload role. Adding
// the role needs no check: dropping the role clears the kinds, so neither is
// enabled at the moment the role returns.
func (s *Service) checkEnabledWorkloadRouterPort(ctx context.Context, srv routing.AIServer, kindsAfter []routing.WorkloadKind) error {
	enabledBefore, err := s.workloadRouterEnabled(ctx, srv)
	if err != nil {
		return err
	}
	dockerAfter, vmAfter := runtimeKindsIn(kindsAfter)
	if enabledBefore || !srv.HasRole(routing.ServerRoleWorkload) || (!dockerAfter && !vmAfter) {
		return nil
	}
	return s.checkWorkloadRouterPort(ctx, srv, srv.WorkloadRouterPort)
}

func newWorkloadRouterToken() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// workloadRouterToken returns the server's router token in plaintext,
// generating and storing it (sealed) on first need. The generation is
// serialized, so two derivations never store different tokens.
func (s *Service) workloadRouterToken(ctx context.Context, serverID string) (string, error) {
	s.workload.routerMu.Lock()
	defer s.workload.routerMu.Unlock()
	srv, err := s.routes.AIServerByID(ctx, serverID)
	if err != nil {
		return "", err
	}
	if srv.WorkloadRouterToken != "" {
		return capture.OpenSecret(s.cipher, srv.WorkloadRouterToken)
	}
	return s.storeNewWorkloadRouterToken(ctx, srv)
}

// storeNewWorkloadRouterToken generates a token and stores it sealed next to
// the server's stored port. The caller holds workload.routerMu.
func (s *Service) storeNewWorkloadRouterToken(ctx context.Context, srv routing.AIServer) (string, error) {
	tok, err := newWorkloadRouterToken()
	if err != nil {
		return "", err
	}
	sealed, err := capture.SealSecret(s.cipher, s.settingsVolatile, tok)
	if err != nil {
		return "", err
	}
	if err := s.routes.SetServerWorkloadRouter(ctx, srv.ID, srv.WorkloadRouterPort, sealed); err != nil {
		return "", err
	}
	return tok, nil
}

func mcpOnly(workloadType, v string) string {
	if workloadType == routing.WorkloadTypeMcp {
		return v
	}
	return ""
}

// typeInHash is the workload type as the spec hash carries it: mcp and agent
// count (the agent normalizes them differently), generic keeps the hash it had
// before the types existed.
func typeInHash(workloadType string) string {
	if workloadType == routing.WorkloadTypeMcp || workloadType == routing.WorkloadTypeAgent {
		return workloadType
	}
	return ""
}

func intIfMcp(workloadType string, v int) int {
	if workloadType == routing.WorkloadTypeMcp {
		return v
	}
	return 0
}

// workloadSpecHash hashes the fields a container's Docker config is built
// from, secret values included. Mode, admin state, timeouts, names and the
// registry credential do not recreate a container.
func workloadSpecHash(c AgentWorkloadContainerDTO) string {
	raw, _ := json.Marshal(struct {
		ID        string            `json:"id"`
		Image     string            `json:"image"`
		Port      *int              `json:"port"`
		Args      []string          `json:"args"`
		Env       map[string]string `json:"env"`
		Secrets   map[string]string `json:"secrets"`
		MemoryMB  int               `json:"memory_mb"`
		CPUMillis *int              `json:"cpu_millis"`
		// The MCP fields count only for an mcp container (the type also for an
		// agent one), so every generic container keeps the hash it had before
		// they existed.
		WorkloadType   string   `json:"workload_type,omitempty"`
		Transport      string   `json:"transport,omitempty"`
		PerUser        bool     `json:"per_user,omitempty"`
		MaxInstances   int      `json:"max_instances,omitempty"`
		CredentialEnvs []string `json:"credential_envs,omitempty"`
		// Volumes count only when there are any, so a container without
		// volumes keeps the hash it had before they existed.
		Volumes []volumeHashEntry `json:"volumes,omitempty"`
		// Isolation is set only for vm, so a container keeps the hash it had
		// before isolation existed; a switch either way recreates the entry.
		Isolation string `json:"isolation,omitempty"`
	}{c.ID, c.Image, c.Port, c.Args, c.Env, c.Secrets, c.MemoryMB, c.CPUMillis, typeInHash(c.WorkloadType), mcpOnly(c.WorkloadType, c.Transport), c.PerUser && c.WorkloadType == routing.WorkloadTypeMcp, intIfMcp(c.WorkloadType, c.MaxInstances), perUserCredentialEnvs(c), volumesInHash(c.Volumes), vmOnly(c.Isolation)})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// vmOnly is the isolation as the spec hash carries it: vm, else nothing.
func vmOnly(isolation string) string {
	if isolation == routing.WorkloadIsolationVM {
		return isolation
	}
	return ""
}

// perUserCredentialEnvs is c's credential declarations for the spec hash:
// only for a per_user mcp container, nil otherwise (no hash moves for the
// containers that have none).
func perUserCredentialEnvs(c AgentWorkloadContainerDTO) []string {
	if !c.PerUser || c.WorkloadType != routing.WorkloadTypeMcp || len(c.credentialEnvs) == 0 {
		return nil
	}
	return c.credentialEnvs
}

// agentWorkloadContainer builds one container's document entry under the
// isolation policy of its stored server, decrypting its secrets and registry
// credential. A value that cannot be opened is an error naming the container
// only, never the value.
func (s *Service) agentWorkloadContainer(ctx context.Context, c routing.WorkloadContainer) (AgentWorkloadContainerDTO, error) {
	srvIsolation, err := s.serverWorkloadIsolation(ctx, c.ServerID)
	if err != nil {
		return AgentWorkloadContainerDTO{}, err
	}
	return s.agentWorkloadContainerWith(ctx, c, s.readVolumeAreaIndex(ctx), srvIsolation)
}

// serverWorkloadIsolation is the stored isolation policy of serverID; an
// unknown server has the default (container).
func (s *Service) serverWorkloadIsolation(ctx context.Context, serverID string) (string, error) {
	srv, err := s.routes.AIServerByID(ctx, serverID)
	if errors.Is(err, storeerr.ErrNotFound) {
		return routing.WorkloadIsolationContainer, nil
	}
	if err != nil {
		return "", err
	}
	return routing.NormalizeWorkloadIsolation(srv.WorkloadIsolation), nil
}

// agentWorkloadContainerWith is agentWorkloadContainer with the volume
// areas of the whole document read once (nil: no area list is sent) and the
// server's isolation policy srvIsolation given.
func (s *Service) agentWorkloadContainerWith(ctx context.Context, c routing.WorkloadContainer, areas volumeAreaIndex, srvIsolation string) (AgentWorkloadContainerDTO, error) {
	secrets, registry, err := s.openWorkloadSecrets(ctx, c)
	if err != nil {
		return AgentWorkloadContainerDTO{}, err
	}
	entry := workloadContainerEntry(c, secrets, registry, routing.EffectiveWorkloadIsolation(c, routing.AIServer{WorkloadIsolation: srvIsolation}))
	if c.WorkloadType == routing.WorkloadTypeMcp {
		if err := s.applyMcpFields(ctx, c, &entry); err != nil {
			return AgentWorkloadContainerDTO{}, fmt.Errorf("workload container %s: mcp settings: %w", c.ID, err)
		}
	}
	if len(c.Volumes) > 0 {
		if entry.Volumes, err = s.documentVolumes(ctx, c, entry.PerUser); err != nil {
			return AgentWorkloadContainerDTO{}, fmt.Errorf("workload container %s: volumes: %w", c.ID, err)
		}
		entry.SpecHash = workloadSpecHash(entry)
	}
	// For every container once the areas are usable, also one that
	// declares no volume any more (a removed volume keeps its area until
	// the container is deleted) or whose last area was discarded: the
	// agent reads a missing list as "age only" for a retained copy.
	entry.VolumeAreaIDs = withVolumeAreaIDs(areas.idsOf(c.ID), entry.Volumes)
	return entry, nil
}

// openWorkloadSecrets decrypts c's secrets (name -> value) and its registry
// credential. A value that cannot be opened is an error naming the container
// only, never the value.
func (s *Service) openWorkloadSecrets(ctx context.Context, c routing.WorkloadContainer) (map[string]string, string, error) {
	stored, err := s.routes.WorkloadContainerSecrets(ctx, c.ID)
	if err != nil {
		return nil, "", err
	}
	secrets := make(map[string]string, len(stored))
	for _, sec := range stored {
		v, err := capture.OpenSecret(s.cipher, sec.Value)
		if err != nil {
			return nil, "", fmt.Errorf("workload container %s: open secret: %w", c.ID, err)
		}
		secrets[sec.Name] = v
	}
	registry, err := capture.OpenSecret(s.cipher, c.RegistryAuth)
	if err != nil {
		return nil, "", fmt.Errorf("workload container %s: open registry credential: %w", c.ID, err)
	}
	return secrets, registry, nil
}

// withVolumeAreaIDs is the index's area ids of a container (nil: no list is
// sent) plus the area id of each of its document volumes that the index
// lacks, sorted: an area made while the volumes were derived is not in the
// index read before.
func withVolumeAreaIDs(indexed *[]string, vols []AgentWorkloadVolumeDTO) *[]string {
	if indexed == nil {
		return nil
	}
	ids := *indexed
	for _, v := range vols {
		if v.AreaID != "" && !slices.Contains(ids, v.AreaID) {
			ids = append(ids, v.AreaID)
		}
	}
	slices.Sort(ids)
	return &ids
}

// applyMcpFields fills the MCP fields of an mcp container's entry from the MCP
// server running in it and recomputes the spec hash. Only "no server yet" falls
// back to transport http and no per-user instances (a port-less http entry is
// answered no_port by the agent's router and runs nothing, so it is harmless);
// a read or parse error is returned, because a default the stored server does
// not have would change the hash and make the agent recreate the container in
// the wrong mode.
func (s *Service) applyMcpFields(ctx context.Context, c routing.WorkloadContainer, entry *AgentWorkloadContainerDTO) error {
	entry.WorkloadType, entry.Transport = routing.WorkloadTypeMcp, mcpconf.TransportHTTP
	srv, found, err := s.mcpServerForContainer(ctx, c.ID)
	if err != nil {
		return err
	}
	if found {
		cs, err := containerSettingsOf(srv)
		if err != nil {
			return err
		}
		entry.Transport = cs.Transport
		if cs.Identity == mcpconf.IdentityPerUser {
			entry.PerUser, entry.MaxInstances = true, cs.MaxInstances
			for _, f := range cs.UserCredentials {
				entry.credentialEnvs = append(entry.credentialEnvs, f.Name+"="+f.Env)
			}
			slices.Sort(entry.credentialEnvs)
		}
		if cs.Identity == mcpconf.IdentityJWT {
			// Fail closed: a jwt container without its OP_GATEWAY_* environment
			// would run unable to verify a token, so an unreadable key or a
			// missing public URL fails the document instead.
			jwtEnv, err := s.mcpJWTEnv(ctx, srv)
			if err != nil {
				return err
			}
			maps.Copy(entry.Env, jwtEnv)
		}
	}
	entry.SpecHash = workloadSpecHash(*entry)
	return nil
}

// workloadContainerEntry is c's document entry with the given plaintext
// secrets and registry credential, run with the effective isolation
// (routing.EffectiveWorkloadIsolation).
func workloadContainerEntry(c routing.WorkloadContainer, secrets map[string]string, registry, effective string) AgentWorkloadContainerDTO {
	dto := AgentWorkloadContainerDTO{
		ID: c.ID, Slug: c.Slug, Name: c.Name, Image: c.Image, Port: c.Port, HealthPath: c.HealthPath,
		Args: append([]string{}, c.Args...), Env: map[string]string{}, Secrets: secrets, RegistryAuth: registry,
		MemoryMB: c.MemoryMB, CPUMillis: c.CPUMillis, Mode: c.Mode, AdminState: c.AdminState,
		IdleTimeoutSeconds: c.IdleTimeoutSeconds, StartupTimeoutSeconds: c.StartupTimeoutSeconds,
		WorkloadType: routing.NormalizeWorkloadType(c.WorkloadType), Isolation: vmOnly(effective),
	}
	maps.Copy(dto.Env, c.Env)
	dto.SpecHash = workloadSpecHash(dto)
	return dto
}

// budgetContainerEntry is c's document entry for the budget: the entry with
// its volumes at their largest (budgetVolumes), run as a vm and, when it can
// ever carry it, waiting for an idle moment (the longer forms, whatever the
// server's policy and the image switches turn into).
func (s *Service) budgetContainerEntry(ctx context.Context, c routing.WorkloadContainer, secrets map[string]string, registry string, areas volumeAreaIndex) (AgentWorkloadContainerDTO, error) {
	e := workloadContainerEntry(c, secrets, registry, routing.WorkloadIsolationVM)
	// Only a generic or MCP entry carries apply, and only for an agent
	// declaring the feature (addApplyWhenIdle); one whose declaration is not
	// known yet may turn out to.
	if !isAgentDefinition(c) && !s.agentLacks(c.ServerID, AgentFeatureWorkloadImageApplyWhenIdle) {
		e.Apply = workloadApplyWhenIdle
	}
	perUser := false
	if len(c.Volumes) > 0 {
		var err error
		if perUser, err = s.workloadPerUser(ctx, c); err != nil {
			return AgentWorkloadContainerDTO{}, err
		}
	}
	e.Volumes = budgetVolumes(c, perUser)
	// The area list under the rule of the real entry: sent for every
	// container once the areas are usable, at least one id per declared
	// volume (an area made later), up to the bound for a per_user server.
	if n, listed := budgetVolumeAreaCount(c, perUser, areas); listed {
		ids := budgetVolumeAreaIDs(n)
		e.VolumeAreaIDs = &ids
	}
	return e, nil
}

// budgetVolumeAreaCount is how many VolumeAreaIDs c's entry may carry and
// whether it carries the list at all: up to maxDocumentVolumeAreaIDs for a
// per_user server (an area per user), else the live volume areas of the
// container or one per declared volume, whichever is more (a renamed
// volume's old area stays live until the sweep). Without a readable area
// index only a container with volumes budgets a list, one id per volume.
func budgetVolumeAreaCount(c routing.WorkloadContainer, perUser bool, areas volumeAreaIndex) (int, bool) {
	if perUser && len(c.Volumes) > 0 {
		return maxDocumentVolumeAreaIDs, true
	}
	if areas == nil {
		return len(c.Volumes), len(c.Volumes) > 0
	}
	return min(max(len(c.Volumes), len(areas[c.ID])), maxDocumentVolumeAreaIDs), true
}

// workloadPerUser reports whether c is the definition of a per-user MCP
// server (its document entry is per_user). Settings that cannot be read
// count as not per-user: the larger budget.
func (s *Service) workloadPerUser(ctx context.Context, c routing.WorkloadContainer) (bool, error) {
	if c.WorkloadType != routing.WorkloadTypeMcp {
		return false, nil
	}
	srv, found, err := s.mcpServerForContainer(ctx, c.ID)
	if err != nil || !found {
		return false, err
	}
	cs, err := containerSettingsOf(srv)
	return err == nil && cs.Identity == mcpconf.IdentityPerUser, nil
}

// openForBudget opens a sealed value for the document budget. A value that
// cannot be opened counts in its sealed form: the derivation itself fails on
// it, and a write that repairs it must not be refused because of it.
func (s *Service) openForBudget(v string) string {
	if p, err := capture.OpenSecret(s.cipher, v); err == nil {
		return p
	}
	return v
}

// budgetSecrets is the container's stored secrets in plaintext for the budget
// (openForBudget).
func (s *Service) budgetSecrets(ctx context.Context, id string) (map[string]string, error) {
	stored, err := s.routes.WorkloadContainerSecrets(ctx, id)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(stored))
	for _, sec := range stored {
		out[sec.Name] = s.openForBudget(sec.Value)
	}
	return out, nil
}

// checkWorkloadDocumentBudget refuses a container write after which
// serverID's workload document would exceed workloadDocumentBudgetBytes
// (ErrContainerDocumentTooLarge). next is the container as it will be stored
// (its registry credential sealed), secrets its plaintext secrets (nil = the
// stored ones). The size is that of the document with every entry included, a
// full-length router token and the vm policy, whatever the server's state, so
// enabling a kind or switching the policy later never pushes it over. Concurrent writes are not serialized: the
// budget's distance to the 1 MiB frame limit and the push path's own check
// (gateway pushWorkloadDocumentPass) absorb that.
func (s *Service) checkWorkloadDocumentBudget(ctx context.Context, serverID string, next routing.WorkloadContainer, secrets map[string]string) error {
	defs, err := s.routes.WorkloadContainersByServer(ctx, serverID)
	if err != nil {
		return err
	}
	full := strings.Repeat("0", 64)
	areas := s.readVolumeAreaIndex(ctx)
	doc := AgentWorkloadDocumentDTO{
		ETag: full, RouterPort: 65535, RouterToken: full, IsolationPolicy: routing.WorkloadIsolationVM,
		Containers: make([]AgentWorkloadContainerDTO, 0, len(defs)+1),
	}
	for _, c := range defs {
		if c.ID == next.ID {
			continue
		}
		sec, err := s.budgetSecrets(ctx, c.ID)
		if err != nil {
			return err
		}
		e, err := s.budgetContainerEntry(ctx, c, sec, s.openForBudget(c.RegistryAuth), areas)
		if err != nil {
			return err
		}
		doc.Containers = append(doc.Containers, e)
	}
	if secrets == nil {
		if secrets, err = s.budgetSecrets(ctx, next.ID); err != nil {
			return err
		}
	}
	e, err := s.budgetContainerEntry(ctx, next, secrets, s.openForBudget(next.RegistryAuth), areas)
	if err != nil {
		return err
	}
	doc.Containers = append(doc.Containers, e)
	// The image keys of a feature agent, for the definitions after the write.
	after := slices.DeleteFunc(slices.Clone(defs), func(c routing.WorkloadContainer) bool { return c.ID == next.ID })
	if err := s.addWorkloadImageKeys(ctx, serverID, append(after, next), &doc); err != nil {
		return err
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	if len(raw) > workloadDocumentBudgetBytes {
		return ErrContainerDocumentTooLarge
	}
	return nil
}

// agentWorkloadDocumentETag hashes doc with its own ETag blanked, mirroring
// agentTransferDocumentETag.
func agentWorkloadDocumentETag(doc AgentWorkloadDocumentDTO) string {
	doc.ETag = ""
	raw, _ := json.Marshal(doc)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// AgentWorkloadDocument derives serverID's workload document: while the server
// has the workload role and the docker or the vm/qemu kind enabled, the
// router's effective port and token, the isolation policy (vm only) and the
// definitions with decrypted secrets that can run there (documentIncludes:
// a container needs docker, a vm the vm/qemu kind and an agent declaring
// workload_vm); otherwise router port 0 (the agent does not listen) and no
// containers. The document is held
// (AwaitsAgentFeatures) while the agent's declaration is unknown. Any store or
// decrypt error is returned: the agent treats the first document it applies as
// authoritative, so one derived from a failed read must never be served as an
// empty one. The one exception is the volume-area index (readVolumeAreaIndex):
// a failed read is logged and the document goes out without area lists, which
// only makes the agent keep retained copies by age. An index read that fails
// and then works again changes the ETag both times: two extra pushes, no
// restart, so a flapping read is harmless.
func (s *Service) AgentWorkloadDocument(ctx context.Context, serverID string) (AgentWorkloadDocumentDTO, error) {
	doc := AgentWorkloadDocumentDTO{Containers: []AgentWorkloadContainerDTO{}}
	if known, _ := s.workloadFeatureState(serverID); !known {
		doc.AwaitsAgentFeatures = true
		return doc, nil
	}
	srv, err := s.routes.AIServerByID(ctx, serverID)
	if errors.Is(err, storeerr.ErrNotFound) {
		doc.ETag = agentWorkloadDocumentETag(doc)
		return doc, nil
	}
	if err != nil {
		return AgentWorkloadDocumentDTO{}, err
	}
	docker, vm, err := s.workloadRuntimeKinds(ctx, srv)
	if err != nil {
		return AgentWorkloadDocumentDTO{}, err
	}
	if !docker && !vm {
		// No containers run, but a feature agent still keeps what is
		// delivered and pinned (addWorkloadImageKeys).
		if err := s.addWorkloadImageKeys(ctx, serverID, nil, &doc); err != nil {
			return AgentWorkloadDocumentDTO{}, fmt.Errorf("workload images: %w", err)
		}
		doc.ETag = agentWorkloadDocumentETag(doc)
		return doc, nil
	}
	vmDeclared := s.agentFeatures != nil && s.agentFeatures.Has(serverID, AgentFeatureWorkloadVM)
	srvIsolation := routing.NormalizeWorkloadIsolation(srv.WorkloadIsolation)
	doc.IsolationPolicy = vmOnly(srvIsolation)
	doc.RouterPort = srv.EffectiveWorkloadRouterPort()
	if doc.RouterToken, err = s.workloadRouterToken(ctx, serverID); err != nil {
		return AgentWorkloadDocumentDTO{}, fmt.Errorf("workload router token: %w", err)
	}
	defs, err := s.routes.WorkloadContainersByServer(ctx, serverID)
	if err != nil {
		return AgentWorkloadDocumentDTO{}, err
	}
	// Deterministic order keeps the ETag stable whatever the store returns.
	slices.SortFunc(defs, func(a, b routing.WorkloadContainer) int { return strings.Compare(a.ID, b.ID) })
	areas := s.readVolumeAreaIndex(ctx)
	for _, c := range defs {
		if !documentIncludes(routing.EffectiveWorkloadIsolation(c, srv), docker, vm, vmDeclared) {
			continue
		}
		entry, err := s.agentWorkloadContainerWith(ctx, c, areas, srvIsolation)
		if err != nil {
			return AgentWorkloadDocumentDTO{}, err
		}
		doc.Containers = append(doc.Containers, entry)
	}
	if err := s.addWorkloadImageKeys(ctx, serverID, defs, &doc); err != nil {
		return AgentWorkloadDocumentDTO{}, fmt.Errorf("workload images: %w", err)
	}
	if err := s.addApplyWhenIdle(ctx, serverID, &doc); err != nil {
		return AgentWorkloadDocumentDTO{}, fmt.Errorf("workload image switches: %w", err)
	}
	doc.ETag = agentWorkloadDocumentETag(doc)
	return doc, nil
}

// SetServerWorkloadRouterPort sets the port of the server's container router
// (0 = the default), keeping its token. The agent gets the new document and
// the access policy follows.
func (s *Service) SetServerWorkloadRouterPort(ctx context.Context, principal auth.Token, serverID string, port int) (ServerDTO, error) {
	if err := s.RequireWorkloadModule(ctx); err != nil {
		return ServerDTO{}, err
	}
	if port < 0 || port > 65535 {
		return ServerDTO{}, ErrWorkloadRouterPortInvalid
	}
	server, err := s.authorizeWorkloadServer(ctx, principal, serverID)
	if err != nil {
		return ServerDTO{}, err
	}
	if err := s.checkWorkloadRouterPort(ctx, server, port); err != nil {
		return ServerDTO{}, err
	}
	s.workload.routerMu.Lock()
	srv, err := s.routes.AIServerByID(ctx, serverID)
	if err == nil {
		err = s.routes.SetServerWorkloadRouter(ctx, serverID, port, srv.WorkloadRouterToken)
	}
	s.workload.routerMu.Unlock()
	if err != nil {
		if errors.Is(err, storeerr.ErrNotFound) {
			return ServerDTO{}, ErrServerNotFound
		}
		return ServerDTO{}, err
	}
	s.workloadDocumentChanged(serverID)
	s.reconcilePolicyAsync(serverID)
	srv.WorkloadRouterPort = port
	return s.serverDTO(ctx, principal, srv)
}

// RotateServerWorkloadRouterToken replaces the server's router token; the
// agent gets the new document and the old token stops working there.
func (s *Service) RotateServerWorkloadRouterToken(ctx context.Context, principal auth.Token, serverID string) error {
	if err := s.RequireWorkloadModule(ctx); err != nil {
		return err
	}
	if _, err := s.authorizeWorkloadServer(ctx, principal, serverID); err != nil {
		return err
	}
	s.workload.routerMu.Lock()
	srv, err := s.routes.AIServerByID(ctx, serverID)
	if err == nil {
		_, err = s.storeNewWorkloadRouterToken(ctx, srv)
	}
	s.workload.routerMu.Unlock()
	if err != nil {
		if errors.Is(err, storeerr.ErrNotFound) {
			return ErrServerNotFound
		}
		return err
	}
	s.workloadDocumentChanged(serverID)
	return nil
}
