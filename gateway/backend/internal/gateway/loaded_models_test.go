// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"reflect"
	"sort"
	"testing"
	"time"
)

func TestLoadedModelRegistryGatewayProbe(t *testing.T) {
	r := NewLoadedModelRegistry()
	r.SetGatewayProbe("app1", []string{"m2", "m1", "m1"}) // unsorted + dup
	got := r.LoadedAppModels("app1", "srvX")
	sort.Strings(got)
	if !reflect.DeepEqual(got, []string{"m1", "m2"}) {
		t.Fatalf("gateway probe = %v, want [m1 m2]", got)
	}
	// Unknown app/server returns nil.
	if got := r.LoadedAppModels("nope", "nope"); got != nil {
		t.Fatalf("unknown = %v, want nil", got)
	}
}

func TestLoadedModelRegistryAgentWinsWhenFresh(t *testing.T) {
	now := time.Now()
	r := NewLoadedModelRegistry()
	r.now = func() time.Time { return now }
	r.SetGatewayProbe("app1", []string{"gateway-model"})
	r.SetAgentReport("srv1", []string{"agent-model"})

	// A fresh agent report for the server overrides the gateway poll for its apps.
	if got := r.LoadedAppModels("app1", "srv1"); !reflect.DeepEqual(got, []string{"agent-model"}) {
		t.Fatalf("fresh agent report = %v, want [agent-model]", got)
	}
	// A DIFFERENT server has no agent report -> gateway poll still applies.
	if got := r.LoadedAppModels("app1", "srv2"); !reflect.DeepEqual(got, []string{"gateway-model"}) {
		t.Fatalf("other server = %v, want [gateway-model]", got)
	}
}

func TestLoadedModelRegistryAgentTTLExpiry(t *testing.T) {
	now := time.Now()
	r := NewLoadedModelRegistry()
	r.now = func() time.Time { return now }
	r.SetGatewayProbe("app1", []string{"gateway-model"})
	r.SetAgentReport("srv1", []string{"agent-model"})

	// Advance beyond the agent TTL: the stale agent report is ignored and the
	// gateway poll takes over again.
	now = now.Add(defaultAgentLoadedTTL + time.Second)
	if got := r.LoadedAppModels("app1", "srv1"); !reflect.DeepEqual(got, []string{"gateway-model"}) {
		t.Fatalf("expired agent report = %v, want [gateway-model]", got)
	}
}

func TestLoadedModelRegistryRetainEvictsDeleted(t *testing.T) {
	r := NewLoadedModelRegistry()
	r.SetGatewayProbe("appKeep", []string{"m1"})
	r.SetGatewayProbe("appGone", []string{"m2"})
	r.SetAgentReport("srvKeep", []string{"a1"})
	r.SetAgentReport("srvGone", []string{"a2"})

	// Retain only the live ids: the deleted app/server entries are evicted.
	r.Retain(map[string]struct{}{"appKeep": {}}, map[string]struct{}{"srvKeep": {}})

	if got := r.LoadedAppModels("appKeep", "other"); !reflect.DeepEqual(got, []string{"m1"}) {
		t.Fatalf("appKeep should survive Retain: %v", got)
	}
	if got := r.LoadedAppModels("appGone", "other"); got != nil {
		t.Fatalf("appGone should be evicted: %v", got)
	}
	// srvKeep's agent report survives (fresh); srvGone is gone so its app falls back.
	if got := r.LoadedAppModels("appKeep", "srvKeep"); !reflect.DeepEqual(got, []string{"a1"}) {
		t.Fatalf("srvKeep agent report should survive: %v", got)
	}
	if got := r.LoadedAppModels("appKeep", "srvGone"); !reflect.DeepEqual(got, []string{"m1"}) {
		t.Fatalf("srvGone evicted -> appKeep gateway poll: %v", got)
	}
}

func TestLoadedModelRegistryNilSafe(t *testing.T) {
	var r *LoadedModelRegistry
	r.SetGatewayProbe("a", []string{"x"}) // must not panic
	r.SetAgentReport("s", []string{"x"})
	r.Retain(nil, nil)
	if got := r.LoadedAppModels("a", "s"); got != nil {
		t.Fatalf("nil registry = %v, want nil", got)
	}
}

func TestLoadedModelRegistrySubscribePublish(t *testing.T) {
	r := NewLoadedModelRegistry()
	ch, unsub := r.Subscribe()
	defer unsub()

	r.SetGatewayProbe("app1", []string{"m1"})
	select {
	case <-ch:
	case <-time.After(time.Second):
		t.Fatal("expected a signal after SetGatewayProbe")
	}

	r.SetAgentReport("srv1", []string{"m1"})
	select {
	case <-ch:
	case <-time.After(time.Second):
		t.Fatal("expected a signal after SetAgentReport")
	}

	// Coalescing: two writes with no intervening drain leave exactly one pending signal.
	r.SetGatewayProbe("app1", []string{"m2"})
	r.SetGatewayProbe("app1", []string{"m3"})
	<-ch // drain the one pending
	select {
	case <-ch:
		t.Fatal("expected coalesced signals to leave at most one pending")
	default:
	}

	// After unsub, no more signals are delivered.
	unsub()
	r.SetGatewayProbe("app1", []string{"m4"})
	select {
	case <-ch:
		t.Fatal("expected no signal after unsubscribe")
	case <-time.After(50 * time.Millisecond):
	}
}

