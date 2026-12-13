// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package serve

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"op-ai-server-agent/internal/mirror"
	"op-ai-server-agent/internal/mirror/store"
	"op-ai-server-agent/internal/transfer"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// syncEntry is one artifact a fake sync peer lists and serves.
type syncEntry struct {
	key, data, contentType string
	unverified             bool
}

func (e syncEntry) listed() syncIndexEntry {
	return syncIndexEntry{Key: e.key, SHA256: hexSum([]byte(e.data)), Size: int64(len(e.data)), Unverified: e.unverified}
}

// syncPeer is a raw fake holder of the sync routes, listing the same
// entries for every source. index and blob replace its answers when set; it
// records the after parameter and arrival time of every index request, the
// key of every blob request and the most requests it saw at once.
type syncPeer struct {
	srv     *httptest.Server
	entries []syncEntry // ascending by key

	mu          sync.Mutex
	index       http.HandlerFunc
	blob        func(w http.ResponseWriter, r *http.Request, e syncEntry)
	afters      []string
	indexAt     []time.Time
	blobKeys    []string
	inFlight    int
	maxInFlight int
}

func newSyncPeer(t *testing.T, entries ...syncEntry) *syncPeer {
	t.Helper()
	p := &syncPeer{entries: entries}
	p.srv = httptest.NewServer(http.HandlerFunc(p.serve))
	t.Cleanup(p.srv.Close)
	return p
}

func (p *syncPeer) serve(w http.ResponseWriter, r *http.Request) {
	rest, _ := strings.CutPrefix(r.URL.Path, "/v1/mirror-sync/")
	_, route, _ := strings.Cut(rest, "/")
	p.mu.Lock()
	index, blob := p.index, p.blob
	p.inFlight++
	p.maxInFlight = max(p.maxInFlight, p.inFlight)
	switch route {
	case "index":
		p.afters = append(p.afters, r.URL.Query().Get("after"))
		p.indexAt = append(p.indexAt, time.Now())
	case "blob":
		p.blobKeys = append(p.blobKeys, r.URL.Query().Get("key"))
	}
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		p.inFlight--
		p.mu.Unlock()
	}()
	switch route {
	case "index":
		if index != nil {
			index(w, r)
			return
		}
		after := r.URL.Query().Get("after")
		page := syncIndexPage{Entries: []syncIndexEntry{}}
		for _, e := range p.entries {
			if e.key > after {
				page.Entries = append(page.Entries, e.listed())
			}
		}
		_ = json.NewEncoder(w).Encode(page)
	case "blob":
		key := r.URL.Query().Get("key")
		for _, e := range p.entries {
			if e.key != key {
				continue
			}
			if blob != nil {
				blob(w, r, e)
			} else {
				serveSyncEntry(w, e)
			}
			return
		}
		writeCode(w, http.StatusNotFound, codeNotHeld)
	default:
		http.NotFound(w, r)
	}
}

func (p *syncPeer) set(index http.HandlerFunc, blob func(http.ResponseWriter, *http.Request, syncEntry)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.index, p.blob = index, blob
}

func (p *syncPeer) requests() (afters, blobKeys []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string{}, p.afters...), append([]string{}, p.blobKeys...)
}

// serveSyncEntry answers e as the holder's blob route does.
func serveSyncEntry(w http.ResponseWriter, e syncEntry) {
	h := w.Header()
	h.Set("Content-Length", strconv.Itoa(len(e.data)))
	h.Set(mirror.HeaderSHA256, hexSum([]byte(e.data)))
	if e.unverified {
		h.Set(mirror.HeaderUnverified, "1")
	}
	if e.contentType != "" {
		h.Set(mirror.HeaderContentTypeCopy, e.contentType)
	}
	_, _ = w.Write([]byte(e.data))
}

// pullerSection serves "pypi" with sync on, listing peers as its sync peers,
// with storageKey as this server's peer key.
func pullerSection(peers ...transfer.MirrorEndpoint) *transfer.MirrorServeSection {
	m := section(false)
	m.Sources[0].Sync = true
	m.Sources[0].SyncPeers = peers
	m.PeerKey = storageKey
	return m
}

// newPuller is a service without internet serving pullerSection.
func newPuller(t *testing.T, mod func(*Options)) *svcEnv {
	t.Helper()
	e := newSvc(t, func(o *Options) {
		o.AllowInternet = false
		if mod != nil {
			mod(o)
		}
	})
	e.s.Apply(docOf(pullerSection()))
	e.s.log = slog.New(slog.DiscardHandler)
	return e
}

// pass runs one sync pass of "pypi" against peer from cursor and returns its
// result, cursor and progress reports.
func (e *svcEnv) pass(peer transfer.MirrorEndpoint, cursor string) (transfer.MirrorSyncResult, string, []transfer.MirrorSyncResult) {
	var progress []transfer.MirrorSyncResult
	end := e.s.runSyncPass(context.Background(), syncPair{source: "pypi", peer: peer}, passStart{cursor: cursor}, func(r transfer.MirrorSyncResult) {
		progress = append(progress, r)
	})
	return end.res, end.cursor, progress
}

func (p *syncPeer) endpoint(t *testing.T) transfer.MirrorEndpoint {
	t.Helper()
	return endpointOf(t, p.srv, "peer-1", false)
}

// commitEntry commits data under key into "pypi" on demand. It reports an
// error instead of failing a test, so a server goroutine may call it.
func commitEntry(st *store.Store, key string, kind store.Kind, data string) error {
	w, err := st.Begin("pypi", key, kind)
	if err != nil {
		return err
	}
	if _, err := w.Write([]byte(data)); err != nil {
		w.Abort()
		return err
	}
	_, err = w.Commit(nil, store.OriginOnDemand, "")
	return err
}

