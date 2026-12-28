// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package vm

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
)

// LaunchCmd is one process to start. Stdout is the serial ring; Stderr is
// qemu's diagnostics (a tail is kept to recognise errCIDInUse).
type LaunchCmd struct {
	Path           string
	Args           []string
	Stdout, Stderr io.Writer
}

// Process is a started child.
type Process interface {
	Pid() int
	Wait() error
	ExitCode() int
	Signal(os.Signal) error
}

// Launcher starts processes. ctx bounds the spawn only: the process outlives
// ctx (the runtime Close cancels its ctx before the graceful CloseAll).
type Launcher interface {
	Start(ctx context.Context, c LaunchCmd) (Process, error)
}

const tailBytes = 4 << 10

// tailBuffer is an io.Writer that keeps the last tailBytes bytes written.
type tailBuffer struct {
	mu  sync.Mutex
	buf []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > tailBytes {
		t.buf = append(t.buf[:0], t.buf[len(t.buf)-tailBytes:]...)
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buf)
}

// errCIDInUse marks an early qemu exit caused by a guest CID collision.
var errCIDInUse = errors.New("vm: guest CID already in use")

// isCIDInUse reports whether qemu's stderr tail names a CID collision.
func isCIDInUse(stderrTail string) bool {
	return strings.Contains(strings.ToLower(stderrTail), "unable to set guest cid")
}
