// Package wlrt is the agent's Docker workload runtime. This file holds the
// container policy: which images may run and the container config the agent
// builds itself from the constrained spec.
package wlrt

import (
	"fmt"
	"log/slog"
	"op-ai-server-agent/internal/wlrt/docker"
	"regexp"
	"sort"
	"strings"
)

// DefaultPidsLimit is the PIDs limit applied when the caller passes none.
const DefaultPidsLimit int64 = 512

// Reasons ImagePermitted reports.
const (
	ReasonImageDigestRequired = "image_digest_required"
	ReasonImageNotAllowed     = "image_not_allowed"
	// ReasonImageNotDelivered: a storage-delivered image
	// (op-images.invalid/...) the image store does not hold in Docker. It
	// is never pulled; the entry backs off until a copy delivers it.
	ReasonImageNotDelivered = "image_not_delivered"
	// ReasonImageRefInvalid: an image on the reserved host that is not a
	// canonical storage-delivered reference (op-images.invalid/<name>@
	// sha256:<hex>): another spelling of the host (case, a port), or a
	// malformed name or digest. It never runs and is never pulled.
	ReasonImageRefInvalid = "image_ref_invalid"
)

// ContainerSpec is one container of the gateway's workload document
// (AgentWorkloadContainerDTO, same JSON names). Port and CPUMillis are null
// when unset.
type ContainerSpec struct {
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
	// The MCP fields (workload_type "mcp" containers): the router moves the
	// JWT header for them, and PerUser containers get instances on demand.
	// The gateway hashes them into SpecHash.
	WorkloadType string `json:"workload_type"`
	Transport    string `json:"transport"`
	PerUser      bool   `json:"per_user"`
	MaxInstances int    `json:"max_instances"`
	// Volumes are the container's persistent volumes (volumes.go). The
	// gateway hashes their settings and area ids into SpecHash.
	Volumes []VolumeSpec `json:"volumes,omitempty"`
	// VolumeAreaIDs are the definition's live volume areas (its own and,
	// per_user, its users'), as the gateway lists them: a retained volume
	// directory whose area is not among them is deleted (retainPolicy). nil
	// = not listed (an older gateway, or too many): retained directories
	// then go by age only. Not part of SpecHash.
	VolumeAreaIDs []string `json:"volume_area_ids"`
	// Isolation is how the container runs: IsolationContainer (a Docker
	// container; also when unset) or IsolationVM (a VM of the vm backend).
	// The gateway hashes it into SpecHash.
	Isolation string `json:"isolation,omitempty"`
	// Apply is when a new spec hash takes effect: "" at once (a container
	// up or coming up under the old spec restarts), ApplyWhenIdle only in
	// the container's first quiet moment (no call, pin or waiter). Not part
	// of SpecHash.
	Apply string `json:"apply,omitempty"`
}

// ApplyWhenIdle is the Apply value that holds a new spec back until the
// container is quiet: meanwhile it keeps running the old one and its status
// reports switch_pending.
const ApplyWhenIdle = "when_idle"

// isolation is the spec's isolation kind; unset is IsolationContainer.
func (s ContainerSpec) isolation() string {
	if s.Isolation == "" {
		return IsolationContainer
	}
	return s.Isolation
}

// normalizeAgent makes an agent definition what the runtime treats it as: a
// stdio container without a port that is always per-instance. The fields are
// not part of the gateway's hash of an agent definition, so the spec hash
// stays as sent.
func (s *ContainerSpec) normalizeAgent() {
	if s.WorkloadType == WorkloadTypeAgent {
		s.Transport, s.PerUser, s.Port = TransportStdio, true, nil
	}
}

var digestRe = regexp.MustCompile(`@sha256:[0-9a-f]{64}$`)

// repository strips the digest and any tag, then normalises the Docker Hub
// prefixes so "nginx", "library/nginx" and "docker.io/library/nginx" compare
// equal.
func repository(ref string) string {
	ref = strings.TrimSpace(ref)
	if i := strings.IndexByte(ref, '@'); i >= 0 {
		ref = ref[:i]
	}
	if i := strings.LastIndexByte(ref, ':'); i > strings.LastIndexByte(ref, '/') {
		ref = ref[:i]
	}
	ref = strings.ToLower(ref)
	ref = strings.TrimPrefix(ref, "docker.io/")
	ref = strings.TrimPrefix(ref, "library/")
	return ref
}

// ImagePermitted reports whether image may run: it must carry an
// @sha256:<64 hex> digest, and its repository must be in allowed (entries are
// trimmed, blanks ignored) or allowGateway must be on.
func ImagePermitted(image string, allowed []string, allowGateway bool) (bool, string) {
	// The string checked must be the string used: surrounding whitespace is
	// refused (as image_digest_required) rather than trimmed.
	if image != strings.TrimSpace(image) || !digestRe.MatchString(image) {
		return false, ReasonImageDigestRequired
	}
	if allowGateway {
		return true, ""
	}
	repo := repository(image)
	for _, a := range allowed {
		if strings.TrimSpace(a) == "" {
			continue
		}
		if repository(a) == repo {
			return true, ""
		}
	}
	return false, ReasonImageNotAllowed
}

