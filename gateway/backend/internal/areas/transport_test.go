// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areas

import (
	"context"
	"errors"
	"net/http"
	"testing"
)

func TestKindFor(t *testing.T) {
	for _, tc := range []struct {
		status int
		code   string
		want   error
	}{
		{401, "area.unauthorized", ErrUnavailable},
		{403, "area.forbidden", ErrReadOnly},
		{404, "area.chunk_not_found", errChunkMissing},
		{404, "area.checkpoint_not_found", errNoCheckpoint},
		{410, "area.journal_truncated", errTruncated},
		{410, "area.purged", ErrUnavailable},
		{503, "area.unavailable", ErrUnavailable},
		{500, "area.corrupt", ErrUnavailable},
		{507, "area.quota_exceeded", ErrQuota},
		{507, "area.no_space", ErrQuota},
		{413, "area.too_large", ErrTooLarge},
		{400, "area.invalid_request", ErrUnavailable},
		{405, "area.method_not_allowed", ErrUnavailable},
	} {
		if got := kindFor(tc.status, tc.code); !errors.Is(got, tc.want) {
			t.Errorf("kindFor(%d, %s) = %v, want %v", tc.status, tc.code, got, tc.want)
		}
	}
}

func TestBatchGetPagesAndWrongKey(t *testing.T) {
	env := newTestEnv(t)
	c := env.client(true)
	data := randomBytes(t, 9<<20)
	mustWrite(t, c, "/big.bin", data, WriteOptions{})
	readAll(t, env.client(false), "/big.bin")
	env.fake.mu.Lock()
	most := env.fake.maxBatchGet
	env.fake.mu.Unlock()
	if most == 0 || most > fetchPage {
		t.Fatalf("a batch-get asked for %d chunks, want 1..%d", most, fetchPage)
	}

	acc := env.access(true)
	acc.Target.Secret = "wrong"
	bad := New(Options{
		Resolve: func(context.Context, string) (Access, error) { return acc, nil },
		HTTP:    func(Target) *http.Client { return env.fake.srv.Client() },
	})
	defer bad.Close()
	if _, err := bad.Stat(context.Background(), testAreaID, "/big.bin"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("wrong key: %v", err)
	}
}
