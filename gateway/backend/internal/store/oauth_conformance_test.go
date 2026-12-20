// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"errors"
	"op-ai-gateway/internal/routing"
	"reflect"
	"sync"
	"testing"
	"time"
)

// TestOAuthStoreConformance pins, on the memory store and both SQL dialects, the
// OAuth rows: client upsert and prune, grant listing and cascade into tokens, the
// single-use code, the once-only rotation, family revocation and the expiry sweep.
func TestOAuthStoreConformance(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	seed := func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		if err := s.CreateUser(ctx, newTestUser("u_o", "o@example.test", now)); err != nil {
			t.Fatal(err)
		}
		rec := testTokenRecord(now)
		rec.ID, rec.UserID = "tok_o", "u_o"
		if err := s.CreatePlainToken(ctx, rec, "secret-o"); err != nil {
			t.Fatal(err)
		}
	}
	forEachRoutingStoreSeeded(t, seed, func(t *testing.T, s routing.Store) {
		ctx := context.Background()

		// Clients.
		c := routing.OAuthClient{
			ID: "oc1", ClientID: "cid-1", Kind: routing.OAuthClientDCR, ClientName: "One",
			RedirectURIs: []string{"http://127.0.0.1:1/cb"}, CreatedAt: now, LastUsedAt: now, FetchedAt: now,
		}
		if _, err := s.OAuthClient(ctx, "cid-1"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unknown client = %v", err)
		}
		if err := s.UpsertOAuthClient(ctx, c); err != nil {
			t.Fatal(err)
		}
		if got, err := s.OAuthClient(ctx, "cid-1"); err != nil || !reflect.DeepEqual(got, c) {
			t.Fatalf("client = %+v, %v; want %+v", got, err, c)
		}
		c2 := c
		c2.ID, c2.Kind, c2.ClientName, c2.RedirectURIs, c2.FetchedAt = "other", routing.OAuthClientCIMD, "Renamed", []string{"https://a/cb", "https://b/cb"}, now.Add(time.Hour)
		if err := s.UpsertOAuthClient(ctx, c2); err != nil {
			t.Fatal(err)
		}
		c.ClientName, c.RedirectURIs, c.FetchedAt = c2.ClientName, c2.RedirectURIs, c2.FetchedAt
		if got, _ := s.OAuthClient(ctx, "cid-1"); !reflect.DeepEqual(got, c) {
			t.Fatalf("upsert = %+v, want %+v (id, kind, created_at kept)", got, c)
		}
		if err := s.TouchOAuthClient(ctx, "cid-1", now.Add(2*time.Hour)); err != nil {
			t.Fatal(err)
		}
		if err := s.TouchOAuthClient(ctx, "missing", now); err != nil {
			t.Fatalf("touch unknown = %v, want nil", err)
		}
		if n, err := s.PruneOAuthClients(ctx, now.Add(time.Hour)); err != nil || n != 0 {
			t.Fatalf("prune used = %d, %v", n, err)
		}
		if n, err := s.PruneOAuthClients(ctx, now.Add(3*time.Hour)); err != nil || n != 1 {
			t.Fatalf("prune unused = %d, %v; want 1", n, err)
		}

		// Grants.
		g1 := routing.OAuthGrant{ID: "g1", UserID: "u_o", ParentTokenID: "tok_o", ClientID: "cid", ClientName: "C", Resource: "https://x/mcp", CreatedAt: now, LastUsedAt: now}
		g2 := g1
		g2.ID, g2.CreatedAt, g2.LastUsedAt = "g2", now.Add(time.Minute), now.Add(time.Minute)
		for _, g := range []routing.OAuthGrant{g1, g2} {
			if got, err := s.CreateOAuthGrant(ctx, g); err != nil || !reflect.DeepEqual(got, g) {
				t.Fatalf("create grant = %+v, %v", got, err)
			}
		}
		if _, err := s.CreateOAuthGrant(ctx, g1); !errors.Is(err, ErrConflict) {
			t.Fatalf("duplicate grant = %v", err)
		}
		for name, list := range map[string]func() ([]routing.OAuthGrant, error){
			"user":  func() ([]routing.OAuthGrant, error) { return s.OAuthGrantsByUser(ctx, "u_o") },
			"token": func() ([]routing.OAuthGrant, error) { return s.OAuthGrantsByParentToken(ctx, "tok_o") },
		} {
			if got, err := list(); err != nil || !reflect.DeepEqual(got, []routing.OAuthGrant{g2, g1}) {
				t.Fatalf("by %s = %+v, %v; want newest first", name, got, err)
			}
		}
		if got, err := s.OAuthGrantsByUser(ctx, "nobody"); err != nil || got == nil || len(got) != 0 {
			t.Fatalf("empty list = %#v, %v", got, err)
		}
		if got, err := s.OAuthGrantCountsByUser(ctx); err != nil || !reflect.DeepEqual(got, map[string]int{"u_o": 2}) {
			t.Fatalf("counts = %v, %v; want u_o: 2", got, err)
		}
		if err := s.TouchOAuthGrant(ctx, "g1", now.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		if got, _ := s.OAuthGrant(ctx, "g1"); !got.LastUsedAt.Equal(now.Add(time.Hour)) {
			t.Fatalf("touch = %+v", got)
		}

		// A client that still has a grant survives the unused-client sweep.
		held := routing.OAuthClient{ID: "oc_held", ClientID: "cid", Kind: routing.OAuthClientCIMD, ClientName: "C", RedirectURIs: []string{"https://a/cb"}, CreatedAt: now, LastUsedAt: now, FetchedAt: now}
		if err := s.UpsertOAuthClient(ctx, held); err != nil {
			t.Fatal(err)
		}
		if n, err := s.PruneOAuthClients(ctx, now.Add(24*time.Hour)); err != nil || n != 0 {
			t.Fatalf("prune of a client with grants = %d, %v; want 0", n, err)
		}

		// Codes.
		code := routing.OAuthCode{
			CodeHash: "ch1", UserID: "u_o", ParentTokenID: "tok_o", ClientID: "cid", ClientName: "C",
			RedirectURI: "http://127.0.0.1:1/cb", Resource: "https://x/mcp", CodeChallenge: "chal", ExpiresAt: now.Add(time.Minute),
		}
		if _, err := s.ConsumeOAuthCode(ctx, "ch1"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("consume unknown = %v", err)
		}
		if err := s.InsertOAuthCode(ctx, code); err != nil {
			t.Fatal(err)
		}
		if err := s.InsertOAuthCode(ctx, code); !errors.Is(err, ErrConflict) {
			t.Fatalf("duplicate code = %v", err)
		}
		if _, err := s.OAuthCode(ctx, "missing"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("read unknown code = %v", err)
		}
		if got, err := s.OAuthCode(ctx, "ch1"); err != nil || !reflect.DeepEqual(got, code) {
			t.Fatalf("fresh code = %+v, %v", got, err)
		}
		var wg sync.WaitGroup
		results := make([]error, 4)
		for i := range results {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, results[i] = s.ConsumeOAuthCode(ctx, "ch1")
			}()
		}
		wg.Wait()
		won := 0
		for _, err := range results {
			switch {
			case err == nil:
				won++
			case !errors.Is(err, ErrConflict):
				t.Fatalf("consume = %v", err)
			}
		}
		if won != 1 {
			t.Fatalf("%d consumers won, want exactly 1", won)
		}
		// The losers marked the code reused, so its first user can tell.
		if got, err := s.OAuthCode(ctx, "ch1"); err != nil || !got.Used || !got.Reused {
			t.Fatalf("code after reuse = %+v, %v; want used and reused", got, err)
		}
		once := code
		once.CodeHash = "ch2"
		if err := s.InsertOAuthCode(ctx, once); err != nil {
			t.Fatal(err)
		}
		if _, err := s.ConsumeOAuthCode(ctx, "ch2"); err != nil {
			t.Fatal(err)
		}
		if got, err := s.OAuthCode(ctx, "ch2"); err != nil || !got.Used || got.Reused {
			t.Fatalf("code used once = %+v, %v; want used, not reused", got, err)
		}

		// Tokens.
		access := routing.OAuthToken{TokenHash: "ta", Kind: routing.OAuthTokenAccess, GrantID: "g1", FamilyID: "f1", ClientID: "cid", Resource: "https://x/mcp", ExpiresAt: now.Add(time.Hour)}
		refresh := routing.OAuthToken{TokenHash: "tr", Kind: routing.OAuthTokenRefresh, GrantID: "g1", FamilyID: "f1", ClientID: "cid", Resource: "https://x/mcp", ExpiresAt: now.Add(30 * 24 * time.Hour)}
		if err := s.InsertOAuthToken(ctx, routing.OAuthToken{TokenHash: "x", GrantID: "nope", ExpiresAt: now}); !errors.Is(err, ErrNotFound) {
			t.Fatalf("token for unknown grant = %v", err)
		}
		for _, tk := range []routing.OAuthToken{access, refresh} {
			if err := s.InsertOAuthToken(ctx, tk); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.InsertOAuthToken(ctx, access); !errors.Is(err, ErrConflict) {
			t.Fatalf("duplicate token = %v", err)
		}
		if got, err := s.OAuthTokenByHash(ctx, "tr"); err != nil || !reflect.DeepEqual(got, refresh) {
			t.Fatalf("token = %+v, %v", got, err)
		}
		if err := s.RotateOAuthToken(ctx, "missing", now); !errors.Is(err, ErrNotFound) {
			t.Fatalf("rotate unknown = %v", err)
		}
		if err := s.RotateOAuthToken(ctx, "tr", now); err != nil {
			t.Fatal(err)
		}
		if err := s.RotateOAuthToken(ctx, "tr", now.Add(time.Second)); !errors.Is(err, ErrConflict) {
			t.Fatalf("second rotation = %v, want ErrConflict (reuse)", err)
		}
		if got, _ := s.OAuthTokenByHash(ctx, "tr"); got.RotatedAt == nil || !got.RotatedAt.Equal(now) {
			t.Fatalf("rotated = %+v", got)
		}
		if err := s.RevokeOAuthFamily(ctx, "f1"); err != nil {
			t.Fatal(err)
		}
		for _, h := range []string{"ta", "tr"} {
			if got, _ := s.OAuthTokenByHash(ctx, h); !got.Revoked {
				t.Fatalf("%s not revoked", h)
			}
		}

		// Sweep: the code expired at now+1m and the access token at now+1h.
		if n, err := s.PruneOAuth(ctx, now); err != nil || n != 0 {
			t.Fatalf("early prune = %d, %v", n, err)
		}
		if n, err := s.PruneOAuth(ctx, now.Add(2*time.Hour)); err != nil || n != 3 {
			t.Fatalf("prune = %d, %v; want both codes + access token", n, err)
		}
		if _, err := s.OAuthTokenByHash(ctx, "tr"); err != nil {
			t.Fatalf("refresh token pruned early: %v", err)
		}

		// Deleting a grant takes its tokens with it.
		if err := s.DeleteOAuthGrant(ctx, "g1"); err != nil {
			t.Fatal(err)
		}
		if err := s.DeleteOAuthGrant(ctx, "g1"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("second delete = %v", err)
		}
		if _, err := s.OAuthTokenByHash(ctx, "tr"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("token survived its grant: %v", err)
		}
		if _, err := s.OAuthGrant(ctx, "g2"); err != nil {
			t.Fatalf("other grant lost: %v", err)
		}
		if err := s.DeleteOAuthGrant(ctx, "g2"); err != nil {
			t.Fatal(err)
		}
		if n, err := s.PruneOAuthClients(ctx, now.Add(24*time.Hour)); err != nil || n != 1 {
			t.Fatalf("prune after the grants are gone = %d, %v; want 1", n, err)
		}
	})
}

