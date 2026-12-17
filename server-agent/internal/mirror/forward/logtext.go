// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package forward

import (
	"op-ai-server-agent/internal/fsx"
	"op-ai-server-agent/internal/mirror/clientcfg"
)

// logErr is err for a log line: never a path, not the user-level client
// config's (which names the home directory) and not the install helper's
// (fsx.PathFree). The file's report name ("pip.conf") goes beside it.
func logErr(err error) string {
	return fsx.PathFree(err, clientcfg.ErrUnmanagedContent)
}
