// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package routing

import (
	"context"
	"errors"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/inference"
	"testing"
	"time"
)

var loadedOnlyNow = time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)

// loadedOnlyRequest is a chat request for qwen-coder that only a loaded
// instance may serve (inference.Request.LoadedOnly).
func loadedOnlyRequest() inference.Request {
	req := chatRequest("qwen-coder")
	req.LoadedOnly = true
	return req
}

// requireNoWaitNoDemand fails when the request waited in the admission queue
// or signalled demand: a loaded-only resolve does neither, whatever it answers.
func requireNoWaitNoDemand(t *testing.T, adm *fakeAdmission, sink *fakeDemandSink) {
	t.Helper()
	if adm != nil && adm.calls != 0 {
		t.Fatalf("admission waits = %d, want none", adm.calls)
	}
	if sink != nil && len(sink.got) != 0 {
		t.Fatalf("demand signals = %+v, want none", sink.got)
	}
}

// Of two candidates only the one with the model loaded is eligible, though
// the other scores better.
func TestLoadedOnlyPicksTheLoadedInstance(t *testing.T) {
	r := NewResolver(seededResolverStore(t, loadedOnlyNow), func() time.Time { return loadedOnlyNow }, nil)
	r.SetLoadedModelChecker(&fakeLoaded{byServer: map[string][]string{"srv_slow": {"qwen2.5"}}})

	target, err := r.Resolve(context.Background(), auth.Token{}, loadedOnlyRequest())
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if target.ServerID != "srv_slow" {
		t.Fatalf("target.ServerID = %q, want srv_slow, the one with the model loaded", target.ServerID)
	}
}

// With the model loaded nowhere the request is refused at once: no cold
// instance 0, no wait, no demand for another instance.
func TestLoadedOnlyRefusesWhenNoneLoaded(t *testing.T) {
	r := NewResolver(instanceCandidateStore(t, loadedOnlyNow, 0), func() time.Time { return loadedOnlyNow }, nil)
	r.SetInstanceSource(&fakeInstanceSource{views: map[string]InstanceView{"map_inst": {Replicable: true, Parallelism: 1}}})
	r.SetInstanceActivityChecker(&fakeInstanceActivity{byKey: map[string]int{}})
	r.SetLoadedModelChecker(&fakeLoaded{byServer: map[string][]string{"srv_inst": {"some-other-model"}}})
	adm := timeoutAdmission()
	sink := &fakeDemandSink{}
	r.SetAdmissionController(adm)
	r.SetDemandSink(sink)

	_, err := r.Resolve(context.Background(), auth.Token{}, loadedOnlyRequest())
	if !errors.Is(err, ErrNoLoadedInstance) {
		t.Fatalf("Resolve err = %v, want ErrNoLoadedInstance", err)
	}
	requireNoWaitNoDemand(t, adm, sink)
}

// A resolver without loaded-model data (no checker) knows of no loaded
// instance, so a loaded-only request is refused rather than served blind.
func TestLoadedOnlyTreatsUnknownAsNotLoaded(t *testing.T) {
	r := NewResolver(seededResolverStore(t, loadedOnlyNow), func() time.Time { return loadedOnlyNow }, nil)

	_, err := r.Resolve(context.Background(), auth.Token{}, loadedOnlyRequest())
	if !errors.Is(err, ErrNoLoadedInstance) {
		t.Fatalf("Resolve err = %v, want ErrNoLoadedInstance (unknown loaded state is not loaded)", err)
	}
}

