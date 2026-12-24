// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areasync

// Windows has no FIFOs in the tree and os.Root does not follow a final
// link it opens for reading here; no extra flags.
const (
	fileOpenFlags = 0
	dirOpenFlags  = 0
)
