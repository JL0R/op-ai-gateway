// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package routing

import (
	"errors"
	"reflect"
	"testing"
)

func TestNormalizeWorkloadKinds(t *testing.T) {
	got, err := NormalizeWorkloadKinds([]WorkloadKind{{Kind: "vm", Hypervisor: "qemu"}, {Kind: "docker"}, {Kind: " Docker "}})
	want := []WorkloadKind{{Kind: "docker"}, {Kind: "vm", Hypervisor: "qemu"}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, %v; want %v", got, err, want)
	}
	got, err = NormalizeWorkloadKinds([]WorkloadKind{{Kind: "docker"}, {Kind: "native"}})
	if err != nil || !reflect.DeepEqual(got, []WorkloadKind{{Kind: "native"}, {Kind: "docker"}}) {
		t.Fatalf("order: %v, %v", got, err)
	}
	got, err = NormalizeWorkloadKinds(nil)
	if err != nil || got == nil || len(got) != 0 {
		t.Fatalf("nil input: %#v, %v; want empty non-nil", got, err)
	}
	for _, tc := range []struct {
		name string
		in   WorkloadKind
		want error
	}{
		{"hypervisor required", WorkloadKind{Kind: "vm"}, ErrWorkloadHypervisorRequired},
		{"hypervisor unexpected", WorkloadKind{Kind: "docker", Hypervisor: "qemu"}, ErrWorkloadHypervisorUnexpected},
		{"hypervisor unknown", WorkloadKind{Kind: "vm", Hypervisor: "kvm"}, ErrWorkloadHypervisorUnknown},
		{"kind unknown", WorkloadKind{Kind: "podman"}, ErrWorkloadKindUnknown},
	} {
		if _, err := NormalizeWorkloadKinds([]WorkloadKind{tc.in}); !errors.Is(err, tc.want) {
			t.Errorf("%s: err = %v, want %v", tc.name, err, tc.want)
		}
	}
}