// tmpEmpty fails t when the store's temp directory holds a file.
func tmpEmpty(t *testing.T, e *svcEnv) {
	t.Helper()
	des, err := os.ReadDir(filepath.Join(e.s.opts.Dir, "tmp"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if len(des) != 0 {
		t.Fatalf("tmp/ holds %d files", len(des))
	}
}

func wantPass(t *testing.T, res transfer.MirrorSyncResult, state, code string) {
	t.Helper()
	if res.State != state || res.Code != code {
		t.Fatalf("pass %s %q, want %s %q (%+v)", res.State, res.Code, state, code, res)
	}
}

func TestSyncPassPullsMissingArtifacts(t *testing.T) {
	var tick atomic.Int64
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	clock := func() time.Time { return base.Add(time.Duration(tick.Add(1)) * time.Second) }
	holder := newSvc(t, func(o *Options) { o.AllowInternet = false; o.Now = clock })
	holder.s.Apply(docOf(syncSection(false)))
	manifest := `{"schemaVersion":2}`
	const manifestKey = "v2/lib/demo/manifests/sha256:abc"
	putMeta(t, holder.s.st, "files/a.whl", "aaa", nil, false)
	putMeta(t, holder.s.st, "files/b.whl", "bbbb", nil, true)
	putMeta(t, holder.s.st, manifestKey, manifest, map[string]string{mirror.MetaContentType: ociManifestType}, false)
	putEntry(t, holder.s.st, "simple/demo/", store.KindMeta, store.OriginOnDemand, "page", false)
	held := map[string]store.Entry{}
	for _, k := range []string{"files/a.whl", "files/b.whl", manifestKey} {
		held[k], _ = holder.s.st.Lookup("pypi", k)
	}

	peer := endpointOf(t, holder.srv, "holder-1", false)
	e := newSvc(t, func(o *Options) { o.AllowInternet = false; o.Now = clock })
	e.s.Apply(docOf(pullerSection(peer)))
	putEntry(t, e.s.st, "files/a.whl", store.KindArtifact, store.OriginOnDemand, "local a", false)

	res, next, progress := e.pass(peer, "")
	wantPass(t, res, stateDone, "")
	if res.Listed != 3 || res.Pulled != 2 || res.Skipped != 1 || res.Failed != 0 || res.PulledBytes != int64(4+len(manifest)) || next != "" {
		t.Fatalf("pass %+v next %q", res, next)
	}
	if res.Source != "pypi" || res.PeerServerID != "holder-1" || res.StartedAt.IsZero() || !res.FinishedAt.After(res.StartedAt) {
		t.Fatalf("pass identity or times: %+v", res)
	}
	if len(progress) != 3 || progress[2].State != stateRunning || progress[2].Listed != 3 || progress[0].Listed != 1 {
		t.Fatalf("progress %+v", progress)
	}

	if l, _ := e.s.st.Lookup("pypi", "files/a.whl"); l.SHA256 != hexSum([]byte("local a")) || l.Origin != store.OriginOnDemand {
		t.Fatalf("local entry changed: %+v", l)
	}
	b, ok := e.s.st.Lookup("pypi", "files/b.whl")
	if !ok || b.Origin != store.OriginSync || b.SHA256 != held["files/b.whl"].SHA256 || !b.Unverified || len(b.Meta) != 0 {
		t.Fatalf("pulled unverified entry: %+v", b)
	}
	m, ok := e.s.st.Lookup("pypi", manifestKey)
	if !ok || m.Origin != store.OriginSync || m.SHA256 != hexSum([]byte(manifest)) || m.Unverified || m.Meta[mirror.MetaContentType] != ociManifestType {
		t.Fatalf("pulled manifest: %+v", m)
	}
	if _, ok := e.s.st.Lookup("pypi", "simple/demo/"); ok {
		t.Fatal("the meta entry was synced")
	}
	for k, before := range held {
		if after, _ := holder.s.st.Lookup("pypi", k); !after.LastAccess.Equal(before.LastAccess) {
			t.Fatalf("%s: holder LastAccess moved from %v to %v", k, before.LastAccess, after.LastAccess)
		}
	}
	tmpEmpty(t, e)
}

func TestSyncPassBodyMismatch(t *testing.T) {
	x := syncEntry{key: "files/x.whl", data: "0123456789"}
	cases := []struct {
		name string
		blob func(w http.ResponseWriter, r *http.Request, e syncEntry)
	}{
		{"other bytes under the listed sha", func(w http.ResponseWriter, _ *http.Request, e syncEntry) {
			w.Header().Set(mirror.HeaderSHA256, hexSum([]byte(e.data)))
			_, _ = w.Write([]byte("abcdefghij"))
		}},
		{"another stated sha", func(w http.ResponseWriter, _ *http.Request, e syncEntry) {
			w.Header().Set(mirror.HeaderSHA256, hexSum([]byte("other")))
			_, _ = w.Write([]byte(e.data))
		}},
		{"a longer body", func(w http.ResponseWriter, _ *http.Request, e syncEntry) {
			w.Header().Set(mirror.HeaderSHA256, hexSum([]byte(e.data)))
			w.Header().Set("Content-Length", strconv.Itoa(len(e.data)+1))
			_, _ = w.Write([]byte(e.data + "!"))
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			peer := newSyncPeer(t, x)
			peer.set(nil, c.blob)
			e := newPuller(t, nil)
			res, _, _ := e.pass(peer.endpoint(t), "")
			wantPass(t, res, stateDone, "")
			if res.Failed != 1 || res.Pulled != 0 || res.PulledBytes != 0 {
				t.Fatalf("pass %+v", res)
			}
			if _, ok := e.s.st.Lookup("pypi", x.key); ok {
				t.Fatal("a mismatching body was stored")
			}
			tmpEmpty(t, e)
		})
	}
}

func TestSyncPassFailureCap(t *testing.T) {
	var entries []syncEntry
	for i := range 20 {
		entries = append(entries, syncEntry{key: fmt.Sprintf("files/%02d.whl", i), data: "data"})
	}
	peer := newSyncPeer(t, entries...)
	peer.set(nil, func(w http.ResponseWriter, _ *http.Request, e syncEntry) {
		w.Header().Set(mirror.HeaderSHA256, hexSum([]byte("not it")))
		_, _ = w.Write([]byte(e.data))
	})
	e := newPuller(t, nil)
	res, next, _ := e.pass(peer.endpoint(t), "")
	wantPass(t, res, stateFailed, codeIntegrityFailed)
	if res.Failed != 16 || res.Listed != 16 {
		t.Fatalf("pass %+v", res)
	}
	// The failure cap keeps the cursor: the next pass goes on past the
	// failing keys.
	if next != entries[15].key {
		t.Fatalf("cursor %q, want %q", next, entries[15].key)
	}
	if _, blobs := peer.requests(); len(blobs) != 16 {
		t.Fatalf("%d blob requests, want 16", len(blobs))
	}
}

func rawPage(entries []syncIndexEntry, next string) []byte {
	b, _ := json.Marshal(syncIndexPage{Entries: entries, Next: next})
	return b
}

func TestSyncPassMalformedIndex(t *testing.T) {
	sha := hexSum([]byte("x"))
	en := func(key string) syncIndexEntry { return syncIndexEntry{Key: key, SHA256: sha, Size: 1} }
	many := make([]syncIndexEntry, syncPageLimit+1)
	for i := range many {
		many[i] = en(fmt.Sprintf("files/%05d", i))
	}
	cases := []struct {
		name, cursor string
		body         []byte
	}{
		{"descending keys", "", rawPage([]syncIndexEntry{en("files/b"), en("files/a")}, "")},
		{"repeated key", "", rawPage([]syncIndexEntry{en("files/a"), en("files/a")}, "")},
		{"key equal to the cursor", "files/a", rawPage([]syncIndexEntry{en("files/a")}, "")},
		{"key before the cursor", "files/b", rawPage([]syncIndexEntry{en("files/a")}, "")},
		{"empty key", "", rawPage([]syncIndexEntry{en("")}, "")},
		{"63-hex sha", "", rawPage([]syncIndexEntry{{Key: "files/a", SHA256: sha[:63], Size: 1}}, "")},
		{"upper-case sha", "", rawPage([]syncIndexEntry{{Key: "files/a", SHA256: strings.ToUpper(sha), Size: 1}}, "")},
		{"negative size", "", rawPage([]syncIndexEntry{{Key: "files/a", SHA256: sha, Size: -1}}, "")},
		{"size over 1 TiB", "", rawPage([]syncIndexEntry{{Key: "files/a", SHA256: sha, Size: maxSyncEntrySize + 1}}, "")},
		{"largest int64 size", "", rawPage([]syncIndexEntry{{Key: "files/a", SHA256: sha, Size: math.MaxInt64}}, "")},
		{"control character in a key", "", rawPage([]syncIndexEntry{en("files/a\x01")}, "")},
		{"key over 1024 bytes", "", rawPage([]syncIndexEntry{en(strings.Repeat("k", 1025))}, "")},
		{"next not the last key", "", rawPage([]syncIndexEntry{en("files/a"), en("files/b")}, "files/a")},
		{"next without entries", "", rawPage(nil, "files/a")},
		{"more entries than the limit", "", rawPage(many, "")},
		{"invalid JSON", "", []byte(`{"entries":[`)},
		{"3 MiB body", "", []byte(`{"entries":[],"next":"` + strings.Repeat("a", 3<<20) + `"}`)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			peer := newSyncPeer(t)
			peer.set(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(c.body) }, nil)
			e := newPuller(t, nil)
			res, next, _ := e.pass(peer.endpoint(t), c.cursor)
			wantPass(t, res, stateFailed, codePeerFailed)
			if next != "" {
				t.Fatalf("cursor %q", next)
			}
			if _, blobs := peer.requests(); len(blobs) != 0 {
				t.Fatalf("%d blob requests", len(blobs))
			}
		})
	}
}

