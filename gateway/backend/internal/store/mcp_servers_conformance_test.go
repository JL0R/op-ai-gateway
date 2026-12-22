// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"op-ai-gateway/internal/routing"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"
)

func mcpServerFixture(id, slug string, now time.Time) routing.McpServer {
	return routing.McpServer{
		ID: id, Slug: slug, Name: "Name " + id, Description: "Desc " + id, Kind: "builtin_web_search", Enabled: true,
		Settings: json.RawMessage(`{"mode":"allowlist","api_key":"enc:abc"}`), CreatedAt: now, UpdatedAt: now,
	}
}

func seedMcpResourceGroups(ctx context.Context, t *testing.T, s routing.Store, now time.Time, ids ...string) {
	t.Helper()
	for _, id := range ids {
		if err := s.CreateResourceGroup(ctx, routing.ResourceGroup{ID: id, Name: id, Status: routing.ServerStatusActive, CreatedAt: now, UpdatedAt: now}); err != nil {
			t.Fatalf("create resource group %s: %v", id, err)
		}
	}
}

// TestMcpServerStoreConformance pins, on the memory store and both SQL
// dialects, the instance CRUD (slug conflict, unknown ids, immutable slug and
// created_at), the resource-group links, the call record and the image ids.
func TestMcpServerStoreConformance(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	forEachRoutingStore(t, func(t *testing.T, s routing.Store) {
		ctx := context.Background()

		a := mcpServerFixture("mcp_a", "alpha", now)
		created, err := s.CreateMcpServer(ctx, a)
		if err != nil || !reflect.DeepEqual(created, a) {
			t.Fatalf("create = %+v, %v; want %+v", created, err, a)
		}
		if _, err := s.CreateMcpServer(ctx, mcpServerFixture("mcp_dup", "alpha", now)); !errors.Is(err, ErrConflict) {
			t.Fatalf("duplicate slug = %v, want ErrConflict", err)
		}
		if _, err := s.CreateMcpServer(ctx, mcpServerFixture("mcp_a", "other", now)); !errors.Is(err, ErrConflict) {
			t.Fatalf("duplicate id = %v, want ErrConflict", err)
		}
		bare, err := s.CreateMcpServer(ctx, routing.McpServer{ID: "mcp_b", Slug: "bravo", Name: "Bare", Kind: "builtin_images", CreatedAt: now, UpdatedAt: now})
		if err != nil || bare.Enabled || string(bare.Settings) != "{}" || bare.Description != "" {
			t.Fatalf("bare = %+v, %v; want disabled, {} settings, empty description", bare, err)
		}
		if got, err := s.McpServer(ctx, "mcp_a"); err != nil || !reflect.DeepEqual(got, a) {
			t.Fatalf("by id = %+v, %v", got, err)
		}
		if got, err := s.McpServerBySlug(ctx, "alpha"); err != nil || !reflect.DeepEqual(got, a) {
			t.Fatalf("by slug = %+v, %v", got, err)
		}
		if _, err := s.McpServerBySlug(ctx, "nope"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unknown slug = %v, want ErrNotFound", err)
		}
		if _, err := s.McpServer(ctx, "mcp_nope"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unknown id = %v, want ErrNotFound", err)
		}
		list, err := s.McpServers(ctx)
		if err != nil || len(list) != 2 || list[0].ID != "mcp_a" || list[1].ID != "mcp_b" {
			t.Fatalf("list = %+v, %v", list, err)
		}

		upd := a
		upd.Slug, upd.CreatedAt = "changed", now.Add(-time.Hour)
		upd.Name, upd.Enabled, upd.Settings, upd.UpdatedAt = "Renamed", false, json.RawMessage(`{"mode":"blocklist"}`), now.Add(time.Minute)
		got, err := s.UpdateMcpServer(ctx, upd)
		want := a
		want.Name, want.Enabled, want.Settings, want.UpdatedAt = upd.Name, false, upd.Settings, upd.UpdatedAt
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("update = %+v, %v; want slug and created_at kept: %+v", got, err, want)
		}
		if _, err := s.UpdateMcpServer(ctx, mcpServerFixture("mcp_nope", "zz", now)); !errors.Is(err, ErrNotFound) {
			t.Fatalf("update unknown = %v, want ErrNotFound", err)
		}

		// Resource-group links.
		seedMcpResourceGroups(ctx, t, s, now, "rg1", "rg2", "rg3")
		for _, link := range [][2]string{{"rg1", "mcp_a"}, {"rg1", "mcp_b"}, {"rg2", "mcp_b"}, {"rg1", "mcp_a"}} {
			if err := s.SetResourceGroupMcpServer(ctx, link[0], link[1]); err != nil {
				t.Fatalf("link %v: %v", link, err)
			}
		}
		if err := s.SetResourceGroupMcpServer(ctx, "rg_missing", "mcp_a"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unknown group = %v, want ErrNotFound", err)
		}
		if err := s.SetResourceGroupMcpServer(ctx, "rg1", "mcp_missing"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unknown server = %v, want ErrNotFound", err)
		}
		if ids, err := s.ResourceGroupMcpServers(ctx, "rg1"); err != nil || len(ids) != 2 || !slices.Contains(ids, "mcp_a") || !slices.Contains(ids, "mcp_b") {
			t.Fatalf("rg1 servers = %v, %v; want both once", ids, err)
		}
		if ids, err := s.ResourceGroupMcpServers(ctx, "rg3"); err != nil || ids == nil || len(ids) != 0 {
			t.Fatalf("rg3 servers = %#v, %v; want empty non-nil", ids, err)
		}
		if ids, err := s.ResourceGroupsByMcpServer(ctx, "mcp_b"); err != nil || !reflect.DeepEqual(ids, []string{"rg1", "rg2"}) {
			t.Fatalf("groups of mcp_b = %v, %v", ids, err)
		}
		if ids, err := s.McpServerIDsInResourceGroups(ctx, []string{"rg2", "rg1", "rg3"}); err != nil || !reflect.DeepEqual(ids, []string{"mcp_a", "mcp_b"}) {
			t.Fatalf("ids in groups = %v, %v; want distinct sorted", ids, err)
		}
		if ids, err := s.McpServerIDsInResourceGroups(ctx, nil); err != nil || ids == nil || len(ids) != 0 {
			t.Fatalf("ids in no groups = %#v, %v; want empty non-nil", ids, err)
		}
		if err := s.RemoveResourceGroupMcpServer(ctx, "rg1", "mcp_a"); err != nil {
			t.Fatal(err)
		}
		if err := s.RemoveResourceGroupMcpServer(ctx, "rg1", "mcp_a"); err != nil {
			t.Fatalf("unlinking twice = %v, want a no-op", err)
		}
		if ids, _ := s.ResourceGroupMcpServers(ctx, "rg1"); !reflect.DeepEqual(ids, []string{"mcp_b"}) {
			t.Fatalf("rg1 after unlink = %v", ids)
		}

		// Call record.
		call := func(i int, serverID, tokenID string, at time.Time) routing.McpToolCall {
			return routing.McpToolCall{
				ID: fmt.Sprintf("call_%02d", i), At: at, ServerID: serverID, ServerSlug: "alpha", Tool: "web_search",
				UserID: "u1", ServiceID: "svc1", TokenID: tokenID, ProjectID: "p1", Endpoint: "aggregate", DurationMs: 42,
				Outcome: "ok", ErrorCode: "e", ClientName: "cli", ClientVersion: "1.2", OAuthClientID: "oc1",
				AgentSessionID: "ags_00000000000000000000000000000001",
			}
		}
		first := call(1, "mcp_a", "tok_1", now)
		for i, c := range []routing.McpToolCall{
			first, call(2, "mcp_a", "tok_1", now.Add(time.Minute)), call(3, "mcp_a", "tok_2", now.Add(2*time.Minute)),
			call(4, "mcp_b", "tok_1", now.Add(3*time.Minute)), call(5, "mcp_a", "tok_1", now.Add(-48*time.Hour)),
		} {
			if err := s.InsertMcpToolCall(ctx, c); err != nil {
				t.Fatalf("insert call %d: %v", i, err)
			}
		}
		if err := s.InsertMcpToolCall(ctx, first); !errors.Is(err, ErrConflict) {
			t.Fatalf("duplicate call id = %v, want ErrConflict", err)
		}
		byToken, err := s.McpToolCallsByToken(ctx, "tok_1", 3)
		if err != nil || len(byToken) != 3 || byToken[0].ID != "call_04" || byToken[1].ID != "call_02" || byToken[2].ID != "call_01" {
			t.Fatalf("by token (limit 3) = %+v, %v; want newest first", byToken, err)
		}
		if !reflect.DeepEqual(byToken[2], first) {
			t.Fatalf("call round trip = %+v, want %+v", byToken[2], first)
		}
		byServer, err := s.McpToolCallsByServer(ctx, "mcp_a", 10)
		if err != nil || len(byServer) != 4 || byServer[0].ID != "call_03" || byServer[3].ID != "call_05" {
			t.Fatalf("by server = %+v, %v", byServer, err)
		}
		if none, err := s.McpToolCallsByServer(ctx, "mcp_none", 10); err != nil || none == nil || len(none) != 0 {
			t.Fatalf("by unknown server = %#v, %v; want empty non-nil", none, err)
		}
		if n, err := s.PruneMcpToolCalls(ctx, now.Add(-24*time.Hour)); err != nil || n != 1 {
			t.Fatalf("prune calls = %d, %v; want 1", n, err)
		}
		if n, err := s.PruneMcpToolCalls(ctx, now.Add(-24*time.Hour)); err != nil || n != 0 {
			t.Fatalf("second prune = %d, %v; want 0", n, err)
		}

		// Image ids.
		img := func(id, server, principal string, created time.Time, expires time.Time) routing.McpImage {
			return routing.McpImage{
				ID: id, ServerID: server, Principal: principal, TokenID: "tok_1", MimeType: "image/png",
				CreatedAt: created, ExpiresAt: expires, KeyVersion: 2, Blob: []byte{9, 8, 7, byte(len(id))},
			}
		}
		for i := 1; i <= 3; i++ {
			id := fmt.Sprintf("img_u1_%d", i)
			if err := s.InsertMcpImage(ctx, img(id, "mcp_b", "u1", now.Add(time.Duration(i)*time.Second), now.Add(time.Hour)), 2); err != nil {
				t.Fatalf("insert %s: %v", id, err)
			}
		}
		if err := s.InsertMcpImage(ctx, img("img_u2_1", "mcp_b", "u2", now, now.Add(-time.Hour)), 2); err != nil {
			t.Fatal(err)
		}
		if _, err := s.McpImage(ctx, "img_u1_1"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("oldest image of u1 = %v, want evicted", err)
		}
		wantImg := img("img_u1_3", "mcp_b", "u1", now.Add(3*time.Second), now.Add(time.Hour))
		if got, err := s.McpImage(ctx, "img_u1_3"); err != nil || !reflect.DeepEqual(got, wantImg) {
			t.Fatalf("image round trip = %+v, %v; want %+v", got, err, wantImg)
		}
		if _, err := s.McpImage(ctx, "img_u1_2"); err != nil {
			t.Fatalf("second newest of u1: %v", err)
		}
		if _, err := s.McpImage(ctx, "img_u2_1"); err != nil {
			t.Fatalf("other principal's image was evicted: %v", err)
		}
		if err := s.InsertMcpImage(ctx, img("img_u1_3", "mcp_b", "u1", now, now), 2); !errors.Is(err, ErrConflict) {
			t.Fatalf("duplicate image id = %v, want ErrConflict", err)
		}
		if err := s.InsertMcpImage(ctx, img("img_x", "mcp_missing", "u3", now, now), 2); !errors.Is(err, ErrNotFound) {
			t.Fatalf("image for an unknown server = %v, want ErrNotFound", err)
		}
		// Expired: u2's image only (expires_at strictly before now).
		if n, err := s.PruneExpiredMcpImages(ctx, now); err != nil || n != 1 {
			t.Fatalf("prune images = %d, %v; want 1", n, err)
		}
		if _, err := s.McpImage(ctx, "img_u2_1"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("expired image = %v, want pruned", err)
		}
		if _, err := s.McpImage(ctx, "img_u1_3"); err != nil {
			t.Fatalf("live image was pruned: %v", err)
		}

		// Deleting a server cascades its links and images; the calls stay.
		if err := s.DeleteMcpServer(ctx, "mcp_b"); err != nil {
			t.Fatal(err)
		}
		if err := s.DeleteMcpServer(ctx, "mcp_b"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("delete twice = %v, want ErrNotFound", err)
		}
		if ids, _ := s.ResourceGroupMcpServers(ctx, "rg1"); len(ids) != 0 {
			t.Fatalf("links after server delete = %v", ids)
		}
		if _, err := s.McpImage(ctx, "img_u1_3"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("image after server delete = %v, want ErrNotFound", err)
		}
		if calls, _ := s.McpToolCallsByServer(ctx, "mcp_b", 10); len(calls) != 1 {
			t.Fatalf("calls of the deleted server = %d, want 1 (the record outlives it)", len(calls))
		}
		// Deleting a resource group cascades its links.
		if err := s.SetResourceGroupMcpServer(ctx, "rg2", "mcp_a"); err != nil {
			t.Fatal(err)
		}
		if err := s.DeleteResourceGroup(ctx, "rg2"); err != nil {
			t.Fatal(err)
		}
		if ids, _ := s.ResourceGroupsByMcpServer(ctx, "mcp_a"); len(ids) != 0 {
			t.Fatalf("groups of mcp_a after group delete = %v, want none", ids)
		}
	})
}

