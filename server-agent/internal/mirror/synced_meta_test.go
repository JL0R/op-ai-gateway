// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mirror

import (
	"context"
	"errors"
	"io"
	"net/http"
	"op-ai-server-agent/internal/mirror/store"
	"testing"
	"time"
)

// putSynced stores body under key as a sync pass does: a KindArtifact entry
// of origin sync.
func putSynced(t *testing.T, st *store.Store, source, key, body string) {
	t.Helper()
	w, err := st.BeginNoEvict(source, key, store.KindArtifact)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte(body)); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Commit(nil, store.OriginSync, ""); err != nil {
		t.Fatal(err)
	}
}

// TestMetaIgnoresSyncedEntry: metadata is never synced, so an entry a sync
// pass stored under a metadata key is not a metadata document: Meta and
// MetaStream treat it as absent (a miss offline, a fetch online) and the
// fetched document replaces it.
func TestMetaIgnoresSyncedEntry(t *testing.T) {
	e := newCacheEnv(t, func(r *http.Request) (*http.Response, error) {
		return respond(r, 200, "upstream page", "Content-Type", "text/html"), nil
	})
	src := testSource()
	env := metaEnv(e.cache, src)
	ctx := context.Background()
	const ttl = time.Hour
	for _, key := range []string{"simple/a/", "simple/b/"} {
		putSynced(t, e.st, src.Name, key, "planted page")
	}

	e.online.Store(false)
	if _, _, err := env.Meta(ctx, "simple/a/", "https://hub.example/simple/a/", nil, ttl, nil); !errors.Is(err, ErrMissOffline) {
		t.Fatalf("Meta offline over a synced entry: %v, want ErrMissOffline", err)
	}
	if _, err := env.MetaStream(ctx, "simple/b/", "https://hub.example/simple/b/", nil, ttl); !errors.Is(err, ErrMissOffline) {
		t.Fatalf("MetaStream offline over a synced entry: %v, want ErrMissOffline", err)
	}

	e.online.Store(true)
	ent, body, err := env.Meta(ctx, "simple/a/", "https://hub.example/simple/a/", nil, ttl, nil)
	if err != nil || string(body) != "upstream page" || ent.Kind != store.KindMeta || ent.Origin != store.OriginOnDemand {
		t.Fatalf("Meta online: %+v %q %v", ent, body, err)
	}
	s, err := env.MetaStream(ctx, "simple/b/", "https://hub.example/simple/b/", nil, ttl)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(s)
	_ = s.Close()
	if string(got) != "upstream page" {
		t.Fatalf("MetaStream online served %q", got)
	}
	for _, key := range []string{"simple/a/", "simple/b/"} {
		if st, _ := e.st.Lookup(src.Name, key); st.Kind != store.KindMeta || st.Origin != store.OriginOnDemand {
			t.Fatalf("%s after the fetch: %+v", key, st)
		}
	}
	// The stored document now answers fresh, without a request.
	n := len(e.ft.requests())
	if _, body, err := env.Meta(ctx, "simple/a/", "https://hub.example/simple/a/", nil, ttl, nil); err != nil || string(body) != "upstream page" || len(e.ft.requests()) != n {
		t.Fatalf("fresh hit: %q %v, %d new requests", body, err, len(e.ft.requests())-n)
	}
}

// TestEnvLocalMeta: LocalMeta and HeldMeta are LocalEntry and Held for a
// metadata key: a synced entry is not one; LocalEntry and Held (artifact
// reads) still see it.
func TestEnvLocalMeta(t *testing.T) {
	e := newCacheEnv(t, func(r *http.Request) (*http.Response, error) { return respond(r, 404, ""), nil })
	src := testSource()
	env := metaEnv(e.cache, src)
	putSynced(t, e.st, src.Name, "dists/x/Release", "planted")
	if _, err := e.cache.putMeta(src.Name, "dists/y/Release", []byte("real"), nil, store.OriginOnDemand); err != nil {
		t.Fatal(err)
	}
	if _, ok := env.LocalMeta("dists/x/Release"); ok {
		t.Fatal("LocalMeta returned a synced entry")
	}
	if ent, ok := env.LocalMeta("dists/y/Release"); !ok || ent.Kind != store.KindMeta {
		t.Fatalf("LocalMeta of a stored document: %+v %v", ent, ok)
	}
	if _, ok := env.HeldMeta("dists/x/Release"); ok {
		t.Fatal("HeldMeta returned a synced entry")
	}
	if ent, ok := env.HeldMeta("dists/y/Release"); !ok || ent.Kind != store.KindMeta {
		t.Fatalf("HeldMeta of a stored document: %+v %v", ent, ok)
	}
	if ent, ok := env.Held("dists/x/Release"); !ok || ent.Origin != store.OriginSync {
		t.Fatalf("Held of a synced artifact: %+v %v", ent, ok)
	}
	if ent, ok := env.LocalEntry("dists/x/Release"); !ok || ent.Origin != store.OriginSync {
		t.Fatalf("LocalEntry of a synced artifact: %+v %v", ent, ok)
	}
}
