// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package routing

import "testing"

func TestWorkloadIsolationHelpers(t *testing.T) {
	for in, want := range map[string]bool{"container": true, "vm": true, "": false, "VM": false, "docker": false} {
		if got := ValidWorkloadIsolation(in); got != want {
			t.Errorf("ValidWorkloadIsolation(%q) = %v, want %v", in, got, want)
		}
	}
	if got := NormalizeWorkloadIsolation(""); got != WorkloadIsolationContainer {
		t.Errorf("Normalize(\"\") = %q", got)
	}
	if got := NormalizeWorkloadIsolation(WorkloadIsolationVM); got != WorkloadIsolationVM {
		t.Errorf("Normalize(vm) = %q", got)
	}
	cases := []struct{ c, s, want string }{
		{"", "", WorkloadIsolationContainer},
		{WorkloadIsolationContainer, WorkloadIsolationContainer, WorkloadIsolationContainer},
		{WorkloadIsolationVM, "", WorkloadIsolationVM},
		{"", WorkloadIsolationVM, WorkloadIsolationVM},
		{WorkloadIsolationContainer, WorkloadIsolationVM, WorkloadIsolationVM},
		{WorkloadIsolationVM, WorkloadIsolationVM, WorkloadIsolationVM},
	}
	for _, tc := range cases {
		got := EffectiveWorkloadIsolation(WorkloadContainer{Isolation: tc.c}, AIServer{WorkloadIsolation: tc.s})
		if got != tc.want {
			t.Errorf("Effective(%q, %q) = %q, want %q", tc.c, tc.s, got, tc.want)
		}
	}
}