// retentionSection is pullerSection under the given retention.
func retentionSection(mode string, maxBytes int64) *transfer.MirrorServeSection {
	m := pullerSection()
	m.Retention = transfer.MirrorRetention{Mode: mode, MaxBytes: maxBytes}
	return m
}

func TestSyncPassStoreFullNeverEvicts(t *testing.T) {
	big := strings.Repeat("b", 80)
	for _, mode := range []string{"lru", "keep"} {
		t.Run(mode+" headroom", func(t *testing.T) {
			// 80 of 100 bytes used: 10 more reach the 90 % headroom, 11 do not.
			peer := newSyncPeer(t, syncEntry{key: "files/a.whl", data: strings.Repeat("a", 10)}, syncEntry{key: "files/b.whl", data: strings.Repeat("x", 11)})
			e := newPuller(t, nil)
			e.s.Apply(docOf(retentionSection(mode, 100)))
			putEntry(t, e.s.st, "files/big.whl", store.KindArtifact, store.OriginOnDemand, big, false)
			res, _, _ := e.pass(peer.endpoint(t), "")
			wantPass(t, res, stateFailed, codeSpaceExhausted)
			if res.Pulled != 1 || res.Listed != 2 {
				t.Fatalf("pass %+v", res)
			}
			if _, blobs := peer.requests(); len(blobs) != 1 {
				t.Fatalf("blob requests %v: the entry over the headroom was asked for", blobs)
			}
			if _, ok := e.s.st.Lookup("pypi", "files/big.whl"); !ok {
				t.Fatal("the on-demand entry was evicted")
			}
			if e.s.Caps().SpaceExhausted {
				t.Fatal("the headroom refusal latched SpaceExhausted")
			}
			tmpEmpty(t, e)
		})
		t.Run(mode+" refused reservation", func(t *testing.T) {
			// The headroom holds when the pass checks it; an on-demand write
			// fills the store before the reservation.
			peer := newSyncPeer(t, syncEntry{key: "files/x.whl", data: strings.Repeat("x", 30)})
			e := newPuller(t, nil)
			e.s.Apply(docOf(retentionSection(mode, 100)))
			peer.set(nil, func(w http.ResponseWriter, _ *http.Request, se syncEntry) {
				if err := commitEntry(e.s.st, "files/big.whl", store.KindArtifact, big); err != nil {
					t.Error(err)
				}
				serveSyncEntry(w, se)
			})
			res, _, _ := e.pass(peer.endpoint(t), "")
			wantPass(t, res, stateFailed, codeSpaceExhausted)
			if _, ok := e.s.st.Lookup("pypi", "files/big.whl"); !ok {
				t.Fatal("the on-demand entry was evicted")
			}
			if _, ok := e.s.st.Lookup("pypi", "files/x.whl"); ok {
				t.Fatal("the synced entry was stored")
			}
			if got, want := e.s.Caps().SpaceExhausted, mode == "keep"; got != want {
				t.Fatalf("SpaceExhausted %v, want %v", got, want)
			}
			tmpEmpty(t, e)
		})
	}
}

