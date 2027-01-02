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
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/storeerr"
	"regexp"
	"slices"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

// AgentFeatureWorkloadRole is the feature an agent declares when it can report
// the workload block (which workload kinds the operator allowed on it and
// whether each is available). It is declared unconditionally.
const AgentFeatureWorkloadRole = "workload_role"

// AgentFeatureWorkloadDocker is the feature an agent declares when it can run
// workload containers (the Docker runtime). It is declared unconditionally.
const AgentFeatureWorkloadDocker = "workload_docker"

// AgentFeatureWorkloadVM is the feature an agent declares when it can run
// workload containers in a VM (the vm/qemu backend, agent 0.42.0).
const AgentFeatureWorkloadVM = "workload_vm"

// Effective states of one workload kind on one server.
const (
	WorkloadStateUsable           = "usable"
	WorkloadStateNotEnabled       = "not_enabled"
	WorkloadStateAgentOffline     = "agent_offline"
	WorkloadStateAgentUnsupported = "agent_unsupported"
	WorkloadStateNotAllowed       = "not_allowed"
	WorkloadStateUnavailable      = "unavailable"
)

const maxWorkloadVersionLen = 64

var workloadReasonPattern = regexp.MustCompile(`^[a-z_]{1,64}$`)

// workloadSyncPattern is the shape of a container's sync code
// (sync.final_push_failed).
var workloadSyncPattern = regexp.MustCompile(`^sync\.[a-z_]{1,64}$`)

