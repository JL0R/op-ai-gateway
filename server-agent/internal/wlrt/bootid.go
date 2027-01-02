// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package wlrt

import "op-ai-server-agent/internal/gwapi"

// HeaderBootID is the response header that carries this process's boot id on
// every workload router answer, including errors and the stdio 101. The
// gateway compares the id it saw when it dialled a relay with the id of the
// process that answers a later probe, which tells a restarted ServerAgent
// from a network outage. It is the same header the agent sends on its own
// gateway requests (gwapi.HeaderBootID).
const HeaderBootID = gwapi.HeaderBootID

// bootID is the process-wide boot id (gwapi.BootID), read once.
var bootID = gwapi.BootID()

// BootID returns the process-wide boot id: 32 lowercase hex characters,
// stable for the life of the process.
func BootID() string { return bootID }