func TestSyncPassDiskFloor(t *testing.T) {
	var free atomic.Uint64
	var freeErr atomic.Bool
	e := newPuller(t, func(o *Options) {
		o.FreeSpace = func() (uint64, error) {
			if freeErr.Load() {
				return 0, errors.New("statfs failed")
			}
			return free.Load(), nil
		}
	})
	peer := newSyncPeer(t, syncEntry{key: "files/x.whl", data: strings.Repeat("x", 20)})

	free.Store(1<<30 + 10)
	res, _, _ := e.pass(peer.endpoint(t), "")
	wantPass(t, res, stateFailed, codeSyncDiskLow)
	freeErr.Store(true)
	res, _, _ = e.pass(peer.endpoint(t), "")
	wantPass(t, res, stateFailed, codeSyncDiskLow)
	freeErr.Store(false)
	if _, blobs := peer.requests(); len(blobs) != 0 {
		t.Fatalf("%d blob requests below the floor", len(blobs))
	}

	free.Store(1<<30 + 20)
	res, _, _ = e.pass(peer.endpoint(t), "")
	wantPass(t, res, stateDone, "")
	if res.Pulled != 1 {
		t.Fatalf("pass %+v", res)
	}
}

// TestSyncPassFreeSpaceHung: a FreeSpace call that does not answer counts as
// mirror.sync_disk_low after its timeout; while it still runs no second call
// starts (a probe still running is disk low too); a cancelled pass does not
// wait for it.
func TestSyncPassFreeSpaceHung(t *testing.T) {
	var calls atomic.Int32
	var gate atomic.Pointer[chan struct{}]
	first, second := make(chan struct{}), make(chan struct{})
	var closeFirst, closeSecond sync.Once
	t.Cleanup(func() {
		closeFirst.Do(func() { close(first) })
		closeSecond.Do(func() { close(second) })
	})
	gate.Store(&first)
	e := newPuller(t, func(o *Options) {
		o.FreeSpace = func() (uint64, error) {
			calls.Add(1)
			<-*gate.Load()
			return 1 << 40, nil
		}
		o.sync.freeSpaceTimeout = 50 * time.Millisecond
	})
	peer := newSyncPeer(t, syncEntry{key: "files/x.whl", data: "x"}, syncEntry{key: "files/y.whl", data: "y"})

	res, _, _ := e.pass(peer.endpoint(t), "")
	wantPass(t, res, stateFailed, codeSyncDiskLow)
	start := time.Now()
	res, _, _ = e.pass(peer.endpoint(t), "")
	wantPass(t, res, stateFailed, codeSyncDiskLow)
	if n := calls.Load(); n != 1 {
		t.Fatalf("%d FreeSpace calls while the first still runs, want 1", n)
	}
	if d := time.Since(start); d > 40*time.Millisecond {
		t.Logf("second pass took %v", d)
	}

	// The probe ends: the next pass asks again and pulls.
	gate.Store(&second)
	closeFirst.Do(func() { close(first) })
	deadline := time.Now().Add(5 * time.Second)
	for e.s.freeProbe.Load() {
		if time.Now().After(deadline) {
			t.Fatal("the probe did not end")
		}
		time.Sleep(5 * time.Millisecond)
	}
	closeSecond.Do(func() { close(second) })
	res, _, _ = e.pass(peer.endpoint(t), "")
	wantPass(t, res, stateDone, "")
	if res.Pulled != 2 || calls.Load() != 3 {
		t.Fatalf("pass %+v after %d calls", res, calls.Load())
	}

	// A cancelled pass returns while FreeSpace hangs.
	third := make(chan struct{})
	defer close(third)
	gate.Store(&third)
	e.s.opts.sync.freeSpaceTimeout = time.Minute
	other := newSyncPeer(t, syncEntry{key: "files/z.whl", data: "z"})
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	start = time.Now()
	e.s.runSyncPass(ctx, syncPair{source: "pypi", peer: other.endpoint(t)}, passStart{}, func(transfer.MirrorSyncResult) {})
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("a cancelled pass waited %v for FreeSpace", d)
	}
}

func TestSyncPassPeerGoesAway(t *testing.T) {
	one := syncEntry{key: "files/1.whl", data: strings.Repeat("1", 4096)}
	two := syncEntry{key: "files/2.whl", data: strings.Repeat("2", 4096)}
	peer := newSyncPeer(t, one, two)
	peer.set(nil, func(w http.ResponseWriter, _ *http.Request, se syncEntry) {
		if se.key == one.key {
			serveSyncEntry(w, se)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(se.data)))
		w.Header().Set(mirror.HeaderSHA256, hexSum([]byte(se.data)))
		_, _ = w.Write([]byte(se.data[:len(se.data)/2]))
		rc := http.NewResponseController(w)
		_ = rc.Flush()
		if conn, _, err := rc.Hijack(); err == nil {
			_ = conn.Close()
		}
	})
	e := newPuller(t, nil)
	res, _, _ := e.pass(peer.endpoint(t), "")
	wantPass(t, res, stateFailed, codePeerUnreachable)
	if res.Pulled != 1 {
		t.Fatalf("pass %+v", res)
	}
	if _, ok := e.s.st.Lookup("pypi", one.key); !ok {
		t.Fatal("the first entry is missing")
	}
	if _, ok := e.s.st.Lookup("pypi", two.key); ok {
		t.Fatal("the cut entry was stored")
	}
	tmpEmpty(t, e)

	// A peer that does not answer at all is unreachable too.
	peer.srv.Close()
	res, _, _ = e.pass(peer.endpoint(t), "")
	wantPass(t, res, stateFailed, codePeerUnreachable)
}

