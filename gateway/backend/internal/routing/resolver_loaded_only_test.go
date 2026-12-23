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

// Of two candidates only the one with the model loaded is eligible, even where
// ordinary routing takes the cold one: here the loaded srv_slow's known context
// window is too small for the request, so without the flag the context-fit
// filter sends it to srv_fast, which would load the model. A loaded-only
// request keeps to srv_slow (the filter fails open on an empty set, as for
// every request).
func TestLoadedOnlyPicksTheLoadedInstance(t *testing.T) {
	ctx := context.Background()
	store := seededResolverStore(t, loadedOnlyNow)
	if err := store.UpdateMappingContextProbe(ctx, "map_slow", 8, loadedOnlyNow); err != nil {
		t.Fatalf("UpdateMappingContextProbe: %v", err)
	}
	r := NewResolver(store, func() time.Time { return loadedOnlyNow }, nil)
	r.SetLoadedModelChecker(&fakeLoaded{byServer: map[string][]string{"srv_slow": {"qwen2.5"}}})
	req := loadedOnlyRequest()
	req.MaxTokens = 64

	ordinary := req
	ordinary.LoadedOnly = false
	if target, err := r.Resolve(ctx, auth.Token{}, ordinary); err != nil || target.ServerID != "srv_fast" {
		t.Fatalf("ordinary Resolve = %q, %v; want the cold srv_fast (the fixture's premise)", target.ServerID, err)
	}
	target, err := r.Resolve(ctx, auth.Token{}, req)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if target.ServerID != "srv_slow" {
		t.Fatalf("target.ServerID = %q, want srv_slow, the one with the model loaded", target.ServerID)
	}
}

// twoCappedServersStore is seededResolverStore with max_concurrency 1 on both
// mappings, and srv_slow's latency set to latencySlow.
func twoCappedServersStore(t *testing.T, latencySlow int) *MemoryStore {
	t.Helper()
	ctx := context.Background()
	store := NewMemoryStore()
	for _, s := range []struct {
		serverID, appID, mappingID string
		latency                    int
	}{
		{"srv_fast", "app_fast", "map_fast", 100},
		{"srv_slow", "app_slow", "map_slow", latencySlow},
	} {
		must(t, store.CreateAIServer(ctx, AIServer{ID: s.serverID, Name: s.serverID, Domain: s.serverID + ".test", Status: ServerStatusActive, HealthStatus: HealthHealthy, CreatedAt: loadedOnlyNow, UpdatedAt: loadedOnlyNow}))
		must(t, store.CreateApplication(ctx, Application{ID: s.appID, ServerID: s.serverID, Type: ProviderMock, Port: 8000, Scheme: "http", APIFlavors: []string{APIFlavorOpenAI}, Priority: 10, Weight: 50, TimeoutMS: 30000, Status: ServerStatusActive, CreatedAt: loadedOnlyNow, UpdatedAt: loadedOnlyNow}))
		must(t, store.CreateMapping(ctx, ModelMapping{ID: s.mappingID, ApplicationID: s.appID, GatewayModelName: "qwen-coder", AppModelName: "qwen2.5", MaxConcurrency: 1, Status: ServerStatusActive, CreatedAt: loadedOnlyNow, UpdatedAt: loadedOnlyNow}))
		must(t, store.UpsertTelemetry(ctx, ServerTelemetry{ServerID: s.serverID, ReportedAt: loadedOnlyNow, LatencyMS: s.latency, ProviderHealth: "{}", Capabilities: "{}", RawSummary: "{}", UpdatedAt: loadedOnlyNow}))
	}
	return store
}