// Every loaded candidate at its cap refuses the request at once, with or
// without a queue to park in: it is neither parked, nor served over the cap,
// nor sent to a free instance that has the model not loaded, and it signals no
// demand.
func TestLoadedOnlyNeverParks(t *testing.T) {
	// Instance 2 has the model loaded and is at its parallelism; instance 0 is
	// free but cold.
	instances := func(t *testing.T, queue bool) (*Resolver, *fakeAdmission, *fakeDemandSink) {
		r := NewResolver(instanceCandidateStore(t, loadedOnlyNow, 0), func() time.Time { return loadedOnlyNow }, nil)
		r.SetInstanceSource(&fakeInstanceSource{views: map[string]InstanceView{"map_inst": {Replicable: true, Parallelism: 1, Running: []int{2}}}})
		r.SetInstanceActivityChecker(&fakeInstanceActivity{byKey: map[string]int{"map_inst#2": 1}})
		r.SetLoadedModelChecker(&fakeLoaded{byServer: map[string][]string{"srv_inst": {"qwen2.5#2"}}})
		sink := &fakeDemandSink{}
		r.SetDemandSink(sink)
		var adm *fakeAdmission
		if queue {
			adm = timeoutAdmission()
			r.SetAdmissionController(adm)
		}
		return r, adm, sink
	}
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T) (*Resolver, *fakeAdmission, *fakeDemandSink)
		req   func() inference.Request
	}{
		{"instances with a queue", func(t *testing.T) (*Resolver, *fakeAdmission, *fakeDemandSink) { return instances(t, true) }, loadedOnlyRequest},
		{"instances without a queue", func(t *testing.T) (*Resolver, *fakeAdmission, *fakeDemandSink) { return instances(t, false) }, loadedOnlyRequest},
		{"a server override", func(t *testing.T) (*Resolver, *fakeAdmission, *fakeDemandSink) { return instances(t, true) }, func() inference.Request {
			req := loadedOnlyRequest()
			req.ServerOverrideID = "srv_inst"
			return req
		}},
		{"a server cap without a queue", func(t *testing.T) (*Resolver, *fakeAdmission, *fakeDemandSink) {
			r := NewResolver(singleCapCandidateStore(t, loadedOnlyNow, 1), func() time.Time { return loadedOnlyNow }, nil)
			r.SetServerActivityChecker(&fakeActivity{inFlight: map[string]int{"srv_only": 1}}, 30*time.Second)
			r.SetLoadedModelChecker(&fakeLoaded{byServer: map[string][]string{"srv_only": {"qwen2.5"}}})
			sink := &fakeDemandSink{}
			r.SetDemandSink(sink)
			return r, nil, sink
		}, loadedOnlyRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, adm, sink := tc.setup(t)
			target, err := r.Resolve(context.Background(), auth.Token{}, tc.req())
			if !errors.Is(err, ErrNoLoadedInstance) {
				t.Fatalf("Resolve = %q (%q), %v; want ErrNoLoadedInstance", target.ServerID, target.InstanceKey, err)
			}
			requireNoWaitNoDemand(t, adm, sink)
		})
	}
}

// A vendor account serving the same name is never the target of a loaded-only
// request, in vendor_first mode (where it would win) or as the fallback when
// nothing self-hosted is loaded.
func TestLoadedOnlySkipsVendorAccounts(t *testing.T) {
	for _, tc := range []struct {
		name    string
		loaded  map[string][]string
		wantErr error
	}{
		{"a loaded self-hosted instance", map[string][]string{"srv_slow": {"qwen2.5"}}, nil},
		{"nothing loaded", map[string][]string{}, ErrNoLoadedInstance},
	} {
		for _, mode := range []string{vendorRoutingModeVendorFirst, vendorRoutingModeFallbackOnly} {
			t.Run(tc.name+" "+mode, func(t *testing.T) {
				store := seededResolverStore(t, loadedOnlyNow)
				seedVendorAccount(t, store, loadedOnlyNow, "acc_openai", vendorOwner, VendorOpenAI, vendorKey, "", "qwen-coder", APIFlavorOpenAI)
				r := vendorResolver(store, loadedOnlyNow, true, mode)
				r.SetLoadedModelChecker(&fakeLoaded{byServer: tc.loaded})

				target, err := r.Resolve(context.Background(), ownerToken(), loadedOnlyRequest())
				if target.VendorAccountID != "" {
					t.Fatalf("target = vendor account %q, want no vendor target", target.VendorAccountID)
				}
				if tc.wantErr != nil {
					if !errors.Is(err, tc.wantErr) {
						t.Fatalf("Resolve err = %v, want %v", err, tc.wantErr)
					}
					return
				}
				if err != nil || target.ServerID != "srv_slow" {
					t.Fatalf("Resolve = %q, %v; want srv_slow", target.ServerID, err)
				}
			})
		}
	}
}

