// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package wlrt

import (
	"bufio"
	"strings"
	"testing"
)

// The volume capabilities are read from CapEff: all four bits are needed;
// root without a readable line is enough, anyone else is not.
func TestHasVolumeCaps(t *testing.T) {
	for _, tc := range []struct {
		status string
		euid   int
		want   bool
	}{
		{"Name:\tagent\nCapEff:\t000001ffffffffff\n", 1000, true},
		{"CapEff:\t000000000000000f\n", 1000, true},
		{"CapEff:\t000000000000000b\n", 0, false}, // no CAP_DAC_READ_SEARCH, even as root
		{"CapEff:\t000000000000000e\n", 1000, false},
		{"CapEff:\t0000000000000000\n", 0, false},
		{"Name:\tagent\n", 0, true},
		{"Name:\tagent\n", 1000, false},
		{"CapEff:\tzz\n", 1000, false},
	} {
		if got := hasVolumeCaps(bufio.NewScanner(strings.NewReader(tc.status)), tc.euid); got != tc.want {
			t.Errorf("%q as %d: %v, want %v", tc.status, tc.euid, got, tc.want)
		}
	}
}

// Applying a volume entry's owner needs CAP_CHOWN alone (or root without a
// readable CapEff line).
func TestHasChownCap(t *testing.T) {
	for _, tc := range []struct {
		status string
		euid   int
		want   bool
	}{
		{"CapEff:\t0000000000000001\n", 1000, true},
		{"CapEff:\t000000000000000e\n", 0, false},
		{"Name:\tagent\n", 0, true},
		{"Name:\tagent\n", 1000, false},
	} {
		if got := hasCaps(bufio.NewScanner(strings.NewReader(tc.status)), tc.euid, []uint{capChown}); got != tc.want {
			t.Errorf("%q as %d: %v, want %v", tc.status, tc.euid, got, tc.want)
		}
	}
}
