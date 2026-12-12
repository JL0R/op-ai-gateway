// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mirror

import (
	"container/list"
	"io"
	"sync"
)

// LRU keeps values adapters parsed from stored documents by (source, key),
// each valid for the SHA-256 of the stored entry it was parsed from, least
// recently used first out, at most max in total cost. It is safe for
// concurrent use.
type LRU[V any] struct {
	mu    sync.Mutex
	max   int
	n     int
	cost  func(V) int
	order *list.List // of *lruItem[V], most recent first
	byKey map[lruKey]*list.Element
}

type lruKey struct{ source, key string }

type lruItem[V any] struct {
	k   lruKey
	sha string
	v   V
}

// NewLRU returns an LRU bounded to maxCost in total, each value costing
// cost(v).
func NewLRU[V any](maxCost int, cost func(V) int) *LRU[V] {
	return &LRU[V]{max: maxCost, cost: cost, order: list.New(), byKey: map[lruKey]*list.Element{}}
}

// Get returns the value of key in source when it was parsed from content
// with SHA-256 sha, marking it most recently used.
func (c *LRU[V]) Get(source, key, sha string) (V, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var zero V
	el := c.byKey[lruKey{source, key}]
	if el == nil {
		return zero, false
	}
	it := el.Value.(*lruItem[V])
	if it.sha != sha {
		return zero, false
	}
	c.order.MoveToFront(el)
	return it.v, true
}

// GetAny returns the value of key in source whatever content it was parsed
// from, with that content's SHA-256, marking it most recently used: for a
// caller that serves any parse it holds and compares the SHA-256 itself.
func (c *LRU[V]) GetAny(source, key string) (v V, sha string, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el := c.byKey[lruKey{source, key}]
	if el == nil {
		return v, "", false
	}
	it := el.Value.(*lruItem[V])
	c.order.MoveToFront(el)
	return it.v, it.sha, true
}

// Put keeps v as the value of key in source parsed from content sha,
// replacing an older one, and drops the least recently used values beyond
// the bound. A value costing more than the bound is not kept.
func (c *LRU[V]) Put(source, key, sha string, v V) {
	c.mu.Lock()
	defer c.mu.Unlock()
	k := lruKey{source, key}
	if el := c.byKey[k]; el != nil {
		c.removeLocked(el)
	}
	cost := c.cost(v)
	if cost > c.max {
		return
	}
	c.byKey[k] = c.order.PushFront(&lruItem[V]{k: k, sha: sha, v: v})
	c.n += cost
	for c.n > c.max {
		c.removeLocked(c.order.Back())
	}
}

func (c *LRU[V]) removeLocked(el *list.Element) {
	it := el.Value.(*lruItem[V])
	c.order.Remove(el)
	delete(c.byKey, it.k)
	c.n -= c.cost(it.v)
}

// BoundedReader reads at most limit bytes from r, then fails with tooLarge
// if r has more (io.LimitReader would end silently, and a truncated document
// must not parse as a complete one).
func BoundedReader(r io.Reader, limit int64, tooLarge error) io.Reader {
	return &boundedReader{r: r, left: limit, tooLarge: tooLarge}
}

type boundedReader struct {
	r        io.Reader
	left     int64
	tooLarge error
}

func (l *boundedReader) Read(p []byte) (int, error) {
	if l.left <= 0 {
		var one [1]byte
		if n, err := l.r.Read(one[:]); n > 0 {
			return 0, l.tooLarge
		} else if err != nil {
			return 0, err
		}
		return 0, nil
	}
	if int64(len(p)) > l.left {
		p = p[:l.left]
	}
	n, err := l.r.Read(p)
	l.left -= int64(n)
	return n, err
}
