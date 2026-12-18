// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package wlrt

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const wlDocV1 = `{"etag":"v1","router_port":9100,"router_token":"ROUTER-TOKEN-1","containers":[{"id":"c1","slug":"web","name":"Web","image":"nginx@sha256:` +
	"0000000000000000000000000000000000000000000000000000000000000000" +
	`","port":8080,"health_path":"/","args":null,"env":{"A":"1"},"secrets":{"DB_PASS":"SECRET-VALUE-1"},"registry_auth":"REGISTRY-AUTH-1","memory_mb":256,"cpu_millis":null,"mode":"on_demand","admin_state":"","idle_timeout_seconds":300,"startup_timeout_seconds":60,"spec_hash":"h1"}]}`

func TestWorkloadSourceConditionalGet(t *testing.T) {
	var gotINM, gotPath, gotAuth atomic.Value
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		gotINM.Store(r.Header.Get("If-None-Match"))
		gotPath.Store(r.URL.Path)
		gotAuth.Store(r.Header.Get("Authorization"))
		if n == 1 {
			_, _ = w.Write([]byte(wlDocV1))
			return
		}
		w.WriteHeader(http.StatusNotModified)
	}))
	defer srv.Close()
	s := NewGatewaySource(srv.URL, "tok", nil, "", nil)
	if s.Held() {
		t.Fatal("Held before any document")
	}
	doc, changed, err := s.Load(context.Background())
	if err != nil || !changed || doc.ETag != "v1" || len(doc.Containers) != 1 {
		t.Fatalf("first load: doc=%v changed=%v err=%v", doc.ETag, changed, err)
	}
	if gotINM.Load() != "" || gotPath.Load() != "/api/agent/v1/workload-config" || gotAuth.Load() != "Bearer tok" {
		t.Fatalf("request: inm=%v path=%v auth=%v", gotINM.Load(), gotPath.Load(), gotAuth.Load())
	}
	if !s.Held() {
		t.Fatal("not Held after a 200")
	}
	doc, changed, err = s.Load(context.Background())
	if err != nil || changed || doc.ETag != "v1" || len(doc.Containers) != 1 {
		t.Fatalf("304 load: doc=%v changed=%v err=%v", doc.ETag, changed, err)
	}
	if gotINM.Load() != "v1" {
		t.Fatalf("If-None-Match = %v, want the document etag v1", gotINM.Load())
	}
}

func TestWorkloadSourcePendingIsNotAnEmptyDocument(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "2")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":"workload_config.agent_features_pending"}`))
	}))
	defer srv.Close()
	s := NewGatewaySource(srv.URL, "tok", nil, "", nil)
	doc, changed, err := s.Load(context.Background())
	if err != nil || changed || s.Held() || len(doc.Containers) != 0 {
		t.Fatalf("503: doc=%+v changed=%v held=%v err=%v", doc, changed, s.Held(), err)
	}
	if d := s.RetryAfter(); d != 2*time.Second {
		t.Fatalf("RetryAfter = %v, want 2s", d)
	}
	if d := s.RetryAfter(); d != 0 {
		t.Fatalf("RetryAfter not cleared: %v", d)
	}
}

func TestWorkloadSourceCacheSealsSecrets(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(wlDocV1))
	}))
	defer srv.Close()
	cache := filepath.Join(t.TempDir(), "wl.cache.json")
	key := []byte("0123456789abcdef0123456789abcdef")
	s := NewGatewaySource(srv.URL, "tok", nil, cache, key)
	if _, _, err := s.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(cache)
	if err != nil {
		t.Fatal(err)
	}
	for _, leak := range []string{"SECRET-VALUE-1", "ROUTER-TOKEN-1", "REGISTRY-AUTH-1"} {
		if strings.Contains(string(raw), leak) {
			t.Fatalf("cache file contains %q", leak)
		}
	}
	if !strings.Contains(string(raw), sealedSecretPrefix) {
		t.Fatal("cache file has no sealed value")
	}

	// Reload with the key, before any Load: opened from the cache alone.
	s2 := NewGatewaySource(srv.URL, "tok", nil, cache, key)
	doc := s2.cached
	if !s2.Held() || doc.RouterToken != "ROUTER-TOKEN-1" || doc.Containers[0].Secrets["DB_PASS"] != "SECRET-VALUE-1" || doc.Containers[0].RegistryAuth != "REGISTRY-AUTH-1" {
		t.Fatalf("reload with key: %+v", doc)
	}
	if s2.etag != "v1" {
		t.Fatalf("etag after good reload = %q", s2.etag)
	}

	// Wrong key: the whole cache is discarded (never held with blank
	// secrets), so nothing is applied until the gateway delivers a document.
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer down.Close()
	s3 := NewGatewaySource(down.URL, "tok", nil, cache, []byte("ffffffffffffffffffffffffffffffff"))
	if s3.Held() || s3.etag != "" || len(s3.cached.Containers) != 0 {
		t.Fatalf("wrong key: held=%v etag=%q cached=%+v", s3.Held(), s3.etag, s3.cached)
	}
	if _, changed, _ := s3.Load(context.Background()); changed || s3.Held() {
		t.Fatal("failed load after wrong key must stay not held")
	}
}

func TestWorkloadSourceApplyPushedEqualETag(t *testing.T) {
	s := NewGatewaySource("http://127.0.0.1:1", "tok", nil, "", nil)
	doc, changed, err := s.ApplyPushed([]byte(wlDocV1))
	if err != nil || !changed || doc.ETag != "v1" || !s.Held() {
		t.Fatalf("first push: changed=%v err=%v", changed, err)
	}
	_, changed, err = s.ApplyPushed([]byte(wlDocV1))
	if err != nil || changed {
		t.Fatalf("equal etag: changed=%v err=%v", changed, err)
	}
	cur, changed, err := s.ApplyPushed([]byte(`{not json`))
	if err == nil || changed || cur.ETag != "v1" {
		t.Fatalf("malformed: etag=%q changed=%v err=%v", cur.ETag, changed, err)
	}
}
