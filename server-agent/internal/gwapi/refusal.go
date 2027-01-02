// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gwapi

import (
	"crypto/rand"
	"encoding/hex"
	"sync"
)

// HeaderBootID carries this process's boot id: on every request to the
// gateway (the shared trust transport sets it), on every sample as
// agent_boot_id, and on every workload router answer. The gateway uses it to
// tell two agent processes on one token apart (#603) and, in its refuse
// mode, to refuse every request of the process it does not keep.
const HeaderBootID = "X-OP-Agent-Boot-Id"

// HeaderRefused marks a gateway response that refuses this process;
// RefusedConcurrentProcess is its value when another agent process reports
// with the same server token and the gateway keeps that one.
const (
	HeaderRefused            = "X-OP-Agent-Refused"
	RefusedConcurrentProcess = "concurrent_process"
)

// CloseConcurrentProcess is the WebSocket close code (private use range)
// the gateway closes a refused process's stream with.
const CloseConcurrentProcess = 4409

// bootID is drawn once per process from 128 random bits and kept in memory
// only: a restart is exactly what makes it change.
var bootID = newBootID()

func newBootID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("gwapi: boot id: " + err.Error())
	}
	return hex.EncodeToString(b[:])
}

// BootID returns the process-wide boot id: 32 lowercase hex characters,
// stable for the life of the process.
func BootID() string { return bootID }

var (
	refusalMu      sync.Mutex
	refusalHandler func(reason string)
	refusalFired   bool
)

// SetRefusalHandler installs what runs when the gateway refuses this process
// (main stops the agent) and arms it: it runs at most once per installation,
// and main installs it once per process.
func SetRefusalHandler(f func(reason string)) {
	refusalMu.Lock()
	defer refusalMu.Unlock()
	refusalHandler, refusalFired = f, false
}

// ReportRefusal reports a refusal by the gateway: the first call runs the
// installed handler (in its own goroutine, so a transport or read loop never
// blocks on the shutdown it starts); later calls and calls without a handler
// do nothing.
func ReportRefusal(reason string) {
	refusalMu.Lock()
	f := refusalHandler
	if f == nil || refusalFired {
		refusalMu.Unlock()
		return
	}
	refusalFired = true
	refusalMu.Unlock()
	go f(reason)
}
