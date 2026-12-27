// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package vm

import (
	"errors"
	"fmt"
	"sync"
)

const (
	cidBase, cidSpan uint32 = 100000, 65536
)

var errCIDExhausted = errors.New("vm: no free guest CID")

// cidAlloc hands out guest CIDs from [cidBase, cidBase+cidSpan). A CID is
// never reused while a state dir holds it (the inUse callback), while it is
// held by a live VM, or after qemu reported it in use (taboo).
type cidAlloc struct {
	mu    sync.Mutex
	held  map[uint32]bool
	taboo map[uint32]bool
}

// Reserve returns the lowest CID that is not in inUse, held or taboo, and
// marks it held.
func (a *cidAlloc) Reserve(inUse func() map[uint32]bool) (uint32, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	var used map[uint32]bool
	if inUse != nil {
		used = inUse()
	}
	for cid := cidBase; cid < cidBase+cidSpan; cid++ {
		if used[cid] || a.held[cid] || a.taboo[cid] {
			continue
		}
		if a.held == nil {
			a.held = map[uint32]bool{}
		}
		a.held[cid] = true
		return cid, nil
	}
	return 0, fmt.Errorf("%w (range %d..%d)", errCIDExhausted, cidBase, cidBase+cidSpan-1)
}

// Release unmarks cid as held. Call it after the run and sock dirs are gone.
func (a *cidAlloc) Release(cid uint32) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.held, cid)
}

// Taboo marks cid unusable (qemu reported it in use) and releases it.
func (a *cidAlloc) Taboo(cid uint32) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.taboo == nil {
		a.taboo = map[uint32]bool{}
	}
	a.taboo[cid] = true
	delete(a.held, cid)
}

// isHeld reports whether cid is held by a VM of this process.
func (a *cidAlloc) isHeld(cid uint32) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.held[cid]
}
