// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"testing"
	"time"
)

func seedM137Server(ctx context.Context, t *testing.T, s *SQLStore, id, roles string, now time.Time) {
	t.Helper()
	mustExec(ctx, t, s, `insert into ai_servers (id, name, domain, provider, endpoint, status, health_status, roles, created_at, updated_at)
		values (?, ?, ?, 'mock', ?, 'active', 'healthy', ?, ?, ?)`,
		id, id, id+".example.test", "mock://"+id, roles, now, now)
}

func seedM137Source(ctx context.Context, t *testing.T, s *SQLStore, now time.Time) {
	t.Helper()
	mustExec(ctx, t, s, `insert into mirror_sources (id, name, type, config_json, redirect_hosts_json, created_at, updated_at)
		values ('src_m137', 'src', 'oci', '{}', '[]', ?, ?)`, now, now)
}

func m137Setting(ctx context.Context, t *testing.T, s *SQLStore, key string) (string, bool) {
	t.Helper()
	var v string
	rows, err := s.db.QueryContext(ctx, s.dl.rebind(`select value from system_settings where key = ?`), key)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	if rows.Next() {
		if err := rows.Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v, true
	}
	return "", false
}

func wantM137(ctx context.Context, t *testing.T, s *SQLStore, key, want string, present bool) {
	t.Helper()
	got, ok := m137Setting(ctx, t, s, key)
	if ok != present || got != want {
		t.Errorf("%s = %q (present %v), want %q (present %v)", key, got, ok, want, present)
	}
}

func TestMigration137SeedsStorageWhereInUse(t *testing.T) {
	forEachDialectMigratedTo(t, 136, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
		seedM137Server(ctx, t, s, "srv_a", "ai,storage", now)
		seedM137Source(ctx, t, s, now)
		if err := s.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		wantM137(ctx, t, s, "storage_enabled", "true", true)
		wantM137(ctx, t, s, "mirror_enabled", "true", true)
	})
}

func TestMigration137StorageWithoutMirrorSources(t *testing.T) {
	forEachDialectMigratedTo(t, 136, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
		seedM137Server(ctx, t, s, "srv_a", "storage", now)
		if err := s.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		wantM137(ctx, t, s, "storage_enabled", "true", true)
		wantM137(ctx, t, s, "mirror_enabled", "", false)
	})
}

func TestMigration137SourceWithoutStorageRoleSeedsMirror(t *testing.T) {
	forEachDialectMigratedTo(t, 136, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
		seedM137Server(ctx, t, s, "srv_a", "ai", now)
		seedM137Source(ctx, t, s, now)
		if err := s.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		wantM137(ctx, t, s, "storage_enabled", "", false)
		wantM137(ctx, t, s, "mirror_enabled", "true", true)
	})
}

func TestMigration137FreshInstallSeedsNothing(t *testing.T) {
	forEachDialectMigratedTo(t, 136, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
		seedM137Server(ctx, t, s, "srv_a", "ai", now)
		mustExec(ctx, t, s, `insert into storage_jobs (id, kind, state, created_at) values ('sjb_done', 'upload', 'done', ?)`, now)
		if err := s.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		wantM137(ctx, t, s, "storage_enabled", "", false)
		wantM137(ctx, t, s, "mirror_enabled", "", false)
	})
}

func TestMigration137ActiveStorageJobSeedsStorage(t *testing.T) {
	for _, state := range []string{"queued", "running"} {
		t.Run(state, func(t *testing.T) {
			forEachDialectMigratedTo(t, 136, func(t *testing.T, s *SQLStore) {
				ctx := context.Background()
				now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
				seedM137Server(ctx, t, s, "srv_a", "ai", now)
				mustExec(ctx, t, s, `insert into storage_jobs (id, kind, state, created_at) values ('sjb_1', 'upload', ?, ?)`, state, now)
				if err := s.Migrate(ctx); err != nil {
					t.Fatal(err)
				}
				wantM137(ctx, t, s, "storage_enabled", "true", true)
				wantM137(ctx, t, s, "mirror_enabled", "", false)
			})
		})
	}
}

func TestMigration137InstalledPackageSeedsStorage(t *testing.T) {
	forEachDialectMigratedTo(t, 136, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
		seedM137Server(ctx, t, s, "srv_a", "ai", now)
		mustExec(ctx, t, s, `insert into server_installed_packages (server_id, install_job_id, kind, name, digest, path, files, bytes, installed_at)
			values ('srv_a', 'sjb_inst', 'model', 'm', 'sha256:00', '/models/m', 1, 1, ?)`, now)
		if err := s.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		wantM137(ctx, t, s, "storage_enabled", "true", true)
	})
}

func TestMigration137KeepsExistingValue(t *testing.T) {
	forEachDialectMigratedTo(t, 136, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
		seedM137Server(ctx, t, s, "srv_a", "ai,storage", now)
		mustExec(ctx, t, s, `insert into system_settings (key, value, updated_at) values ('storage_enabled', 'false', ?)`, now)
		if err := s.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		wantM137(ctx, t, s, "storage_enabled", "false", true)
		if err := s.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		wantM137(ctx, t, s, "storage_enabled", "false", true)
	})
}

func TestMigration137KeepsStoredMirrorOff(t *testing.T) {
	forEachDialectMigratedTo(t, 136, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
		seedM137Server(ctx, t, s, "srv_a", "ai,storage", now)
		seedM137Source(ctx, t, s, now)
		mustExec(ctx, t, s, `insert into system_settings (key, value, updated_at) values ('mirror_enabled', 'false', ?)`, now)
		if err := s.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		wantM137(ctx, t, s, "storage_enabled", "true", true)
		wantM137(ctx, t, s, "mirror_enabled", "false", true)
	})
}
