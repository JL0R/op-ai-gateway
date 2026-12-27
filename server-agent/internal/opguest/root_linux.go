// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build linux

package opguest

import (
	"fmt"
	"op-ai-server-agent/internal/vmproto"
	"os"
	"path/filepath"
	"strconv"

	"golang.org/x/sys/unix"
)

const (
	rootDisk   = "/dev/vda"
	lowerDir   = "/mnt/lower"
	scratchDir = "/mnt/scratch"
	newRoot    = "/newroot"
)

// setupRoot builds the workload root: the read-only rootfs image under a
// tmpfs-backed overlay at /newroot, the system mounts inside it and the
// virtiofs shares at their targets. Every path inside /newroot is resolved
// within it, so an image symlink cannot aim a mount at the guest's own
// tree.
func setupRoot(cfg vmproto.StartConfig) error {
	scratchData := "mode=0755"
	if cfg.ScratchMB > 0 {
		scratchData += ",size=" + strconv.Itoa(cfg.ScratchMB) + "m"
	}
	if err := mountAll([]mountSpec{
		{rootDisk, lowerDir, "ext4", unix.MS_RDONLY, "noload"},
		{"tmpfs", scratchDir, "tmpfs", unix.MS_NOSUID | unix.MS_NODEV, scratchData},
	}); err != nil {
		return err
	}
	upper, work := filepath.Join(scratchDir, "upper"), filepath.Join(scratchDir, "work")
	for _, d := range []string{upper, work} {
		if err := os.Mkdir(d, 0o755); err != nil && !os.IsExist(err) {
			return err
		}
	}
	if err := mountAll([]mountSpec{{
		"overlay", newRoot, "overlay", 0,
		"lowerdir=" + lowerDir + ",upperdir=" + upper + ",workdir=" + work,
	}}); err != nil {
		return err
	}

	inner := []mountSpec{
		{"proc", "/proc", "proc", unix.MS_NOSUID | unix.MS_NODEV | unix.MS_NOEXEC, ""},
		{"sysfs", "/sys", "sysfs", unix.MS_NOSUID | unix.MS_NODEV | unix.MS_NOEXEC | unix.MS_RDONLY, ""},
		{"devtmpfs", "/dev", "devtmpfs", unix.MS_NOSUID, "mode=0755"},
		{"devpts", "/dev/pts", "devpts", unix.MS_NOSUID | unix.MS_NOEXEC, "newinstance,ptmxmode=0666,mode=0620,gid=5"},
		{"tmpfs", "/dev/shm", "tmpfs", unix.MS_NOSUID | unix.MS_NODEV, "mode=1777"},
	}
	for _, m := range cfg.Mounts {
		var flags uintptr
		if m.ReadOnly {
			flags = unix.MS_RDONLY
		}
		inner = append(inner, mountSpec{m.Tag, m.Target, "virtiofs", flags, ""})
	}
	for i, m := range inner {
		p, err := scopedPath(newRoot, m.target)
		if err != nil {
			return err
		}
		if p == newRoot {
			return fmt.Errorf("mount target %q is the root", m.target)
		}
		inner[i].target = p
	}
	return mountAll(inner)
}