func TestSyncPassBoundsPartial(t *testing.T) {
	var entries []syncEntry
	for i := range 5 {
		entries = append(entries, syncEntry{key: fmt.Sprintf("files/%d.whl", i), data: "data " + strconv.Itoa(i)})
	}
	t.Run("pulls", func(t *testing.T) {
		peer := newSyncPeer(t, entries...)
		e := newPuller(t, func(o *Options) { o.sync.maxPulls = 2 })
		res, next, _ := e.pass(peer.endpoint(t), "")
		wantPass(t, res, statePartial, "")
		if res.Pulled != 2 || next != entries[1].key {
			t.Fatalf("pass %+v cursor %q", res, next)
		}
		e.s.opts.sync.maxPulls = 10
		res, next, _ = e.pass(peer.endpoint(t), next)
		wantPass(t, res, stateDone, "")
		if res.Listed != 3 || res.Pulled != 3 || next != "" {
			t.Fatalf("second pass %+v cursor %q", res, next)
		}
		if afters, _ := peer.requests(); len(afters) != 2 || afters[0] != "" || afters[1] != entries[1].key {
			t.Fatalf("index afters %q", afters)
		}
	})
	t.Run("listed", func(t *testing.T) {
		peer := newSyncPeer(t, entries...)
		e := newPuller(t, func(o *Options) { o.sync.maxListed = 3 })
		res, next, _ := e.pass(peer.endpoint(t), "")
		wantPass(t, res, statePartial, "")
		if res.Listed != 3 || next != entries[2].key {
			t.Fatalf("pass %+v cursor %q", res, next)
		}
	})
	t.Run("wall clock", func(t *testing.T) {
		peer := newSyncPeer(t, entries...)
		e := newPuller(t, func(o *Options) { o.sync.passBound = time.Nanosecond })
		res, next, _ := e.pass(peer.endpoint(t), "")
		wantPass(t, res, statePartial, "")
		if res.Listed != 1 || next != entries[0].key {
			t.Fatalf("pass %+v cursor %q", res, next)
		}
	})
	t.Run("exact end is done", func(t *testing.T) {
		peer := newSyncPeer(t, entries[:2]...)
		e := newPuller(t, func(o *Options) { o.sync.maxPulls = 2 })
		res, next, _ := e.pass(peer.endpoint(t), "")
		wantPass(t, res, stateDone, "")
		if res.Pulled != 2 || next != "" {
			t.Fatalf("pass %+v cursor %q", res, next)
		}
	})
}

func TestSyncPassPagesOn(t *testing.T) {
	sha := hexSum([]byte("x"))
	peer := newSyncPeer(t, syncEntry{key: "files/a", data: "x"}, syncEntry{key: "files/b", data: "x"})
	peer.set(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("limit") != strconv.Itoa(syncPageLimit) {
			http.Error(w, "bad limit", http.StatusBadRequest)
			return
		}
		switch r.URL.Query().Get("after") {
		case "":
			_, _ = w.Write(rawPage([]syncIndexEntry{{Key: "files/a", SHA256: sha, Size: 1}}, "files/a"))
		case "files/a":
			_, _ = w.Write(rawPage([]syncIndexEntry{{Key: "files/b", SHA256: sha, Size: 1}}, ""))
		}
	}, nil)
	e := newPuller(t, nil)
	res, _, _ := e.pass(peer.endpoint(t), "")
	wantPass(t, res, stateDone, "")
	if res.Listed != 2 || res.Pulled != 2 || res.PulledBytes != 2 {
		t.Fatalf("pass %+v", res)
	}
}

func TestSyncPassVanishedEntry(t *testing.T) {
	gone := syncEntry{key: "files/a.whl", data: "aaa"}
	kept := syncEntry{key: "files/b.whl", data: "bbb"}
	answer := func(status int, code string) func(http.ResponseWriter, *http.Request, syncEntry) {
		return func(w http.ResponseWriter, _ *http.Request, se syncEntry) {
			if se.key != gone.key {
				serveSyncEntry(w, se)
				return
			}
			if code == "" {
				http.Error(w, "gone", status)
				return
			}
			writeCode(w, status, code)
		}
	}
	peer := newSyncPeer(t, gone, kept)
	peer.set(nil, answer(http.StatusNotFound, codeNotHeld))
	e := newPuller(t, nil)
	res, _, _ := e.pass(peer.endpoint(t), "")
	wantPass(t, res, stateDone, "")
	if res.Skipped != 1 || res.Pulled != 1 || res.Failed != 0 {
		t.Fatalf("pass %+v", res)
	}

	// A holder's 5xx mirror.io_failed is the blob's own failure (unreadable
	// on the holder): the entry fails and the pass goes on to later keys.
	for _, status := range []int{http.StatusInternalServerError, http.StatusServiceUnavailable} {
		peer := newSyncPeer(t, gone, kept)
		peer.set(nil, answer(status, codeIOFailed))
		e := newPuller(t, nil)
		res, _, _ := e.pass(peer.endpoint(t), "")
		wantPass(t, res, stateDone, "")
		if res.Failed != 1 || res.Pulled != 1 || res.Skipped != 0 {
			t.Fatalf("%d io_failed: pass %+v", status, res)
		}
		if _, ok := e.s.st.Lookup("pypi", kept.key); !ok {
			t.Fatalf("%d io_failed: the later key was not pulled", status)
		}
	}

	// Only not_held means gone since the listing: sync turned off on the
	// holder ends the pass, as does any other refusal.
	for _, c := range []struct {
		status    int
		code, out string
	}{
		{http.StatusNotFound, codeSyncOff, codeSyncOff},
		{http.StatusNotFound, "", codePeerFailed},
		{http.StatusInternalServerError, "", codePeerFailed},
		{http.StatusForbidden, codeIOFailed, codeIOFailed},
	} {
		peer := newSyncPeer(t, gone, kept)
		peer.set(nil, answer(c.status, c.code))
		e := newPuller(t, nil)
		res, _, _ := e.pass(peer.endpoint(t), "")
		wantPass(t, res, stateFailed, c.out)
		if _, blobs := peer.requests(); len(blobs) != 1 {
			t.Fatalf("%d %q: blob requests %v", c.status, c.code, blobs)
		}
	}
}

