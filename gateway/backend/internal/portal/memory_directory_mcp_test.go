// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"errors"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/store"
	"reflect"
	"testing"
	"time"
)

// TestMemoryDirectoryTokenMcpServers mirrors the SQL repository's selection
// contract (store.TestSQLTokenMcpAccessAndServers): sorted deduplicated ids,
// never nil, an unknown token is ErrNotFound, and the selection goes with the
// token or the server.
func TestMemoryDirectoryTokenMcpServers(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	dir := NewMemoryDirectory(auth.NewTokenStore())
	for _, id := range []string{"tok_1", "tok_2"} {
		rec := store.TokenRecord{ID: id, UserID: "u1", Name: id, Status: store.TokenStatusActive, Scopes: `["gateway:use"]`, SecretHash: "h-" + id, CreatedAt: now, UpdatedAt: now}
		if err := dir.CreatePlainToken(ctx, rec, "secret-"+id); err != nil {
			t.Fatalf("create %s: %v", id, err)
		}
	}
	if ids, err := dir.TokenMcpServers(ctx, "tok_1"); err != nil || ids == nil || len(ids) != 0 {
		t.Fatalf("fresh selection = %#v, %v; want empty non-nil", ids, err)
	}
	if err := dir.ReplaceTokenMcpServers(ctx, "tok_1", []string{"mcp_c", "mcp_a", "mcp_a"}); err != nil {
		t.Fatal(err)
	}
	if err := dir.ReplaceTokenMcpServers(ctx, "tok_2", []string{"mcp_a", "mcp_b"}); err != nil {
		t.Fatal(err)
	}
	if ids, err := dir.TokenMcpServers(ctx, "tok_1"); err != nil || !reflect.DeepEqual(ids, []string{"mcp_a", "mcp_c"}) {
		t.Fatalf("selection = %v, %v; want sorted and deduplicated", ids, err)
	}
	if err := dir.ReplaceTokenMcpServers(ctx, "tok_nope", []string{"mcp_a"}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("unknown token = %v, want ErrNotFound", err)
	}
	if _, err := dir.TokenMcpServers(ctx, "tok_nope"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("unknown token read = %v, want ErrNotFound", err)
	}
	// The returned slice is a copy.
	ids, _ := dir.TokenMcpServers(ctx, "tok_1")
	ids[0] = "mutated"
	if again, _ := dir.TokenMcpServers(ctx, "tok_1"); again[0] != "mcp_a" {
		t.Fatalf("selection aliased the caller's slice: %v", again)
	}

	// The memory twin of the server-delete cascade.
	if err := dir.RemoveMcpServerFromTokens(ctx, "mcp_a"); err != nil {
		t.Fatal(err)
	}
	if ids, _ := dir.TokenMcpServers(ctx, "tok_1"); !reflect.DeepEqual(ids, []string{"mcp_c"}) {
		t.Fatalf("tok_1 after removing mcp_a = %v", ids)
	}
	if ids, _ := dir.TokenMcpServers(ctx, "tok_2"); !reflect.DeepEqual(ids, []string{"mcp_b"}) {
		t.Fatalf("tok_2 after removing mcp_a = %v", ids)
	}
	if err := dir.RemoveMcpServerFromTokens(ctx, "mcp_never"); err != nil {
		t.Fatalf("removing an unselected server = %v, want a no-op", err)
	}

	// The token delete takes its selection along; a token created under the
	// same id starts empty.
	if err := dir.DeleteToken(ctx, "tok_1"); err != nil {
		t.Fatal(err)
	}
	rec := store.TokenRecord{ID: "tok_1", UserID: "u1", Name: "again", Status: store.TokenStatusActive, Scopes: `["gateway:use"]`, SecretHash: "h-again", CreatedAt: now, UpdatedAt: now}
	if err := dir.CreatePlainToken(ctx, rec, "secret-again"); err != nil {
		t.Fatal(err)
	}
	if ids, _ := dir.TokenMcpServers(ctx, "tok_1"); len(ids) != 0 {
		t.Fatalf("a recreated token inherited the selection %v", ids)
	}
}

// TestMemoryDirectoryMcpAccessReachesTheBearer pins that the token's mcp_access
// reaches the auth.Token the bearer lookup returns, on create and on update.
func TestMemoryDirectoryMcpAccessReachesTheBearer(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	dir := NewMemoryDirectory(auth.NewTokenStore())
	rec := store.TokenRecord{ID: "tok_a", UserID: "u1", Name: "a", Status: store.TokenStatusActive, Scopes: `["gateway:use"]`, SecretHash: "h-a", McpAccess: auth.McpAccessAll, CreatedAt: now, UpdatedAt: now}
	if err := dir.CreatePlainToken(ctx, rec, "secret-a"); err != nil {
		t.Fatal(err)
	}
	tok, ok := dir.auth.LookupBearer("Bearer secret-a")
	if !ok || tok.EffectiveMcpAccess() != auth.McpAccessAll {
		t.Fatalf("bearer after create = %q, %v; want all", tok.McpAccess, ok)
	}
	rec.McpAccess = auth.McpAccessSelected
	if err := dir.UpdateTokenMetadata(ctx, rec); err != nil {
		t.Fatal(err)
	}
	if tok, _ = dir.auth.LookupBearer("Bearer secret-a"); tok.EffectiveMcpAccess() != auth.McpAccessSelected {
		t.Fatalf("bearer after update = %q, want selected", tok.McpAccess)
	}
	if (auth.Token{}).EffectiveMcpAccess() != auth.McpAccessNone {
		t.Fatal("an empty McpAccess must read as none")
	}
}
