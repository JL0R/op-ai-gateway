// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"op-ai-gateway/internal/routing"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestMigration136AddsCopilotColumns runs migration 136 against a genuine
// version-135 database holding a vendor account, a model row, a usage snapshot
// and a usage event, and pins the upgrade: the five new columns arrive with
// their declared defaults, every pre-upgrade row reads back "unknown / off"
// (no opt-in, no endpoints, no overage reading, no stored vendor cost), and
// replaying the ledger is a no-op.
func TestMigration136AddsCopilotColumns(t *testing.T) {
	forEachDialectMigratedTo(t, 135, func(t *testing.T, s *SQLStore) {
		ctx := context.Background()
		now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)

		cols := []struct{ table, col string }{
			{"vendor_account_models", "supported_endpoints"},
			{"vendor_accounts", "allow_overage"},
			{"vendor_account_usage", "overage"},
			{"vendor_account_usage", "overage_used"},
			{"usage_events", "vendor_cost_usd"},
		}
		for _, c := range cols {
			if have := tableColumns(ctx, t, s, c.table); slices.Contains(have, c.col) {
				t.Fatalf("%s already has %s at v135: %v", c.table, c.col, have)
			}
		}
		if err := createUserAtBaseline(ctx, s, newTestUser("u_m136", "m136@example.test", now)); err != nil {
			t.Fatalf("seed user: %v", err)
		}
		seedBaselineToken(ctx, t, s, "tok_pre136", "u_m136", "Pre", "hash-pre136", now)
		mustExec(ctx, t, s, `insert into vendor_accounts
			(id, owner_user_id, vendor, auth_type, name, status, api_key, oauth_tokens, model_prefix, base_url, created_at, updated_at)
			values (?, ?, ?, ?, ?, ?, '', '', '', '', ?, ?)`,
			"va_pre136", "u_m136", routing.VendorOpenAI, routing.VendorAuthSubscription, "Pre", routing.VendorAccountStatusActive, now, now)
		mustExec(ctx, t, s, `insert into vendor_account_models (account_id, gateway_model, upstream_model, api_flavor, display_name)
			values (?, ?, ?, ?, ?)`, "va_pre136", "m1", "m1", routing.APIFlavorOpenAI, "M1")
		mustExec(ctx, t, s, `insert into vendor_account_usage (account_id, five_hour_pct, weekly_pct, credit_balance, updated_at)
			values (?, ?, ?, ?, ?)`, "va_pre136", 10, 20, "", now)
		mustExec(ctx, t, s, `insert into usage_events
			(id, request_id, user_id, token_id, session_id, api_flavor, model, provider, host, status, error_code, http_status,
			 input_tokens, output_tokens, total_tokens, latency_ms, created_at)
			values (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			"ue_pre136", "ue_pre136", "u_m136", "tok_pre136", "", "", "m1", "p1", "h1", "success", "", 200,
			1, 2, 3, 4, now)

		if err := s.Migrate(ctx); err != nil {
			t.Fatalf("migrate to head: %v", err)
		}

		want := map[string][]string{
			"supported_endpoints": {"text", "not null", "''"},
			"allow_overage":       {"int", "not null", "0"},
			"overage":             {"text", "not null", "''"},
			"overage_used":        {"text", "not null", "''"},
			"vendor_cost_usd":     {"double", "null"},
		}
		for _, c := range cols {
			raw, ok := tableColumnDecls(ctx, t, s, c.table)[c.col]
			if !ok {
				t.Fatalf("%s lacks %s after migration 136", c.table, c.col)
			}
			d := strings.ToLower(raw)
			for _, frag := range want[c.col] {
				if !strings.Contains(d, frag) {
					t.Errorf("%s.%s = %q, want it to contain %q", c.table, c.col, raw, frag)
				}
			}
			if c.col == "vendor_cost_usd" && strings.Contains(d, "not null") {
				t.Errorf("%s.%s = %q, want nullable", c.table, c.col, raw)
			}
		}

		acc, err := s.VendorAccountByID(ctx, "va_pre136")
		if err != nil || acc.AllowOverage {
			t.Fatalf("pre-upgrade account: err=%v AllowOverage=%v, want false", err, acc.AllowOverage)
		}
		models, err := s.VendorAccountModels(ctx, "va_pre136")
		if err != nil || len(models) != 1 || models[0].Endpoints != nil {
			t.Fatalf("pre-upgrade model: err=%v %+v, want one model with nil Endpoints", err, models)
		}
		u, ok, err := s.VendorAccountUsageByID(ctx, "va_pre136")
		if err != nil || !ok || u.Overage != routing.VendorOverageUnknown || u.OverageUsed != "" {
			t.Fatalf("pre-upgrade usage: ok=%v err=%v %+v, want unknown overage", ok, err, u)
		}
		events := s.All()
		if len(events) != 1 || events[0].VendorCostUSD != nil {
			t.Fatalf("pre-upgrade usage row: %+v, want one event with nil VendorCostUSD", events)
		}

		if err := s.Migrate(ctx); err != nil {
			t.Fatalf("re-migrate: %v", err)
		}
	})
}