func TestSyncPassPeerCode(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		code   string
	}{
		{"sync off", http.StatusNotFound, `{"code":"mirror.sync_off"}`, codeSyncOff},
		{"unauthorized", http.StatusUnauthorized, `{"code":"mirror.unauthorized"}`, codeUnauthorized},
		{"html", http.StatusBadGateway, `<html><body>bad gateway</body></html>`, codePeerFailed},
		{"not a mirror code", http.StatusForbidden, `{"code":"other.thing"}`, codePeerFailed},
		{"upper case", http.StatusForbidden, `{"code":"mirror.Sync_off"}`, codePeerFailed},
		{"too long", http.StatusForbidden, `{"code":"mirror.` + strings.Repeat("a", 49) + `"}`, codePeerFailed},
		{"empty name", http.StatusForbidden, `{"code":"mirror."}`, codePeerFailed},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			peer := newSyncPeer(t)
			peer.set(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(c.status)
				_, _ = w.Write([]byte(c.body))
			}, nil)
			e := newPuller(t, nil)
			res, _, _ := e.pass(peer.endpoint(t), "")
			wantPass(t, res, stateFailed, c.code)
		})
	}
}

func TestSyncPassNoPeerKey(t *testing.T) {
	peer := newSyncPeer(t, syncEntry{key: "files/a.whl", data: "a"})
	e := newPuller(t, nil)
	m := pullerSection(peer.endpoint(t))
	m.PeerKey = ""
	e.s.Apply(docOf(m))
	res, next, _ := e.pass(peer.endpoint(t), "files/0")
	wantPass(t, res, stateFailed, codePeerFailed)
	if afters, blobs := peer.requests(); len(afters)+len(blobs) != 0 || next != "" {
		t.Fatalf("requests %q %q cursor %q", afters, blobs, next)
	}
	if res.FinishedAt.IsZero() || res.PeerServerID != "peer-1" {
		t.Fatalf("pass %+v", res)
	}
}

func TestSyncPassStalledIndex(t *testing.T) {
	t.Run("idle body", func(t *testing.T) {
		peer := newSyncPeer(t)
		peer.set(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"entries":[`))
			_ = http.NewResponseController(w).Flush()
			<-r.Context().Done()
		}, nil)
		e := newPuller(t, func(o *Options) { o.sync.idleTimeout = 100 * time.Millisecond })
		res, _, _ := e.pass(peer.endpoint(t), "")
		wantPass(t, res, stateFailed, codePeerUnreachable)
	})
	t.Run("page deadline", func(t *testing.T) {
		peer := newSyncPeer(t)
		peer.set(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"entries":[],"next":"`))
			for {
				select {
				case <-r.Context().Done():
					return
				case <-time.After(10 * time.Millisecond):
				}
				_, _ = w.Write([]byte("a"))
				_ = http.NewResponseController(w).Flush()
			}
		}, nil)
		e := newPuller(t, func(o *Options) { o.sync.pageDeadline = 300 * time.Millisecond })
		start := time.Now()
		res, _, _ := e.pass(peer.endpoint(t), "")
		wantPass(t, res, stateFailed, codePeerUnreachable)
		if d := time.Since(start); d > 5*time.Second {
			t.Fatalf("the trickling page held the pass for %v", d)
		}
	})
	t.Run("idle blob", func(t *testing.T) {
		peer := newSyncPeer(t, syncEntry{key: "files/a.whl", data: "0123456789"})
		peer.set(nil, func(w http.ResponseWriter, r *http.Request, se syncEntry) {
			w.Header().Set("Content-Length", strconv.Itoa(len(se.data)))
			w.Header().Set(mirror.HeaderSHA256, hexSum([]byte(se.data)))
			_, _ = w.Write([]byte(se.data[:3]))
			_ = http.NewResponseController(w).Flush()
			<-r.Context().Done()
		})
		e := newPuller(t, func(o *Options) { o.sync.idleTimeout = 100 * time.Millisecond })
		res, _, _ := e.pass(peer.endpoint(t), "")
		wantPass(t, res, stateFailed, codePeerUnreachable)
		tmpEmpty(t, e)
	})
}

func TestSyncPassCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	peer := newSyncPeer(t, syncEntry{key: "files/a.whl", data: "0123456789"})
	peer.set(nil, func(w http.ResponseWriter, r *http.Request, se syncEntry) {
		w.Header().Set("Content-Length", strconv.Itoa(len(se.data)))
		w.Header().Set(mirror.HeaderSHA256, hexSum([]byte(se.data)))
		_, _ = w.Write([]byte(se.data[:3]))
		_ = http.NewResponseController(w).Flush()
		cancel()
		<-r.Context().Done()
	})
	e := newPuller(t, nil)
	done := make(chan struct{})
	go func() {
		defer close(done)
		e.s.runSyncPass(ctx, syncPair{source: "pypi", peer: peer.endpoint(t)}, passStart{}, func(transfer.MirrorSyncResult) {})
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("a cancelled pass did not end")
	}
	if _, ok := e.s.st.Lookup("pypi", "files/a.whl"); ok {
		t.Fatal("a cancelled pull was stored")
	}
	tmpEmpty(t, e)
}

