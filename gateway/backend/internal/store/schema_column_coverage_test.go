// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"slices"
	"testing"
)

// columnCoverage classifies EVERY column of a table for assertColumnCoverage,
// so a column added by a future migration cannot reach the readers and still be
// absent from the parity fixture (issue #84). Exactly one bucket per column:
//
//   - bools:   the integer-boolean columns carried by the parity bit-pattern
//     table (applicationParityBools / aiServerParityBools /
//     runtimeSpecParityBools). These are the dangerous ones -- a bool reads back
//     0 = false, a plausible value, so a reader that drops one stays green
//     unless a fixture row seeds it TRUE. The distinguishability guards pin the
//     bit-pattern (true-somewhere + every pair distinct); this list is the SAME
//     bool set those guards name, reused so the two cannot drift.
//   - seeded:  every other column the reader-agreement fixture gives a distinct,
//     non-zero value per row, so a dropped or reordered column shows as a
//     mismatch against the field-by-field baseline.
//   - ignored: columns deliberately covered by NO fixture row, each with the
//     reason it is safe (only genuinely unread columns belong here).
type columnCoverage struct {
	bools   []string
	seeded  []string
	ignored map[string]string // column -> reason it is deliberately uncovered
}

// assertColumnCoverage is the #84 guard: it ties a table's parity fixture to its
// LIVE migrated schema. The column-parity fixtures pin column PARITY by hand --
// applicationParityBools and its names[] are checked only against each other,
// never against the schema -- so a column added to `applications` /
// `agent_runtime_specs` / `ai_servers` could reach every reader correctly and
// still never appear in a fixture row: the conformance suite stays green because
// it does not know the column exists. That is worst for the ActiveMappingsForModel
// routing join, whose memory mirror serves a new Go field from a by-value copy
// while a column missed from the SQL join's select list reads back a clean zero
// (persistence.md records the hazard).
//
// The forcing function: every column the live schema reports must fall in exactly
// one coverage bucket, or this fails naming the column. Since the bit-pattern
// bools cannot be told apart from ordinary integers by SQL type (both are
// `integer not null default 0`), the bool-vs-seeded split stays a hand list -- but
// it can no longer silently OMIT a column, because the schema is the checklist.
func assertColumnCoverage(ctx context.Context, t *testing.T, s *SQLStore, table string, cov columnCoverage) {
	t.Helper()

	bucket := map[string]string{}
	classify := func(col, name string) {
		if prev, ok := bucket[col]; ok {
			t.Fatalf("%s.%s is classified in two buckets (%s and %s): a column belongs to exactly one", table, col, prev, name)
		}
		bucket[col] = name
	}
	for _, c := range cov.bools {
		classify(c, "bools")
	}
	for _, c := range cov.seeded {
		classify(c, "seeded")
	}
	for c := range cov.ignored {
		classify(c, "ignored")
	}

	schema := tableColumns(ctx, t, s, table) // sorted names from the live migrated schema
	inSchema := map[string]bool{}
	for _, c := range schema {
		inSchema[c] = true
	}

	// A classified column that is not in the schema: a rename, a typo, or a
	// dropped column the fixture was never told about.
	for col, name := range bucket {
		if !inSchema[col] {
			t.Errorf("the %s parity fixture classifies %q as %s, but no such column exists in the migrated schema -- a rename, a typo, or a dropped column: fix the fixture", table, col, name)
		}
	}
	// THE forcing function: a schema column no bucket covers. A migration added
	// it and nothing seeds it, so it reads back its zero value from every reader
	// and a reader that silently drops it stays green.
	for _, col := range schema {
		if _, ok := bucket[col]; ok {
			continue
		}
		t.Errorf("%s.%s exists in the migrated schema but the parity fixture covers no such column. A column no fixture row seeds a distinguishing value into reads back its zero from every reader, so a reader that drops it (e.g. the ActiveMappingsForModel join) stays GREEN while live routing ignores it (issue #84). Classify it: if it is an integer-boolean, add it to the bit-pattern (bools) and widen the table; if the fixture should vary it, add it to seeded and seed a distinct value; only if it is genuinely unread, add it to ignored WITH a reason.", table, col)
	}
}