// With some loaded candidates at their cap a loaded-only request is served by
// one under its cap, and never fails open onto a capped one: when the only one
// under its cap is not viable, it is refused, where an ordinary request would
// be served over srv_fast's cap.
func TestLoadedOnlyServesUnderCapOnly(t *testing.T) {
	for _, tc := range []struct {
		name        string
		latencySlow int
		wantErr     error
	}{
		{"the under-cap candidate is viable", 900, nil},
		// A latency this high drives srv_slow's score below zero (Score not viable).
		{"the under-cap candidate is not viable", 100000, ErrNoLoadedInstance},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := NewResolver(twoCappedServersStore(t, tc.latencySlow), func() time.Time { return loadedOnlyNow }, nil)
			r.SetServerActivityChecker(&fakeActivity{inFlight: map[string]int{"srv_fast": 1}}, 0)
			r.SetLoadedModelChecker(&fakeLoaded{byServer: map[string][]string{"srv_fast": {"qwen2.5"}, "srv_slow": {"qwen2.5"}}})
			sink := &fakeDemandSink{}
			r.SetDemandSink(sink)

			target, err := r.Resolve(context.Background(), auth.Token{}, loadedOnlyRequest())
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("Resolve = %q, %v; want %v", target.ServerID, err, tc.wantErr)
				}
				ordinary, oerr := r.Resolve(context.Background(), auth.Token{}, chatRequest("qwen-coder"))
				if oerr != nil || ordinary.ServerID != "srv_fast" {
					t.Fatalf("ordinary Resolve = %q, %v; want the fail-open onto the capped srv_fast (the fixture's premise)", ordinary.ServerID, oerr)
				}
			} else if err != nil || target.ServerID != "srv_slow" {
				t.Fatalf("Resolve = %q, %v; want srv_slow, the loaded one under its cap", target.ServerID, err)
			}
			requireNoWaitNoDemand(t, nil, sink)
		})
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

// fakeStrictLoaded is a LoadedOnlyModelChecker whose loaded-only read may disagree with
// its ordinary one, as the gateway's registry does after a dispatch outside its poll.
type fakeStrictLoaded struct {
	fakeLoaded
	strict map[string][]string
}

func (f *fakeStrictLoaded) LoadedOnlyAppModels(_, serverID string) []string {
	return f.strict[serverID]
}

// A checker that also answers the loaded-only read is asked that read for a loaded-only
// request, on the plain path and on a server override alike, while ordinary routing keeps
// its ordinary read: here srv_slow reads loaded for ordinary routing but unknown for a
// loaded-only request, which is therefore refused, and srv_fast the other way round.
func TestLoadedOnlyReadsTheLoadedOnlyCheck(t *testing.T) {
	r := NewResolver(seededResolverStore(t, loadedOnlyNow), func() time.Time { return loadedOnlyNow }, nil)
	checker := &fakeStrictLoaded{fakeLoaded: fakeLoaded{byServer: map[string][]string{"srv_slow": {"qwen2.5"}}}}
	r.SetLoadedModelChecker(checker)

	if target, err := r.Resolve(context.Background(), auth.Token{}, chatRequest("qwen-coder")); err != nil || target.ServerID != "srv_slow" {
		t.Fatalf("ordinary Resolve = %q, %v; want srv_slow, loaded per the ordinary read", target.ServerID, err)
	}
	if _, err := r.Resolve(context.Background(), auth.Token{}, loadedOnlyRequest()); !errors.Is(err, ErrNoLoadedInstance) {
		t.Fatalf("loaded-only Resolve err = %v, want ErrNoLoadedInstance (the loaded-only read knows nothing loaded)", err)
	}
	override := loadedOnlyRequest()
	override.ServerOverrideID = "srv_slow"
	if _, err := r.Resolve(context.Background(), auth.Token{}, override); !errors.Is(err, ErrNoLoadedInstance) {
		t.Fatalf("loaded-only override to srv_slow: err = %v, want ErrNoLoadedInstance", err)
	}

	checker.strict = map[string][]string{"srv_fast": {"qwen2.5"}}
	target, err := r.Resolve(context.Background(), auth.Token{}, loadedOnlyRequest())
	if err != nil || target.ServerID != "srv_fast" {
		t.Fatalf("loaded-only Resolve = %q, %v; want srv_fast, loaded per the loaded-only read", target.ServerID, err)
	}
	if target.ApplicationID != "app_fast" {
		t.Fatalf("target.ApplicationID = %q, want app_fast", target.ApplicationID)
	}
}
