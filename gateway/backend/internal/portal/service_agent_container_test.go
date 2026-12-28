// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"errors"
	"op-ai-gateway/internal/routing"
	"testing"
)

// TestAgentContainerValidation: an agent definition is on_demand without a
// port; a port or any other mode is container.agent_mode_invalid.
func TestAgentContainerValidation(t *testing.T) {
	x := newMcpContainerFixture(t)
	create := func(edit func(*WorkloadContainerRequest)) error {
		x.containerSeqN++
		req := validContainerRequest(x.wl.ID)
		req.Slug, req.WorkloadType, req.Port = "agt-"+string(rune('a'+x.containerSeqN)), routing.WorkloadTypeAgent, nil
		edit(&req)
		_, err := x.s.CreateWorkloadContainer(x.ctx, x.wlCM, req)
		return err
	}
	port := 8080
	for name, tt := range map[string]struct {
		edit func(*WorkloadContainerRequest)
		want error
	}{
		"with a port":              {func(r *WorkloadContainerRequest) { r.Port = &port }, ErrContainerAgentModeInvalid},
		"pinned":                   {func(r *WorkloadContainerRequest) { r.Mode = routing.WorkloadModePinned }, ErrContainerAgentModeInvalid},
		"manual":                   {func(r *WorkloadContainerRequest) { r.Mode = routing.WorkloadModeManual }, ErrContainerAgentModeInvalid},
		"on demand without a port": {func(*WorkloadContainerRequest) {}, nil},
		"unset mode is on demand":  {func(r *WorkloadContainerRequest) { r.Mode = "" }, nil},
	} {
		t.Run(name, func(t *testing.T) {
			if err := create(tt.edit); !errors.Is(err, tt.want) || (tt.want == nil && err != nil) {
				t.Fatalf("err = %v, want %v", err, tt.want)
			}
		})
	}
}

// TestAgentContainerRefusedOnContainerURL: the container URL never opens an
// agent definition, whoever manages it.
func TestAgentContainerRefusedOnContainerURL(t *testing.T) {
	x := newMcpContainerFixture(t)
	c := x.container(t, routing.WorkloadTypeAgent, func(r *WorkloadContainerRequest) { r.Port = nil })
	if _, err := x.s.ContainerAccess(x.ctx, x.wlCM, c.Slug); !errors.Is(err, ErrContainerNotFound) {
		t.Fatalf("ContainerAccess on an agent container = %v", err)
	}
}

// TestAgentContainerDocumentEntry: the document entry carries workload_type
// agent, and the type is part of the spec hash.
func TestAgentContainerDocumentEntry(t *testing.T) {
	x := newMcpContainerFixture(t)
	c := x.container(t, routing.WorkloadTypeAgent, func(r *WorkloadContainerRequest) { r.Port = nil })
	stored, err := x.s.routes.WorkloadContainer(x.ctx, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	entry := workloadContainerEntry(stored, map[string]string{}, "", routing.WorkloadIsolationContainer)
	if entry.WorkloadType != routing.WorkloadTypeAgent {
		t.Fatalf("workload_type = %q", entry.WorkloadType)
	}
	stored.WorkloadType = routing.WorkloadTypeGeneric
	if generic := workloadContainerEntry(stored, map[string]string{}, "", routing.WorkloadIsolationContainer); generic.SpecHash == entry.SpecHash {
		t.Fatal("the workload type is not part of the spec hash")
	}
}
