package wlrt

import (
	"context"
	"errors"
	"op-ai-server-agent/internal/sample"
	"op-ai-server-agent/internal/wlrt/vm"
	"slices"
	"strings"
	"sync"
	"testing"
)

// TestDocumentImageFieldsOmittedWhenEmpty pins that a document without image
// fields parses to nil slices and re-marshals without their keys, so an agent
// without the image feature sees a byte-identical document.
func TestDocumentImageFieldsOmittedWhenEmpty(t *testing.T) {
	doc, err := parseDocument([]byte(`{"etag":"e","router_port":1,"router_token":"t","containers":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	if doc.HeldImages != nil || doc.ImageNames != nil {
		t.Fatalf("held %v names %v, want nil", doc.HeldImages, doc.ImageNames)
	}
	raw, err := marshalDocument(doc)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"held_images", "image_names"} {
		if strings.Contains(string(raw), key) {
			t.Errorf("%s has %s", raw, key)
		}
	}
	doc, err = parseDocument([]byte(`{"etag":"e","containers":[],"held_images":[{"image":"i","reason":"next"}],"image_names":["a"]}`))
	if err != nil || len(doc.HeldImages) != 1 || doc.HeldImages[0] != (HeldImage{Image: "i", Reason: "next"}) || doc.ImageNames[0] != "a" {
		t.Fatalf("doc = %+v, %v", doc, err)
	}
	raw, _ = marshalDocument(doc)
	if !strings.Contains(string(raw), `"held_images":[{"image":"i","reason":"next"}]`) || !strings.Contains(string(raw), `"image_names":["a"]`) {
		t.Errorf("marshal = %s", raw)
	}
}

// ---- delivered images (op-images.invalid) ----

// fakeImageStore is an ImageStore: ids maps a reference to its Docker image
// ID; every lookup and collection is recorded. collectGate, when set, holds
// every Collect until it closes (or ctx ends).
type fakeImageStore struct {
	mu          sync.Mutex
	ids         map[string]string
	lookups     []string
	collects    [][]string
	inFlight    int
	maxInFlight int
	collectGate chan struct{}
	kind        string
	// vm are the references whose image the VM prepared.
	vm map[string]bool
}

func newFakeImageStore() *fakeImageStore {
	return &fakeImageStore{ids: map[string]string{}, kind: "classic", vm: map[string]bool{}}
}

func (f *fakeImageStore) VMPrepared(ref string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lookups = append(f.lookups, ref)
	return f.vm[ref]
}

func (f *fakeImageStore) DockerImage(ref string) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lookups = append(f.lookups, ref)
	id, ok := f.ids[ref]
	return id, ok
}

func (f *fakeImageStore) Collect(ctx context.Context, keep []string) {
	f.mu.Lock()
	f.inFlight++
	f.maxInFlight = max(f.maxInFlight, f.inFlight)
	gate := f.collectGate
	f.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.inFlight--
	f.collects = append(f.collects, slices.Clone(keep))
}

func (f *fakeImageStore) Status(refs []string) []sample.WorkloadImageEntry {
	f.mu.Lock()
	defer f.mu.Unlock()
	sorted := slices.Compact(slices.Sorted(slices.Values(refs)))
	out := make([]sample.WorkloadImageEntry, 0, len(sorted))
	for _, ref := range sorted {
		state := "missing"
		if _, ok := f.ids[ref]; ok {
			state = "present"
		}
		out = append(out, sample.WorkloadImageEntry{Image: ref, State: state})
	}
	return out
}

func (f *fakeImageStore) StoreKind() string { return f.kind }

func (f *fakeImageStore) lookupCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.lookups)
}

func (f *fakeImageStore) collected() [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.collects)
}

func (f *fakeImageStore) set(ref, id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ids[ref] = id
}

// deliveredRef is a storage-delivered image reference of name whose index
// digest repeats hex digit d.
func deliveredRef(name, d string) string {
	return "op-images.invalid/" + name + "@sha256:" + strings.Repeat(d, 64)
}

func deliveredSpec(id, ref string) ContainerSpec {
	s := wspec(id, modePinned)
	s.Image = ref
	return s
}

// TestReservedHostNeverPulls (Review Focus 6): a container entry on the
// reserved host whose image the store does not hold backs off with
// image_not_delivered and is never pulled; nor is one whose image the store
// names but Docker lost, nor one on a runtime without an image store.
func TestReservedHostNeverPulls(t *testing.T) {
	ref := deliveredRef("agent-codex", "a")
	t.Run("store has no entry", func(t *testing.T) {
		fd := newFakeDocker()
		st := newFakeImageStore()
		h := newHarness(t, fd, func(o *Options) { o.Images = st })
		h.r.Apply(docOf(deliveredSpec("a", ref)))
		got := h.waitState("a", StateBackoff)
		if got.Reason != ReasonImageNotDelivered {
			t.Fatalf("reason %q, want %q", got.Reason, ReasonImageNotDelivered)
		}
		if pulls := fd.callsWith("pull "); len(pulls) != 0 {
			t.Fatalf("pulled %v", pulls)
		}
		if creates := fd.callsWith("create "); len(creates) != 0 {
			t.Fatalf("created %v without a delivered image", creates)
		}
	})
	t.Run("Docker lost the image", func(t *testing.T) {
		fd := newFakeDocker()
		st := newFakeImageStore()
		st.set(ref, "sha256:cfg") // the fake Docker does not hold it: Create answers not found
		h := newHarness(t, fd, func(o *Options) { o.Images = st })
		h.r.Apply(docOf(deliveredSpec("a", ref)))
		if got := h.waitState("a", StateBackoff); got.Reason != ReasonImageNotDelivered {
			t.Fatalf("reason %q, want %q", got.Reason, ReasonImageNotDelivered)
		}
		if pulls := fd.callsWith("pull "); len(pulls) != 0 {
			t.Fatalf("pulled %v", pulls)
		}
	})
	t.Run("no image store", func(t *testing.T) {
		fd := newFakeDocker()
		h := newHarness(t, fd, nil)
		h.r.Apply(docOf(deliveredSpec("a", ref)))
		if got := h.waitState("a", StateBackoff); got.Reason != ReasonImageNotDelivered {
			t.Fatalf("reason %q, want %q", got.Reason, ReasonImageNotDelivered)
		}
		if pulls := fd.callsWith("pull "); len(pulls) != 0 {
			t.Fatalf("pulled %v", pulls)
		}
		if h.r.ImageStatus() != nil {
			t.Error("ImageStatus without an image store is not nil")
		}
	})
}

// TestReservedHostCreatesByImageID: a delivered image is created by the
// Docker image ID the store holds, and the status names the reference it
// runs.
func TestReservedHostCreatesByImageID(t *testing.T) {
	ref := deliveredRef("agent-codex", "a")
	fd := newFakeDocker()
	fd.images["sha256:cfg"] = true
	st := newFakeImageStore()
	st.set(ref, "sha256:cfg")
	h := newHarness(t, fd, func(o *Options) { o.Images = st })
	h.r.Apply(docOf(deliveredSpec("a", ref)))
	got := h.waitState("a", StateRunning)
	run := fd.running()
	if len(run) != 1 || run[0].image != "sha256:cfg" {
		t.Fatalf("running %+v, want one container of image sha256:cfg", run)
	}
	if got.RunningImage != ref {
		t.Fatalf("RunningImage %q, want %q", got.RunningImage, ref)
	}
	if pulls := fd.callsWith("pull "); len(pulls) != 0 {
		t.Fatalf("pulled %v", pulls)
	}
}

// TestReservedHostStillChecksAllowlist: the local allowlist runs first, on
// the reference as named, before the store is asked.
func TestReservedHostStillChecksAllowlist(t *testing.T) {
	ref := deliveredRef("agent-codex", "a")
	fd := newFakeDocker()
	fd.images["sha256:cfg"] = true
	st := newFakeImageStore()
	st.set(ref, "sha256:cfg")
	h := newHarness(t, fd, func(o *Options) {
		o.Images = st
		o.AllowGatewayImages = false
		o.AllowedImages = []string{"ghcr.io/acme/tool"}
	})
	h.r.Apply(docOf(deliveredSpec("a", ref)))
	if got := h.waitState("a", StateNotPermitted); got.Reason != ReasonImageNotAllowed {
		t.Fatalf("reason %q, want %q", got.Reason, ReasonImageNotAllowed)
	}
	h.settled()
	if n := st.lookupCount(); n != 0 {
		t.Fatalf("%d store lookups for an image the allowlist refuses", n)
	}
	if creates := fd.callsWith("create "); len(creates) != 0 {
		t.Fatalf("created %v", creates)
	}
}

// TestVMGCKeepsHeldImages (Review Focus 10): the vm collector keeps every
// held image, also one no entry uses.
func TestVMGCKeepsHeldImages(t *testing.T) {
	h, api := vmHarness(t, newFakeDocker(), nil)
	api.fd.images[testImage] = true
	next, rollback := deliveredRef("agent-codex", "b"), deliveredRef("agent-codex", "c")
	doc := docOf(vmSpec("a", modePinned))
	doc.HeldImages = []HeldImage{{Image: next, Reason: "next"}, {Image: rollback, Reason: "rollback"}}
	h.r.Apply(doc)
	h.waitState("a", StateRunning)
	h.waitFor("the startup collection", func() bool { return len(api.fd.callsWith("gc ")) == 1 })
	want := "gc " + strings.Join(sortedStrings(testImage, next, rollback), ",")
	if got := api.fd.callsWith("gc "); got[0] != want {
		t.Fatalf("collection %q, want %q", got[0], want)
	}
}

// TestStartupSweepKeepsCachedHeldImages (Review Focus 10): the cached
// document, applied before the first gateway document, already names the
// held images: the startup collections -- the store's right away, the vm
// collector's after the vm sweep -- keep them.
func TestStartupSweepKeepsCachedHeldImages(t *testing.T) {
	st := newFakeImageStore()
	h, api := vmHarness(t, newFakeDocker(), func(o *Options) { o.Images = st })
	gate := make(chan struct{})
	api.sweepGate = gate
	next, rollback := deliveredRef("agent-codex", "b"), deliveredRef("agent-codex", "c")
	cached := docOf()
	cached.HeldImages = []HeldImage{{Image: next, Reason: "next"}, {Image: rollback, Reason: "rollback"}}
	h.r.Apply(cached)
	h.waitFor("the store's startup collection", func() bool { return len(st.collected()) >= 1 })
	want := sortedStrings(next, rollback)
	if got := st.collected()[0]; !slices.Equal(got, want) {
		t.Fatalf("store keep %v, want %v", got, want)
	}
	if got := api.fd.callsWith("gc "); len(got) != 0 {
		t.Fatalf("vm collection %v before the vm sweep", got)
	}
	close(gate)
	h.waitFor("the vm startup collection", func() bool { return len(api.fd.callsWith("gc ")) == 1 })
	if got := api.fd.callsWith("gc ")[0]; got != "gc "+strings.Join(want, ",") {
		t.Fatalf("vm collection %q, want the held images", got)
	}
	for _, keep := range st.collected() {
		if !slices.Equal(keep, want) {
			t.Fatalf("store keep %v, want %v", keep, want)
		}
	}
}

// TestImageVerdicts: each image name the document lists, and each name of a
// delivered reference the host keeps, gets the local allowlist's verdict;
// the allowlist itself is never reported.
func TestImageVerdicts(t *testing.T) {
	held := deliveredRef("held-tool", "d")
	doc := docOf()
	doc.ImageNames = []string{"my-tool", "agent-codex"}
	doc.HeldImages = []HeldImage{{Image: held, Reason: "next"}}
	for _, tc := range []struct {
		name    string
		gateway bool
		want    []sample.WorkloadImageVerdict
	}{
		{"allowlist", false, []sample.WorkloadImageVerdict{{Name: "agent-codex", Allowed: true}, {Name: "held-tool", Allowed: false}, {Name: "my-tool", Allowed: false}}},
		{"gateway images", true, []sample.WorkloadImageVerdict{{Name: "agent-codex", Allowed: true}, {Name: "held-tool", Allowed: true}, {Name: "my-tool", Allowed: true}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, newFakeDocker(), func(o *Options) {
				o.Images = newFakeImageStore()
				o.AllowGatewayImages = tc.gateway
				o.AllowedImages = []string{"op-images.invalid/agent-codex"}
			})
			h.r.Apply(doc)
			got := h.r.ImageStatus()
			if got == nil || !slices.Equal(got.Verdicts, tc.want) {
				t.Fatalf("verdicts %+v, want %+v", got, tc.want)
			}
		})
	}
}

// TestImageStatusListsUsedAndHeld: the image status has one entry per
// delivered reference a spec uses or the document holds (a registry image
// is not the store's), and the store's kind.
func TestImageStatusListsUsedAndHeld(t *testing.T) {
	used, shared, held := deliveredRef("agent-codex", "a"), deliveredRef("tool", "b"), deliveredRef("agent-codex", "c")
	st := newFakeImageStore()
	st.set(used, "sha256:cfg")
	h := newHarness(t, newFakeDocker(), func(o *Options) { o.Images = st })
	a, b, c := deliveredSpec("a", used), deliveredSpec("b", shared), deliveredSpec("c", shared)
	a.Mode, b.Mode, c.Mode = modeOnDemand, modeOnDemand, modeOnDemand
	doc := docOf(a, b, c, wspec("reg", modeOnDemand))
	doc.HeldImages = []HeldImage{{Image: held, Reason: "rollback"}}
	h.r.Apply(doc)
	got := h.r.ImageStatus()
	want := []sample.WorkloadImageEntry{{Image: used, State: "present"}, {Image: shared, State: "missing"}, {Image: held, State: "missing"}}
	slices.SortFunc(want, func(x, y sample.WorkloadImageEntry) int { return strings.Compare(x.Image, y.Image) })
	if got == nil || !slices.Equal(got.Entries, want) || got.Store != "classic" {
		t.Fatalf("image status %+v, want entries %+v in store classic", got, want)
	}
}

// TestImageStoreCollectsAfterApplyAndForget: the store collects after each
// apply, after each stop and once a removed container is forgotten, with
// what is still used or held, one collection at a time. The stop and the
// removal are each followed by no Apply: only their own collection can
// drop the image they released.
func TestImageStoreCollectsAfterApplyAndForget(t *testing.T) {
	ref := deliveredRef("agent-codex", "a")
	fd := newFakeDocker()
	fd.images["sha256:cfg"] = true
	st := newFakeImageStore()
	st.set(ref, "sha256:cfg")
	h := newHarness(t, fd, func(o *Options) { o.Images = st })
	h.r.Apply(docOf(deliveredSpec("a", ref)))
	h.waitState("a", StateRunning)
	h.waitFor("the collection after the apply", func() bool { return len(st.collected()) >= 1 })
	if got := st.collected()[0]; !slices.Equal(got, []string{ref}) {
		t.Fatalf("keep %v, want [%s]", got, ref)
	}
	collectedSince := func(n int, want []string) func() bool {
		return func() bool {
			c := st.collected()
			for _, keep := range c[min(n, len(c)):] {
				if slices.Equal(keep, want) {
					return true
				}
			}
			return false
		}
	}

	// a moves to a registry image: the apply's collection keeps ref (a
	// still runs it), the one after the stop (stopDone) no longer does.
	n := len(st.collected())
	moved := wspec("a", modePinned)
	moved.SpecHash = "h2-a"
	h.r.Apply(docOf(moved))
	h.waitFor("the collection after the stop", collectedSince(n, []string{testImage}))
	if got := st.collected()[n]; !slices.Contains(got, ref) {
		t.Fatalf("the apply's collection %v does not keep the image a still runs", got)
	}
	h.waitState("a", StateRunning)

	// a leaves: the apply's collection keeps what a runs, the one after its
	// stop and forget keeps nothing.
	n = len(st.collected())
	h.r.Apply(docOf())
	h.waitFor("the collection after the forget", collectedSince(n, nil))
	if got := st.collected()[n]; !slices.Equal(got, []string{testImage}) {
		t.Fatalf("the apply's collection %v, want the image a still runs", got)
	}

	// One collection at a time: those asked for meanwhile run afterwards.
	gate := make(chan struct{})
	st.mu.Lock()
	st.collectGate = gate
	st.mu.Unlock()
	other := deliveredRef("tool", "b")
	b := deliveredSpec("b", other)
	b.Mode = modeOnDemand
	h.r.Apply(docOf(b))
	h.r.Apply(docOf(b, wspec("reg", modeOnDemand)))
	h.settled()
	close(gate)
	h.waitFor("the collection with the last document", collectedSince(0, sortedStrings(other, testImage)))
	st.mu.Lock()
	maxInFlight := st.maxInFlight
	st.mu.Unlock()
	if maxInFlight != 1 {
		t.Fatalf("%d collections ran at once, want one at a time", maxInFlight)
	}
}

// TestReservedHostOtherSpellingsRefused (finding 1): the reserved host in
// any other spelling -- upper case, with a port -- or with a malformed name
// is refused as image_ref_invalid: never pulled, never created, the store
// never asked.
func TestReservedHostOtherSpellingsRefused(t *testing.T) {
	hex := strings.Repeat("a", 64)
	for _, image := range []string{
		"OP-IMAGES.INVALID/agent-codex@sha256:" + hex,
		"Op-Images.Invalid/agent-codex@sha256:" + hex,
		"op-images.invalid:443/agent-codex@sha256:" + hex,
		"OP-IMAGES.INVALID:5000/agent-codex@sha256:" + hex,
		"op-images.invalid/Agent-Codex@sha256:" + hex,
	} {
		t.Run(image, func(t *testing.T) {
			if !onReservedHost(image) {
				t.Fatalf("%s is not on the reserved host", image)
			}
			fd := newFakeDocker()
			st := newFakeImageStore()
			st.set(image, "sha256:cfg")
			fd.images["sha256:cfg"], fd.images[image] = true, true
			h := newHarness(t, fd, func(o *Options) { o.Images = st })
			h.r.Apply(docOf(deliveredSpec("a", image)))
			if got := h.waitState("a", StateNotPermitted); got.Reason != ReasonImageRefInvalid {
				t.Fatalf("reason %q, want %q", got.Reason, ReasonImageRefInvalid)
			}
			h.settled()
			if calls := callsOf(fd.allCalls(), "pull ", "create "); len(calls) != 0 {
				t.Fatalf("calls %v", calls)
			}
			if n := st.lookupCount(); n != 0 {
				t.Fatalf("%d store lookups", n)
			}
			if _, _, err := h.r.Ensure(context.Background(), "a"); !errors.Is(err, ErrUnavailable{Reason: ReasonNotPermitted}) {
				t.Fatalf("Ensure = %v, want not_permitted", err)
			}
		})
	}
	for _, image := range []string{"ghcr.io/op-images.invalid/x" + testDigest, "op-images.invalid.example/x" + testDigest, "x" + testDigest} {
		if onReservedHost(image) {
			t.Errorf("%s counted as the reserved host", image)
		}
	}
}

// TestImageNotDeliveredFailsSessionsFast (finding 2): a session start on an
// image that is not delivered fails with image_not_delivered, at once also
// for a caller that arrives during the backoff; once the store holds the
// image, the next caller starts it without waiting out the backoff.
func TestImageNotDeliveredFailsSessionsFast(t *testing.T) {
	ref := deliveredRef("agent-codex", "a")
	fd := newFakeDocker()
	st := newFakeImageStore()
	h := newHarness(t, fd, func(o *Options) { o.Images = st })
	spec := deliveredSpec("a", ref)
	spec.Mode = modeOnDemand
	h.r.Apply(docOf(spec))
	want := ErrUnavailable{Reason: ReasonImageNotDelivered}
	if res := recvEnsure(t, h.ensureAsync("a")); !errors.Is(res.err, want) {
		t.Fatalf("first caller: %v, want %v", res.err, want)
	}
	h.waitState("a", StateBackoff)
	lookups := st.lookupCount()
	// No clock advance: the backoff and the startup timeout are both still
	// running, so only a fast answer arrives here.
	if res := recvEnsure(t, h.ensureAsync("a")); !errors.Is(res.err, want) {
		t.Fatalf("caller during the backoff: %v, want %v", res.err, want)
	}
	if got := callsOf(fd.allCalls(), "pull "); len(got) != 0 {
		t.Fatalf("pulled %v", got)
	}

	st.set(ref, "sha256:cfg")
	fd.mu.Lock()
	fd.images["sha256:cfg"] = true
	fd.mu.Unlock()
	res := recvEnsure(t, h.ensureAsync("a"))
	if res.err != nil {
		t.Fatalf("caller after the delivery: %v", res.err)
	}
	res.release()
	if st.lookupCount() <= lookups {
		t.Fatal("the store was not asked again")
	}
}

// TestImageStatusNilAfterClose (finding 6): a closed runtime reports no
// image status rather than every image missing.
func TestImageStatusNilAfterClose(t *testing.T) {
	st := newFakeImageStore()
	h := newHarness(t, newFakeDocker(), func(o *Options) { o.Images = st })
	doc := docOf()
	doc.HeldImages = []HeldImage{{Image: deliveredRef("agent-codex", "b"), Reason: "next"}}
	h.r.Apply(doc)
	if got := h.r.ImageStatus(); got == nil || len(got.Entries) != 1 {
		t.Fatalf("image status %+v, want the held image", got)
	}
	h.r.Close()
	if got := h.r.ImageStatus(); got != nil {
		t.Fatalf("image status after Close %+v, want nil", got)
	}
}

// TestReservedHostVMStartNeverPulling: a vm entry on a delivered image
// resolves it through the vm backend's disk source in state starting, never
// pulling, and the runtime does not count it as pulled (no removal of it
// when the entry leaves: the image store owns it).
func TestReservedHostVMStartNeverPulling(t *testing.T) {
	ref := deliveredRef("agent-codex", "a")
	fd := newFakeDocker()
	h, api := vmHarness(t, fd, nil)
	gate := make(chan struct{})
	api.fd.mu.Lock()
	api.fd.pullGate = gate // the disk source's resolve (Prepare) waits here
	api.fd.mu.Unlock()
	spec := vmSpec("a", modePinned)
	spec.Image = ref
	h.r.Apply(docOf(spec))
	h.waitFor("the resolve in flight", func() bool {
		api.fd.mu.Lock()
		defer api.fd.mu.Unlock()
		return slices.Contains(api.fd.calls, "prepare "+ref)
	})
	h.settled()
	if st, _ := h.status("a"); st.State != StateStarting {
		t.Fatalf("state %q while the delivered image resolves, want %q", st.State, StateStarting)
	}
	close(gate)
	h.waitState("a", StateRunning)
	h.r.Apply(docOf())
	h.waitFor("a gone", func() bool { _, ok := h.status("a"); return !ok && len(api.fd.running()) == 0 })
	h.settled()
	if got := callsOf(api.fd.allCalls(), "rmi "); len(got) != 0 {
		t.Fatalf("the runtime removed the delivered image: %v", got)
	}
}

// TestImageNotDeliveredFailsVMSessionsFast: a vm entry whose delivered
// image the store does not hold fails a session start fast during the
// backoff, like a container entry; once the store holds the image prepared
// for the VM, the next caller starts it without waiting out the backoff.
func TestImageNotDeliveredFailsVMSessionsFast(t *testing.T) {
	ref := deliveredRef("agent-codex", "a")
	st := newFakeImageStore()
	h, api := vmHarness(t, newFakeDocker(), func(o *Options) { o.Images = st })
	api.mu.Lock()
	api.prepareErr = &vm.Error{Reason: vm.ReasonImageNotDelivered}
	api.mu.Unlock()
	spec := vmSpec("a", modeOnDemand)
	spec.Image = ref
	h.r.Apply(docOf(spec))
	want := ErrUnavailable{Reason: ReasonImageNotDelivered}
	if res := recvEnsure(t, h.ensureAsync("a")); !errors.Is(res.err, want) {
		t.Fatalf("first caller: %v, want %v", res.err, want)
	}
	h.waitState("a", StateBackoff)
	// No clock advance: only a fast answer arrives here.
	if res := recvEnsure(t, h.ensureAsync("a")); !errors.Is(res.err, want) {
		t.Fatalf("caller during the backoff: %v, want %v", res.err, want)
	}

	api.mu.Lock()
	api.prepareErr = nil
	api.mu.Unlock()
	api.fd.mu.Lock()
	api.fd.images[ref] = true
	api.fd.mu.Unlock()
	st.mu.Lock()
	st.vm[ref] = true
	st.mu.Unlock()
	res := recvEnsure(t, h.ensureAsync("a"))
	if res.err != nil {
		t.Fatalf("caller after the delivery: %v", res.err)
	}
	res.release()
}
