// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"testing"
	"time"
)

func TestMigration139KeepsExistingPackages(t *testing.T) {
	forEachDialectMigratedTo(t, 138, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
		seedM137Server(ctx, t, s, "srv_a", "storage", now)
		insertPkg := func(id, kind, category, name, version string) {
			mustExec(ctx, t, s, `insert into storage_packages (id, server_id, kind, category, name, version, state, created_at, updated_at)
				values (?, 'srv_a', ?, ?, ?, ?, 'ready', ?, ?)`, id, kind, category, name, version, now, now)
		}
		insertPkg("pkg_bin", "binary", "", "llama", "b1")
		mustExec(ctx, t, s, `update storage_packages set platform = 'linux-x86_64', descriptor_json = '{"platform":"linux-x86_64"}' where id = 'pkg_bin'`)
		insertPkg("pkg_model", "model", "chat", "qwen", "")
		mustExec(ctx, t, s, `insert into storage_package_files (package_id, rel_path, size, sha256) values ('pkg_bin', 'bin/llama', 7, 'aa')`)
		mustExec(ctx, t, s, `insert into storage_package_files (package_id, rel_path, size, sha256) values ('pkg_model', 'q.gguf', 9, 'bb')`)

		if err := s.Migrate(ctx); err != nil {
			t.Fatal(err)
		}

		for _, id := range []string{"pkg_bin", "pkg_model"} {
			var variant string
			if err := s.db.QueryRowContext(ctx, s.dl.rebind(`select variant from storage_packages where id = ?`), id).Scan(&variant); err != nil {
				t.Fatalf("%s: %v", id, err)
			}
			if variant != "" {
				t.Errorf("%s variant = %q, want empty", id, variant)
			}
			var files int
			if err := s.db.QueryRowContext(ctx, s.dl.rebind(`select count(*) from storage_package_files where package_id = ?`), id).Scan(&files); err != nil {
				t.Fatal(err)
			}
			if files != 1 {
				t.Errorf("%s files = %d, want 1", id, files)
			}
		}
		var platform, descriptor string
		if err := s.db.QueryRowContext(ctx, `select platform, descriptor_json from storage_packages where id = 'pkg_bin'`).Scan(&platform, &descriptor); err != nil {
			t.Fatal(err)
		}
		if platform != "linux-x86_64" || descriptor != `{"platform":"linux-x86_64"}` {
			t.Errorf("binary platform = %q descriptor = %q, want both kept", platform, descriptor)
		}
		var version string
		if err := s.db.QueryRowContext(ctx, `select version from storage_packages where id = 'pkg_model'`).Scan(&version); err != nil || version != "" {
			t.Errorf("model version = %q, %v; want empty", version, err)
		}

		mustExec(ctx, t, s, `insert into storage_packages (id, server_id, kind, category, name, version, variant, state, created_at, updated_at)
			values ('pkg_vk', 'srv_a', 'binary', '', 'llama', 'b1', 'vulkan', 'ready', ?, ?)`, now, now)
		// The file list still cascades with its package after the rebuild.
		mustExec(ctx, t, s, `delete from storage_packages where id = 'pkg_bin'`)
		var left int
		if err := s.db.QueryRowContext(ctx, `select count(*) from storage_package_files where package_id = 'pkg_bin'`).Scan(&left); err != nil {
			t.Fatal(err)
		}
		if left != 0 {
			t.Errorf("files of a deleted package = %d, want 0 (cascade)", left)
		}
	})
}