// A server override is held to the same rule: the named server must have the
// model loaded.
func TestLoadedOnlyServerOverrideHonoursLoaded(t *testing.T) {
	r := NewResolver(seededResolverStore(t, loadedOnlyNow), func() time.Time { return loadedOnlyNow }, nil)
	r.SetLoadedModelChecker(&fakeLoaded{byServer: map[string][]string{"srv_slow": {"qwen2.5"}}})

	req := loadedOnlyRequest()
	req.ServerOverrideID = "srv_fast"
	if _, err := r.Resolve(context.Background(), auth.Token{}, req); !errors.Is(err, ErrNoLoadedInstance) {
		t.Fatalf("override to srv_fast: err = %v, want ErrNoLoadedInstance (the model is not loaded there)", err)
	}
	req.ServerOverrideID = "srv_slow"
	target, err := r.Resolve(context.Background(), auth.Token{}, req)
	if err != nil || target.ServerID != "srv_slow" {
		t.Fatalf("override to srv_slow = %q, %v; want srv_slow", target.ServerID, err)
	}
}

// A model group is not eligible for a loaded-only request, even with every
// member loaded.
func TestLoadedOnlyRefusesGroups(t *testing.T) {
	r := NewResolver(seededGroupStore(t, loadedOnlyNow), func() time.Time { return loadedOnlyNow }, nil)
	r.SetGroupResolver(twoMemberGroup("sticky"))
	r.SetLoadedModelChecker(&fakeLoaded{byServer: map[string][]string{"srv_a": {"coder-a-up"}, "srv_b": {"coder-b-up"}}})

	req := groupReq("")
	req.LoadedOnly = true
	if _, err := r.Resolve(context.Background(), auth.Token{}, req); !errors.Is(err, ErrModelNotCapable) {
		t.Fatalf("Resolve err = %v, want ErrModelNotCapable", err)
	}
}

// A loaded-only request neither follows the token's affinity pin (which may
// name a server the model is not loaded on) nor writes or moves one: it is no
// turn of the conversation the pin keeps together.
func TestLoadedOnlyIgnoresTheAffinityPin(t *testing.T) {
	store := seededResolverStore(t, loadedOnlyNow)
	r := NewResolver(store, func() time.Time { return loadedOnlyNow }, nil)
	token := auth.Token{ID: "tok_dev", UserID: "usr_dev", Active: true}
	key := AffinityKey{APITokenID: "tok_dev", Model: "qwen-coder", APIFlavor: APIFlavorOpenAI}

	// Nothing loaded yet: the ordinary request pins the better-scoring srv_fast.
	if target, err := r.Resolve(context.Background(), token, chatRequest("qwen-coder")); err != nil || target.ServerID != "srv_fast" {
		t.Fatalf("pinning Resolve = %q, %v; want srv_fast", target.ServerID, err)
	}
	r.SetLoadedModelChecker(&fakeLoaded{byServer: map[string][]string{"srv_slow": {"qwen2.5"}}})

	target, err := r.Resolve(context.Background(), token, loadedOnlyRequest())
	if err != nil || target.ServerID != "srv_slow" {
		t.Fatalf("loaded-only Resolve = %q, %v; want srv_slow, not the pinned srv_fast", target.ServerID, err)
	}
	pin, ok, err := store.Affinity(context.Background(), key)
	if err != nil || !ok || pin.ServerID != "srv_fast" {
		t.Fatalf("pin = %+v (ok %v, err %v), want it left on srv_fast", pin, ok, err)
	}

	// Without a pin, a loaded-only request writes none.
	if err := store.DeleteAffinity(context.Background(), key); err != nil {
		t.Fatalf("DeleteAffinity: %v", err)
	}
	if _, err := r.Resolve(context.Background(), token, loadedOnlyRequest()); err != nil {
		t.Fatalf("loaded-only Resolve: %v", err)
	}
	if _, ok, err := store.Affinity(context.Background(), key); err != nil || ok {
		t.Fatalf("pin after a loaded-only request: ok %v, err %v; want none", ok, err)
	}
}
