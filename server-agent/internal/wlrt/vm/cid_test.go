// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package vm

import (
	"sync"
	"testing"
)

func TestCIDAllocSkipsStateDirs(t *testing.T) {
	var a cidAlloc
	got, err := a.Reserve(func() map[uint32]bool { return map[uint32]bool{100000: true, 100001: true} })
	if err != nil || got != 100002 {
		t.Fatalf("got %d, %v", got, err)
	}
}

func TestCIDAllocRetriesOnInUse(t *testing.T) {
	var a cidAlloc
	none := func() map[uint32]bool { return nil }
	a.Taboo(100000)
	a.Taboo(100001)
	cid, _ := a.Reserve(none)
	if cid != 100002 {
		t.Fatalf("cid = %d", cid)
	}
	a.Taboo(cid)
	if cid, _ = a.Reserve(none); cid != 100003 {
		t.Fatalf("after taboo cid = %d", cid)
	}
	all := func() map[uint32]bool {
		m := map[uint32]bool{}
		for c := cidBase; c < cidBase+cidSpan; c++ {
			m[c] = true
		}
		return m
	}
	if _, err := a.Reserve(all); err == nil {
		t.Fatal("exhausted range must error")
	}
}

func TestCIDAllocHeldUntilRelease(t *testing.T) {
	var a cidAlloc
	none := func() map[uint32]bool { return nil }
	c0, _ := a.Reserve(none)
	c1, _ := a.Reserve(none)
	if c0 != 100000 || c1 != 100001 {
		t.Fatalf("c0=%d c1=%d", c0, c1)
	}
	a.Release(c0)
	if c, _ := a.Reserve(none); c != 100000 {
		t.Fatalf("after release got %d", c)
	}
}

func TestCIDAllocConcurrentReserveDistinct(t *testing.T) {
	var a cidAlloc
	var mu sync.Mutex
	var wg sync.WaitGroup
	seen := map[uint32]bool{}
	for range 64 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, err := a.Reserve(func() map[uint32]bool { return nil })
			if err != nil {
				t.Error(err)
				return
			}
			mu.Lock()
			seen[c] = true
			mu.Unlock()
		}()
	}
	wg.Wait()
	if len(seen) != 64 {
		t.Fatalf("distinct = %d", len(seen))
	}
}
