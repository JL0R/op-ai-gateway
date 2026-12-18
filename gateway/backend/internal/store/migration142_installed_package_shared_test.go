// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"op-ai-gateway/internal/routing"
	"reflect"
	"strings"
	"testing"
	"time"
)

// TestMigration142InstalledPackageShared runs migration 142 over a genuine
// version-141 database: shared, as_dependency and dependencies are added with
// their defaults, and a row written before reads back as a plain package.
func TestMigration142InstalledPackageShared(t *testing.T) {
	forEachDialectMigratedTo(t, 141, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
		if _, ok := tableColumnDecls(ctx, t, s, "server_installed_packages")["shared"]; ok {
			t.Fatal("server_installed_packages already has shared at v141")
		}
		seedM137Server(ctx, t, s, "srv_m142", "ai", now)
		if _, err := s.exec(ctx, `insert into server_installed_packages
			(server_id, install_job_id, kind, name, digest, path, files, bytes, installed_at)
			values ('srv_m142', 'sjb_m142', 'binary', 'llama', ?, '/opt/bin/llama', 1, 2, ?)`, strings.Repeat("ab", 32), now); err != nil {
			t.Fatal(err)
		}
		if err := s.Migrate(ctx); err != nil {
			t.Fatalf("migrate to head: %v", err)
		}
		decls := tableColumnDecls(ctx, t, s, "server_installed_packages")
		for col, want := range map[string]string{
			"shared":        "integer not null default 0",
			"as_dependency": "integer not null default 0",
			"dependencies":  "text not null default ''",
		} {
			got, ok := decls[col]
			if !ok || !strings.EqualFold(strings.ReplaceAll(got, "::text", ""), want) {
				t.Fatalf("server_installed_packages.%s = %q (present %v), want %q", col, got, ok, want)
			}
		}
		rows, err := s.InstalledPackages(ctx, "srv_m142")
		if err != nil || len(rows) != 1 {
			t.Fatalf("rows = %+v, %v", rows, err)
		}
		if r := rows[0]; r.Shared || r.AsDependency || r.Dependencies != nil {
			t.Fatalf("existing row = %+v", r)
		}
	})
}

// TestConformanceInstalledPackagesShared pins the shared-package fields of the
// installed inventory on every routing store: shared, as_dependency and the
// dependencies by key and digest round-trip; a package without them reads
// back without them.
func TestConformanceInstalledPackagesShared(t *testing.T) {
	now := time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		seedBinariesServer(ctx, t, s, "srv_is", now)
		base := routing.InstalledPackage{
			Kind: "binary", Name: "llama", Version: "b1", Digest: strings.Repeat("ab", 32),
			Path: "/opt/bin/llama", Files: 1, Bytes: 2, InstalledAt: now,
		}
		sh, dep, plain := base, base, base
		sh.InstallJobID, sh.Name, sh.Variant, sh.Path = "sjb_s1", "cudart", "cuda-12.4", "/opt/bin/.shared/cudart/b1/cuda-12.4"
		sh.Shared, sh.AsDependency = true, true
		deps := []routing.InstalledDependency{{Kind: "binary", Name: "cudart", Version: "b1", Variant: "cuda-12.4", Digest: strings.Repeat("ab", 32)}}
		dep.InstallJobID, dep.Dependencies = "sjb_s2", deps
		plain.InstallJobID, plain.Version = "sjb_s3", "b2"
		if err := s.ReplaceInstalledPackages(ctx, "srv_is", []routing.InstalledPackage{sh, dep, plain}); err != nil {
			t.Fatalf("replace: %v", err)
		}
		deps[0].Name = "aliased" // the store must not alias the caller's slice
		got, err := s.InstalledPackages(ctx, "srv_is")
		if err != nil || len(got) != 3 {
			t.Fatalf("list = %+v, %v", got, err)
		}
		byID := map[string]routing.InstalledPackage{}
		for _, r := range got {
			byID[r.InstallJobID] = r
		}
		if r := byID["sjb_s1"]; !r.Shared || !r.AsDependency || r.Dependencies != nil {
			t.Fatalf("shared row = %+v", r)
		}
		want := []routing.InstalledDependency{{Kind: "binary", Name: "cudart", Version: "b1", Variant: "cuda-12.4", Digest: strings.Repeat("ab", 32)}}
		if r := byID["sjb_s2"]; r.Shared || r.AsDependency || !reflect.DeepEqual(r.Dependencies, want) {
			t.Fatalf("dependant row = %+v", r)
		}
		if r := byID["sjb_s3"]; r.Shared || r.AsDependency || r.Dependencies != nil {
			t.Fatalf("plain row = %+v", r)
		}
	})
}
