// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package opguest

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestResolveUser(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, "etc/passwd", "root:x:0:0:root:/root:/bin/sh\n# comment\napp:x:1000:1001::/home/app:/bin/sh\nsvc:x:500:500::/:/bin/false\n")
	writeFile(t, root, "etc/group", "root:x:0:root\nappgrp:x:1001:\nvideo:x:44:app,svc\naudio:x:63:app\nstaff:x:50:\n")

	cases := []struct {
		user string
		want Cred
	}{
		{"", Cred{UID: 0, GID: 0, Groups: []uint32{0}}},
		{"root", Cred{UID: 0, GID: 0, Groups: []uint32{0}}},
		{"app", Cred{UID: 1000, GID: 1001, Groups: []uint32{44, 63}}},
		{"1000", Cred{UID: 1000, GID: 1001, Groups: []uint32{44, 63}}},
		{"4242", Cred{UID: 4242, GID: 0}},
		{"4242:77", Cred{UID: 4242, GID: 77}},
		{"app:staff", Cred{UID: 1000, GID: 50}},
		{"app:44", Cred{UID: 1000, GID: 44}},
		{"svc", Cred{UID: 500, GID: 500, Groups: []uint32{44}}},
		{":staff", Cred{UID: 0, GID: 50}},
	}
	for _, tc := range cases {
		got, err := ResolveUser(root, tc.user)
		if err != nil {
			t.Errorf("ResolveUser(%q): %v", tc.user, err)
			continue
		}
		if fmt.Sprint(got) != fmt.Sprint(tc.want) {
			t.Errorf("ResolveUser(%q) = %+v, want %+v", tc.user, got, tc.want)
		}
	}

	for _, bad := range []string{"nobody", "app:nogroup", "-1", "app:-5", "99999999999", "a:b:c"} {
		if _, err := ResolveUser(root, bad); err == nil {
			t.Errorf("ResolveUser(%q) succeeded, want an error", bad)
		}
	}
}

func TestResolveUserWithoutFiles(t *testing.T) {
	root := t.TempDir()
	if got, err := ResolveUser(root, "1:2"); err != nil || got.UID != 1 || got.GID != 2 {
		t.Fatalf("numeric without passwd = %+v, %v", got, err)
	}
	if got, err := ResolveUser(root, ""); err != nil || got.UID != 0 || got.GID != 0 {
		t.Fatalf("default without passwd = %+v, %v", got, err)
	}
	if _, err := ResolveUser(root, "app"); err == nil {
		t.Fatal("a name without /etc/passwd resolved")
	}
}

func TestResolveUserStaysInRoot(t *testing.T) {
	outside := t.TempDir()
	writeFile(t, outside, "passwd", "evil:x:0:0::/:/bin/sh\n")
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "etc"), 0o755); err != nil {
		t.Fatal(err)
	}
	// An absolute link target restarts at the guest root, not the host's.
	if err := os.Symlink(filepath.Join(outside, "passwd"), filepath.Join(root, "etc", "passwd")); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveUser(root, "evil"); err == nil {
		t.Fatal("followed /etc/passwd out of the root")
	}
}

func TestHomeDir(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, "etc/passwd", "root:x:0:0:root:/root:/bin/sh\napp:x:1000:1001::/home/app:/bin/sh\nnohome:x:7:7::\nshort:x:8:8\n")
	for uid, want := range map[uint32]string{0: "/root", 1000: "/home/app", 7: "/", 8: "/", 4242: "/"} {
		if got, err := homeDir(root, uid); err != nil || got != want {
			t.Errorf("homeDir(%d) = %q, %v, want %q", uid, got, err, want)
		}
	}
	if got, err := homeDir("", 0); err != nil || got != "/" {
		t.Errorf("homeDir without a root = %q, %v", got, err)
	}
}
