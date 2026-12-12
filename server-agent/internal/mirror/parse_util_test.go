// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mirror

import (
	"errors"
	"io"
	"strings"
	"testing"
)

func TestLRUBySHAAndCost(t *testing.T) {
	c := NewLRU[string](3, func(v string) int { return len(v) })
	c.Put("s", "a", "sha1", "x")
	if v, ok := c.Get("s", "a", "sha1"); !ok || v != "x" {
		t.Fatalf("Get = %q, %v", v, ok)
	}
	if _, ok := c.Get("s", "a", "sha2"); ok {
		t.Fatal("a value parsed from other content was returned")
	}
	if _, ok := c.Get("t", "a", "sha1"); ok {
		t.Fatal("a value of another source was returned")
	}
	c.Put("s", "b", "sha1", "yy") // total 3
	c.Get("s", "a", "sha1")       // a most recent
	c.Put("s", "c", "sha1", "z")  // total 4: b goes
	if _, ok := c.Get("s", "b", "sha1"); ok {
		t.Fatal("the least recently used value was kept beyond the bound")
	}
	if _, ok := c.Get("s", "a", "sha1"); !ok {
		t.Fatal("a recently used value was dropped")
	}
	c.Put("s", "big", "sha1", "wxyz")
	if _, ok := c.Get("s", "big", "sha1"); ok {
		t.Fatal("a value over the bound was kept")
	}
}

func TestLRUGetAny(t *testing.T) {
	c := NewLRU[string](2, func(string) int { return 1 })
	if _, _, ok := c.GetAny("s", "a"); ok {
		t.Fatal("GetAny of an empty cache")
	}
	c.Put("s", "a", "sha-a", "va")
	c.Put("s", "b", "sha-b", "vb")
	v, sha, ok := c.GetAny("s", "a")
	if !ok || v != "va" || sha != "sha-a" {
		t.Fatalf("GetAny = %q %q %v", v, sha, ok)
	}
	c.Put("s", "c", "sha-c", "vc") // GetAny made a most recent: b goes
	if _, _, ok := c.GetAny("s", "b"); ok {
		t.Fatal("GetAny did not mark the value most recently used")
	}
	if _, _, ok := c.GetAny("s", "a"); !ok {
		t.Fatal("a value GetAny used was dropped")
	}
}

func TestBoundedReader(t *testing.T) {
	errBig := errors.New("too big")
	r := BoundedReader(strings.NewReader("0123456789"), 4, errBig)
	got, err := io.ReadAll(r)
	if !errors.Is(err, errBig) || string(got) != "0123" {
		t.Fatalf("got %q, %v; want the first 4 bytes and the too-large error", got, err)
	}
	got, err = io.ReadAll(BoundedReader(strings.NewReader("0123"), 4, errBig))
	if err != nil || string(got) != "0123" {
		t.Fatalf("at the bound: %q, %v", got, err)
	}
}
