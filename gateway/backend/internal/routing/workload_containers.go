// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package routing

import (
	"context"
	"time"
)

// Container modes: when the agent keeps a container running.
const (
	// WorkloadModeOnDemand starts the container on the first request and stops
	// it after the idle timeout.
	WorkloadModeOnDemand = "on_demand"
	// WorkloadModePinned keeps the container running.
	WorkloadModePinned = "pinned"
	// WorkloadModeManual runs it only while the admin state forces it.
	WorkloadModeManual = "manual"
)

// Container admin states: the manual start and stop. The empty state follows
// the mode.
const (
	WorkloadAdminForceRunning = "force_running"
	WorkloadAdminForceStopped = "force_stopped"
)

// Workload types of a container definition: generic is the default, mcp marks
// a container that runs an MCP server (reached only through /mcp), agent marks
// a container that runs an ACP coding agent, one instance per session.
const (
	WorkloadTypeGeneric = "generic"
	WorkloadTypeMcp     = "mcp"
	WorkloadTypeAgent   = "agent"
)

// NormalizeWorkloadType is the stored workload type: an unset one is generic.
func NormalizeWorkloadType(t string) string {
	if t == "" {
		return WorkloadTypeGeneric
	}
	return t
}

// Workload isolation: how a container definition is run on its server.
// container is the default Docker container; vm runs the image inside a
// micro-VM (spec #510). The same two values are the server's policy.
const (
	WorkloadIsolationContainer = "container"
	WorkloadIsolationVM        = "vm"
)

// ValidWorkloadIsolation reports whether s is one of the two isolation values.
func ValidWorkloadIsolation(s string) bool {
	return s == WorkloadIsolationContainer || s == WorkloadIsolationVM
}

// NormalizeWorkloadIsolation is the stored isolation: an unset one is container.
func NormalizeWorkloadIsolation(s string) string {
	if s == "" {
		return WorkloadIsolationContainer
	}
	return s
}

// EffectiveWorkloadIsolation is the isolation a container runs with: vm if
// either the definition or the server's policy asks for it.
func EffectiveWorkloadIsolation(c WorkloadContainer, srv AIServer) string {
	if c.Isolation == WorkloadIsolationVM || srv.WorkloadIsolation == WorkloadIsolationVM {
		return WorkloadIsolationVM
	}
	return WorkloadIsolationContainer
}

// WorkloadContainer is one Docker container definition on a workload server.
// Image carries a sha256 digest. Port is nil for a container without a URL.
// RegistryAuth is sealed (enc:); the plaintext never reaches the store.
type WorkloadContainer struct {
	ID                    string
	Slug                  string
	Name                  string
	ServerID              string
	Image                 string
	Port                  *int
	HealthPath            string
	Args                  []string
	Env                   map[string]string
	MemoryMB              int
	CPUMillis             *int
	Mode                  string
	AdminState            string
	IdleTimeoutSeconds    int
	StartupTimeoutSeconds int
	RegistryAuth          string
	WorkloadType          string
	// Isolation (migration 169) is container or vm; unset reads as container.
	Isolation string
	// ImageAutoUpdate (migration 174) moves the definition to a newer image
	// version of its package automatically; off by default.
	ImageAutoUpdate bool
	// Volumes are the container's persistent volumes (exclusive file
	// areas, spec §6.6); never nil once read from a store.
	Volumes   []WorkloadVolume
	CreatedBy string
	CreatedAt time.Time
	UpdatedAt time.Time
}

// WorkloadVolume is one persistent volume of a container definition: an
// exclusive file area (owner_kind workload, scope volume, scope_ref Name)
// mounted read-write at MountPath. Every SyncIntervalSeconds the agent runs
// PreSnapshot in the container (when set), pauses the container around a
// local staging copy unless Pause is false, and pushes from the staging
// copy. Name matches ^[a-z0-9][a-z0-9_-]{0,62}$ and is unique per
// container; MountPath is absolute, clean, not / and not below /proc, /sys
// or /dev.
type WorkloadVolume struct {
	Name                string   `json:"name"`
	MountPath           string   `json:"mount_path"`
	Pause               bool     `json:"pause"`
	PreSnapshot         []string `json:"pre_snapshot"`
	SyncIntervalSeconds int      `json:"sync_interval_seconds"`
}

// Defaults of a volume: paused snapshots every 60 seconds.
const (
	DefaultWorkloadVolumeIntervalSeconds = 60
)

