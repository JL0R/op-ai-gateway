// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package routing

import (
	"context"
	"sort"
	"strings"
)

// The kinds of workload a workload server can run, and the one hypervisor a
// vm kind can use.
const (
	WorkloadKindNative = "native"
	WorkloadKindDocker = "docker"
	WorkloadKindVM     = "vm"
	HypervisorQEMU     = "qemu"
)

// WorkloadKind is one workload kind a server offers. Hypervisor is empty for
// native and docker and required for vm.
type WorkloadKind struct {
	Kind       string `json:"kind"`
	Hypervisor string `json:"hypervisor,omitempty"`
}

var (
	// ErrWorkloadKindUnknown rejects a kind other than native, docker and vm.
	ErrWorkloadKindUnknown = &ServerRoleError{"Unbekannte Workload-Art."}
	// ErrWorkloadHypervisorUnknown rejects a hypervisor other than qemu.
	ErrWorkloadHypervisorUnknown = &ServerRoleError{"Unbekannter Hypervisor."}
	// ErrWorkloadHypervisorRequired rejects a vm kind without a hypervisor.
	ErrWorkloadHypervisorRequired = &ServerRoleError{"Für virtuelle Maschinen ist ein Hypervisor nötig."}
	// ErrWorkloadHypervisorUnexpected rejects a hypervisor on native or docker.
	ErrWorkloadHypervisorUnexpected = &ServerRoleError{"Nur virtuelle Maschinen haben einen Hypervisor."}
)

func workloadKindRank(k WorkloadKind) int {
	switch k.Kind {
	case WorkloadKindNative:
		return 0
	case WorkloadKindDocker:
		return 1
	default:
		return 2
	}
}

// NormalizeWorkloadKinds trims, lowercases and dedupes in, validates every
// entry and returns them in canonical order: native, docker, then vm by
// hypervisor. Empty input is an empty (non-nil) slice.
func NormalizeWorkloadKinds(in []WorkloadKind) ([]WorkloadKind, error) {
	seen := make(map[WorkloadKind]struct{}, len(in))
	out := make([]WorkloadKind, 0, len(in))
	for _, raw := range in {
		k := WorkloadKind{
			Kind:       strings.ToLower(strings.TrimSpace(raw.Kind)),
			Hypervisor: strings.ToLower(strings.TrimSpace(raw.Hypervisor)),
		}
		switch k.Kind {
		case WorkloadKindNative, WorkloadKindDocker:
			if k.Hypervisor != "" {
				return nil, ErrWorkloadHypervisorUnexpected
			}
		case WorkloadKindVM:
			switch k.Hypervisor {
			case "":
				return nil, ErrWorkloadHypervisorRequired
			case HypervisorQEMU:
			default:
				return nil, ErrWorkloadHypervisorUnknown
			}
		default:
			return nil, ErrWorkloadKindUnknown
		}
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, k)
	}
	sort.Slice(out, func(i, j int) bool {
		ri, rj := workloadKindRank(out[i]), workloadKindRank(out[j])
		if ri != rj {
			return ri < rj
		}
		return out[i].Hypervisor < out[j].Hypervisor
	})
	return out, nil
}

// WorkloadKindsStore persists the workload kinds a server offers.
type WorkloadKindsStore interface {
	// WorkloadKinds returns the server's kinds in canonical order; none is an
	// empty slice.
	WorkloadKinds(ctx context.Context, serverID string) ([]WorkloadKind, error)
	// ReplaceWorkloadKinds atomically replaces the set (normalised again; an
	// invalid set is rejected before any write). An unknown server is
	// ErrNotFound.
	ReplaceWorkloadKinds(ctx context.Context, serverID string, kinds []WorkloadKind) error
}
