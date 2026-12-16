// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"errors"
	"op-ai-gateway/internal/routing"
	"reflect"
	"testing"
	"time"
)

func TestConformanceGitHubSources(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		storageTestServer(ctx, t, s, "srv_a", now)
		storageTestServer(ctx, t, s, "srv_b", now)
		src := routing.GitHubSource{
			ID: "gsr_2", ServerID: "srv_a", Repo: "ggml-org/llama.cpp", Mode: routing.GitHubModeManual,
			CheckIntervalSeconds: 21600, KeepVersions: 3, CreatedAt: now,
		}
		if err := s.CreateGitHubSource(ctx, src); err != nil {
			t.Fatalf("create: %v", err)
		}
		other := src
		other.ID, other.Repo = "gsr_1", "acme/tool"
		if err := s.CreateGitHubSource(ctx, other); err != nil {
			t.Fatal(err)
		}
		dup := src
		dup.ID = "gsr_3"
		if err := s.CreateGitHubSource(ctx, dup); !errors.Is(err, routing.ErrGitHubSourceExists) {
			t.Fatalf("duplicate repo = %v, want ErrGitHubSourceExists", err)
		}
		onB := src
		onB.ID, onB.ServerID = "gsr_4", "srv_b"
		if err := s.CreateGitHubSource(ctx, onB); err != nil {
			t.Fatalf("same repo on another server: %v", err)
		}
		list, err := s.GitHubSources(ctx, "srv_a")
		if err != nil {
			t.Fatal(err)
		}
		if len(list) != 2 || list[0].ID != "gsr_1" || list[1].ID != "gsr_2" {
			t.Fatalf("sources = %+v, want ordered by repo", list)
		}
		if got := list[1]; got.Repo != src.Repo || got.Mode != src.Mode || got.CheckIntervalSeconds != 21600 || got.KeepVersions != 3 || !got.LastCheckedAt.IsZero() || !got.CreatedAt.Equal(now) {
			t.Fatalf("created source = %+v", got)
		}

		upd := src
		upd.Repo, upd.ServerID = "evil/other", "srv_b" // identity is not updated
		upd.Mode, upd.CheckIntervalSeconds, upd.KeepVersions = routing.GitHubModeAuto, 3600, 5
		upd.Tracked = []routing.GitHubTrack{{Pattern: "llama-{build}-bin-win-cuda-12.4-x64.zip", Name: "llama", Variant: "cuda-12.4", Platform: "windows-x86_64"}, {Pattern: "cudart-llama-bin-win-cuda-12.4-x64.zip", Name: "cudart-llama", Variant: "cuda-12.4", Platform: "windows-x86_64", Shared: true}}
		upd.State, upd.Error, upd.AvailableTag, upd.LastCheckedAt = "ok", "github.rate_limited", "b13340", now.Add(time.Hour)
		if err := s.UpdateGitHubSource(ctx, upd); err != nil {
			t.Fatalf("update: %v", err)
		}
		list, _ = s.GitHubSources(ctx, "srv_a")
		got := list[1]
		if got.ID != "gsr_2" || got.Repo != src.Repo || got.ServerID != "srv_a" || got.Mode != routing.GitHubModeAuto || got.CheckIntervalSeconds != 3600 || got.KeepVersions != 5 ||
			got.State != "ok" || got.Error != "github.rate_limited" || got.AvailableTag != "b13340" || !got.LastCheckedAt.Equal(now.Add(time.Hour)) || !reflect.DeepEqual(got.Tracked, upd.Tracked) {
			t.Fatalf("updated source = %+v", got)
		}
		if err := s.UpdateGitHubSource(ctx, routing.GitHubSource{ID: "gsr_nope"}); !errors.Is(err, routing.ErrGitHubSourceNotFound) {
			t.Fatalf("update unknown = %v", err)
		}
		if err := s.DeleteGitHubSource(ctx, "gsr_1"); err != nil {
			t.Fatal(err)
		}
		if err := s.DeleteGitHubSource(ctx, "gsr_1"); !errors.Is(err, routing.ErrGitHubSourceNotFound) {
			t.Fatalf("delete twice = %v", err)
		}
		if err := s.DeleteAIServer(ctx, "srv_a"); err != nil {
			t.Fatal(err)
		}
		if list, _ := s.GitHubSources(ctx, "srv_a"); len(list) != 0 {
			t.Fatalf("sources survived the server: %+v", list)
		}
		if list, _ := s.GitHubSources(ctx, "srv_b"); len(list) != 1 {
			t.Fatalf("other server's sources = %+v", list)
		}
	})
}

func TestConformanceStoragePackageGitHubFields(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		storageTestServer(ctx, t, s, "srv_a", now)
		published := now.Add(-time.Hour)
		pkg := routing.StoragePackage{
			ID: "pkg_gh", ServerID: "srv_a", Kind: routing.StorageKindBinary, Name: "llama", Version: "b13335", Variant: "cuda-12.4", Platform: "windows-x86_64",
			ArchiveFormat: routing.StorageArchiveZip, Source: routing.StorageSourceGitHub, GHRepo: "ggml-org/llama.cpp", GHTag: "b13335", GHPublishedAt: &published,
			ExcludeFromCleanup: true, State: routing.StoragePackageIngesting, CreatedAt: now, UpdatedAt: now,
		}
		if err := s.CreateStoragePackage(ctx, pkg); err != nil {
			t.Fatal(err)
		}
		plain := storageTestPackage("pkg_plain", "srv_a", now)
		if err := s.CreateStoragePackage(ctx, plain); err != nil {
			t.Fatal(err)
		}
		got, err := s.StoragePackage(ctx, "pkg_gh")
		if err != nil {
			t.Fatal(err)
		}
		if got.Source != routing.StorageSourceGitHub || got.GHRepo != "ggml-org/llama.cpp" || got.GHTag != "b13335" || got.GHPublishedAt == nil || !got.GHPublishedAt.Equal(published) || !got.ExcludeFromCleanup {
			t.Fatalf("github package = %+v", got)
		}
		list, err := s.StoragePackagesByServer(ctx, "srv_a")
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range list {
			if p.ID == "pkg_plain" && (p.GHRepo != "" || p.GHTag != "" || p.GHPublishedAt != nil || p.ExcludeFromCleanup) {
				t.Fatalf("plain package = %+v", p)
			}
		}
	})
}
