// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"encoding/json"
	"errors"
	"op-ai-gateway/internal/routing"
	"reflect"
	"testing"
	"time"
)

// TestMcpContainerServerStoreConformance pins, on the memory store and both
// SQL dialects, the workload_type column (an unset type reads generic), the
// container-backed MCP server (container_id round-trip, unique, immutable,
// cascade) and the per-user credentials (upsert with a growing version,
// delete, cascades).
func TestMcpContainerServerStoreConformance(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	seed := func(t *testing.T, s *SQLStore) {
		if err := createUserAtBaseline(context.Background(), s, newTestUser("u_1", "u1@example.test", now)); err != nil {
			t.Fatal(err)
		}
	}
	forEachRoutingStoreSeeded(t, seed, func(t *testing.T, s routing.Store) {
		ctx := context.Background()
		seedWorkloadServer(ctx, t, s, "srv_a", now)
		mcpC := workloadContainerFixture("wc_mcp", "mcp-one", "srv_a", now)
		generic := workloadContainerFixture("wc_gen", "gen-one", "srv_a", now)
		generic.WorkloadType = "" // unset reads generic
		for _, c := range []routing.WorkloadContainer{mcpC, generic} {
			if err := s.CreateWorkloadContainer(ctx, c); err != nil {
				t.Fatal(err)
			}
		}
		if got, err := s.WorkloadContainer(ctx, "wc_mcp"); err != nil || got.WorkloadType != routing.WorkloadTypeMcp {
			t.Fatalf("mcp container type = %q, %v", got.WorkloadType, err)
		}
		if got, err := s.WorkloadContainer(ctx, "wc_gen"); err != nil || got.WorkloadType != routing.WorkloadTypeGeneric {
			t.Fatalf("unset type = %q, %v; want generic", got.WorkloadType, err)
		}

		srv := mcpServerFixture("mcp_c", "cont", now)
		srv.Kind, srv.ContainerID = "container", "wc_mcp"
		created, err := s.CreateMcpServer(ctx, srv)
		if err != nil || !reflect.DeepEqual(created, srv) {
			t.Fatalf("create = %+v, %v; want %+v", created, err, srv)
		}
		dup := mcpServerFixture("mcp_d", "cont2", now)
		dup.Kind, dup.ContainerID = "container", "wc_mcp"
		if _, err := s.CreateMcpServer(ctx, dup); !errors.Is(err, ErrConflict) {
			t.Fatalf("second server on one container = %v, want ErrConflict", err)
		}
		dup.ContainerID = "wc_missing"
		if _, err := s.CreateMcpServer(ctx, dup); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unknown container = %v, want ErrNotFound", err)
		}
		if _, err := s.CreateMcpServer(ctx, mcpServerFixture("mcp_x", "x1", now)); err != nil {
			t.Fatal(err)
		}
		if _, err := s.CreateMcpServer(ctx, mcpServerFixture("mcp_y", "y1", now)); err != nil {
			t.Fatalf("two servers without a container = %v", err)
		}
		if got, err := s.McpServerByContainer(ctx, "wc_mcp"); err != nil || !reflect.DeepEqual(got, srv) {
			t.Fatalf("by container = %+v, %v", got, err)
		}
		if _, err := s.McpServerByContainer(ctx, "wc_gen"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("by container without a server = %v, want ErrNotFound", err)
		}
		moved := srv
		moved.ContainerID, moved.Name, moved.UpdatedAt = "wc_gen", "Renamed", now.Add(time.Minute)
		if got, err := s.UpdateMcpServer(ctx, moved); err != nil || got.ContainerID != "wc_mcp" || got.Name != "Renamed" {
			t.Fatalf("update = %+v, %v; want container_id kept", got, err)
		}

		// Credentials.
		if _, err := s.McpUserCredentials(ctx, "u_1", "mcp_c"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("no credentials = %v, want ErrNotFound", err)
		}
		put := func(values string, at time.Time) routing.McpUserCredentials {
			c, err := s.PutMcpUserCredentials(ctx, routing.McpUserCredentials{UserID: "u_1", ServerID: "mcp_c", Values: json.RawMessage(values), UpdatedAt: at})
			if err != nil {
				t.Fatalf("put: %v", err)
			}
			return c
		}
		first := put(`{"token":"enc:a"}`, now)
		want := routing.McpUserCredentials{UserID: "u_1", ServerID: "mcp_c", Values: json.RawMessage(`{"token":"enc:a"}`), Version: 1, UpdatedAt: now}
		if !reflect.DeepEqual(first, want) {
			t.Fatalf("first put = %+v, want %+v", first, want)
		}
		second := put(`{"token":"enc:b"}`, now.Add(time.Hour))
		if second.Version != 2 || string(second.Values) != `{"token":"enc:b"}` || !second.UpdatedAt.Equal(now.Add(time.Hour)) {
			t.Fatalf("second put = %+v, want version 2 with the new values", second)
		}
		if got, err := s.McpUserCredentials(ctx, "u_1", "mcp_c"); err != nil || !reflect.DeepEqual(got, second) {
			t.Fatalf("read = %+v, %v", got, err)
		}
		if _, err := s.PutMcpUserCredentials(ctx, routing.McpUserCredentials{UserID: "u_1", ServerID: "mcp_missing", Values: json.RawMessage(`{}`), UpdatedAt: now}); !errors.Is(err, ErrNotFound) {
			t.Fatalf("put for an unknown server = %v, want ErrNotFound", err)
		}
		if err := s.DeleteMcpUserCredentials(ctx, "u_1", "mcp_c"); err != nil {
			t.Fatal(err)
		}
		if err := s.DeleteMcpUserCredentials(ctx, "u_1", "mcp_c"); err != nil {
			t.Fatalf("deleting twice = %v, want a no-op", err)
		}
		if _, err := s.McpUserCredentials(ctx, "u_1", "mcp_c"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("after delete = %v, want ErrNotFound", err)
		}

		// Cascades: deleting the container takes the server and its credentials.
		put(`{"token":"enc:c"}`, now)
		if err := s.DeleteWorkloadContainer(ctx, "wc_mcp"); err != nil {
			t.Fatal(err)
		}
		if _, err := s.McpServer(ctx, "mcp_c"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("server after container delete = %v, want ErrNotFound", err)
		}
		if _, err := s.McpUserCredentials(ctx, "u_1", "mcp_c"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("credentials after container delete = %v, want ErrNotFound", err)
		}
	})
}