// TestSQLTokenMcpAccessAndServers pins, on both SQL dialects, the token's
// mcp_access round trip (an unset value stores none) and the selection
// (TokenMcpServers / ReplaceTokenMcpServers) with its cascades and its FK
// errors.
func TestSQLTokenMcpAccessAndServers(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	forEachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		if err := s.CreateUser(ctx, newTestUser("u_mcp", "mcp@example.test", now)); err != nil {
			t.Fatalf("create user: %v", err)
		}
		rec := testTokenRecord(now)
		rec.ID, rec.UserID = "tok_mcp", "u_mcp"
		if err := s.CreatePlainToken(ctx, rec, "secret-mcp-1"); err != nil {
			t.Fatalf("create token: %v", err)
		}
		got, err := s.TokenByID(ctx, "tok_mcp")
		if err != nil || got.McpAccess != "none" {
			t.Fatalf("new token mcp_access = %q, %v; want none", got.McpAccess, err)
		}
		got.McpAccess = "selected"
		if err := s.UpdateTokenMetadata(ctx, got); err != nil {
			t.Fatal(err)
		}
		if got, _ = s.TokenByID(ctx, "tok_mcp"); got.McpAccess != "selected" {
			t.Fatalf("after update mcp_access = %q, want selected", got.McpAccess)
		}
		if tok, ok := s.LookupBearer("Bearer secret-mcp-1"); !ok || tok.McpAccess != "selected" {
			t.Fatalf("bearer lookup McpAccess = %q, %v; want selected", tok.McpAccess, ok)
		}
		got.McpAccess = ""
		if err := s.UpdateTokenMetadata(ctx, got); err != nil {
			t.Fatal(err)
		}
		if got, _ = s.TokenByID(ctx, "tok_mcp"); got.McpAccess != "none" {
			t.Fatalf("an unset value stored %q, want none", got.McpAccess)
		}
		got.HostedWebSearchServerID = "mcp_ws"
		if err := s.UpdateTokenMetadata(ctx, got); err != nil {
			t.Fatal(err)
		}
		if got, _ = s.TokenByID(ctx, "tok_mcp"); got.HostedWebSearchServerID != "mcp_ws" {
			t.Fatalf("hosted web search id = %q, want mcp_ws", got.HostedWebSearchServerID)
		}
		if tok, ok := s.LookupBearer("Bearer secret-mcp-1"); !ok || tok.HostedWebSearchServerID != "mcp_ws" {
			t.Fatalf("bearer lookup HostedWebSearchServerID = %q, %v; want mcp_ws", tok.HostedWebSearchServerID, ok)
		}

		for _, id := range []string{"mcp_a", "mcp_b", "mcp_c"} {
			if _, err := s.CreateMcpServer(ctx, mcpServerFixture(id, "s-"+id[4:], now)); err != nil {
				t.Fatal(err)
			}
		}
		if ids, err := s.TokenMcpServers(ctx, "tok_mcp"); err != nil || ids == nil || len(ids) != 0 {
			t.Fatalf("fresh selection = %#v, %v; want empty non-nil", ids, err)
		}
		if err := s.ReplaceTokenMcpServers(ctx, "tok_mcp", []string{"mcp_c", "mcp_a", "mcp_a"}); err != nil {
			t.Fatalf("replace: %v", err)
		}
		if ids, err := s.TokenMcpServers(ctx, "tok_mcp"); err != nil || !reflect.DeepEqual(ids, []string{"mcp_a", "mcp_c"}) {
			t.Fatalf("selection = %v, %v; want sorted and deduplicated", ids, err)
		}
		if err := s.ReplaceTokenMcpServers(ctx, "tok_mcp", []string{"mcp_b", "mcp_missing"}); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unknown server = %v, want ErrNotFound", err)
		}
		if ids, _ := s.TokenMcpServers(ctx, "tok_mcp"); !reflect.DeepEqual(ids, []string{"mcp_a", "mcp_c"}) {
			t.Fatalf("a failed replace changed the selection to %v", ids)
		}
		if err := s.ReplaceTokenMcpServers(ctx, "tok_nope", []string{"mcp_a"}); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unknown token = %v, want ErrNotFound", err)
		}
		if _, err := s.TokenMcpServers(ctx, "tok_nope"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unknown token read = %v, want ErrNotFound", err)
		}
		if err := s.ReplaceTokenMcpServers(ctx, "tok_mcp", []string{"mcp_b"}); err != nil {
			t.Fatal(err)
		}
		if ids, _ := s.TokenMcpServers(ctx, "tok_mcp"); !reflect.DeepEqual(ids, []string{"mcp_b"}) {
			t.Fatalf("replaced selection = %v, want [mcp_b]", ids)
		}
		// Deleting the server removes it from the selection (the FK cascade);
		// RemoveMcpServerFromTokens is a no-op on SQL.
		if err := s.DeleteMcpServer(ctx, "mcp_b"); err != nil {
			t.Fatal(err)
		}
		if err := s.RemoveMcpServerFromTokens(ctx, "mcp_b"); err != nil {
			t.Fatal(err)
		}
		if ids, _ := s.TokenMcpServers(ctx, "tok_mcp"); len(ids) != 0 {
			t.Fatalf("selection after the server delete = %v, want empty", ids)
		}
		if err := s.ReplaceTokenMcpServers(ctx, "tok_mcp", []string{"mcp_a"}); err != nil {
			t.Fatal(err)
		}
		if err := s.DeleteToken(ctx, "tok_mcp"); err != nil {
			t.Fatal(err)
		}
		var n int
		if err := s.db.QueryRowContext(ctx, `select count(*) from token_mcp_servers`).Scan(&n); err != nil || n != 0 {
			t.Fatalf("selections after the token delete = %d, %v; want 0", n, err)
		}
	})
}