// TestUsageEventsSchemaColumnsAllCovered is the #84 guard applied to
// usage_events. Unlike applications/ai_servers/agent_runtime_specs it has no
// reader-agreement fixture pinning a bit-pattern for its one
// integer-boolean column (stream) -- this test exists purely so a future
// column that reaches neither usageEventColumns nor Record's INSERT list
// cannot stay invisible to every test in this package the way the billing
// pair itself could have.
//
// request_id is the one WRITE-only column: Record's INSERT list carries it,
// but usageEventColumns (and its textual duplicates in ByUser/All) never
// select it back, because id already identifies the row for every lookup.
// It is declared in `ignored` rather than `seeded` for that reason -- it is
// not "genuinely unread" by oversight, it is unread by design, but the
// distinction the ignored map exists to record is the same: no fixture row
// needs to seed it a distinguishing value.
func TestUsageEventsSchemaColumnsAllCovered(t *testing.T) {
	forEachDialect(t, func(t *testing.T, s *SQLStore) {
		assertColumnCoverage(context.Background(), t, s, "usage_events", columnCoverage{
			bools: []string{"decision_emulated", "stream", "vendor_window_family_other"},
			seeded: []string{
				"account_id", "agent_id", "api_flavor", "billing_quantity", "billing_unit",
				"cache_write_tokens", "cached_tokens", "content_type", "created_at",
				"energy_marginal_wh", "energy_source", "energy_wh", "error_code",
				"host", "http_status", "id", "input_tokens", "latency_ms", "model",
				"output_tokens", "project_id", "project_name", "prompt_per_second", "agent_session_id",
				"provider", "provider_model", "provider_path", "req_path",
				"requested_model", "route_id", "server_name", "service_id",
				"service_name", "session_id", "session_source", "status",
				"token_id", "token_name", "tokens_per_second", "total_tokens",
				"user_id", "vendor_cost_usd", "vendor_group_id", "vendor_window_minutes", "vendor_window_pct", "vendor_window_reset_at",
				// The account snapshot (migration 172) is seeded by TestConformanceAccountSnapshotRoundTrip.
				"account_name", "account_owner_user_id", "account_deleted_at", "snap_api_equiv_usd", "snap_vendor_cost",
				"snap_vendor_cost_unit", "snap_vendor_cost_method", "snap_vendor_cost_factor",
			},
			ignored: map[string]string{
				"request_id": "written by Record's INSERT but never selected back by any reader (id already identifies the row; usageEventColumns, ByUser and All all omit it)",
			},
		})
	})
}

// TestMirrorSchemaColumnsAllCovered is the #84 guard applied to the storage
// mirror tables of migration 133 and to server_transfer_capabilities, which
// gained the mirror blocks there. Their fixture is mirror_conformance_test.go:
// every seeded column round-trips through a field-by-field reflect.DeepEqual
// against the value written, on all three drivers, and every integer-boolean
// is written TRUE in at least one row there (sync, primary_source, internet,
// container_access) so a reader that drops one reads back a visible false.
func TestMirrorSchemaColumnsAllCovered(t *testing.T) {
	tables := map[string]columnCoverage{
		"mirror_sources": {
			bools:  []string{"sync"},
			seeded: []string{"config_json", "created_at", "id", "name", "redirect_hosts_json", "type", "updated_at", "variant_group"},
		},
		"mirror_profiles": {
			seeded: []string{"created_at", "id", "name", "target_json", "updated_at"},
		},
		"mirror_profile_sources": {
			bools: []string{"primary_source"},
			// port_offset (migration 135) is seeded with 0, -1 and 3 by
			// TestMirrorProfileSourcePortOffsetRoundTrip.
			seeded: []string{"port_offset", "position", "profile_id", "source_id"},
		},
		"mirror_prefill_entries": {
			seeded: []string{"position", "profile_id", "spec", "type"},
		},
		"storage_mirror_settings": {
			bools:  []string{"internet"},
			seeded: []string{"max_bytes", "retention", "server_id", "updated_at"},
		},
		"storage_mirror_sources": {
			seeded: []string{"credential_env", "priority", "server_id", "source_id"},
		},
		"mirror_identities": {
			bools:  []string{"container_access"},
			seeded: []string{"key_created_at", "key_sealed", "kind", "profile_id", "server_id", "updated_at"},
		},
		"mirror_prefill_runs": {
			seeded: []string{"code", "created_at", "entries_json", "finished_at", "id", "profile_id", "progress_at", "resolver_server_id", "started_at", "state", "trigger_kind"},
		},
		"mirror_prefill_results": {
			seeded: []string{"code", "message", "position", "run_id", "spec", "state", "type"},
		},
		"mirror_prefill_fills": {
			seeded: []string{"code", "done", "failed", "holder_server_id", "paths_json", "progress_at", "run_id", "server_id", "source_name", "state"},
		},
		"mirror_cache_deletes": {
			bools:  []string{"exact"},
			seeded: []string{"created_at", "id", "prefix", "progress_at", "server_id", "source_name", "state"},
			ignored: map[string]string{
				"code":        "written by FinishMirrorCacheDelete only; the one reader (ActiveMirrorCacheDeletes) lists unfinished deletes, whose code is always empty",
				"entries":     "written by FinishMirrorCacheDelete only; the one reader (ActiveMirrorCacheDeletes) lists unfinished deletes, whose counts are always zero",
				"bytes":       "written by FinishMirrorCacheDelete only; the one reader (ActiveMirrorCacheDeletes) lists unfinished deletes, whose counts are always zero",
				"finished_at": "written by FinishMirrorCacheDelete only; the one reader (ActiveMirrorCacheDeletes) filters on it being NULL, which the conformance test pins by the finished delete leaving the list",
			},
		},
		"server_transfer_capabilities": {
			seeded: []string{"install_json", "mirror_client_json", "mirror_json", "server_id", "storage_json", "updated_at"},
		},
	}
	forEachDialect(t, func(t *testing.T, s *SQLStore) {
		for table, cov := range tables {
			assertColumnCoverage(context.Background(), t, s, table, cov)
		}
	})
}

