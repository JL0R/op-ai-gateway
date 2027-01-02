// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"slices"
	"testing"
	"time"
)

// TestMigration177CreatesWorkloadImageProblemDismissals runs migration 177
// against a genuine version-175 database: the table appears with every
// column, replaying the migration is harmless, and a dismissal written
// through the store keeps who dismissed it.
func TestMigration177CreatesWorkloadImageProblemDismissals(t *testing.T) {
	forEachDialectMigratedTo(t, 175, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		if err := s.Migrate(ctx); err != nil {
			t.Fatalf("migrate to head: %v", err)
		}
		if err := rerun(ctx, s, migration177Up); err != nil {
			t.Fatalf("re-running migration177Up: %v", err)
		}
		cols := tableColumns(ctx, t, s, "workload_image_problem_dismissals")
		for _, want := range []string{"problem_key", "dismissed_by", "dismissed_at"} {
			if !slices.Contains(cols, want) {
				t.Fatalf("workload_image_problem_dismissals lacks %s: %v", want, cols)
			}
		}
		now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
		if err := s.DismissWorkloadImageProblem(ctx, "copy_failed|srv_a|sha256:1|copy.x|sjb_1", "usr_a", now); err != nil {
			t.Fatal(err)
		}
		if err := s.DismissWorkloadImageProblem(ctx, "copy_failed|srv_a|sha256:1|copy.x|sjb_1", "usr_b", now.Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
		var by string
		if err := s.queryRow(ctx, `select dismissed_by from workload_image_problem_dismissals where problem_key = ?`,
			"copy_failed|srv_a|sha256:1|copy.x|sjb_1").Scan(&by); err != nil || by != "usr_b" {
			t.Fatalf("dismissed_by = %q, %v; want usr_b", by, err)
		}
	})
}