// TestSQLReplaceTokenMcpServersConcurrentLastWriterWins: two concurrent saves
// of one token's selection (two browser tabs) end with one of the two sets,
// never their union. Postgres runs READ COMMITTED, so without a row lock each
// delete sees only committed rows and both inserts survive.
func TestSQLReplaceTokenMcpServersConcurrentLastWriterWins(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	forEachDialect(t, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		if err := s.CreateUser(ctx, newTestUser("u_race", "race@example.test", now)); err != nil {
			t.Fatal(err)
		}
		rec := testTokenRecord(now)
		rec.ID, rec.UserID = "tok_race", "u_race"
		if err := s.CreatePlainToken(ctx, rec, "secret-race-1"); err != nil {
			t.Fatal(err)
		}
		for _, id := range []string{"mcp_x", "mcp_y"} {
			if _, err := s.CreateMcpServer(ctx, mcpServerFixture(id, "s-"+id[4:], now)); err != nil {
				t.Fatal(err)
			}
		}
		for round := range 40 {
			if err := s.ReplaceTokenMcpServers(ctx, "tok_race", nil); err != nil {
				t.Fatal(err)
			}
			start := make(chan struct{})
			var wg sync.WaitGroup
			for _, set := range [][]string{{"mcp_x"}, {"mcp_y"}} {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					if err := s.ReplaceTokenMcpServers(ctx, "tok_race", set); err != nil {
						t.Errorf("replace %v: %v", set, err)
					}
				}()
			}
			close(start)
			wg.Wait()
			ids, err := s.TokenMcpServers(ctx, "tok_race")
			if err != nil {
				t.Fatal(err)
			}
			if len(ids) != 1 {
				t.Fatalf("round %d: selection = %v; want exactly one writer's set", round, ids)
			}
		}
	})
}
