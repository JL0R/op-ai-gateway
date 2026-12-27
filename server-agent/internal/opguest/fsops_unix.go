// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build linux || darwin

package opguest

import (
	"os"

	"golang.org/x/sys/unix"
)

// osFS is built for Linux, the guest, and for darwin, where the portable tests
// run; other unixes lack Lsetxattr in x/sys/unix.
type osFS struct{}

// OSFS returns the FSOps backed by the real syscalls (no symlink is followed).
func OSFS() FSOps { return osFS{} }

func (osFS) Lchown(path string, uid, gid int) error { return os.Lchown(path, uid, gid) }

func (osFS) Lsetxattr(path, name string, value []byte) error {
	return unix.Lsetxattr(path, name, value, 0)
}

func (osFS) Mknod(path string, mode uint32, dev int) error { return unix.Mknod(path, mode, dev) }
