package main

import (
	"op-ai-server-agent/internal/agent"
	"op-ai-server-agent/internal/config"
	"op-ai-server-agent/internal/wlrt"
	"testing"

	runtimectl "op-ai-server-agent/internal/runtime"
)

type recordingHostInfo struct{ got []int }

func (r *recordingHostInfo) SetHostInfo(hi runtimectl.HostInfo) {
	r.got = append(r.got, hi.MemAvailableMB)
}

func TestNewWorkloadRuntimeTeesHostInfo(t *testing.T) {
	next := &recordingHostInfo{}
	deps := agent.Deps{HostInfo: next}
	rt := newWorkloadRuntime(config.Config{WorkloadAllowDocker: true}, &deps, "windows")
	defer rt.Close()
	deps.HostInfo.SetHostInfo(runtimectl.HostInfo{MemAvailableMB: 4096})
	if len(next.got) != 1 || next.got[0] != 4096 {
		t.Fatalf("model runtime got %v", next.got)
	}
	rt.Apply(wlrt.Document{Containers: []wlrt.ContainerSpec{{ID: "a", Mode: "pinned", SpecHash: "h"}}})
	st := rt.Status()
	if len(st) != 1 || st[0].State != wlrt.StateNotPermitted || st[0].Reason != wlrt.ReasonUnsupportedOS {
		t.Fatalf("status on windows = %+v", st)
	}
}