// workloadHolderServerPattern is the shape of a lease holder's server id the
// agent reports with volume_leased (the agent's own bound and alphabet).
var workloadHolderServerPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,128}$`)

// WorkloadKindCaps is the agent's report for one workload kind: whether the
// operator allowed it on the host and whether it can run right now.
type WorkloadKindCaps struct {
	Allowed   bool   `json:"allowed"`
	Available bool   `json:"available"`
	Reason    string `json:"reason,omitempty"`
	Version   string `json:"version,omitempty"`
	Rootless  bool   `json:"rootless,omitempty"`
}

// WorkloadCaps is the telemetry "workload" block. A kind the agent does not
// report is nil.
type WorkloadCaps struct {
	Native *WorkloadKindCaps `json:"native"`
	Docker *WorkloadKindCaps `json:"docker"`
	QEMU   *WorkloadKindCaps `json:"qemu"`
	// RequireVM is the agent's workload_require_vm: it refuses every container
	// entry that is not vm. Wire key require_vm, read on its own
	// (ParseWorkloadCaps), so a wrong-typed value loses only itself.
	RequireVM bool `json:"-"`
	// Containers is the agent's per-container status, already validated
	// (ParseWorkloadCaps drops an invalid entry on its own).
	Containers []WorkloadContainerStatus `json:"-"`
	// HostCPUBusyNanos is the host's cumulative busy CPU time, the divisor of
	// a container's energy share.
	HostCPUBusyNanos uint64 `json:"-"`
	// DroppedContainers counts the entries ParseWorkloadCaps rejected.
	DroppedContainers int `json:"-"`
	// Images is the agent's status of its storage-delivered images (feature
	// workload_images), already validated (parseWorkloadImages); nil when
	// the sample carries none or a malformed one.
	Images *WorkloadImageReport `json:"-"`
}

// WorkloadImageReport is the image status of a workload host: one entry per
// image reference it holds or uses, the agent-local allowlist verdict
// (workload_docker_allowed_images) per image name, and the Docker image
// store in use ("classic", "containerd", or "" without Docker).
type WorkloadImageReport struct {
	Entries  []WorkloadImageEntry
	Verdicts map[string]bool
	Store    string
}

// WorkloadImageEntry is one image reference on the host: its state (one of
// workloadImageStates) and, for a failure, a stable code ("" when none).
type WorkloadImageEntry struct {
	Image, State, Code string
}

// workloadImageStates are the agent's image states (wlrt/images).
var workloadImageStates = []string{"present", "importing", "preparing", "missing", "failed"}

// workloadImageStores are the Docker image stores the agent reports.
var workloadImageStores = []string{"classic", "containerd"}

// workloadImageCodePattern is the shape of an image entry's code
// (image.import_mismatch).
var workloadImageCodePattern = regexp.MustCompile(`^[a-z]{1,16}\.[a-z_]{1,64}$`)

// maxWorkloadImageEntries bounds the image entries and the verdicts read
// per sample.
const maxWorkloadImageEntries = 256

// workloadImagesWire is the images block, each field decoded on its own
// (parseWorkloadImages), so a wrong-typed one loses only itself.
type workloadImagesWire struct {
	Entries  json.RawMessage `json:"entries"`
	Verdicts json.RawMessage `json:"verdicts"`
	Store    json.RawMessage `json:"store"`
}

type workloadImageEntryWire struct {
	Image string `json:"image"`
	State string `json:"state"`
	Code  string `json:"code"`
}

type workloadImageVerdictWire struct {
	Name    string `json:"name"`
	Allowed bool   `json:"allowed"`
}

// parseWorkloadImages reads the image status. An entry whose image does
// not parse as a storage-delivered reference (routing.ParseImageReference),
// whose state is unknown or whose image repeats is dropped alone, and so is
// a verdict whose name is not an image name (routing.ValidImageName) or
// repeats; a malformed code loses only itself, an unknown store reads as
// none, and a wrong-typed entries, verdicts or store reads as empty. At
// most maxWorkloadImageEntries of each are kept. A block that is not an
// object is none.
func parseWorkloadImages(raw json.RawMessage) *WorkloadImageReport {
	var w workloadImagesWire
	if len(raw) == 0 || string(raw) == "null" || json.Unmarshal(raw, &w) != nil {
		return nil
	}
	out := &WorkloadImageReport{Entries: []WorkloadImageEntry{}, Verdicts: map[string]bool{}}
	var store string
	if json.Unmarshal(w.Store, &store) == nil && slices.Contains(workloadImageStores, store) {
		out.Store = store
	}
	var entries, verdicts []json.RawMessage
	_ = json.Unmarshal(w.Entries, &entries)   // wrong-typed: no entries
	_ = json.Unmarshal(w.Verdicts, &verdicts) // wrong-typed: no verdicts
	out.Entries = parseWorkloadImageEntries(entries)
	out.Verdicts = parseWorkloadImageVerdicts(verdicts)
	return out
}

// parseWorkloadImageEntries reads the entries of an image status (see
// parseWorkloadImages), dropping the ones that do not parse alone.
func parseWorkloadImageEntries(entries []json.RawMessage) []WorkloadImageEntry {
	out := []WorkloadImageEntry{}
	seen := map[string]bool{}
	for _, item := range entries {
		var e workloadImageEntryWire
		if len(out) >= maxWorkloadImageEntries || json.Unmarshal(item, &e) != nil || seen[e.Image] ||
			!slices.Contains(workloadImageStates, e.State) {
			continue
		}
		if _, _, ok := routing.ParseImageReference(e.Image); !ok {
			continue
		}
		seen[e.Image] = true
		if !workloadImageCodePattern.MatchString(e.Code) {
			e.Code = ""
		}
		out = append(out, WorkloadImageEntry(e))
	}
	return out
}

// parseWorkloadImageVerdicts reads the allowlist verdicts of an image
// status (see parseWorkloadImages), dropping the ones that do not parse,
// repeat or are beyond the bound alone.
func parseWorkloadImageVerdicts(verdicts []json.RawMessage) map[string]bool {
	out := map[string]bool{}
	for _, item := range verdicts {
		var v workloadImageVerdictWire
		if len(out) >= maxWorkloadImageEntries || json.Unmarshal(item, &v) != nil || !routing.ValidImageName(v.Name) {
			continue
		}
		if _, dup := out[v.Name]; dup {
			continue
		}
		out[v.Name] = v.Allowed
	}
	return out
}

// workloadReasonVolumeLeased is the agent's reason of a start refused because
// another holder has a volume's lease (wlrt.ReasonVolumeLeased).
const workloadReasonVolumeLeased = "volume_leased"

// Agent-reported container states, in the order of a container's life.
var workloadAgentStates = []string{"stopped", "pulling", "starting", "running", "stopping", "backoff", "start_failed", "crashed", "not_permitted"}

const (
	maxWorkloadContainerEntries = 256
	maxWorkloadContainerIDLen   = 128
	maxWorkloadContainerRefLen  = 256
)

// WorkloadContainerStatus is the agent's report for one container. DockerID
// and CPUNanos feed the energy accounting.
type WorkloadContainerStatus struct {
	ID          string
	State       string
	Reason      string
	Since       time.Time
	Restarts    int
	ExitCode    *int
	ImageDigest string
	DockerID    string
	MemoryBytes uint64
	CPUNanos    uint64
	// Sync is a sync problem of the container's own area set
	// (sync.final_push_failed: a volume's final push is failing, the state
	// stays stopping), "" when none.
	Sync string
	// LeaseHolderServer is, with reason volume_leased, the id of the server
	// holding the volume's lease that refused the start, "" when unknown.
	LeaseHolderServer string
	// Instances are the per-user or per-session instances of the container,
	// with their own cumulative CPU and memory readings (0 = no reading).
	Instances []WorkloadInstanceStatus
	// RunningImage is the image reference the container currently runs,
	// which differs from the document's while a switch waits; "" when it
	// holds no container or the agent does not report it.
	RunningImage string
	// SwitchPending reports a new spec waiting for the container's first
	// quiet moment (apply when_idle): it still runs the old one.
	SwitchPending bool
}

// WorkloadInstanceStatus is one instance of a per-user or agent container as
// the agent reports it: the router's instance key, its agent state and its
// cumulative readings. Instances feed the per-instance energy buckets.
type WorkloadInstanceStatus struct {
	Key         string
	State       string
	MemoryBytes uint64
	CPUNanos    uint64
}

type workloadInstanceWire struct {
	Key         string `json:"key"`
	State       string `json:"state"`
	MemoryBytes uint64 `json:"memory_bytes"`
	CPUNanos    uint64 `json:"cpu_nanos"`
}

type workloadContainerWire struct {
	ID          string `json:"id"`
	State       string `json:"state"`
	Reason      string `json:"reason"`
	Since       string `json:"since"`
	Restarts    int    `json:"restarts"`
	ExitCode    *int   `json:"exit_code"`
	ImageDigest string `json:"image_digest"`
	DockerID    string `json:"docker_id"`
	MemoryBytes uint64 `json:"memory_bytes"`
	CPUNanos    uint64 `json:"cpu_nanos"`
	// Sync and LeaseHolderServer lose only themselves when malformed. The
	// agent's per-container "isolation" echo is not decoded: the gateway
	// derives the effective isolation itself, so nothing would read it, and a
	// wrong-typed echo cannot cost the entry.
	Sync              string `json:"sync"`
	LeaseHolderServer string `json:"lease_holder_server"`
	// Instances is decoded entry by entry (parseWorkloadInstances): one bad
	// instance is dropped, not the container.
	Instances json.RawMessage `json:"instances"`
	// RunningImage loses only itself when overlong or non-printable.
	RunningImage string `json:"running_image"`
	// SwitchPending is decoded on its own (parseWorkloadContainer): a
	// wrong-typed flag reads as false and costs nothing else.
	SwitchPending json.RawMessage `json:"switch_pending"`
}

// workloadInstanceKeyPattern is the shape of a router instance key: 24
// lowercase hex digits (mcpgw.InstanceKey, instanceKeyLen; duplicated here
// because portal does not import mcpgw). Anything else would become its own
// energy series, so a faulty agent cannot grow the energy table with made-up keys.
var workloadInstanceKeyPattern = regexp.MustCompile(`^[0-9a-f]{24}$`)

// maxWorkloadInstanceEntries bounds the instances read per container.
const maxWorkloadInstanceEntries = 512

// parseWorkloadInstances reads a container's instance entries; an entry with
// no key, an overlong or non-printable key, or an unknown state is dropped,
// and so is a repeated key. An unparsable list is none.
func parseWorkloadInstances(raw json.RawMessage) []WorkloadInstanceStatus {
	var entries []json.RawMessage
	if len(raw) == 0 || json.Unmarshal(raw, &entries) != nil {
		return nil
	}
	var out []WorkloadInstanceStatus
	seen := map[string]bool{}
	for _, entry := range entries {
		var w workloadInstanceWire
		if len(out) >= maxWorkloadInstanceEntries || json.Unmarshal(entry, &w) != nil || !workloadInstanceKeyPattern.MatchString(w.Key) ||
			!slices.Contains(workloadAgentStates, w.State) || seen[w.Key] {
			continue
		}
		seen[w.Key] = true
		out = append(out, WorkloadInstanceStatus(w))
	}
	return out
}

// WorkloadInstancesRunning is the number of a container's instances that are
// active: pulling, starting or running. Stopping, stopped, crashed and backoff
// instances do not count. A nil status (not reported) has none.
func WorkloadInstancesRunning(st *WorkloadContainerStatus) int {
	if st == nil {
		return 0
	}
	n := 0
	for _, in := range st.Instances {
		if workloadStateRunning(in.State) {
			n++
		}
	}
	return n
}

// workloadStateRunning is the one definition of a live workload state:
// pulling, starting or running.
func workloadStateRunning(state string) bool {
	switch state {
	case "pulling", "starting", "running":
		return true
	}
	return false
}

// parseWorkloadContainer validates one entry; false drops it.
func parseWorkloadContainer(raw json.RawMessage) (WorkloadContainerStatus, bool) {
	var w workloadContainerWire
	if err := json.Unmarshal(raw, &w); err != nil {
		return WorkloadContainerStatus{}, false
	}
	if w.ID == "" || len(w.ID) > maxWorkloadContainerIDLen || !slices.Contains(workloadAgentStates, w.State) ||
		(w.Reason != "" && !workloadReasonPattern.MatchString(w.Reason)) || w.Restarts < 0 ||
		len(w.ImageDigest) > maxWorkloadContainerRefLen || len(w.DockerID) > maxWorkloadContainerRefLen {
		return WorkloadContainerStatus{}, false
	}
	if !printable(w.ID + w.ImageDigest + w.DockerID) {
		return WorkloadContainerStatus{}, false
	}
	var since time.Time
	if w.Since != "" {
		t, err := time.Parse(time.RFC3339Nano, w.Since)
		if err != nil {
			return WorkloadContainerStatus{}, false
		}
		since = t.UTC()
	}
	st := WorkloadContainerStatus{
		ID: w.ID, State: w.State, Reason: w.Reason, Since: since, Restarts: w.Restarts,
		ExitCode: w.ExitCode, ImageDigest: w.ImageDigest, DockerID: w.DockerID, MemoryBytes: w.MemoryBytes, CPUNanos: w.CPUNanos,
		Instances: parseWorkloadInstances(w.Instances),
	}
	if workloadSyncPattern.MatchString(w.Sync) {
		st.Sync = w.Sync
	}
	if w.Reason == workloadReasonVolumeLeased && workloadHolderServerPattern.MatchString(w.LeaseHolderServer) {
		st.LeaseHolderServer = w.LeaseHolderServer
	}
	if len(w.RunningImage) <= maxWorkloadContainerRefLen && printable(w.RunningImage) {
		st.RunningImage = w.RunningImage
	}
	if len(w.SwitchPending) > 0 {
		_ = json.Unmarshal(w.SwitchPending, &st.SwitchPending)
	}
	return st, true
}

// printable reports whether every rune of v is printable.
func printable(v string) bool {
	for _, r := range v {
		if !unicode.IsPrint(r) {
			return false
		}
	}
	return true
}

// ParseWorkloadCaps parses and validates the block. A malformed block, a
// reason that is not a short lowercase code, or an overlong or non-printable
// version is invalid as a whole: (nil, false).
func ParseWorkloadCaps(raw json.RawMessage) (*WorkloadCaps, bool) {
	var c WorkloadCaps
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, false
	}
	var extra struct {
		Containers       json.RawMessage `json:"containers"`
		HostCPUBusyNanos json.RawMessage `json:"host_cpu_busy_nanos"`
		RequireVM        json.RawMessage `json:"require_vm"`
		Images           json.RawMessage `json:"images"`
	}
	_ = json.Unmarshal(raw, &extra) // the object itself parsed above
	if len(extra.HostCPUBusyNanos) > 0 {
		// A wrong-typed counter loses that field only.
		_ = json.Unmarshal(extra.HostCPUBusyNanos, &c.HostCPUBusyNanos)
	}
	if len(extra.RequireVM) > 0 {
		// A wrong-typed flag reads as false; the rest of the block stands.
		_ = json.Unmarshal(extra.RequireVM, &c.RequireVM)
	}
	// A malformed image status loses only itself.
	c.Images = parseWorkloadImages(extra.Images)
	var entries []json.RawMessage
	if len(extra.Containers) > 0 && string(extra.Containers) != "null" {
		if err := json.Unmarshal(extra.Containers, &entries); err != nil {
			c.DroppedContainers++
		}
	}
	seen := map[string]bool{}
	for i, entry := range entries {
		st, ok := parseWorkloadContainer(entry)
		if i >= maxWorkloadContainerEntries || !ok || seen[st.ID] {
			c.DroppedContainers++
			continue
		}
		seen[st.ID] = true
		c.Containers = append(c.Containers, st)
	}
	for _, k := range []*WorkloadKindCaps{c.Native, c.Docker, c.QEMU} {
		if k == nil {
			continue
		}
		if k.Reason != "" && !workloadReasonPattern.MatchString(k.Reason) {
			return nil, false
		}
		if utf8.RuneCountInString(k.Version) > maxWorkloadVersionLen {
			return nil, false
		}
		if !printable(k.Version) {
			return nil, false
		}
	}
	return &c, true
}

// workloadRuntime holds the agents' latest workload blocks. Unlike the
// persisted capability blocks, an absent block is not "unchanged": it replaces
// the value with nil, so a sample without the block allows nothing.
type workloadRuntime struct {
	mu   sync.RWMutex
	caps map[string]*WorkloadCaps
	// capsAt is when each server's workload block was last noted (the
	// gateway's receive time of its newest sample), also when the sample
	// carried none.
	capsAt map[string]time.Time
	// goneHook is the instance-gone hook (SetWorkloadInstanceGoneHook).
	goneHook func(serverID, containerID string)
	// warnedDropped holds the servers whose rejected container entries were
	// already logged, so a persistent fault is one line, not one per sample.
	warnedDropped map[string]bool
	// routerMu serializes the read-modify-write of a server's router port and
	// token (first-need generation, port change, rotation).
	routerMu sync.Mutex
	// processStart is when this process started: the agents' declarations are
	// unknown until their first samples (workloadRouterHeldPort).
	processStart time.Time
}

// NoteWorkloadCaps replaces the in-memory workload block of serverID; nil
// clears it. The registry keeps its own copy.
func (s *Service) NoteWorkloadCaps(serverID string, caps *WorkloadCaps) {
	s.workload.mu.Lock()
	defer s.workload.mu.Unlock()
	// A container that ran and no longer does (this report against the last
	// one) has lost its instance; the hook breaks the volume leases it held.
	s.runGoneHook(s.workload.goneHook, serverID, goneContainers(s.workload.caps[serverID], caps))
	if s.workload.capsAt == nil {
		s.workload.capsAt = map[string]time.Time{}
	}
	now := time.Now
	if s.clock != nil {
		now = s.clock
	}
	s.workload.capsAt[serverID] = now().UTC()
	if caps == nil || caps.DroppedContainers == 0 {
		delete(s.workload.warnedDropped, serverID)
	} else if !s.workload.warnedDropped[serverID] {
		if s.workload.warnedDropped == nil {
			s.workload.warnedDropped = map[string]bool{}
		}
		s.workload.warnedDropped[serverID] = true
		slog.Warn("workload container entries rejected", "server_id", serverID, "count", caps.DroppedContainers)
	}
	if caps == nil {
		delete(s.workload.caps, serverID)
		return
	}
	if s.workload.caps == nil {
		s.workload.caps = map[string]*WorkloadCaps{}
	}
	s.workload.caps[serverID] = cloneWorkloadCaps(caps)
}

// workloadSampleAt is when serverID's workload block was last noted (the
// receive time of its newest sample); ok is false before its first sample in
// this process.
func (s *Service) workloadSampleAt(serverID string) (at time.Time, ok bool) {
	s.workload.mu.RLock()
	defer s.workload.mu.RUnlock()
	at, ok = s.workload.capsAt[serverID]
	return at, ok
}

// workloadCapsOf returns a copy of the server's workload block, nil when the
// agent's latest sample carried none (or none arrived since this start).
func (s *Service) workloadCapsOf(serverID string) *WorkloadCaps {
	s.workload.mu.RLock()
	defer s.workload.mu.RUnlock()
	return cloneWorkloadCaps(s.workload.caps[serverID])
}

func cloneWorkloadCaps(c *WorkloadCaps) *WorkloadCaps {
	if c == nil {
		return nil
	}
	cp := func(k *WorkloadKindCaps) *WorkloadKindCaps {
		if k == nil {
			return nil
		}
		v := *k
		return &v
	}
	out := &WorkloadCaps{
		Native: cp(c.Native), Docker: cp(c.Docker), QEMU: cp(c.QEMU), RequireVM: c.RequireVM,
		HostCPUBusyNanos: c.HostCPUBusyNanos, DroppedContainers: c.DroppedContainers,
	}
	out.Containers = make([]WorkloadContainerStatus, len(c.Containers))
	for i, st := range c.Containers {
		if st.ExitCode != nil {
			code := *st.ExitCode
			st.ExitCode = &code
		}
		st.Instances = slices.Clone(st.Instances)
		out.Containers[i] = st
	}
	if len(c.Containers) == 0 {
		out.Containers = nil
	}
	if c.Images != nil {
		out.Images = &WorkloadImageReport{Entries: slices.Clone(c.Images.Entries), Verdicts: maps.Clone(c.Images.Verdicts), Store: c.Images.Store}
	}
	return out
}

// workloadAgentState reports, for the effective workload state of server,
// whether its agent is online, whether its feature declaration is known and
// whether it declares workload_role. A nil feature reader counts every agent
// as known without any feature.
func (s *Service) workloadAgentState(ctx context.Context, server routing.AIServer, values map[string]string, settingsOK bool) (online, featuresKnown, hasFeature bool) {
	online = s.agentStatus(ctx, server, values, settingsOK) == "active"
	if s.agentFeatures == nil {
		return online, true, false
	}
	return online, s.agentFeatures.Known(server.ID), s.agentFeatures.Has(server.ID, AgentFeatureWorkloadRole)
}

// WorkloadKindDTO is one workload kind of a server with its effective state.
type WorkloadKindDTO struct {
	Kind       string `json:"kind"`
	Hypervisor string `json:"hypervisor,omitempty"`
	Enabled    bool   `json:"enabled"`
	State      string `json:"state"`
	Reason     string `json:"reason,omitempty"`
	Version    string `json:"version,omitempty"`
	Rootless   bool   `json:"rootless,omitempty"`
	Available  *bool  `json:"available,omitempty"`
}

// workloadKindCapsFor selects the caps entry of a kind (vm maps to qemu).
func workloadKindCapsFor(caps *WorkloadCaps, kind routing.WorkloadKind) *WorkloadKindCaps {
	if caps == nil {
		return nil
	}
	switch kind.Kind {
	case routing.WorkloadKindNative:
		return caps.Native
	case routing.WorkloadKindDocker:
		return caps.Docker
	case routing.WorkloadKindVM:
		if kind.Hypervisor == routing.HypervisorQEMU {
			return caps.QEMU
		}
	}
	return nil
}

// workloadKindStates lists every enabled kind with its effective state, plus
// every kind the agent reports as allowed but that is not enabled (as
// not_enabled, carrying what the agent reported while it is online), in
// canonical order.
//
// An enabled kind is, in precedence: agent_offline (agent not online or its
// declaration unknown), agent_unsupported (no workload_role; for vm also no
// workload_vm, so a pre-0.42 agent's old qemu probe does not read as usable),
// not_allowed (no block or the operator did not allow the kind), unavailable
// (allowed but cannot run, with the reason), else usable.
func workloadKindStates(enabled []routing.WorkloadKind, caps *WorkloadCaps, online, featuresKnown, hasFeature, hasVM bool) []WorkloadKindDTO {
	enabledSet := map[routing.WorkloadKind]bool{}
	for _, k := range enabled {
		enabledSet[k] = true
	}
	canonical := []routing.WorkloadKind{
		{Kind: routing.WorkloadKindNative},
		{Kind: routing.WorkloadKindDocker},
		{Kind: routing.WorkloadKindVM, Hypervisor: routing.HypervisorQEMU},
	}
	out := []WorkloadKindDTO{}
	for _, kind := range canonical {
		kc := workloadKindCapsFor(caps, kind)
		isEnabled := enabledSet[kind]
		if !isEnabled && (kc == nil || !kc.Allowed) {
			continue
		}
		dto := WorkloadKindDTO{Kind: kind.Kind, Hypervisor: kind.Hypervisor, Enabled: isEnabled}
		switch {
		case !isEnabled:
			dto.State = WorkloadStateNotEnabled
			// The in-memory block is never aged out, so an agent that is not
			// online (or whose features are unknown) reports nothing current.
			if online && featuresKnown {
				available := kc.Available
				dto.Available = &available
				dto.Reason, dto.Version, dto.Rootless = kc.Reason, kc.Version, kc.Rootless
			}
		case !online || !featuresKnown:
			dto.State = WorkloadStateAgentOffline
		case !hasFeature, kind.Kind == routing.WorkloadKindVM && !hasVM:
			dto.State = WorkloadStateAgentUnsupported
		case kc == nil || !kc.Allowed:
			dto.State = WorkloadStateNotAllowed
		case !kc.Available:
			dto.State = WorkloadStateUnavailable
			dto.Reason = kc.Reason
		default:
			dto.State = WorkloadStateUsable
			dto.Version, dto.Rootless = kc.Version, kc.Rootless
		}
		out = append(out, dto)
	}
	return out
}

// ServerWorkloadDTO is the workload block of a server carrying the workload
// role: its enabled kinds (and what the agent reports as allowed) with their
// effective states.
type ServerWorkloadDTO struct {
	Kinds []WorkloadKindDTO `json:"kinds"`
	// RouterPort is the port of the agent's container router (the default
	// while none is configured).
	RouterPort int `json:"router_port"`
	// UserAgentsAllowed lets users with the own-agents right create personal
	// agent templates on this server (default false).
	UserAgentsAllowed bool `json:"user_agents_allowed"`
	// IsolationPolicy is the server's workload isolation policy: container
	// (containers allowed, the default) or vm (vm only).
	IsolationPolicy string `json:"isolation_policy"`
	// RequireVM is the agent's own workload_require_vm, as its latest report
	// says (false while the agent is offline or has not reported).
	RequireVM bool `json:"require_vm"`
	// IsolationMismatch is set when the agent's report is current and its
	// require_vm disagrees with the policy (vm only versus containers allowed).
	// The stricter side wins on the agent; this only flags the disagreement.
	IsolationMismatch bool `json:"isolation_mismatch"`
}

// serverWorkloadDTO builds the workload block; nil for a server without the
// workload role.
func (s *Service) serverWorkloadDTO(ctx context.Context, server routing.AIServer, values map[string]string, settingsOK bool) (*ServerWorkloadDTO, error) {
	if !server.HasRole(routing.ServerRoleWorkload) {
		return nil, nil
	}
	enabled, err := s.routes.WorkloadKinds(ctx, server.ID)
	if err != nil {
		return nil, err
	}
	online, featuresKnown, hasFeature := s.workloadAgentState(ctx, server, values, settingsOK)
	caps := s.workloadCapsOf(server.ID)
	hasVM := s.agentFeatures != nil && s.agentFeatures.Has(server.ID, AgentFeatureWorkloadVM)
	dto := &ServerWorkloadDTO{
		Kinds:      workloadKindStates(enabled, caps, online, featuresKnown, hasFeature, hasVM),
		RouterPort: server.EffectiveWorkloadRouterPort(),

		UserAgentsAllowed: server.UserAgentsAllowed,
		IsolationPolicy:   routing.NormalizeWorkloadIsolation(server.WorkloadIsolation),
	}
	// The in-memory block is never aged out, so only an online agent with a
	// known declaration reports a current require_vm (like workloadKindStates).
	if caps != nil && online && featuresKnown {
		dto.RequireVM = caps.RequireVM
		dto.IsolationMismatch = caps.RequireVM != (dto.IsolationPolicy == routing.WorkloadIsolationVM)
	}
	return dto, nil
}

// ListWorkloadServers returns the workload-role servers the caller manages on
// the workload side (system: every server carrying the role).
func (s *Service) ListWorkloadServers(ctx context.Context, principal auth.Token) (ServerListResponse, error) {
	servers, err := s.workloadManagedServers(ctx, principal)
	if err != nil {
		return ServerListResponse{}, err
	}
	values, settingsOK := s.systemSettingsSnapshot(ctx)
	out := make([]ServerDTO, 0, len(servers))
	for _, srv := range servers {
		if !srv.HasRole(routing.ServerRoleWorkload) {
			continue
		}
		dto, err := s.serverDTOWith(ctx, principal, srv, values, settingsOK)
		if err != nil {
			return ServerListResponse{}, err
		}
		out = append(out, dto)
	}
	return ServerListResponse{Data: out}, nil
}

// SetWorkloadKinds replaces the workload kinds of a workload-role server the
// caller manages on the workload side. The module guard answers first (like
// the other module guards); an unknown, role-less or unmanaged server is
// ErrServerNotFound; an invalid set is one of the routing.ErrWorkload* errors.
// Enabling docker while the server's effective router port is already used by
// another port of the server is ErrWorkloadRouterPortInvalid.
func (s *Service) SetWorkloadKinds(ctx context.Context, principal auth.Token, id string, kinds []routing.WorkloadKind) (ServerDTO, error) {
	if err := s.RequireWorkloadModule(ctx); err != nil {
		return ServerDTO{}, err
	}
	server, err := s.authorizeWorkloadServer(ctx, principal, id)
	if err != nil {
		return ServerDTO{}, err
	}
	normalized, err := routing.NormalizeWorkloadKinds(kinds)
	if err != nil {
		return ServerDTO{}, err
	}
	if err := s.checkEnabledWorkloadRouterPort(ctx, server, normalized); err != nil {
		return ServerDTO{}, err
	}
	if err := s.routes.ReplaceWorkloadKinds(ctx, server.ID, kinds); err != nil {
		return ServerDTO{}, err
	}
	// The document carries containers only while docker is enabled, and the
	// router port is open in the access policy only then.
	s.workloadDocumentChanged(server.ID)
	s.reconcilePolicyAsync(server.ID)
	return s.serverDTO(ctx, principal, server)
}

// SetServerUserAgentsAllowed switches the server's user_agents_allowed opt-in
// (personal agent templates) with the workload right on the server. The module
// guard answers first; an unknown, role-less or unmanaged server is
// ErrServerNotFound.
func (s *Service) SetServerUserAgentsAllowed(ctx context.Context, principal auth.Token, id string, allowed bool) (ServerDTO, error) {
	if err := s.RequireWorkloadModule(ctx); err != nil {
		return ServerDTO{}, err
	}
	server, err := s.authorizeWorkloadServer(ctx, principal, id)
	if err != nil {
		return ServerDTO{}, err
	}
	if err := s.routes.SetServerUserAgentsAllowed(ctx, server.ID, allowed); err != nil {
		if errors.Is(err, storeerr.ErrNotFound) {
			return ServerDTO{}, ErrServerNotFound
		}
		return ServerDTO{}, err
	}
	server.UserAgentsAllowed = allowed
	return s.serverDTO(ctx, principal, server)
}

// SetServerWorkloadIsolation sets the server's workload isolation policy
// (container: containers allowed; vm: every definition there runs in a VM)
// with the workload right on the server. The module guard answers first; an
// unknown, role-less or unmanaged server is ErrServerNotFound; any value but
// container or vm is ErrWorkloadIsolationInvalid. The policy changes the
// effective isolation of every definition on the server, so the workload
// document is pushed, after the live instances of each agent definition whose
// effective isolation (and so spec hash) it changes are dropped.
func (s *Service) SetServerWorkloadIsolation(ctx context.Context, principal auth.Token, id, isolation string) (ServerDTO, error) {
	if err := s.RequireWorkloadModule(ctx); err != nil {
		return ServerDTO{}, err
	}
	server, err := s.authorizeWorkloadServer(ctx, principal, id)
	if err != nil {
		return ServerDTO{}, err
	}
	if !routing.ValidWorkloadIsolation(isolation) {
		return ServerDTO{}, ErrWorkloadIsolationInvalid
	}
	drops, listed := s.agentDropChecksOn(ctx, server.ID)
	if err := s.routes.SetServerWorkloadIsolation(ctx, server.ID, isolation); err != nil {
		if errors.Is(err, storeerr.ErrNotFound) {
			return ServerDTO{}, ErrServerNotFound
		}
		return ServerDTO{}, err
	}
	server.WorkloadIsolation = isolation
	s.dropIfChangedAll(ctx, server.ID, drops, listed)
	s.workloadDocumentChanged(server.ID)
	return s.serverDTO(ctx, principal, server)
}