// BuildCreateConfig builds the Engine create config for spec. It only ever
// fills the safe subset: no privileged mode, capabilities, devices, host
// namespaces, Binds, Volumes or Tmpfs; always no-new-privileges, a memory
// limit with swap equal to it, a PIDs limit (pidsLimit, default 512),
// NanoCPUs when cpu_millis is set, and the port published on 127.0.0.1 on an
// ephemeral host port; a stdio container instead gets an open stdin to
// attach to, no port and the log driver "none". mounts are the bind mounts of
// an agent instance's area working copies, already checked by the mount
// policy (Runtime.policyMounts): the only mounts a container ever gets.
func BuildCreateConfig(spec ContainerSpec, network string, pidsLimit int64, mounts []docker.Mount) docker.CreateConfig {
	if pidsLimit <= 0 {
		pidsLimit = DefaultPidsLimit
	}
	mem := int64(spec.MemoryMB) << 20
	cfg := docker.CreateConfig{
		Image: spec.Image,
		Cmd:   append([]string(nil), spec.Args...),
		Env:   buildEnv(spec),
		Labels: map[string]string{
			"op.workload":           "1",
			"op.workload.container": spec.ID,
			"op.workload.spec":      spec.SpecHash,
		},
		HostConfig: docker.HostConfig{
			Memory:      mem,
			MemorySwap:  mem,
			PidsLimit:   pidsLimit,
			SecurityOpt: []string{"no-new-privileges"},
			NetworkMode: network,
		},
	}
	if spec.CPUMillis != nil && *spec.CPUMillis > 0 {
		cfg.HostConfig.NanoCPUs = int64(*spec.CPUMillis) * 1_000_000
	}
	if len(mounts) > 0 {
		cfg.HostConfig.Mounts = append([]docker.Mount(nil), mounts...)
	}
	if isStdio(spec) {
		// A stdio MCP container is reached through Attach only: stdin kept
		// open across attaches, no TTY (the streams stay multiplexed), and
		// no published port even if the spec carries one.
		cfg.OpenStdin, cfg.AttachStdin, cfg.AttachStdout = true, true, true
		cfg.AttachStderr, cfg.StdinOnce, cfg.Tty = false, false, false
		// Its stdout is the JSON-RPC stream (tool results, output derived
		// from per-user credentials): no log driver may write it to the
		// host's disk. Stderr reaches the log hub through an attach.
		cfg.HostConfig.LogConfig = &docker.LogConfig{Type: "none"}
		return cfg
	}
	if spec.Port != nil && *spec.Port > 0 {
		key := fmt.Sprintf("%d/tcp", *spec.Port)
		cfg.ExposedPorts = map[string]struct{}{key: {}}
		cfg.HostConfig.PortBindings = map[string][]docker.PortBinding{
			key: {{HostIP: "127.0.0.1", HostPort: ""}},
		}
	}
	return cfg
}

// buildEnv merges env and secrets (secrets win) into sorted KEY=VALUE pairs.
func buildEnv(spec ContainerSpec) []string {
	m := make(map[string]string, len(spec.Env)+len(spec.Secrets))
	for k, v := range spec.Env {
		m[k] = v
	}
	for k, v := range spec.Secrets {
		m[k] = v
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+m[k])
	}
	return out
}

// redacted is a copy of the spec safe to print: secret values, the registry
// credentials and the volumes' data keys and bearers are replaced.
func (s ContainerSpec) redacted() ContainerSpec {
	if len(s.Secrets) > 0 {
		m := make(map[string]string, len(s.Secrets))
		for k := range s.Secrets {
			m[k] = "[redacted]"
		}
		s.Secrets = m
	}
	if s.RegistryAuth != "" {
		s.RegistryAuth = "[redacted]"
	}
	if len(s.Volumes) > 0 {
		vols := make([]VolumeSpec, len(s.Volumes))
		for i, v := range s.Volumes {
			if v.DEK != "" {
				v.DEK = "[redacted]"
			}
			if v.Secret != "" {
				v.Secret = "[redacted]"
			}
			vols[i] = v
		}
		s.Volumes = vols
	}
	return s
}

type plainSpec ContainerSpec // no methods: avoids recursion in String

// String redacts Secrets and RegistryAuth for %v, %+v and %s.
func (s ContainerSpec) String() string { return fmt.Sprintf("%+v", plainSpec(s.redacted())) }

// GoString redacts Secrets and RegistryAuth for %#v.
func (s ContainerSpec) GoString() string { return fmt.Sprintf("%#v", plainSpec(s.redacted())) }

// LogValue redacts Secrets and RegistryAuth for slog.
func (s ContainerSpec) LogValue() slog.Value { return slog.StringValue(s.String()) }
