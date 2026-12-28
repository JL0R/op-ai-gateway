// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build linux

package opguest

import (
	"fmt"
	"net"
	"op-ai-server-agent/internal/vmproto"
	"os"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	prepDisk  = "/dev/vda" // the only disk of a preparation VM
	prepOut   = "/mnt/out"
	prepBlobs = "/mnt/blobs" // the agent's blob dir (it holds sha256/)
	mke2fs    = "/sbin/mke2fs"

	// flushTimeout bounds how long the guest waits for the agent to take
	// the prepared frame before it powers off.
	flushTimeout = 2 * time.Second
)

// prepareRootfs formats the disk, applies the layers from the blobs share
// and syncs and unmounts the result.
func prepareRootfs(r *reaper, cfg vmproto.PrepareConfig) (int64, error) {
	if err := runWait(r, mke2fs, "-t", "ext4", "-F", "-q", "-E", "root_owner=0:0", prepDisk); err != nil {
		return 0, err
	}
	if err := mountAll([]mountSpec{
		{prepDisk, prepOut, "ext4", 0, ""},
		{"blobs", prepBlobs, "virtiofs", unix.MS_RDONLY, ""},
	}); err != nil {
		return 0, err
	}
	n, err := Prepare(prepOut, prepBlobs, cfg.Layers, cfg.Config, OSFS())
	unix.Sync()
	uerr := unix.Unmount(prepOut, 0)
	_ = unix.Unmount(prepBlobs, 0)
	if err != nil {
		return 0, err
	}
	if uerr != nil {
		return 0, fmt.Errorf("unmount %s: %w", prepOut, uerr)
	}
	return n, nil
}

// runWait runs a helper with the console as its output and waits for it.
func runWait(r *reaper, path string, args ...string) error {
	attr := &syscall.ProcAttr{
		Env:   []string{defaultPath},
		Files: []uintptr{os.Stdin.Fd(), os.Stderr.Fd(), os.Stderr.Fd()},
	}
	_, w, err := r.forkExec(path, append([]string{path}, args...), attr)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	ws := <-w.status
	if !ws.Exited() || ws.ExitStatus() != 0 {
		return fmt.Errorf("%s: exit status %d (signal %v)", path, ws.ExitStatus(), ws.Signal())
	}
	return nil
}

// flushControl lets the prepared frame reach the agent before power-off: a
// vsock write only queues the data, which a power-off can discard. It
// half-closes and waits (bounded) for the agent to read and close.
func flushControl(c net.Conn) {
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
	}
	_ = c.SetReadDeadline(time.Now().Add(flushTimeout))
	buf := make([]byte, 512)
	for {
		if _, err := c.Read(buf); err != nil {
			return // closed by the agent, or the deadline passed
		}
	}
}
