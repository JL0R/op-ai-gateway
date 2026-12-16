// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"errors"
	"op-ai-gateway/internal/routing"
	"reflect"
	"strings"
	"testing"
)

func hashOf(c string) string { return strings.Repeat(c, 64) }

// mkModel creates a ready model package whose files are path -> hash letter.
func (f depsFixture) mkModel(id string, files map[string]string) {
	f.e.t.Helper()
	f.mk(id, func(p *routing.StoragePackage) {
		p.Files = nil
		for path, h := range files {
			p.Files = append(p.Files, routing.StoragePackageFile{RelPath: path, Size: 7, SHA256: hashOf(h)})
		}
	})
}

func TestCompareModelsFindsCommonMmproj(t *testing.T) {
	f := newDepsFixture(t)
	f.mkModel("spk_bf", map[string]string{"model-BF16.gguf": "1", "mmproj-BF16.gguf": "9"})
	f.mkModel("spk_q8", map[string]string{"model-Q8.gguf": "2", "proj/mmproj-BF16.gguf": "9"})
	got, err := f.e.svc.CompareStoragePackages(f.e.ctx, f.owner, f.st.ID, []string{"spk_bf", "spk_q8"})
	if err != nil {
		t.Fatal(err)
	}
	want := []StorageCommonFileDTO{{
		SHA256: hashOf("9"), Size: 7,
		Paths: map[string]string{"spk_bf": "mmproj-BF16.gguf", "spk_q8": "proj/mmproj-BF16.gguf"},
	}}
	if !reflect.DeepEqual(got.Common, want) {
		t.Fatalf("common = %+v, want %+v", got.Common, want)
	}
}

func TestCompareBinariesUsesArchiveEntries(t *testing.T) {
	f := newDepsFixture(t)
	entries := func(extra string) string {
		return `[{"path":"bin","dir":true},{"path":"bin/llama","size":5,"sha256":"` + hashOf("4") + `"},` +
			`{"path":"lib/cudart.so","size":9,"sha256":"` + hashOf(extra) + `"}]`
	}
	for id, e := range map[string]string{"spk_b1": entries("7"), "spk_b2": entries("7")} {
		f.mk(id, func(p *routing.StoragePackage) {
			p.Kind, p.Category, p.ArchiveFormat, p.EntriesJSON = routing.StorageKindBinary, "", routing.StorageArchiveZip, e
			p.Files = []routing.StoragePackageFile{{RelPath: id + ".zip", Size: 100, SHA256: hashOf(id[len(id)-1:])}}
		})
	}
	got, err := f.e.svc.CompareStoragePackages(f.e.ctx, f.owner, f.st.ID, []string{"spk_b1", "spk_b2"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Common) != 2 {
		t.Fatalf("common = %+v, want the two archive entries (not the archives, not the directory)", got.Common)
	}
	for _, c := range got.Common {
		if c.Paths["spk_b1"] != c.Paths["spk_b2"] || strings.HasSuffix(c.Paths["spk_b1"], ".zip") {
			t.Fatalf("entry = %+v", c)
		}
	}
}

func TestCompareRefusesMixedKinds(t *testing.T) {
	f := newDepsFixture(t)
	f.mkBinary("spk_bin", "linux-x86_64", false)
	for name, ids := range map[string][]string{
		"mixed kinds": {"spk_dep", "spk_bin"},
		"one package": {"spk_dep"},
		"duplicates":  {"spk_dep", "spk_dep"},
		"unknown":     {"spk_dep", "spk_nope"},
	} {
		if _, err := f.e.svc.CompareStoragePackages(f.e.ctx, f.owner, f.st.ID, ids); !errors.Is(err, ErrStorageCompareInvalid) {
			t.Errorf("%s: err = %v, want ErrStorageCompareInvalid", name, err)
		}
	}
	if _, err := f.e.svc.CompareStoragePackages(f.e.ctx, f.stranger, f.st.ID, []string{"spk_dep", "spk_sh"}); !errors.Is(err, ErrServerNotFound) {
		t.Errorf("stranger: err = %v, want ErrServerNotFound", err)
	}
	// A viewer who may see the catalog may compare (a read).
	if _, err := f.e.svc.CompareStoragePackages(f.e.ctx, f.member, f.st.ID, []string{"spk_dep", "spk_sh"}); err != nil {
		t.Errorf("viewer: %v", err)
	}
}

func TestSharedSuggestionsListsMatchingSharedPackage(t *testing.T) {
	f := newDepsFixture(t)
	f.mk("spk_proj", func(p *routing.StoragePackage) {
		p.Shared = true
		p.Files = []routing.StoragePackageFile{{RelPath: "mmproj.gguf", Size: 7, SHA256: hashOf("9")}, {RelPath: "extra.bin", Size: 1, SHA256: hashOf("8")}}
	})
	f.mkModel("spk_user", map[string]string{"model.gguf": "1", "mmproj-copy.gguf": "9"})
	f.mkModel("spk_other", map[string]string{"model.gguf": "1"})
	f.mkModel("spk_linked", map[string]string{"mmproj-copy.gguf": "9"})
	f.setDeps("spk_linked", "spk_proj")

	cat, err := f.e.svc.StorageCatalog(f.e.ctx, f.owner, f.st.ID)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string][]StorageSharedSuggestionDTO{}
	for _, p := range cat.Packages {
		got[p.ID] = p.SharedSuggestions
	}
	want := []StorageSharedSuggestionDTO{{SharedID: "spk_proj", Files: []string{hashOf("9")}}}
	if !reflect.DeepEqual(got["spk_user"], want) {
		t.Fatalf("spk_user suggestions = %+v, want %+v", got["spk_user"], want)
	}
	for _, id := range []string{"spk_other", "spk_linked", "spk_proj"} {
		if got[id] == nil || len(got[id]) != 0 {
			t.Errorf("%s suggestions = %+v, want an empty list", id, got[id])
		}
	}
}
