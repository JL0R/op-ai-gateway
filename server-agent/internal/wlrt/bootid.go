// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package wlrt

import (
	"crypto/rand"
	"encoding/hex"
)

// HeaderBootID is the response header that carries this process's boot id on
// every workload router answer, including errors and the stdio 101. The
// gateway compares the id it saw when it dialled a relay with the id of the
// process that answers a later probe, which tells a restarted ServerAgent
// from a network outage.
const HeaderBootID = "X-OP-Agent-Boot-Id"

// bootID is drawn once per process from 128 random bits and kept in memory
// only: a restart is exactly what makes it change.
var bootID = newBootID()

func newBootID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("wlrt: boot id: " + err.Error())
	}
	return hex.EncodeToString(b[:])
}

// BootID returns the process-wide boot id: 32 lowercase hex characters,
// stable for the life of the process.
func BootID() string { return bootID }