// TestOAuthGrantSweepConformance pins, on the memory store and both SQL
// dialects, the daily sweep of dead grants: a grant created before the cutoff
// with no token unexpired at now (access or refresh, so neither /mcp nor a
// refresh can use it again) is deleted with its tokens; an unexpired token of
// either kind keeps it, and so does a recent grant without tokens (an exchange
// stores the grant before its tokens).
func TestOAuthGrantSweepConformance(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	old, recent := now.Add(-48*time.Hour), now.Add(-10*time.Minute)
	createdBefore := now.Add(-time.Hour)
	seed := func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		if err := s.CreateUser(ctx, newTestUser("u_s", "s@example.test", now)); err != nil {
			t.Fatal(err)
		}
		rec := testTokenRecord(now)
		rec.ID, rec.UserID = "tok_s", "u_s"
		if err := s.CreatePlainToken(ctx, rec, "secret-s"); err != nil {
			t.Fatal(err)
		}
	}
	forEachRoutingStoreSeeded(t, seed, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		grant := func(id string, created time.Time) {
			t.Helper()
			g := routing.OAuthGrant{ID: id, UserID: "u_s", ParentTokenID: "tok_s", ClientID: "cid-" + id, ClientName: "C", Resource: "https://x/mcp", CreatedAt: created, LastUsedAt: created}
			if _, err := s.CreateOAuthGrant(ctx, g); err != nil {
				t.Fatal(err)
			}
		}
		token := func(hash, grantID, kind string, expires time.Time) {
			t.Helper()
			tk := routing.OAuthToken{TokenHash: hash, Kind: kind, GrantID: grantID, FamilyID: "f-" + grantID, ClientID: "cid-" + grantID, Resource: "https://x/mcp", ExpiresAt: expires}
			if err := s.InsertOAuthToken(ctx, tk); err != nil {
				t.Fatal(err)
			}
		}
		// Kept: the refresh token is still valid, the access token is not.
		grant("g_refresh", old)
		token("a_refresh", "g_refresh", routing.OAuthTokenAccess, now.Add(-47*time.Hour))
		token("r_refresh", "g_refresh", routing.OAuthTokenRefresh, now.Add(time.Hour))
		// Kept: only the access token is still valid.
		grant("g_access", old)
		token("a_access", "g_access", routing.OAuthTokenAccess, now.Add(time.Minute))
		token("r_access", "g_access", routing.OAuthTokenRefresh, now.Add(-time.Minute))
		// Swept: both tokens expired, one exactly at now.
		grant("g_dead", old)
		token("a_dead", "g_dead", routing.OAuthTokenAccess, now.Add(-47*time.Hour))
		token("r_dead", "g_dead", routing.OAuthTokenRefresh, now)
		// Swept: no token left (the hourly sweep already removed them).
		grant("g_bare", old)
		// Kept: created after the cutoff, its exchange may still be storing tokens.
		grant("g_fresh", recent)

		if n, err := s.PruneOAuthGrants(ctx, now, createdBefore); err != nil || n != 2 {
			t.Fatalf("prune grants = %d, %v; want 2", n, err)
		}
		for _, id := range []string{"g_dead", "g_bare"} {
			if _, err := s.OAuthGrant(ctx, id); !errors.Is(err, ErrNotFound) {
				t.Errorf("dead grant %s = %v, want ErrNotFound", id, err)
			}
		}
		for _, h := range []string{"a_dead", "r_dead"} {
			if _, err := s.OAuthTokenByHash(ctx, h); !errors.Is(err, ErrNotFound) {
				t.Errorf("token %s of a swept grant = %v, want ErrNotFound", h, err)
			}
		}
		for _, id := range []string{"g_refresh", "g_access", "g_fresh"} {
			if _, err := s.OAuthGrant(ctx, id); err != nil {
				t.Errorf("live grant %s swept: %v", id, err)
			}
		}
		if n, err := s.PruneOAuthGrants(ctx, now, createdBefore); err != nil || n != 0 {
			t.Fatalf("second prune = %d, %v; want 0", n, err)
		}
	})
}
