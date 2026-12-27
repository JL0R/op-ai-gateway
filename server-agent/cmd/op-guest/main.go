// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Command op-guest is the init of a workload VM. It runs only on Linux, as
// PID 1 of the guest; elsewhere it exits with status 2.
package main

import (
	"op-ai-server-agent/internal/opguest"
	"os"
)

func main() { os.Exit(opguest.Main()) }