// TestWorkloadDockerSchemaColumnsAllCovered is the #84 guard applied to the
// migration 146 tables. workload_containers, workload_container_secrets and
// resource_group_containers round-trip every column field by field through
// TestConformanceWorkloadContainerCRUD, ...SecretsReplace and
// TestConformanceResourceGroupContainers on all three drivers; the container
// fixture carries a distinct non-zero value in each optional column.
// workload_container_energy round-trips every column through
// TestConformanceWorkloadEnergyAddAndUpsert, ...UnpricedAndPrice, ...Daily and
// ...PerInstance,
// whose buckets carry distinct non-zero names, seconds and energy.
// workload_image_switches (migration 174) and workload_containers.image_auto_update
// (migration 175) round-trip through TestConformanceWorkloadImageSwitches and
// TestConformanceWorkloadContainerImageAutoUpdate;
// workload_image_problem_dismissals (migration 177) through
// TestConformanceWorkloadImageProblemDismissals, its dismissed_by through
// TestMigration177CreatesWorkloadImageProblemDismissals.
func TestWorkloadDockerSchemaColumnsAllCovered(t *testing.T) {
	tables := map[string]columnCoverage{
		"workload_containers": {
			seeded: []string{
				"admin_state", "args", "cpu_millis", "created_at", "created_by", "env", "health_path", "id",
				"idle_timeout_seconds", "image", "image_auto_update", "isolation", "memory_mb", "mode", "name", "port", "registry_auth",
				"server_id", "slug", "startup_timeout_seconds", "updated_at", "volumes", "workload_type",
			},
		},
		"workload_container_secrets": {
			seeded: []string{"container_id", "name", "value"},
		},
		"workload_image_switches": {
			seeded: []string{
				"applied_at", "container_id", "created_at", "error_code", "first_started_at", "from_image", "id", "image_name",
				"initiated_by", "mode", "server_id", "state", "to_image", "updated_at",
			},
		},
		"workload_image_problem_dismissals": {
			seeded: []string{"dismissed_at", "problem_key"},
			ignored: map[string]string{
				"dismissed_by": "an audit column no reader returns; TestMigration177CreatesWorkloadImageProblemDismissals reads it back by a direct select",
			},
		},
		"resource_group_containers": {
			seeded: []string{"container_id", "created_at", "resource_group_id"},
		},
		"workload_container_energy": {
			seeded: []string{
				"bucket_start", "container_id", "container_name", "cpu_seconds", "energy_marginal_wh", "energy_source",
				"energy_wh", "host_busy_seconds", "instance_key", "server_id", "server_name",
			},
		},
	}
	forEachDialect(t, func(t *testing.T, s *SQLStore) {
		for table, cov := range tables {
			assertColumnCoverage(context.Background(), t, s, table, cov)
		}
	})
}

