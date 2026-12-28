// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build linux

package opguest

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// modulesOrder lists the bundle's modules deps-first, without built-ins
// (the bundle tool writes it), so file order is a valid load order.
const modulesOrder = "/lib/modules/modules.order"

type mountSpec struct {
	source, target, fstype string
	flags                  uintptr
	data                   string
}

// mountBase mounts what PID 1 needs before anything else.
func mountBase() error {
	return mountAll([]mountSpec{
		{"proc", "/proc", "proc", unix.MS_NOSUID | unix.MS_NODEV | unix.MS_NOEXEC, ""},
		{"sysfs", "/sys", "sysfs", unix.MS_NOSUID | unix.MS_NODEV | unix.MS_NOEXEC, ""},
		{"devtmpfs", "/dev", "devtmpfs", unix.MS_NOSUID, "mode=0755"},
		{"tmpfs", "/run", "tmpfs", unix.MS_NOSUID | unix.MS_NODEV, "mode=0755"},
	})
}

// mountAll creates each target and mounts it; a target already mounted
// (EBUSY, for example a kernel-mounted devtmpfs) is fine.
func mountAll(specs []mountSpec) error {
	for _, m := range specs {
		if err := os.MkdirAll(m.target, 0o755); err != nil {
			return err
		}
		if err := unix.Mount(m.source, m.target, m.fstype, m.flags, m.data); err != nil && !errors.Is(err, unix.EBUSY) {
			return fmt.Errorf("mount %s on %s: %w", m.fstype, m.target, err)
		}
	}
	return nil
}

// loadModules loads every module of the order file in file order with
// finit_module. EEXIST (already loaded) is fine; any other failure is
// reported on the console and loading goes on, so a missing module shows
// as the failed mount or device it leads to.
func loadModules(order string) {
	f, err := os.Open(order)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			fmt.Fprintf(os.Stderr, "op-guest: modules: %v\n", err)
		}
		return
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		name := strings.TrimSpace(sc.Text())
		if name == "" || strings.HasPrefix(name, "#") {
			continue
		}
		if !filepath.IsAbs(name) {
			name = filepath.Join(filepath.Dir(order), name)
		}
		if err := loadModule(name); err != nil && !errors.Is(err, unix.EEXIST) {
			fmt.Fprintf(os.Stderr, "op-guest: load module %s: %v\n", name, err)
		}
	}
	if err := sc.Err(); err != nil {
		fmt.Fprintf(os.Stderr, "op-guest: modules: %v\n", err)
	}
}

func loadModule(path string) error {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(fd) }()
	flags := 0
	if ext := filepath.Ext(path); ext == ".gz" || ext == ".xz" || ext == ".zst" {
		flags = unix.MODULE_INIT_COMPRESSED_FILE // the kernel decompresses
	}
	return unix.FinitModule(fd, "", flags)
}
