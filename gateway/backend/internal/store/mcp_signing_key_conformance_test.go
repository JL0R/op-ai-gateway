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

// TestMcpSigningKeyStoreConformance pins, on the memory store and both SQL
// dialects, the signing-key rows: oldest-first listing, a duplicate kid, the
// once-only rotation mark, and the delete of rotated keys only.
func TestMcpSigningKeyStoreConformance(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	forEachRoutingStoreSeeded(t, nil, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		if got, err := s.McpSigningKeys(ctx); err != nil || got == nil || len(got) != 0 {
			t.Fatalf("empty list = %#v, %v; want empty non-nil", got, err)
		}
		a := routing.McpSigningKey{KID: "ka", PrivateKey: "enc:a", PublicJWK: `{"kid":"ka"}`, CreatedAt: now.Add(-100 * 24 * time.Hour), ActivateAt: now.Add(-100 * 24 * time.Hour)}
		b := routing.McpSigningKey{KID: "kb", PrivateKey: "enc:b", PublicJWK: `{"kid":"kb"}`, CreatedAt: now, ActivateAt: now.Add(24 * time.Hour)}
		for _, k := range []routing.McpSigningKey{b, a} {
			if err := s.InsertMcpSigningKey(ctx, k); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.InsertMcpSigningKey(ctx, a); !errors.Is(err, ErrConflict) {
			t.Fatalf("duplicate kid = %v, want ErrConflict", err)
		}
		got, err := s.McpSigningKeys(ctx)
		if err != nil || !reflect.DeepEqual(got, []routing.McpSigningKey{a, b}) {
			t.Fatalf("list = %+v, %v; want [a b]", got, err)
		}
		if err := s.MarkMcpSigningKeyRotated(ctx, "missing", now); !errors.Is(err, ErrNotFound) {
			t.Fatalf("mark unknown = %v, want ErrNotFound", err)
		}
		first := now.Add(-8 * 24 * time.Hour)
		if err := s.MarkMcpSigningKeyRotated(ctx, "ka", first); err != nil {
			t.Fatal(err)
		}
		if err := s.MarkMcpSigningKeyRotated(ctx, "ka", now); err != nil {
			t.Fatal(err)
		}
		got, _ = s.McpSigningKeys(ctx)
		if got[0].RotatedAt == nil || !got[0].RotatedAt.Equal(first) || got[1].RotatedAt != nil {
			t.Fatalf("rotation marks = %+v", got)
		}
		if n, err := s.DeleteMcpSigningKeysRotatedBefore(ctx, first.Add(-time.Second)); err != nil || n != 0 {
			t.Fatalf("early delete = %d, %v", n, err)
		}
		if n, err := s.DeleteMcpSigningKeysRotatedBefore(ctx, now); err != nil || n != 1 {
			t.Fatalf("delete = %d, %v; want 1 (the active key stays)", n, err)
		}
		if got, _ = s.McpSigningKeys(ctx); len(got) != 1 || got[0].KID != "kb" {
			t.Fatalf("after delete = %+v", got)
		}
	})
}