// CopyWorkloadVolumes is a deep copy of vs (never nil; an empty
// PreSnapshot becomes nil, as every store reads it).
func CopyWorkloadVolumes(vs []WorkloadVolume) []WorkloadVolume {
	out := make([]WorkloadVolume, len(vs))
	for i, v := range vs {
		v.PreSnapshot = append([]string(nil), v.PreSnapshot...)
		out[i] = v
	}
	return out
}

// WorkloadContainerSecret is one secret env value of a container; Value is
// sealed (enc:).
type WorkloadContainerSecret struct {
	Name  string
	Value string
}

// WorkloadContainerStore persists container definitions, their secrets and
// their resource-group grants, plus the server's router address.
type WorkloadContainerStore interface {
	// CreateWorkloadContainer stores a new definition. A duplicate slug or id
	// is ErrConflict; an unknown server is ErrNotFound.
	CreateWorkloadContainer(ctx context.Context, c WorkloadContainer) error
	// UpdateWorkloadContainer writes every column except id, slug, created_by
	// and created_at. An unknown id is ErrNotFound.
	UpdateWorkloadContainer(ctx context.Context, c WorkloadContainer) error
	// DeleteWorkloadContainer removes the definition; its secrets and
	// resource-group links go with it. An unknown id is ErrNotFound.
	DeleteWorkloadContainer(ctx context.Context, id string) error
	// WorkloadContainer returns the definition by id, or ErrNotFound.
	WorkloadContainer(ctx context.Context, id string) (WorkloadContainer, error)
	// WorkloadContainerBySlug returns the definition by slug, or ErrNotFound.
	WorkloadContainerBySlug(ctx context.Context, slug string) (WorkloadContainer, error)
	// WorkloadContainers lists every definition ordered by id; never nil.
	WorkloadContainers(ctx context.Context) ([]WorkloadContainer, error)
	// WorkloadContainersByServer lists a server's definitions ordered by id;
	// never nil.
	WorkloadContainersByServer(ctx context.Context, serverID string) ([]WorkloadContainer, error)
	// WorkloadContainerSecrets lists the sealed secrets ordered by name; never
	// nil.
	WorkloadContainerSecrets(ctx context.Context, id string) ([]WorkloadContainerSecret, error)
	// ReplaceWorkloadContainerSecrets sets (insert or overwrite) the named
	// sealed values and deletes the cleared names in one transaction. An
	// unknown container is ErrNotFound.
	ReplaceWorkloadContainerSecrets(ctx context.Context, id string, set map[string]string, clearNames []string) error
	// SetResourceGroupContainer links the container into the resource group,
	// idempotent. An unknown group or container is ErrNotFound.
	SetResourceGroupContainer(ctx context.Context, rgID, containerID string) error
	// RemoveResourceGroupContainer unlinks; a no-op when not linked.
	RemoveResourceGroupContainer(ctx context.Context, rgID, containerID string) error
	// ResourceGroupContainers lists the container ids linked into rgID in
	// link order; never nil.
	ResourceGroupContainers(ctx context.Context, rgID string) ([]string, error)
	// ResourceGroupsByContainer lists the groups the container is linked into,
	// ordered by id; never nil.
	ResourceGroupsByContainer(ctx context.Context, containerID string) ([]ResourceGroup, error)
	// ContainerIDsInResourceGroups returns the distinct container ids linked
	// into any of rgIDs, sorted; never nil.
	ContainerIDsInResourceGroups(ctx context.Context, rgIDs []string) ([]string, error)
	// SetServerWorkloadRouter writes the agent router's port and sealed bearer
	// token on the server row (the only writer of both). An unknown server is
	// ErrNotFound.
	SetServerWorkloadRouter(ctx context.Context, serverID string, port int, sealedToken string) error
	// SetServerUserAgentsAllowed writes the server's user_agents_allowed
	// opt-in (the only writer besides CreateAIServer). An unknown server is
	// ErrNotFound.
	SetServerUserAgentsAllowed(ctx context.Context, serverID string, allowed bool) error
	// SetServerWorkloadIsolation writes the server's workload_isolation
	// policy (the only writer besides CreateAIServer). An unknown server is
	// ErrNotFound.
	SetServerWorkloadIsolation(ctx context.Context, serverID, isolation string) error
}

// DefaultWorkloadRouterPort is the port of the agent's container router when
// the server row has none set.
const DefaultWorkloadRouterPort = 8790

// EffectiveWorkloadRouterPort is the server's container router port: the
// stored one, or DefaultWorkloadRouterPort while none is set. The single source
// for the workload document and the NetBird access policy.
func (s AIServer) EffectiveWorkloadRouterPort() int {
	if s.WorkloadRouterPort > 0 {
		return s.WorkloadRouterPort
	}
	return DefaultWorkloadRouterPort
}