// TestMcpSchemaColumnsAllCovered is the #84 guard applied to the MCP gateway
// tables (migration 147) and api_tokens.mcp_access. mcp_servers, the two link
// tables, mcp_tool_calls and mcp_images round-trip every column through
// TestMcpServerStoreConformance (distinct non-zero values, DeepEqual on the
// read-back); token_mcp_servers and api_tokens.mcp_access through
// TestSQLTokenMcpAccessAndServers. container_id and mcp_user_credentials
// (migration 149) round-trip through TestMcpContainerServerStoreConformance;
// mcp_signing_keys (migration 150) through TestMcpSigningKeyStoreConformance;
// chats.pending_approval (migration 151) through TestMigration151;
// oauth_clients, oauth_grants, oauth_codes and oauth_tokens (migration 152)
// through TestOAuthStoreConformance.
func TestMcpSchemaColumnsAllCovered(t *testing.T) {
	tables := map[string]columnCoverage{
		"mcp_servers": {
			seeded: []string{"container_id", "created_at", "description", "enabled", "id", "kind", "name", "settings", "slug", "updated_at"},
		},
		"mcp_user_credentials": {
			seeded: []string{"credential_values", "server_id", "updated_at", "user_id", "version"},
		},
		"mcp_signing_keys": {
			seeded: []string{"activate_at", "created_at", "kid", "private_key", "public_jwk", "rotated_at"},
		},
		"oauth_clients": {
			seeded: []string{"client_id", "client_name", "created_at", "fetched_at", "id", "kind", "last_used_at", "redirect_uris"},
		},
		"oauth_grants": {
			seeded: []string{"client_id", "client_name", "created_at", "id", "last_used_at", "parent_token_id", "resource", "user_id"},
		},
		"oauth_codes": {
			seeded: []string{"client_id", "client_name", "code_challenge", "code_hash", "expires_at", "parent_token_id", "redirect_uri", "resource", "used", "user_id"},
		},
		"oauth_tokens": {
			seeded: []string{"client_id", "expires_at", "family_id", "grant_id", "kind", "resource", "revoked", "rotated_at", "token_hash"},
		},
		"resource_group_mcp_servers": {
			seeded: []string{"created_at", "mcp_server_id", "resource_group_id"},
		},
		"token_mcp_servers": {
			seeded: []string{"mcp_server_id", "token_id"},
		},
		"mcp_tool_calls": {
			seeded: []string{
				"at", "client_name", "client_version", "duration_ms", "endpoint", "error_code", "id", "oauth_client_id",
				"outcome", "project_id", "server_id", "server_slug", "service_id", "token_id", "tool", "user_id", "agent_session_id",
			},
		},
		"mcp_images": {
			seeded: []string{"blob", "created_at", "expires_at", "id", "key_version", "mime_type", "principal", "server_id", "token_id"},
		},
	}
	forEachDialect(t, func(t *testing.T, s *SQLStore) {
		for table, cov := range tables {
			assertColumnCoverage(context.Background(), t, s, table, cov)
		}
		// api_tokens is shared with other features; only the new column is pinned here.
		if !slices.Contains(tableColumns(context.Background(), t, s, "api_tokens"), "mcp_access") {
			t.Error("api_tokens.mcp_access missing")
		}
		if !slices.Contains(tableColumns(context.Background(), t, s, "api_tokens"), "hosted_web_search_server_id") {
			t.Error("api_tokens.hosted_web_search_server_id missing (round-tripped by TestMigration148TokenHostedWebSearch)")
		}
		if !slices.Contains(tableColumns(context.Background(), t, s, "api_tokens"), "codex_image_target") {
			t.Error("api_tokens.codex_image_target missing (round-tripped by TestMigration162TokenCodexImageTarget)")
		}
		if !slices.Contains(tableColumns(context.Background(), t, s, "api_tokens"), "codex_search_mode") {
			t.Error("api_tokens.codex_search_mode missing (round-tripped by TestMigration163TokenCodexSearchMode)")
		}
		// chats is shared with the chat feature; only the tool-approval flag is pinned here.
		if !slices.Contains(tableColumns(context.Background(), t, s, "chats"), "pending_approval") {
			t.Error("chats.pending_approval missing (round-tripped by TestMigration151)")
		}
		for _, col := range []string{"project_id", "shared", "creator_user_id"} {
			if !slices.Contains(tableColumns(context.Background(), t, s, "chats"), col) {
				t.Errorf("chats.%s missing (round-tripped by TestChatProjectColumnsRoundTrip)", col)
			}
		}
	})
}