func TestSyncPassRefusedCommitSkipped(t *testing.T) {
	x := syncEntry{key: "files/x.whl", data: "peer bytes"}
	peer := newSyncPeer(t, x)
	e := newPuller(t, nil)
	peer.set(nil, func(w http.ResponseWriter, _ *http.Request, se syncEntry) {
		// An on-demand fetch stores the key while the pass pulls it.
		if err := commitEntry(e.s.st, se.key, store.KindMeta, "local"); err != nil {
			t.Error(err)
		}
		serveSyncEntry(w, se)
	})
	res, _, _ := e.pass(peer.endpoint(t), "")
	wantPass(t, res, stateDone, "")
	if res.Skipped != 1 || res.Pulled != 0 || res.PulledBytes != 0 {
		t.Fatalf("pass %+v", res)
	}
	if l, _ := e.s.st.Lookup("pypi", x.key); l.Kind != store.KindMeta || l.SHA256 != hexSum([]byte("local")) {
		t.Fatalf("local entry replaced: %+v", l)
	}
	tmpEmpty(t, e)
}

func TestSyncPassContentTypeBounds(t *testing.T) {
	cases := map[string]string{
		"files/a": "application/json; charset=utf-8",
		"files/b": strings.Repeat("t", maxSyncContentType),
		"files/c": strings.Repeat("t", maxSyncContentType+1),
		"files/d": "text/plain; name=\u00e9",
		"files/e": "text/plain\tx",
	}
	var entries []syncEntry
	for _, k := range []string{"files/a", "files/b", "files/c", "files/d", "files/e"} {
		entries = append(entries, syncEntry{key: k, data: k, contentType: cases[k]})
	}
	peer := newSyncPeer(t, entries...)
	e := newPuller(t, nil)
	res, _, _ := e.pass(peer.endpoint(t), "")
	wantPass(t, res, stateDone, "")
	if res.Pulled != 5 {
		t.Fatalf("pass %+v", res)
	}
	for k, ct := range cases {
		want := ""
		if k == "files/a" || k == "files/b" {
			want = ct
		}
		l, _ := e.s.st.Lookup("pypi", k)
		if l.Meta[mirror.MetaContentType] != want || (want == "" && len(l.Meta) != 0) {
			t.Errorf("%s: meta %q, want content type %q", k, l.Meta, want)
		}
	}
}

// lockedBuffer is a bytes.Buffer safe for a logger's concurrent writes.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// TestSyncPassPeerKeyNeverLogged: across failing passes the peer key is in
// neither the log (at debug level) nor the encoded results.
func TestSyncPassPeerKeyNeverLogged(t *testing.T) {
	const secret = "peer-key-that-must-never-leak"
	var logs lockedBuffer
	e := newPuller(t, nil)
	e.s.log = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	m := pullerSection()
	m.PeerKey = secret
	e.s.Apply(docOf(m))

	unauthorized := newSyncPeer(t)
	unauthorized.set(func(w http.ResponseWriter, _ *http.Request) {
		writeCode(w, http.StatusUnauthorized, codeUnauthorized)
	}, nil)
	mismatch := newSyncPeer(t, syncEntry{key: "files/a.whl", data: "a"})
	mismatch.set(nil, func(w http.ResponseWriter, _ *http.Request, _ syncEntry) {
		w.Header().Set(mirror.HeaderSHA256, hexSum([]byte("b")))
		_, _ = w.Write([]byte("a"))
	})
	gone := newSyncPeer(t)
	goneEP := gone.endpoint(t)
	gone.srv.Close()

	var results []transfer.MirrorSyncResult
	for _, ep := range []transfer.MirrorEndpoint{unauthorized.endpoint(t), goneEP, mismatch.endpoint(t)} {
		res, _, progress := e.pass(ep, "")
		results = append(results, res)
		results = append(results, progress...)
	}
	m.PeerKey = ""
	e.s.Apply(docOf(m))
	res, _, _ := e.pass(goneEP, "")
	results = append(results, res)

	codes := []string{results[0].Code, results[1].Code, res.Code}
	if codes[0] != codeUnauthorized || codes[1] != codePeerUnreachable || codes[2] != codePeerFailed {
		t.Fatalf("codes %q", codes)
	}
	enc, err := json.Marshal(results)
	if err != nil {
		t.Fatal(err)
	}
	out := logs.String()
	if strings.Contains(out, secret) || bytes.Contains(enc, []byte(secret)) {
		t.Fatalf("the peer key leaked:\nlogs: %s\nresults: %s", out, enc)
	}
	if !strings.Contains(out, "peer-1") || !strings.Contains(out, codePeerUnreachable) {
		t.Fatalf("the failed passes were not logged: %s", out)
	}
}

func TestSyncPairID(t *testing.T) {
	a := syncPair{source: "pypi", peer: transfer.MirrorEndpoint{ServerID: "srv-1", Host: "h1"}}
	b := syncPair{source: "pypi", peer: transfer.MirrorEndpoint{ServerID: "srv-1", Host: "h2", Port: 9}}
	c := syncPair{source: "pyp", peer: transfer.MirrorEndpoint{ServerID: "isrv-1"}}
	if a.id() != b.id() || a.id() == c.id() || a.id() != "pypi\x00srv-1" {
		t.Fatalf("ids %q %q %q", a.id(), b.id(), c.id())
	}
}

// trickle answers se with its headers, then one byte every 10 ms until the
// body is sent or the request ends.
func trickle(w http.ResponseWriter, r *http.Request, status int, body string, h map[string]string) {
	for k, v := range h {
		w.Header().Set(k, v)
	}
	w.WriteHeader(status)
	rc := http.NewResponseController(w)
	_ = rc.Flush()
	for i := range len(body) {
		select {
		case <-r.Context().Done():
			return
		case <-time.After(10 * time.Millisecond):
		}
		_, _ = w.Write([]byte{body[i]})
		_ = rc.Flush()
	}
}

