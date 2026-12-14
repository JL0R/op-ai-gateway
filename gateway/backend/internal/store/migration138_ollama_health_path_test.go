// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"op-ai-gateway/internal/routing"
	"testing"
	"time"
)

// TestMigration138MovesOllamaHealthPath upgrades a version-137 database: an
// Ollama application still on the stock /v1/health (which Ollama answers with
// 404) moves to /api/version, while an Ollama application with a path of its
// own and an application of any other type on /v1/health keep theirs. A
// replay changes nothing.
func TestMigration138MovesOllamaHealthPath(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	forEachDialectMigratedTo(t, 137, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		seedBaselineServer(ctx, t, s, routing.AIServer{
			ID: "srv_m138", Name: "m138", Provider: routing.ProviderOllama, Endpoint: "http://srv_m138:11434",
			Status: routing.ServerStatusActive, HealthStatus: routing.HealthHealthy, CreatedAt: now, UpdatedAt: now,
		})
		apps := []struct {
			id, typ, path, mode, want string
		}{
			{"app_ollama_stock", routing.ProviderOllama, "/v1/health", routing.HealthCheckModeHealthPath, "/api/version"},
			{"app_ollama_stock_always", routing.ProviderOllama, "/v1/health", routing.HealthCheckModeAlwaysReachable, "/api/version"},
			{"app_ollama_custom", routing.ProviderOllama, "/healthz", routing.HealthCheckModeHealthPath, "/healthz"},
			{"app_vllm_stock", routing.ProviderVLLM, "/v1/health", routing.HealthCheckModeHealthPath, "/v1/health"},
			{"app_agent_stock", routing.ProviderServerAgent, "/v1/health", routing.HealthCheckModeHealthPath, "/v1/health"},
		}
		for i, a := range apps {
			seedBaselineApplication(ctx, t, s, routing.Application{
				ID: a.id, ServerID: "srv_m138", Type: a.typ, Port: 11434 + i, Scheme: "http",
				APIFlavors: []string{routing.APIFlavorOpenAI}, Status: routing.ServerStatusActive,
				HealthCheckMode: a.mode, CreatedAt: now, UpdatedAt: now,
			})
			mustExec(ctx, t, s, `update applications set health_check_path = ? where id = ?`, a.path, a.id)
		}
		for round := 0; round < 2; round++ {
			if err := s.Migrate(ctx); err != nil {
				t.Fatalf("Migrate (round %d): %v", round, err)
			}
			for _, a := range apps {
				var got string
				if err := s.db.QueryRowContext(ctx, s.dl.rebind(`select health_check_path from applications where id = ?`), a.id).Scan(&got); err != nil {
					t.Fatalf("read %s: %v", a.id, err)
				}
				if got != a.want {
					t.Errorf("round %d: %s health_check_path = %q, want %q", round, a.id, got, a.want)
				}
			}
		}
	})
}
