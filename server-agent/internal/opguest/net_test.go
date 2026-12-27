// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package opguest

import (
	"strings"
	"testing"
)

// TestGuestResolvConfUsesForwardedDNS pins Review Focus 1: the guest
// resolves through the address passt forwards (--dns-forward), never the
// host's own resolver, which --no-map-gw leaves unreachable.
func TestGuestResolvConfUsesForwardedDNS(t *testing.T) {
	if got := string(ResolvConf("10.0.2.3")); got != "nameserver 10.0.2.3\n" {
		t.Fatalf("ResolvConf = %q", got)
	}
}

func TestMergeEnv(t *testing.T) {
	cases := []struct {
		name         string
		image, start []string
		want         string
	}{
		{"start wins in place, new keys appended", []string{"PATH=/img", "A=1", "B=2"}, []string{"B=3", "C=4"}, "PATH=/img,A=1,B=3,C=4"},
		{"default PATH when absent", []string{"A=1"}, nil, "A=1," + defaultPath},
		{"start PATH replaces the image's", []string{"PATH=/img"}, []string{"PATH=/mine"}, "PATH=/mine"},
		{"later start entry wins", nil, []string{"A=1", "A=2"}, "A=2," + defaultPath},
		{"empty", nil, nil, defaultPath},
		{"value may contain =", []string{"A=x=y"}, []string{"B=p=q"}, "A=x=y,B=p=q," + defaultPath},
	}
	for _, tc := range cases {
		if got := strings.Join(MergeEnv(tc.image, tc.start), ","); got != tc.want {
			t.Errorf("%s: MergeEnv = %s, want %s", tc.name, got, tc.want)
		}
	}
}

func TestImageEnvFromConfig(t *testing.T) {
	root := t.TempDir()
	if env, err := imageEnv(root); err != nil || env != nil {
		t.Fatalf("no config: %v, %v", env, err)
	}
	writeFile(t, root, ".op/config.json", `{"architecture":"amd64","config":{"Env":["A=1","PATH=/x"],"Cmd":["sh"]}}`)
	env, err := imageEnv(root)
	if err != nil || strings.Join(env, ",") != "A=1,PATH=/x" {
		t.Fatalf("imageEnv = %v, %v", env, err)
	}
	writeFile(t, root, ".op/config.json", `{not json`)
	if _, err := imageEnv(root); err == nil {
		t.Fatal("malformed config accepted")
	}
}
