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
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/capture"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/storeerr"
	"slices"
	"strconv"
	"strings"
)

// ErrWorkloadRouterPortInvalid is a router port below 1024, above 65535 or
// already opened by the server's access policy for something else (0 selects
// the default).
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
}

// AgentWorkloadDocumentDTO is the desired state of one server's workload
// containers (GET /api/agent/v1/workload-config and the workload_config
// frame), plus the router's port and bearer token. RouterToken is empty, and
// Containers empty, while the server lacks the workload role or docker is not
// enabled on it.
type AgentWorkloadDocumentDTO struct {
	ETag        string                      `json:"etag"`
	RouterPort  int                         `json:"router_port"`
	RouterToken string                      `json:"router_token"`
	Containers  []AgentWorkloadContainerDTO `json:"containers"`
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

// workloadDockerEnabled reports whether the server carries the workload role
// with the docker kind enabled.
func (s *Service) workloadDockerEnabled(ctx context.Context, srv routing.AIServer) (bool, error) {
	if !srv.HasRole(routing.ServerRoleWorkload) {
		return false, nil
	}
	kinds, err := s.routes.WorkloadKinds(ctx, srv.ID)
	if err != nil {
		return false, err
	}
	return slices.Contains(kinds, routing.WorkloadKind{Kind: routing.WorkloadKindDocker}), nil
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

// workloadRouterPolicyPort is the router port the server's access policy must
// open: the effective port while the server has the workload role with docker
// enabled and its agent declares workload_docker. While the declaration is not
// known in this process (a gateway restart, an unreadable sample) the port is
// closed: an agent that never declares must not keep it open. It reopens on
// the first sample that declares workload_docker (ReconcileWorkloadRouterPolicy).
// 0 = closed.
func (s *Service) workloadRouterPolicyPort(ctx context.Context, srv routing.AIServer) (int, error) {
	if !srv.HasRole(routing.ServerRoleWorkload) {
		return 0, nil
	}
	if known, declared := s.workloadFeatureState(srv.ID); !known || !declared {
		return 0, nil
	}
	enabled, err := s.workloadDockerEnabled(ctx, srv)
	if err != nil || !enabled {
		return 0, err
	}
	return srv.EffectiveWorkloadRouterPort(), nil
}

// checkWorkloadRouterPort refuses a configured port below 1024 and a port the
// server's access policy already opens for something else (an application, its
// HTTPS proxy or the storage listener). 0 selects the default and always passes.
func (s *Service) checkWorkloadRouterPort(ctx context.Context, srv routing.AIServer, port int) error {
	if port == 0 {
		return nil
	}
	if port < 1024 || port > 65535 {
		return ErrWorkloadRouterPortInvalid
	}
	used, ok := s.policyPorts(ctx, srv, 0)
	if !ok {
		return errors.New("workload router port: could not read the server's ports")
	}
	if slices.Contains(used, strconv.Itoa(port)) {
		return ErrWorkloadRouterPortInvalid
	}
	return nil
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
	}{c.ID, c.Image, c.Port, c.Args, c.Env, c.Secrets, c.MemoryMB, c.CPUMillis})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// agentWorkloadContainer builds one container's document entry, decrypting
// its secrets and registry credential. A value that cannot be opened is an
// error naming the container only, never the value.
func (s *Service) agentWorkloadContainer(ctx context.Context, c routing.WorkloadContainer) (AgentWorkloadContainerDTO, error) {
	stored, err := s.routes.WorkloadContainerSecrets(ctx, c.ID)
	if err != nil {
		return AgentWorkloadContainerDTO{}, err
	}
	secrets := make(map[string]string, len(stored))
	for _, sec := range stored {
		v, err := capture.OpenSecret(s.cipher, sec.Value)
		if err != nil {
			return AgentWorkloadContainerDTO{}, fmt.Errorf("workload container %s: open secret: %w", c.ID, err)
		}
		secrets[sec.Name] = v
	}
	registry, err := capture.OpenSecret(s.cipher, c.RegistryAuth)
	if err != nil {
		return AgentWorkloadContainerDTO{}, fmt.Errorf("workload container %s: open registry credential: %w", c.ID, err)
	}
	dto := AgentWorkloadContainerDTO{
		ID: c.ID, Slug: c.Slug, Name: c.Name, Image: c.Image, Port: c.Port, HealthPath: c.HealthPath,
		Args: append([]string{}, c.Args...), Env: map[string]string{}, Secrets: secrets, RegistryAuth: registry,
		MemoryMB: c.MemoryMB, CPUMillis: c.CPUMillis, Mode: c.Mode, AdminState: c.AdminState,
		IdleTimeoutSeconds: c.IdleTimeoutSeconds, StartupTimeoutSeconds: c.StartupTimeoutSeconds,
	}
	for k, v := range c.Env {
		dto.Env[k] = v
	}
	dto.SpecHash = workloadSpecHash(dto)
	return dto, nil
}

// agentWorkloadDocumentETag hashes doc with its own ETag blanked, mirroring
// agentTransferDocumentETag.
func agentWorkloadDocumentETag(doc AgentWorkloadDocumentDTO) string {
	doc.ETag = ""
	raw, _ := json.Marshal(doc)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// AgentWorkloadDocument derives serverID's workload document: the router port
// and token and, while the server has the workload role and docker enabled,
// its container definitions with decrypted secrets. The document is held
// (AwaitsAgentFeatures) while the agent's declaration is unknown. Any store or
// decrypt error is returned: the agent treats the first document it applies as
// authoritative, so one derived from a failed read must never be served as an
// empty one.
func (s *Service) AgentWorkloadDocument(ctx context.Context, serverID string) (AgentWorkloadDocumentDTO, error) {
	doc := AgentWorkloadDocumentDTO{RouterPort: routing.DefaultWorkloadRouterPort, Containers: []AgentWorkloadContainerDTO{}}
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
	doc.RouterPort = srv.EffectiveWorkloadRouterPort()
	enabled, err := s.workloadDockerEnabled(ctx, srv)
	if err != nil {
		return AgentWorkloadDocumentDTO{}, err
	}
	if !enabled {
		doc.ETag = agentWorkloadDocumentETag(doc)
		return doc, nil
	}
	if doc.RouterToken, err = s.workloadRouterToken(ctx, serverID); err != nil {
		return AgentWorkloadDocumentDTO{}, fmt.Errorf("workload router token: %w", err)
	}
	defs, err := s.routes.WorkloadContainersByServer(ctx, serverID)
	if err != nil {
		return AgentWorkloadDocumentDTO{}, err
	}
	// Deterministic order keeps the ETag stable whatever the store returns.
	slices.SortFunc(defs, func(a, b routing.WorkloadContainer) int { return strings.Compare(a.ID, b.ID) })
	for _, c := range defs {
		entry, err := s.agentWorkloadContainer(ctx, c)
		if err != nil {
			return AgentWorkloadDocumentDTO{}, err
		}
		doc.Containers = append(doc.Containers, entry)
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
