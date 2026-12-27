// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build !unix

package vm

import (
	"context"
	"errors"
)

type unsupportedLauncher struct{}

// NewLauncher returns a launcher that always fails: VMs need a unix host.
func NewLauncher() Launcher { return unsupportedLauncher{} }

func (unsupportedLauncher) Start(context.Context, LaunchCmd) (Process, error) {
	return nil, errors.New("vm: not supported on this OS")
}
