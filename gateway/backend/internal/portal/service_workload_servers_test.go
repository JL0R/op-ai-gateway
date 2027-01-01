// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"encoding/json"
	"errors"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestWorkloadKindStates(t *testing.T) {
	docker := []routing.WorkloadKind{{Kind: "docker"}}
	dockerCaps := func(k *WorkloadKindCaps) *WorkloadCaps { return &WorkloadCaps{Docker: k} }
	tests := []struct {
		name                    string
		enabled                 []routing.WorkloadKind
		caps                    *WorkloadCaps
		online, known, hasFeatr bool
		want                    []WorkloadKindDTO
	}{
		{
			"usable", docker, dockerCaps(&WorkloadKindCaps{Allowed: true, Available: true, Version: "27.3.1", Rootless: true}), true, true, true,
			[]WorkloadKindDTO{{Kind: "docker", Enabled: true, State: "usable", Version: "27.3.1", Rootless: true}},
		},
		{
			"nil caps is not_allowed", docker, nil, true, true, true,
			[]WorkloadKindDTO{{Kind: "docker", Enabled: true, State: "not_allowed"}},
		},
		{
			"not allowed by the operator", docker, dockerCaps(&WorkloadKindCaps{Allowed: false, Reason: "not_allowed"}), true, true, true,
			[]WorkloadKindDTO{{Kind: "docker", Enabled: true, State: "not_allowed"}},
		},
		{
			"features unknown is offline", docker, dockerCaps(&WorkloadKindCaps{Allowed: true, Available: true}), true, false, true,
			[]WorkloadKindDTO{{Kind: "docker", Enabled: true, State: "agent_offline"}},
		},
		{
			"offline", docker, dockerCaps(&WorkloadKindCaps{Allowed: true, Available: true}), false, true, true,
			[]WorkloadKindDTO{{Kind: "docker", Enabled: true, State: "agent_offline"}},
		},
		{
			"feature missing", docker, dockerCaps(&WorkloadKindCaps{Allowed: true, Available: true}), true, true, false,
			[]WorkloadKindDTO{{Kind: "docker", Enabled: true, State: "agent_unsupported"}},
		},
		{
			"unavailable", docker, dockerCaps(&WorkloadKindCaps{Allowed: true, Reason: "docker_no_access"}), true, true, true,
			[]WorkloadKindDTO{{Kind: "docker", Enabled: true, State: "unavailable", Reason: "docker_no_access"}},
		},
		{
			"enabled without caps, agent offline", docker, nil, false, true, true,
			[]WorkloadKindDTO{{Kind: "docker", Enabled: true, State: "agent_offline"}},
		},
		{
			"enabled without caps, no workload_role", docker, nil, true, true, false,
			[]WorkloadKindDTO{{Kind: "docker", Enabled: true, State: "agent_unsupported"}},
		},
		{
			"allowed but not enabled", nil, &WorkloadCaps{QEMU: &WorkloadKindCaps{Allowed: true, Reason: "kvm_missing"}}, true, true, true,
			[]WorkloadKindDTO{{Kind: "vm", Hypervisor: "qemu", Enabled: false, State: "not_enabled", Available: boolPtr(false), Reason: "kvm_missing"}},
		},
		{
			"allowed but not enabled, agent offline hides the stale probe data", nil, &WorkloadCaps{Docker: &WorkloadKindCaps{Allowed: true, Available: true, Version: "27.3.1", Rootless: true, Reason: "docker_no_access"}}, false, true, true,
			[]WorkloadKindDTO{{Kind: "docker", State: "not_enabled"}},
		},
		{
			"allowed but not enabled, features unknown hides the stale probe data", nil, &WorkloadCaps{Docker: &WorkloadKindCaps{Allowed: true, Available: true, Version: "27.3.1"}}, true, false, true,
			[]WorkloadKindDTO{{Kind: "docker", State: "not_enabled"}},
		},
		{
			"not enabled and not allowed is not listed", nil, &WorkloadCaps{Native: &WorkloadKindCaps{Allowed: false}}, true, true, true,
			[]WorkloadKindDTO{},
		},
		{
			"canonical order",
			[]routing.WorkloadKind{{Kind: "vm", Hypervisor: "qemu"}, {Kind: "native"}},
			&WorkloadCaps{Docker: &WorkloadKindCaps{Allowed: true, Available: true, Version: "1"}}, true, true, true,
			[]WorkloadKindDTO{
				{Kind: "native", Enabled: true, State: "not_allowed"},
				{Kind: "docker", State: "not_enabled", Available: boolPtr(true), Version: "1"},
				{Kind: "vm", Hypervisor: "qemu", Enabled: true, State: "not_allowed"},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := workloadKindStates(tt.enabled, tt.caps, tt.online, tt.known, tt.hasFeatr, true)
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}

// An agent without workload_vm (one older than 0.42.0, which ran the old qemu
// probe) shows the vm kind as agent_unsupported, as every vm definition on it
// reads; the docker kind is not affected.
func TestWorkloadKindStatesVMNeedsWorkloadVM(t *testing.T) {
	enabled := []routing.WorkloadKind{{Kind: "docker"}, {Kind: "vm", Hypervisor: "qemu"}}
	caps := &WorkloadCaps{Docker: &WorkloadKindCaps{Allowed: true, Available: true}, QEMU: &WorkloadKindCaps{Allowed: true, Available: true}}
	got := workloadKindStates(enabled, caps, true, true, true, false)
	want := []WorkloadKindDTO{
		{Kind: "docker", Enabled: true, State: "usable"},
		{Kind: "vm", Hypervisor: "qemu", Enabled: true, State: "agent_unsupported"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestParseWorkloadCaps(t *testing.T) {
	caps, ok := ParseWorkloadCaps(json.RawMessage(`{"docker":{"allowed":true,"available":true,"version":"27.3.1","rootless":true},"qemu":{"allowed":true,"available":false,"reason":"kvm_missing"}}`))
	if !ok || caps.Native != nil || caps.Docker == nil || !caps.Docker.Rootless || caps.QEMU == nil || caps.QEMU.Reason != "kvm_missing" {
		t.Fatalf("valid block: ok=%v caps=%+v", ok, caps)
	}
	for name, raw := range map[string]string{
		"path reason":  `{"docker":{"allowed":true,"reason":"/var/run/docker.sock"}}`,
		"long version": `{"docker":{"allowed":true,"version":"` + strings.Repeat("1", 65) + `"}}`,
		"control char": `{"docker":{"allowed":true,"version":"1\u0000"}}`,
		"not object":   `"x"`,
	} {
		if got, ok := ParseWorkloadCaps(json.RawMessage(raw)); ok || got != nil {
			t.Errorf("%s: ok=%v caps=%+v, want invalid", name, ok, got)
		}
	}
}

func TestNoteWorkloadCapsReplacesAndClears(t *testing.T) {
	svc := &Service{}
	in := &WorkloadCaps{Docker: &WorkloadKindCaps{Allowed: true}}
	svc.NoteWorkloadCaps("s1", in)
	in.Docker.Allowed = false // the registry holds its own copy
	if got := svc.workloadCapsOf("s1"); got == nil || !got.Docker.Allowed {
		t.Fatalf("stored = %+v", got)
	}
	svc.NoteWorkloadCaps("s1", &WorkloadCaps{Native: &WorkloadKindCaps{Allowed: true}})
	if got := svc.workloadCapsOf("s1"); got.Docker != nil || got.Native == nil {
		t.Fatalf("not replaced: %+v", got)
	}
	svc.NoteWorkloadCaps("s1", nil)
	if got := svc.workloadCapsOf("s1"); got != nil {
		t.Fatalf("not cleared: %+v", got)
	}
}

func TestWorkloadAgentState(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	reader := fakeAgentPresenceReader{reporting: map[string]bool{"on": true}}
	svc, _ := newAgentStatusTestService(t, now, reader)
	ctx := context.Background()
	on, off := routing.AIServer{ID: "on"}, routing.AIServer{ID: "off"}

	svc.agentFeatures = fakeAgentFeatures{"on": {AgentFeatureWorkloadRole}, "off": {}}
	if o, k, h := svc.workloadAgentState(ctx, on, nil, false); !o || !k || !h {
		t.Fatalf("on = %v %v %v", o, k, h)
	}
	if o, k, h := svc.workloadAgentState(ctx, off, nil, false); o || !k || h {
		t.Fatalf("off = %v %v %v", o, k, h)
	}
	if o, k, h := svc.workloadAgentState(ctx, routing.AIServer{ID: "new"}, nil, false); o || k || h {
		t.Fatalf("unknown = %v %v %v", o, k, h)
	}
	svc.agentFeatures = nil
	if o, k, h := svc.workloadAgentState(ctx, on, nil, false); !o || !k || h {
		t.Fatalf("nil reader = %v %v %v", o, k, h)
	}
}

func kindsOf(dto ServerDTO) []string {
	var out []string
	if dto.Workload != nil {
		for _, k := range dto.Workload.Kinds {
			out = append(out, k.Kind)
		}
	}
	return out
}

func TestServerDTOWorkloadBlock(t *testing.T) {
	f := newAccessFixture(t)
	_, _, _, wl, aiWl := addWorkloadFixture(t, f)
	s, ctx := f.e.svc, f.e.ctx
	s.agentFeatures = fakeAgentFeatures{wl.ID: {AgentFeatureWorkloadRole}}

	dto, err := s.serverDTO(ctx, f.system, f.ai)
	if err != nil || dto.Workload != nil {
		t.Fatalf("ai-only: workload=%+v err=%v, want nil", dto.Workload, err)
	}
	if err := f.e.routes.ReplaceWorkloadKinds(ctx, wl.ID, []routing.WorkloadKind{{Kind: "docker"}}); err != nil {
		t.Fatal(err)
	}
	dto, err = s.serverDTO(ctx, f.system, wl)
	if err != nil {
		t.Fatal(err)
	}
	if dto.Workload == nil || len(dto.Workload.Kinds) != 1 || dto.Workload.Kinds[0].Kind != "docker" || !dto.Workload.Kinds[0].Enabled {
		t.Fatalf("workload = %+v", dto.Workload)
	}
	if !slices.Contains(dto.Roles, routing.ServerRoleWorkload) {
		t.Fatalf("roles = %v, want workload", dto.Roles)
	}
	// A dual-role server carries the block next to ai; no kinds is an empty list.
	dto, err = s.serverDTO(ctx, f.system, aiWl)
	if err != nil || dto.Workload == nil || dto.Workload.Kinds == nil || len(dto.Workload.Kinds) != 0 {
		t.Fatalf("dual no kinds: %+v err=%v", dto.Workload, err)
	}
}

func TestListWorkloadServers(t *testing.T) {
	f := newAccessFixture(t)
	wlCM, wlServerCM, _, wl, aiWl := addWorkloadFixture(t, f)
	s, ctx := f.e.svc, f.e.ctx
	for name, tc := range map[string]struct {
		p    auth.Token
		want []string
	}{
		"system":   {f.system, []string{wl.ID, aiWl.ID}},
		"owner":    {f.owner, []string{wl.ID, aiWl.ID}},
		"wlCM":     {wlCM, []string{wl.ID, aiWl.ID}},
		"wlSrvCM":  {wlServerCM, []string{wl.ID, aiWl.ID}},
		"aiCM":     {f.aiCM, nil},
		"stCM":     {f.stCM, nil},
		"stranger": {f.stranger, nil},
	} {
		got := listOf(t)(s.ListWorkloadServers(ctx, tc.p))
		if len(got) != len(tc.want) {
			t.Fatalf("%s lists %v, want %v", name, got, tc.want)
		}
		for _, id := range tc.want {
			if !got[id] {
				t.Fatalf("%s lists %v, want %v", name, got, tc.want)
			}
		}
	}
}

func TestSetWorkloadKinds(t *testing.T) {
	f := newAccessFixture(t)
	wlCM, _, aiCM, wl, aiWl := addWorkloadFixture(t, f)
	s, ctx := f.e.svc, f.e.ctx
	docker := []routing.WorkloadKind{{Kind: "docker"}}

	dto, err := s.SetWorkloadKinds(ctx, wlCM, wl.ID, []routing.WorkloadKind{{Kind: "vm", Hypervisor: "qemu"}, {Kind: "docker"}})
	if err != nil {
		t.Fatal(err)
	}
	if got := kindsOf(dto); !slices.Equal(got, []string{"docker", "vm"}) {
		t.Fatalf("kinds = %v, want [docker vm]", got)
	}
	if _, err := s.SetWorkloadKinds(ctx, wlCM, wl.ID, []routing.WorkloadKind{{Kind: "vm"}}); !errors.Is(err, routing.ErrWorkloadHypervisorRequired) {
		t.Fatalf("vm without hypervisor = %v", err)
	}
	stored, _ := f.e.routes.WorkloadKinds(ctx, wl.ID)
	if len(stored) != 2 {
		t.Fatalf("a rejected set changed the stored kinds: %v", stored)
	}
	for name, p := range map[string]auth.Token{"stranger": f.stranger, "stCM": f.stCM} {
		if _, err := s.SetWorkloadKinds(ctx, p, wl.ID, docker); !errors.Is(err, ErrServerNotFound) {
			t.Fatalf("%s = %v, want ErrServerNotFound", name, err)
		}
	}
	// Review focus 4: the AI right does not reach the workload side of a dual-role server.
	if _, err := s.SetWorkloadKinds(ctx, aiCM, aiWl.ID, docker); !errors.Is(err, ErrServerNotFound) {
		t.Fatalf("AI-only caller on a dual server = %v, want ErrServerNotFound", err)
	}
	// A server without the workload role is not found, even for system scope.
	if _, err := s.SetWorkloadKinds(ctx, f.system, f.ai.ID, docker); !errors.Is(err, ErrServerNotFound) {
		t.Fatalf("ai-only server = %v, want ErrServerNotFound", err)
	}
	setWorkloadModule(t, s, false)
	if _, err := s.SetWorkloadKinds(ctx, wlCM, wl.ID, docker); !errors.Is(err, ErrWorkloadModuleDisabled) {
		t.Fatalf("module off = %v, want ErrWorkloadModuleDisabled", err)
	}
}

func TestDeleteServerClearsWorkloadCaps(t *testing.T) {
	f := newAccessFixture(t)
	_, _, _, wl, _ := addWorkloadFixture(t, f)
	s, ctx := f.e.svc, f.e.ctx
	s.NoteWorkloadCaps(wl.ID, &WorkloadCaps{Docker: &WorkloadKindCaps{Allowed: true}})
	if _, err := s.DeleteServer(ctx, f.system, wl.ID, false); err != nil {
		t.Fatal(err)
	}
	if got := s.workloadCapsOf(wl.ID); got != nil {
		t.Fatalf("caps survive the delete: %+v", got)
	}
}

func TestParseWorkloadCapsContainersDropsInvalidEntryOnly(t *testing.T) {
	long := strings.Repeat("a", 129)
	raw := `{"docker":{"allowed":true,"available":true},"host_cpu_busy_nanos":987654321,"containers":[
		{"id":"ctr_ok","state":"running","reason":"","since":"2026-12-18T10:00:00Z","restarts":1,"exit_code":0,"image_digest":"sha256:abc","docker_id":"d0c","memory_bytes":1024,"cpu_nanos":55},
		{"id":"ctr_badstate","state":"flying"},
		{"id":"ctr_badreason","state":"crashed","reason":"/etc/passwd"},
		{"id":"","state":"running"},
		{"id":"` + long + `","state":"running"},
		{"id":"ctr_neg","state":"running","restarts":-1},
		{"id":"ctr_badsince","state":"running","since":"yesterday"},
		"junk",
		{"id":"ctr_ok","state":"stopped"},
		{"id":"ctr_two","state":"backoff","reason":"exited","exit_code":2}]}`
	caps, ok := ParseWorkloadCaps(json.RawMessage(raw))
	if !ok || caps.Docker == nil {
		t.Fatalf("block rejected as a whole: ok=%v", ok)
	}
	if len(caps.Containers) != 2 || caps.Containers[0].ID != "ctr_ok" || caps.Containers[1].ID != "ctr_two" || caps.DroppedContainers != 8 {
		t.Fatalf("containers = %+v dropped=%d", caps.Containers, caps.DroppedContainers)
	}
	first := caps.Containers[0]
	if first.DockerID != "d0c" || first.CPUNanos != 55 || first.MemoryBytes != 1024 || first.ImageDigest != "sha256:abc" || first.ExitCode == nil || *first.ExitCode != 0 || first.Since.IsZero() {
		t.Fatalf("fields lost: %+v", first)
	}
	if caps.HostCPUBusyNanos != 987654321 {
		t.Fatalf("host busy = %d", caps.HostCPUBusyNanos)
	}
	if cp := cloneWorkloadCaps(caps); cp.HostCPUBusyNanos != caps.HostCPUBusyNanos || len(cp.Containers) != 2 || cp.Containers[0].DockerID != "d0c" || cp.Containers[0].ExitCode == caps.Containers[0].ExitCode {
		t.Fatalf("clone = %+v", cp)
	}

	var many strings.Builder
	many.WriteString(`{"containers":[`)
	for i := range 300 {
		if i > 0 {
			many.WriteString(",")
		}
		many.WriteString(`{"id":"c` + strconv.Itoa(i) + `","state":"stopped"}`)
	}
	many.WriteString(`]}`)
	if capped, ok := ParseWorkloadCaps(json.RawMessage(many.String())); !ok || len(capped.Containers) != 256 || capped.DroppedContainers != 44 {
		t.Fatalf("cap: ok=%v n=%d dropped=%d", ok, len(capped.Containers), capped.DroppedContainers)
	}
}

func TestParseWorkloadCapsWrongTypedBusyKeepsContainers(t *testing.T) {
	for _, busy := range []string{`"lots"`, `-1`, `1.5`, `[1]`} {
		caps, ok := ParseWorkloadCaps(json.RawMessage(`{"host_cpu_busy_nanos":` + busy + `,"containers":[{"id":"c1","state":"running"}]}`))
		if !ok || caps.HostCPUBusyNanos != 0 || len(caps.Containers) != 1 || caps.DroppedContainers != 0 {
			t.Fatalf("busy %s: ok=%v caps=%+v", busy, ok, caps)
		}
	}
	caps, ok := ParseWorkloadCaps(json.RawMessage(`{"host_cpu_busy_nanos":7,"containers":"nope"}`))
	if !ok || caps.HostCPUBusyNanos != 7 || len(caps.Containers) != 0 || caps.DroppedContainers != 1 {
		t.Fatalf("bad list: ok=%v caps=%+v", ok, caps)
	}
}

// TestParseWorkloadCapsInstances: a container's instance entries carry their
// key, state and cumulative readings; a bad or repeated entry is dropped on
// its own and the clone does not share the slice.
func TestParseWorkloadCapsInstances(t *testing.T) {
	raw := `{"containers":[{"id":"ctr_agent","state":"stopped","instances":[
		{"key":"aaaaaaaaaaaaaaaaaaaaaaaa","state":"running","last_used":"2026-12-20T10:00:00Z","cpu_nanos":7000000000,"memory_bytes":4096},
		{"key":"bbbbbbbbbbbbbbbbbbbbbbbb","state":"stopped"},
		{"key":"","state":"running"},
		{"key":"cddddddddddddddddddddddd","state":"flying"},
		{"key":"aaaaaaaaaaaaaaaaaaaaaaaa","state":"running","cpu_nanos":1},
		{"key":"AAAAAAAAAAAAAAAAAAAAAAAA","state":"running"},{"key":"ccccccccccccccccccccccc","state":"running"},{"key":"ccccccccccccccccccccccccc","state":"running"},
		{"key":"ccccccccccccccccccccccc/","state":"running"},{"key":"ccccccccccccccccccccccc ","state":"running"},{"key":"ccccccccccccccccccccccc|","state":"running"},
		"junk"]}]}`
	caps, ok := ParseWorkloadCaps(json.RawMessage(raw))
	if !ok || len(caps.Containers) != 1 {
		t.Fatalf("caps = %+v, ok=%v", caps, ok)
	}
	got := caps.Containers[0].Instances
	want := []WorkloadInstanceStatus{{Key: "aaaaaaaaaaaaaaaaaaaaaaaa", State: "running", CPUNanos: 7000000000, MemoryBytes: 4096}, {Key: "bbbbbbbbbbbbbbbbbbbbbbbb", State: "stopped"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("instances = %+v, want %+v", got, want)
	}
	cp := cloneWorkloadCaps(caps)
	cp.Containers[0].Instances[0].CPUNanos = 1
	if caps.Containers[0].Instances[0].CPUNanos != 7000000000 {
		t.Fatal("the clone shares the instance slice")
	}
}

// TestParseWorkloadCapsSyncAndLeaseHolder: a container's sync code and, with
// reason volume_leased, its lease holder's server id are kept; a malformed
// value loses that field only, and a holder with another reason is dropped.
func TestParseWorkloadCapsSyncAndLeaseHolder(t *testing.T) {
	raw := `{"containers":[
		{"id":"c_sync","state":"stopping","reason":"image_not_allowed","sync":"sync.final_push_failed"},
		{"id":"c_leased","state":"backoff","reason":"volume_leased","lease_holder_server":"srv_0123abcd"},
		{"id":"c_badsync","state":"stopping","sync":"/var/lib/x"},
		{"id":"c_badholder","state":"backoff","reason":"volume_leased","lease_holder_server":"srv/u1"},
		{"id":"c_otherreason","state":"backoff","reason":"exited","lease_holder_server":"srv_0123abcd"}]}`
	caps, ok := ParseWorkloadCaps(json.RawMessage(raw))
	if !ok || len(caps.Containers) != 5 || caps.DroppedContainers != 0 {
		t.Fatalf("caps = %+v, ok=%v", caps, ok)
	}
	want := []struct{ sync, holder string }{
		{"sync.final_push_failed", ""}, {"", "srv_0123abcd"}, {"", ""}, {"", ""}, {"", ""},
	}
	for i, w := range want {
		if st := caps.Containers[i]; st.Sync != w.sync || st.LeaseHolderServer != w.holder {
			t.Errorf("%s: sync=%q holder=%q, want %q %q", st.ID, st.Sync, st.LeaseHolderServer, w.sync, w.holder)
		}
	}
}

func TestSetServerWorkloadIsolation(t *testing.T) {
	f := newAccessFixture(t)
	wlCM, _, aiCM, wl, aiWl := addWorkloadFixture(t, f)
	s, ctx := f.e.svc, f.e.ctx
	var changed []string
	s.SetWorkloadContainerDocumentChangedHook(func(id string) { changed = append(changed, id) })

	dto, err := s.SetServerWorkloadIsolation(ctx, wlCM, wl.ID, "vm")
	if err != nil || dto.Workload == nil || dto.Workload.IsolationPolicy != "vm" {
		t.Fatalf("manager: %+v %v, want policy vm in the workload block", dto.Workload, err)
	}
	if srv, _ := f.e.routes.AIServerByID(ctx, wl.ID); srv.WorkloadIsolation != "vm" {
		t.Fatalf("stored policy = %q, want vm", srv.WorkloadIsolation)
	}
	if !slices.Equal(changed, []string{wl.ID}) {
		t.Fatalf("document hook = %v, want [%s]", changed, wl.ID)
	}
	changed = nil
	for name, p := range map[string]auth.Token{"stranger": f.stranger, "stCM": f.stCM, "aiCM": aiCM} {
		if _, err := s.SetServerWorkloadIsolation(ctx, p, wl.ID, "container"); !errors.Is(err, ErrServerNotFound) {
			t.Fatalf("%s = %v, want ErrServerNotFound", name, err)
		}
	}
	if _, err := s.SetServerWorkloadIsolation(ctx, aiCM, aiWl.ID, "vm"); !errors.Is(err, ErrServerNotFound) {
		t.Fatalf("AI-only caller on a dual server = %v, want ErrServerNotFound", err)
	}
	if _, err := s.SetServerWorkloadIsolation(ctx, f.system, f.ai.ID, "vm"); !errors.Is(err, ErrServerNotFound) {
		t.Fatalf("ai-only server = %v, want ErrServerNotFound", err)
	}
	for _, bad := range []string{"x", "", "VM", "vm_only"} {
		if _, err := s.SetServerWorkloadIsolation(ctx, wlCM, wl.ID, bad); !errors.Is(err, ErrWorkloadIsolationInvalid) {
			t.Fatalf("isolation %q = %v, want ErrWorkloadIsolationInvalid", bad, err)
		}
	}
	if srv, _ := f.e.routes.AIServerByID(ctx, wl.ID); srv.WorkloadIsolation != "vm" || len(changed) != 0 {
		t.Fatalf("a refused write changed something: policy %q, hook %v", srv.WorkloadIsolation, changed)
	}
	if dto, err = s.SetServerWorkloadIsolation(ctx, f.owner, wl.ID, "container"); err != nil || dto.Workload.IsolationPolicy != "container" {
		t.Fatalf("owner back to container: %+v %v", dto.Workload, err)
	}
	setWorkloadModule(t, s, false)
	if _, err := s.SetServerWorkloadIsolation(ctx, wlCM, wl.ID, "vm"); !errors.Is(err, ErrWorkloadModuleDisabled) {
		t.Fatalf("module off = %v, want ErrWorkloadModuleDisabled", err)
	}
}

func TestServerWorkloadIsolationMismatch(t *testing.T) {
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	reader := fakeAgentPresenceReader{reporting: map[string]bool{}}
	svc, routes := newAgentStatusTestService(t, now, reader)
	ctx := context.Background()
	tests := []struct {
		name         string
		policy       string
		online       bool
		caps         *WorkloadCaps
		wantPolicy   string
		wantRequire  bool
		wantMismatch bool
	}{
		{"container policy, agent requires vm", "container", true, &WorkloadCaps{RequireVM: true}, "container", true, true},
		{"vm policy, agent requires vm", "vm", true, &WorkloadCaps{RequireVM: true}, "vm", true, false},
		{"vm policy, agent does not require vm", "vm", true, &WorkloadCaps{}, "vm", false, true},
		{"container policy, agent does not require vm", "container", true, &WorkloadCaps{}, "container", false, false},
		{"caps unknown", "vm", true, nil, "vm", false, false},
		{"agent offline keeps its stale report out", "container", false, &WorkloadCaps{RequireVM: true}, "container", false, false},
		{"unset policy reads as container", "", true, &WorkloadCaps{}, "container", false, false},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			id := "srv_m" + strconv.Itoa(i)
			srv := routing.AIServer{ID: id, Name: id, Domain: id + ".example.test", Status: routing.ServerStatusActive, Roles: []string{routing.ServerRoleWorkload}, CreatedAt: now, UpdatedAt: now}
			if err := routes.CreateAIServer(ctx, srv); err != nil {
				t.Fatal(err)
			}
			if tt.policy != "" {
				if err := routes.SetServerWorkloadIsolation(ctx, id, tt.policy); err != nil {
					t.Fatal(err)
				}
			}
			srv, err := routes.AIServerByID(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			reader.reporting[id] = tt.online
			svc.agentFeatures = fakeAgentFeatures{id: {AgentFeatureWorkloadRole}}
			svc.NoteWorkloadCaps(id, tt.caps)
			dto, err := svc.serverWorkloadDTO(ctx, srv, nil, false)
			if err != nil || dto == nil {
				t.Fatalf("dto = %+v %v", dto, err)
			}
			if dto.IsolationPolicy != tt.wantPolicy || dto.RequireVM != tt.wantRequire || dto.IsolationMismatch != tt.wantMismatch {
				t.Fatalf("policy %q require_vm %v mismatch %v, want %q %v %v", dto.IsolationPolicy, dto.RequireVM, dto.IsolationMismatch, tt.wantPolicy, tt.wantRequire, tt.wantMismatch)
			}
		})
	}
}

func TestParseWorkloadCapsRequireVM(t *testing.T) {
	caps, ok := ParseWorkloadCaps(json.RawMessage(`{"docker":{"allowed":true,"available":true},"require_vm":true}`))
	if !ok || !caps.RequireVM || caps.Docker == nil {
		t.Fatalf("require_vm true: ok=%v caps=%+v", ok, caps)
	}
	if cp := cloneWorkloadCaps(caps); !cp.RequireVM {
		t.Fatal("cloneWorkloadCaps dropped RequireVM")
	}
	caps, ok = ParseWorkloadCaps(json.RawMessage(`{"docker":{"allowed":true,"available":true},"qemu":{"allowed":true},"require_vm":"yes","containers":[{"id":"ctr_1","state":"running"}]}`))
	if !ok || caps.RequireVM || caps.Docker == nil || !caps.Docker.Available || caps.QEMU == nil || len(caps.Containers) != 1 {
		t.Fatalf("wrong-typed require_vm: ok=%v caps=%+v, want the block parsed and RequireVM false", ok, caps)
	}
	if caps, ok = ParseWorkloadCaps(json.RawMessage(`{"docker":{"allowed":true}}`)); !ok || caps.RequireVM {
		t.Fatalf("absent require_vm: ok=%v caps=%+v", ok, caps)
	}
}

// The agent's isolation echo is not decoded, so no value of it costs an entry.
func TestParseWorkloadContainerIgnoresIsolationEcho(t *testing.T) {
	raw := `{"containers":[
		{"id":"c_vm","state":"running","isolation":"vm"},
		{"id":"c_ctr","state":"running","isolation":"container"},
		{"id":"c_none","state":"running"},
		{"id":"c_bad","state":"running","isolation":"x"},
		{"id":"c_typed","state":"running","isolation":7}]}`
	caps, ok := ParseWorkloadCaps(json.RawMessage(raw))
	if !ok || len(caps.Containers) != 5 || caps.DroppedContainers != 0 {
		t.Fatalf("caps = %+v, ok=%v, want every entry kept", caps, ok)
	}
}

func TestWorkloadInstancesRunning(t *testing.T) {
	inst := func(states ...string) *WorkloadContainerStatus {
		st := &WorkloadContainerStatus{}
		for _, s := range states {
			st.Instances = append(st.Instances, WorkloadInstanceStatus{State: s})
		}
		return st
	}
	for _, tc := range []struct {
		name string
		st   *WorkloadContainerStatus
		want int
	}{
		{"nil status", nil, 0},
		{"no instances", inst(), 0},
		{"only active states count", inst("running", "starting", "pulling", "stopping", "stopped", "crashed", "backoff"), 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := WorkloadInstancesRunning(tc.st); got != tc.want {
				t.Fatalf("WorkloadInstancesRunning = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestLiveContainerInstances(t *testing.T) {
	inst := func(states ...string) *WorkloadContainerStatus {
		st := &WorkloadContainerStatus{State: "running"}
		for _, s := range states {
			st.Instances = append(st.Instances, WorkloadInstanceStatus{State: s})
		}
		return st
	}
	for _, tc := range []struct {
		name string
		st   *WorkloadContainerStatus
		want int
	}{
		{"nil", nil, 0},
		{"instanced mixed states", inst("running", "starting", "pulling", "stopped", "crashed"), 3},
		{"non-instanced running", &WorkloadContainerStatus{State: "running"}, 1},
		{"non-instanced stopped", &WorkloadContainerStatus{State: "stopped"}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := liveContainerInstances(tc.st); got != tc.want {
				t.Fatalf("liveContainerInstances = %d, want %d", got, tc.want)
			}
		})
	}
}

// TestParseWorkloadCapsImages: the image status keeps the valid entries and
// verdicts; an invalid reference, an unknown state, a repeated image and a
// bad verdict name are each dropped alone, and the running image of a
// container is read.
func TestParseWorkloadCapsImages(t *testing.T) {
	ref := func(c string) string { return routing.ImageReference("agent-codex", "sha256:"+strings.Repeat(c, 64)) }
	raw := `{"docker":{"allowed":true,"available":true},
		"containers":[{"id":"ctr_1","state":"running","running_image":"` + ref("a") + `"}],
		"images":{"store":"containerd","entries":[
			{"image":"` + ref("a") + `","state":"present"},
			{"image":"` + ref("b") + `","state":"failed","code":"image.import_mismatch"},
			{"image":"registry.example.test/app@sha256:` + strings.Repeat("c", 64) + `","state":"present"},
			{"image":"op-images.invalid/Bad@sha256:` + strings.Repeat("c", 64) + `","state":"present"},
			{"image":"` + ref("d") + `","state":"flying"},
			{"image":"` + ref("a") + `","state":"missing"},
			{"image":"` + ref("e") + `","state":"importing","code":"/etc/passwd"},
			"junk",
			{"image":"` + ref("f") + `","state":"preparing"}],
		"verdicts":[{"name":"agent-codex","allowed":true},{"name":"Bad Name","allowed":true},{"name":"other","allowed":false},{"name":"agent-codex","allowed":false},7]}}`
	caps, ok := ParseWorkloadCaps(json.RawMessage(raw))
	if !ok || caps.Images == nil {
		t.Fatalf("caps = %+v ok=%v", caps, ok)
	}
	want := []WorkloadImageEntry{
		{Image: ref("a"), State: "present"},
		{Image: ref("b"), State: "failed", Code: "image.import_mismatch"},
		{Image: ref("e"), State: "importing"},
		{Image: ref("f"), State: "preparing"},
	}
	if !reflect.DeepEqual(caps.Images.Entries, want) {
		t.Fatalf("entries = %+v", caps.Images.Entries)
	}
	if !reflect.DeepEqual(caps.Images.Verdicts, map[string]bool{"agent-codex": true, "other": false}) {
		t.Fatalf("verdicts = %+v", caps.Images.Verdicts)
	}
	if caps.Images.Store != "containerd" {
		t.Fatalf("store = %q", caps.Images.Store)
	}
	if len(caps.Containers) != 1 || caps.Containers[0].RunningImage != ref("a") {
		t.Fatalf("containers = %+v", caps.Containers)
	}
	cp := cloneWorkloadCaps(caps)
	if !reflect.DeepEqual(cp.Images, caps.Images) || cp.Images == caps.Images {
		t.Fatalf("clone = %+v", cp.Images)
	}
	cp.Images.Verdicts["other"] = true
	cp.Images.Entries[0].State = "missing"
	if caps.Images.Verdicts["other"] || caps.Images.Entries[0].State != "present" {
		t.Fatal("the clone shares the image status")
	}

	// An unknown store reads as none; a wrong-typed block loses only itself;
	// no block is nil.
	if caps, ok := ParseWorkloadCaps(json.RawMessage(`{"images":{"store":"zfs","entries":[],"verdicts":[]}}`)); !ok || caps.Images == nil || caps.Images.Store != "" {
		t.Fatalf("unknown store: %+v ok=%v", caps, ok)
	}
	if caps, ok := ParseWorkloadCaps(json.RawMessage(`{"docker":{"allowed":true},"images":"nope","containers":[{"id":"c1","state":"running"}]}`)); !ok || caps.Images != nil || len(caps.Containers) != 1 {
		t.Fatalf("wrong-typed images: %+v ok=%v", caps, ok)
	}
	if caps, ok := ParseWorkloadCaps(json.RawMessage(`{"docker":{"allowed":true}}`)); !ok || caps.Images != nil {
		t.Fatalf("no images: %+v ok=%v", caps, ok)
	}
	// A wrong-typed field of the block loses only itself.
	entry := `{"image":"` + ref("a") + `","state":"present"}`
	if caps, ok := ParseWorkloadCaps(json.RawMessage(`{"images":{"store":5,"verdicts":{},"entries":[` + entry + `]}}`)); !ok || caps.Images == nil ||
		len(caps.Images.Entries) != 1 || len(caps.Images.Verdicts) != 0 || caps.Images.Store != "" {
		t.Fatalf("wrong-typed store and verdicts: %+v ok=%v", caps.Images, ok)
	}
	if caps, ok := ParseWorkloadCaps(json.RawMessage(`{"images":{"store":"classic","entries":"nope","verdicts":[{"name":"agent-codex","allowed":true}]}}`)); !ok || caps.Images == nil ||
		len(caps.Images.Entries) != 0 || !caps.Images.Verdicts["agent-codex"] || caps.Images.Store != "classic" {
		t.Fatalf("wrong-typed entries: %+v ok=%v", caps.Images, ok)
	}
	// An overlong or non-printable running image loses only itself.
	long := strings.Repeat("x", 300)
	if caps, ok := ParseWorkloadCaps(json.RawMessage(`{"containers":[{"id":"c1","state":"running","running_image":"` + long + `"}]}`)); !ok || len(caps.Containers) != 1 || caps.Containers[0].RunningImage != "" {
		t.Fatalf("overlong running image: %+v ok=%v", caps, ok)
	}

	// At most 256 entries are kept.
	var many strings.Builder
	many.WriteString(`{"images":{"entries":[`)
	for i := range 300 {
		if i > 0 {
			many.WriteString(",")
		}
		many.WriteString(`{"image":"` + routing.ImageReference("img-"+strconv.Itoa(i), "sha256:"+strings.Repeat("a", 64)) + `","state":"present"}`)
	}
	many.WriteString(`],"verdicts":[]}}`)
	if capped, ok := ParseWorkloadCaps(json.RawMessage(many.String())); !ok || capped.Images == nil || len(capped.Images.Entries) != 256 {
		t.Fatalf("cap: ok=%v %+v", ok, capped)
	}
}
