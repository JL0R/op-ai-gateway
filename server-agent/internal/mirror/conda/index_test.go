// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package conda

import (
	"bytes"
	"context"
	"encoding/hex"
	"log/slog"
	"net/http"
	"sync"
	"testing"
)

// countHandler counts the warnings logged.
type countHandler struct {
	mu   sync.Mutex
	warn int
}

func (h *countHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *countHandler) Handle(_ context.Context, r slog.Record) error {
	if r.Level == slog.LevelWarn {
		h.mu.Lock()
		h.warn++
		h.mu.Unlock()
	}
	return nil
}

func (h *countHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *countHandler) WithGroup(string) slog.Handler      { return h }

func (h *countHandler) warnings() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.warn
}

// newCountingState is a state whose warnings are counted.
func newCountingState(maxEntries int) (*state, *countHandler) {
	st := newState(maxEntries)
	h := &countHandler{}
	st.log = slog.New(h)
	return st, h
}

func wantSum(t *testing.T, idx *index, name string, body []byte) {
	t.Helper()
	sum, ok := idx.find(name)
	if !ok || hex.EncodeToString(sum[:]) != sha256Hex(body) {
		t.Fatalf("%s: found %v, sum %x", name, ok, sum)
	}
}

func TestBuildIndexAllVariants(t *testing.T) {
	plain := fixture(t, "repodata.json")
	for _, v := range []struct {
		name string
		body []byte
	}{
		{"repodata.json", plain},
		{"repodata.json.zst", zstdOf(t, plain)},
		{"repodata.json.bz2", fixture(t, "repodata.json.bz2")},
	} {
		st, logs := newCountingState(maxIndexEntries)
		idx, err := st.parse("conda-forge", "linux-64", v.name, bytes.NewReader(v.body))
		if err != nil {
			t.Fatalf("%s: %v", v.name, err)
		}
		if len(idx.entries) != 3 {
			t.Fatalf("%s: %d entries, want 3", v.name, len(idx.entries))
		}
		wantSum(t, idx, zlibFile, zlibBody)
		wantSum(t, idx, numpyFile, numpyBody)
		wantSum(t, idx, pythonFile, pythonBody)
		if _, ok := idx.find("nosum-1.0-0.conda"); ok {
			t.Fatalf("%s: a record without sha256 is listed", v.name)
		}
		if logs.warnings() != 0 {
			t.Fatalf("%s: %d warnings", v.name, logs.warnings())
		}
	}

	st, logs := newCountingState(maxIndexEntries)
	doc := []byte(`{"info":{"subdir":"linux-64","base_url":"https://files.example/linux-64/"},"packages.conda":{"a-1-0.conda":{"sha256":"` + sha256Hex(numpyBody) + `"}}}`)
	for range 2 {
		idx, err := st.parse("conda-forge", "linux-64", "repodata.json", bytes.NewReader(doc))
		if err != nil {
			t.Fatal(err)
		}
		wantSum(t, idx, "a-1-0.conda", numpyBody)
	}
	if logs.warnings() != 1 {
		t.Fatalf("%d base_url warnings, want one per source", logs.warnings())
	}
}

func TestBuildIndexRefusesBadDocuments(t *testing.T) {
	for _, doc := range []string{`[]`, `{"packages":[1]}`, `{"packages":{"a.conda":{"sha256":`, `not json`} {
		st, _ := newCountingState(maxIndexEntries)
		if _, err := st.parse("conda-forge", "linux-64", "repodata.json", bytes.NewReader([]byte(doc))); err == nil {
			t.Errorf("%q parsed", doc)
		}
	}
	st, _ := newCountingState(maxIndexEntries)
	if _, err := st.parse("conda-forge", "linux-64", "repodata.json.zst", bytes.NewReader([]byte("not zstd"))); err == nil {
		t.Error("broken zstd parsed")
	}
	// Upper-case hex is a sum; a short or non-hex one is skipped.
	doc := `{"packages":{"a-1-0.tar.bz2":{"sha256":"` + hexUpper(sha256Hex(zlibBody)) + `"},"b-1-0.tar.bz2":{"sha256":"abc"},"c-1-0.tar.bz2":{"sha256":12}},"v3":{"whl":{"x":[1,{"y":null}]}}}`
	idx, err := st.parse("conda-forge", "linux-64", "repodata.json", bytes.NewReader([]byte(doc)))
	if err != nil {
		t.Fatal(err)
	}
	wantSum(t, idx, "a-1-0.tar.bz2", zlibBody)
	if len(idx.entries) != 1 {
		t.Fatalf("%d entries, want 1", len(idx.entries))
	}
}

