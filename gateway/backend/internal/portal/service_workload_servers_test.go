// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"encoding/json"
	"op-ai-gateway/internal/routing"
	"reflect"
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
			"allowed but not enabled", nil, &WorkloadCaps{QEMU: &WorkloadKindCaps{Allowed: true, Reason: "kvm_missing"}}, true, true, true,
			[]WorkloadKindDTO{{Kind: "vm", Hypervisor: "qemu", Enabled: false, State: "not_enabled", Available: boolPtr(false), Reason: "kvm_missing"}},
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
			got := workloadKindStates(tt.enabled, tt.caps, tt.online, tt.known, tt.hasFeatr)
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("got %+v, want %+v", got, tt.want)
			}
		})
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
