// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build !linux

package wlrt

import (
	"errors"
	"os"
)

// cloneFile is FICLONE on Linux; elsewhere the caller always copies.
func cloneFile(_, _ *os.File) error { return errors.ErrUnsupported }