func TestLoadedModelRegistryNilSafeSubscribe(t *testing.T) {
	var r *LoadedModelRegistry
	ch, unsub := r.Subscribe() // must not panic
	unsub()
	select {
	case <-ch: // a nil registry returns a closed channel
	default:
		t.Fatal("nil registry Subscribe should return a closed channel")
	}
	r.publish() // must not panic
}

// newClockedRegistry is a registry on a settable clock.
func newClockedRegistry() (*LoadedModelRegistry, *time.Time) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	r := NewLoadedModelRegistry()
	r.now = func() time.Time { return now }
	return r, &now
}

// A dispatch of a model the application's probe does not list makes the probe unknown to
// a loaded-only read until a newer probe is stored; the ordinary read is unchanged.
func TestLoadedModelRegistryDispatchOutsideProbeIsUnknownToLoadedOnly(t *testing.T) {
	r, now := newClockedRegistry()
	r.SetGatewayProbe("app1", []string{"small"})
	if got := r.LoadedOnlyAppModels("app1", "srv1"); !reflect.DeepEqual(got, []string{"small"}) {
		t.Fatalf("loaded-only read before any dispatch = %v, want [small]", got)
	}

	*now = now.Add(time.Second)
	r.NoteDispatch("app1", "chat-model")

	if got := r.LoadedOnlyAppModels("app1", "srv1"); got != nil {
		t.Fatalf("loaded-only read after a dispatch outside the probe = %v, want nil (unknown)", got)
	}
	if got := r.LoadedAppModels("app1", "srv1"); !reflect.DeepEqual(got, []string{"small"}) {
		t.Fatalf("ordinary read after the dispatch = %v, want the probe's [small]", got)
	}

	// A probe stored at the same instant as the mark is not newer.
	r.SetGatewayProbe("app1", []string{"small"})
	if got := r.LoadedOnlyAppModels("app1", "srv1"); got != nil {
		t.Fatalf("loaded-only read after a probe at the mark's instant = %v, want nil", got)
	}

	*now = now.Add(time.Second)
	r.SetGatewayProbe("app1", []string{"chat-model"})
	if got := r.LoadedOnlyAppModels("app1", "srv1"); !reflect.DeepEqual(got, []string{"chat-model"}) {
		t.Fatalf("loaded-only read after a newer probe = %v, want [chat-model]", got)
	}
}

// A dispatch of a model the probe already lists, a dispatch to an application without a
// probe entry and a blank dispatch mark nothing; marks are per application.
func TestLoadedModelRegistryDispatchThatMarksNothing(t *testing.T) {
	r, now := newClockedRegistry()
	r.SetGatewayProbe("app1", []string{"chat-model", "small"})
	r.SetGatewayProbe("app2", []string{"other"})
	*now = now.Add(time.Second)

	r.NoteDispatch("app1", "chat-model")
	r.NoteDispatch("app-unprobed", "chat-model")
	r.NoteDispatch("", "chat-model")
	r.NoteDispatch("app1", "")
	r.NoteDispatch("app2", "chat-model")

	if got := r.LoadedOnlyAppModels("app1", "srv1"); !reflect.DeepEqual(got, []string{"chat-model", "small"}) {
		t.Fatalf("app1 after a dispatch of a listed model = %v, want [chat-model small]", got)
	}
	if got := r.LoadedOnlyAppModels("app2", "srv1"); got != nil {
		t.Fatalf("app2 after a dispatch outside its probe = %v, want nil", got)
	}
	if got := r.LoadedOnlyAppModels("app-unprobed", "srv1"); got != nil {
		t.Fatalf("an application without a probe = %v, want nil", got)
	}
}

// A fresh agent report wins over the mark as it wins over the probe.
func TestLoadedModelRegistryAgentReportIgnoresDispatchMark(t *testing.T) {
	r, now := newClockedRegistry()
	r.SetGatewayProbe("app1", []string{"small"})
	r.SetAgentReport("srv1", []string{"small"})
	*now = now.Add(time.Second)
	r.NoteDispatch("app1", "chat-model")

	if got := r.LoadedOnlyAppModels("app1", "srv1"); !reflect.DeepEqual(got, []string{"small"}) {
		t.Fatalf("loaded-only read with a fresh agent report = %v, want the report's [small]", got)
	}
	*now = now.Add(defaultAgentLoadedTTL + time.Second)
	if got := r.LoadedOnlyAppModels("app1", "srv1"); got != nil {
		t.Fatalf("loaded-only read once the report went stale = %v, want nil (the marked probe)", got)
	}
}

// Retain drops the marks of applications that are gone, and a nil registry ignores both
// calls.
func TestLoadedModelRegistryDispatchMarkRetainAndNil(t *testing.T) {
	r, now := newClockedRegistry()
	r.SetGatewayProbe("app1", []string{"small"})
	*now = now.Add(time.Second)
	r.NoteDispatch("app1", "chat-model")
	r.Retain(nil, nil)
	r.mu.RLock()
	marks := len(r.dispatchedAt)
	r.mu.RUnlock()
	if marks != 0 {
		t.Fatalf("dispatch marks after Retain(nil) = %d, want 0", marks)
	}

	var nilReg *LoadedModelRegistry
	nilReg.NoteDispatch("app1", "chat-model")
	if got := nilReg.LoadedOnlyAppModels("app1", "srv1"); got != nil {
		t.Fatalf("nil registry = %v, want nil", got)
	}
}
