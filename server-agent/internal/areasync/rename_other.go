// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build !linux && !darwin

package areasync

import "os"

// noReplaceSupported is false: the placement checks that the target is
// absent and renames, which leaves a short window in which a file created
// at the target is replaced (on Windows the rename replaces it).
const noReplaceSupported = false

func renameNoReplace(*os.File, string, string) error { return errNoReplaceUnsupported }
