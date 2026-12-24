// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areasync

import (
	"net/http"
	"op-ai-server-agent/internal/areaclient"
	"slices"
	"sync/atomic"
	"testing"
)

// The mount point of a nested area (Spec.Exclude) is never pushed, whatever
// its name, and a remote entry at it is never materialized.
func TestExcludedPathsAreNeverSynced(t *testing.T) {
	st := newStore(t)
	c, dir := openCopy(t, st, func(s *Spec) { s.Exclude = []string{"/groups/team [*]"} })
	writeLocal(t, dir, "/groups/team [*]/inner.txt", "belongs to the nested area")
	writeLocal(t, dir, "/groups/teamX/other.txt", "an ordinary directory")
	writeLocal(t, dir, "/top.txt", "top")
	mustPush(t, c)
	want := []string{"/groups", "/groups/teamX", "/groups/teamX/other.txt", "/top.txt"}
	if got := st.tree(t).Paths(); !slices.Equal(got, want) {
		t.Fatalf("area holds %v, want %v", got, want)
	}
	st.put(t, "/groups/team [*]/remote.txt", []byte("r"))
	mustPull(t, c)
	if _, ok := readLocal(t, dir, "/groups/team [*]/remote.txt"); ok {
		t.Fatal("a remote entry below an excluded path was materialized")
	}
}

// countingTransport counts the requests that go through it.
type countingTransport struct {
	n    atomic.Int64
	next http.RoundTripper
}

func (c *countingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	c.n.Add(1)
	return c.next.RoundTrip(r)
}

// A relay target uses Spec.RelayClient instead of a client of its own, so
// the agent's gateway trust roots apply; a TLS flag that disagrees with the
// relay URL's scheme does not matter then.
func TestRelayTargetsUseTheRelayClient(t *testing.T) {
	st := newStore(t)
	relay := newRelayFront(t, st, testRW)
	tr := &countingTransport{next: http.DefaultTransport}
	c, dir := openCopy(t, st, func(s *Spec) {
		s.Targets = nil
		relay.TLS = true
		s.Relay = []areaclient.Target{relay}
		s.RelayClient = &http.Client{Transport: tr}
	})
	writeLocal(t, dir, "/a.txt", "via relay")
	mustPush(t, c)
	if got, ok := st.read(t, "/a.txt"); !ok || got != "via relay" {
		t.Fatalf("area /a.txt = %q, %v", got, ok)
	}
	if tr.n.Load() == 0 {
		t.Fatal("the relay client carried no request")
	}
}
