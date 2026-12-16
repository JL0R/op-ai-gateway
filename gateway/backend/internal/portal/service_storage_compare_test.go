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
	for id, e := range map[string]string{"spk_b1": entries("7"), "spk_b2": entries("8")} {
		f.mk(id, func(p *routing.StoragePackage) {
			p.Kind, p.Category, p.ArchiveFormat, p.EntriesJSON = routing.StorageKindBinary, "", routing.StorageArchiveZip, e
			p.Files = []routing.StoragePackageFile{{RelPath: id + ".zip", Size: 100, SHA256: hashOf(id[len(id)-1:])}}
		})
	}
	got, err := f.e.svc.CompareStoragePackages(f.e.ctx, f.owner, f.st.ID, []string{"spk_b1", "spk_b2"})
	if err != nil {
		t.Fatal(err)
	}
	want := []StorageCommonFileDTO{{SHA256: hashOf("4"), Size: 5, Paths: map[string]string{"spk_b1": "bin/llama", "spk_b2": "bin/llama"}}}
	if !reflect.DeepEqual(got.Common, want) {
		t.Fatalf("common = %+v, want only the shared entry (not the differing one, the archives or the directory): %+v", got.Common, want)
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

func TestCompareRefusesOtherServerNotReadyAndTooMany(t *testing.T) {
	f := newDepsFixture(t)
	f.mk("spk_foreign", func(p *routing.StoragePackage) { p.ServerID = f.ai.ID })
	f.mk("spk_ing", func(p *routing.StoragePackage) { p.State = routing.StoragePackageIngesting })
	many := []string{"spk_dep", "spk_sh"}
	for i := range maxStorageCompare {
		id := "spk_m" + string(rune('a'+i))
		f.mk(id, func(*routing.StoragePackage) {})
		many = append(many, id)
	}
	for name, ids := range map[string][]string{
		"other server": {"spk_dep", "spk_foreign"},
		"not ready":    {"spk_dep", "spk_ing"},
		"too many":     many,
	} {
		if _, err := f.e.svc.CompareStoragePackages(f.e.ctx, f.owner, f.st.ID, ids); !errors.Is(err, ErrStorageCompareInvalid) {
			t.Errorf("%s: err = %v, want ErrStorageCompareInvalid", name, err)
		}
	}
}

func TestSharedSuggestionsExcludeOtherKindAndPlatform(t *testing.T) {
	f := newDepsFixture(t)
	hash := hashOf("9")
	shared := func(id, platform, kind string) {
		f.mk(id, func(p *routing.StoragePackage) {
			p.Shared, p.Platform, p.Kind = true, platform, kind
			p.Files = []routing.StoragePackageFile{{RelPath: "x.bin", Size: 1, SHA256: hash}}
			if kind == routing.StorageKindBinary {
				p.Category, p.ArchiveFormat = "", routing.StorageArchiveZip
				p.EntriesJSON = `[{"path":"x.bin","size":1,"sha256":"` + hash + `"}]`
			}
		})
	}
	shared("spk_s_model", "", routing.StorageKindModel)
	shared("spk_s_arm", "linux-aarch64", routing.StorageKindBinary)
	shared("spk_s_x86", "linux-x86_64", routing.StorageKindBinary)
	f.mk("spk_user", func(p *routing.StoragePackage) {
		p.Kind, p.Category, p.ArchiveFormat, p.Platform = routing.StorageKindBinary, "", routing.StorageArchiveZip, "linux-x86_64"
		p.EntriesJSON = `[{"path":"lib/x.bin","size":1,"sha256":"` + hash + `"}]`
		p.Files = []routing.StoragePackageFile{{RelPath: "u.zip", Size: 9, SHA256: hashOf("5")}}
	})
	cat, err := f.e.svc.StorageCatalog(f.e.ctx, f.owner, f.st.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range cat.Packages {
		if p.ID != "spk_user" {
			continue
		}
		want := []StorageSharedSuggestionDTO{{SharedID: "spk_s_x86", Files: []string{hash}}}
		if !reflect.DeepEqual(p.SharedSuggestions, want) {
			t.Fatalf("suggestions = %+v, want only the same-kind, same-platform package", p.SharedSuggestions)
		}
	}
}