func hexUpper(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'a' && c <= 'f' {
			b[i] = c - 'a' + 'A'
		}
	}
	return string(b)
}

// TestIndexHashCollisionDropped replaces the hash function, so it must not
// run in parallel.
func TestIndexHashCollisionDropped(t *testing.T) {
	old := hashName
	t.Cleanup(func() { hashName = old })
	hashName = func(name string) uint64 {
		if name == "one-1-0.conda" || name == "two-1-0.conda" {
			return 42
		}
		return old(name)
	}
	st, logs := newCountingState(maxIndexEntries)
	doc := repodataOf(map[string][]byte{"one-1-0.conda": numpyBody, "two-1-0.conda": pythonBody, zlibFile: zlibBody})
	idx, err := st.parse("conda-forge", "linux-64", "repodata.json", bytes.NewReader(doc))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"one-1-0.conda", "two-1-0.conda"} {
		if _, ok := idx.find(name); ok {
			t.Fatalf("%s found despite the collision", name)
		}
	}
	wantSum(t, idx, zlibFile, zlibBody)
	if logs.warnings() != 1 {
		t.Fatalf("%d warnings, want 1", logs.warnings())
	}
	// The same name listed twice with one sum is no collision.
	doc = []byte(`{"packages":{"one-1-0.conda":{"sha256":"` + sha256Hex(numpyBody) + `"}},"packages.conda":{"one-1-0.conda":{"sha256":"` + sha256Hex(numpyBody) + `"}}}`)
	idx, err = st.parse("conda-forge", "linux-64", "repodata.json", bytes.NewReader(doc))
	if err != nil {
		t.Fatal(err)
	}
	wantSum(t, idx, "one-1-0.conda", numpyBody)
}

func TestIndexBound(t *testing.T) {
	e := newCondaEnv(t, 3)
	for _, sub := range []string{"linux-aarch64", "linux-ppc64le"} {
		e.up.set("conda-forge/"+sub+"/repodata.json.zst", zstdOf(t, repodataOf(map[string][]byte{
			"a-1-0.conda": []byte(sub + " a"), "b-1-0.conda": []byte(sub + " b"),
		})))
		e.up.set("conda-forge/"+sub+"/a-1-0.conda", []byte(sub+" a"))
		e.up.set("conda-forge/"+sub+"/b-1-0.conda", []byte(sub+" b"))
	}
	wantStatus(t, e.get("conda-forge/linux-aarch64/a-1-0.conda"), http.StatusOK)
	wantStatus(t, e.get("conda-forge/linux-ppc64le/a-1-0.conda"), http.StatusOK)
	if got := e.a.st.builds.Load(); got != 2 {
		t.Fatalf("%d builds, want 2", got)
	}
	// The first index was evicted: its next lookup builds it again.
	wantStatus(t, e.get("conda-forge/linux-aarch64/b-1-0.conda"), http.StatusOK)
	if got := e.a.st.builds.Load(); got != 3 {
		t.Fatalf("%d builds, want 3", got)
	}

	// An index alone over the bound serves the lookup that built it and is
	// not kept.
	f := newCondaEnv(t, 2)
	wantStatus(t, f.get("conda-forge/linux-64/"+numpyFile), http.StatusOK)
	wantStatus(t, f.get("conda-forge/linux-64/"+pythonFile), http.StatusOK)
	if got := f.a.st.builds.Load(); got != 2 {
		t.Fatalf("over-bound index: %d builds, want 2", got)
	}
}
