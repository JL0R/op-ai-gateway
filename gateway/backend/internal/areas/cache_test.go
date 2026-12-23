// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areas

import "testing"

func TestChunkCacheLRUByBytes(t *testing.T) {
	c := newChunkCache(10)
	c.add("a", make([]byte, 4))
	c.add("b", make([]byte, 4))
	if _, ok := c.get("a"); !ok { // a is now the most recent
		t.Fatal("a missing")
	}
	c.add("c", make([]byte, 4)) // evicts b, the least recent
	if _, ok := c.get("b"); ok {
		t.Fatal("b survived")
	}
	for _, k := range []string{"a", "c"} {
		if _, ok := c.get(k); !ok {
			t.Fatalf("%s evicted", k)
		}
	}
	c.add("huge", make([]byte, 11)) // larger than the cache: not kept
	if _, ok := c.get("huge"); ok || c.size != 8 {
		t.Fatalf("huge kept, size %d", c.size)
	}
}
