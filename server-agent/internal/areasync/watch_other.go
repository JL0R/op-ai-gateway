// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build !linux

package areasync

import (
	"errors"
	"os"
)

// errNoWatcher is a platform without a change watcher.
var errNoWatcher = errors.New("areasync: no file watcher on this platform")

// newWatcher has no change notifications to offer outside Linux: a live copy
// there relies on its rescans.
func newWatcher(*os.Root, func(string) bool) (watcher, error) {
	return nil, errNoWatcher
}