// TestSyncPassTricklingBlob: a blob that keeps sending, too slowly to ever
// trip the idle timeout, is cut once the pass is past its bound: the pass
// ends partial with the cursor at the last completed key, nothing stored.
func TestSyncPassTricklingBlob(t *testing.T) {
	one := syncEntry{key: "files/1.whl", data: "first"}
	two := syncEntry{key: "files/2.whl", data: strings.Repeat("2", 4096)}
	peer := newSyncPeer(t, one, two)
	peer.set(nil, func(w http.ResponseWriter, r *http.Request, se syncEntry) {
		if se.key == one.key {
			serveSyncEntry(w, se)
			return
		}
		trickle(w, r, http.StatusOK, se.data, map[string]string{
			"Content-Length": strconv.Itoa(len(se.data)), mirror.HeaderSHA256: hexSum([]byte(se.data)),
		})
	})
	e := newPuller(t, func(o *Options) {
		o.sync.passBound = 300 * time.Millisecond
		o.sync.pageDeadline = 100 * time.Millisecond
	})
	start := time.Now()
	res, next, _ := e.pass(peer.endpoint(t), "")
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("the trickling blob held the pass for %v", d)
	}
	wantPass(t, res, statePartial, "")
	if res.Pulled != 1 || res.Listed != 1 || next != one.key {
		t.Fatalf("pass %+v cursor %q", res, next)
	}
	if _, ok := e.s.st.Lookup("pypi", two.key); ok {
		t.Fatal("the cut blob was stored")
	}
	tmpEmpty(t, e)
}

// TestSyncPassSteadyBlobOutlivesBound: a pull that keeps up the minimum
// rate runs past the pass bound and its grace.
func TestSyncPassSteadyBlobOutlivesBound(t *testing.T) {
	big := syncEntry{key: "files/big.whl", data: strings.Repeat("b", 32<<10)}
	peer := newSyncPeer(t, big)
	peer.set(nil, func(w http.ResponseWriter, r *http.Request, se syncEntry) {
		w.Header().Set("Content-Length", strconv.Itoa(len(se.data)))
		w.Header().Set(mirror.HeaderSHA256, hexSum([]byte(se.data)))
		rc := http.NewResponseController(w)
		for i := 0; i < len(se.data); i += 1 << 10 {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(10 * time.Millisecond):
			}
			_, _ = w.Write([]byte(se.data[i : i+1<<10]))
			_ = rc.Flush()
		}
	})
	e := newPuller(t, func(o *Options) {
		o.sync.passBound = time.Millisecond
		o.sync.pageDeadline = 50 * time.Millisecond
		o.sync.pullMinRate = 16 << 10
	})
	res, _, _ := e.pass(peer.endpoint(t), "")
	wantPass(t, res, stateDone, "")
	if res.Pulled != 1 || res.PulledBytes != int64(len(big.data)) {
		t.Fatalf("pass %+v", res)
	}
}

// TestSyncPassTricklingRefusal: a refusal body is read within the page
// deadline; one that does not arrive in time is no code.
func TestSyncPassTricklingRefusal(t *testing.T) {
	peer := newSyncPeer(t, syncEntry{key: "files/a.whl", data: "a"})
	peer.set(nil, func(w http.ResponseWriter, r *http.Request, _ syncEntry) {
		trickle(w, r, http.StatusNotFound, `{"code":"mirror.not_held"}`, nil)
	})
	e := newPuller(t, func(o *Options) { o.sync.pageDeadline = 100 * time.Millisecond })
	start := time.Now()
	res, _, _ := e.pass(peer.endpoint(t), "")
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("the trickling refusal held the pass for %v", d)
	}
	wantPass(t, res, stateFailed, codePeerFailed)
}

func TestValidSyncPageSizeBound(t *testing.T) {
	sha := hexSum([]byte("x"))
	if !validSyncPage(syncIndexPage{Entries: []syncIndexEntry{{Key: "a", SHA256: sha, Size: maxSyncEntrySize}}}, "") {
		t.Fatal("a 1 TiB entry was refused")
	}
	if maxSyncEntrySize != 1<<40 {
		t.Fatalf("maxSyncEntrySize = %d", maxSyncEntrySize)
	}
}

// TestSyncedEntryNotServedAsMetadata: a peer listing a metadata key (a
// pypi project page) as an artifact gets it stored as a synced artifact,
// but the adapter never serves it as the page: offline it is a miss, online
// the upstream page is fetched, replaces it and then answers fresh.
func TestSyncedEntryNotServedAsMetadata(t *testing.T) {
	peer := newSyncPeer(t, syncEntry{key: "simple/demo/", data: "planted page"})
	for _, internet := range []bool{false, true} {
		e := newSvc(t, func(o *Options) { o.AllowInternet = internet })
		e.s.log = slog.New(slog.DiscardHandler)
		m := pullerSection()
		m.Internet = internet
		e.s.Apply(docOf(m))
		res, _, _ := e.pass(peer.endpoint(t), "")
		wantPass(t, res, stateDone, "")
		if res.Pulled != 1 {
			t.Fatalf("internet %v: pass %+v", internet, res)
		}
		a := e.get(t, "pypi/simple/demo/", aiKey)
		if bytes.Contains(a.body, []byte("planted")) {
			t.Fatalf("internet %v: the synced entry was served as the page: %d %q", internet, a.status, a.body)
		}
		if !internet {
			if a.status == http.StatusOK {
				t.Fatalf("offline: %d %q, want a miss", a.status, a.body)
			}
			continue
		}
		if a.status != http.StatusOK || e.up.count("pypi.example.com/simple/demo/") != 1 {
			t.Fatalf("online: %d %q, %d upstream page requests", a.status, a.body, e.up.count("pypi.example.com/simple/demo/"))
		}
		if l, _ := e.s.st.Lookup("pypi", "simple/demo/"); l.Kind != store.KindMeta || l.Origin != store.OriginOnDemand {
			t.Fatalf("online: stored %+v", l)
		}
		if a := e.get(t, "pypi/simple/demo/", aiKey); a.status != http.StatusOK || e.up.count("pypi.example.com/simple/demo/") != 1 {
			t.Fatalf("fresh hit: %d, %d upstream page requests", a.status, e.up.count("pypi.example.com/simple/demo/"))
		}
	}
}