// TestAgentSchemaColumnsAllCovered is the #84 guard applied to the agent and
// vault tables (migrations 154-156, agent_templates' sync columns of 166). agent_templates, agent_sessions,
// agent_run_tokens, vault_entries and vault_access_log round-trip every column
// through TestAgentStoreConformance (agent_sessions' resume columns of 178 through
// TestAgentSessionResumeColumns) and TestVaultStoreConformance (distinct
// non-zero values, DeepEqual on the read-back, on all three backends); the link
// tables through the same tests' Set/read pairs. api_tokens.agent_access is a
// column of a shared table: its default is pinned by TestMigration154To157 and
// its round trip (record, update, bearer lookup) by TestSQLTokenAgentAccess
// (ai_servers.user_agents_allowed is a bool of
// TestAIServersSchemaColumnsAllCovered).
func TestAgentSchemaColumnsAllCovered(t *testing.T) {
	tables := map[string]columnCoverage{
		"agent_templates": {
			bools: []string{"bind_run_token_address", "catalog_allow_http", "repo_user_editable"},
			seeded: []string{
				"approval", "approval_wait_seconds", "container_id", "created_at", "default_model", "description", "id",
				"idle_timeout_seconds", "initial_mode", "max_session_seconds", "max_sessions", "name", "owner_user_id",
				"repo_hosts", "repo_ref", "repo_url", "slug", "task_permission_wait_seconds", "updated_at",
				// migration 166
				"state_dir", "sync_interval_seconds", "sync_mode", "workspace_gid", "workspace_uid",
			},
		},
		"resource_group_agents": {
			seeded: []string{"created_at", "resource_group_id", "template_id"},
		},
		"agent_sessions": {
			// migration 178 (TestAgentSessionResumeColumns): state_clean is an integer-boolean
			bools: []string{"state_clean"},
			seeded: []string{
				"acp_session_id", "chat_id", "created_at", "end_reason", "ended_at", "id", "instance_key", "last_activity_at",
				"origin", "parent_token_id", "repo_ref", "repo_url", "started_at", "state", "template_id", "user_id", "vault_entry_ids",
				// migration 178
				"resume_mode", "resumed_from", "state_dir", "worktree_key",
			},
		},
		"agent_run_tokens": {
			bools:  []string{"revoked"},
			seeded: []string{"created_at", "expires_at", "parent_token_id", "session_id", "token_hash", "token_sealed"},
		},
		"vault_entries": {
			bools: []string{"allow_private_address", "allow_push", "release_allowed"},
			seeded: []string{
				"base_url", "created_at", "header_name", "header_prefix", "host", "id", "kind", "name", "owner_user_id",
				"path_prefix", "release_env", "updated_at", "username", "value", "version",
			},
		},
		"vault_entry_agents": {
			seeded: []string{"entry_id", "template_id"},
		},
		"resource_group_vault_entries": {
			seeded: []string{"created_at", "entry_id", "resource_group_id"},
		},
		"vault_access_log": {
			seeded: []string{"agent_session_id", "at", "bytes", "entry_id", "entry_name", "id", "kind", "outcome", "user_id"},
		},
		"token_agents": {
			seeded: []string{"template_id", "token_id"},
		},
		"token_vault_entries": {
			seeded: []string{"entry_id", "token_id"},
		},
	}
	forEachDialect(t, func(t *testing.T, s *SQLStore) {
		for table, cov := range tables {
			assertColumnCoverage(context.Background(), t, s, table, cov)
		}
	})
}

// TestFileProjectSchemaColumnsAllCovered is the #84 guard applied to the file
// project tables (migration 164): every column is round-tripped with a distinct
// non-zero value by TestFileProjectConformance on the memory store and both SQL
// dialects. chats.project_id, .shared and .creator_user_id (migration 165) are
// pinned in TestMcpSchemaColumnsAllCovered and round-tripped by
// TestChatProjectColumnsRoundTrip.
func TestFileProjectSchemaColumnsAllCovered(t *testing.T) {
	tables := map[string]columnCoverage{
		"file_projects": {
			seeded: []string{"created_at", "deleted_at", "id", "name", "owner_user_id", "storage_server_id", "updated_at"},
		},
		"file_project_members": {
			seeded: []string{"joined_at", "project_id", "role", "user_id"},
		},
		"file_project_invites": {
			seeded: []string{"created_at", "email_norm", "expires_at", "id", "invited_by", "project_id", "role", "token_sha256"},
		},
	}
	forEachDialect(t, func(t *testing.T, s *SQLStore) {
		for table, cov := range tables {
			assertColumnCoverage(context.Background(), t, s, table, cov)
		}
	})
}
