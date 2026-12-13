// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"net/http"
	"op-ai-gateway/internal/routing"
	"testing"
)

func allowOveragePath(id string) string {
	return "/api/portal/vendor-accounts/" + id + "/allow-overage"
}

// PUT /api/portal/vendor-accounts/{id}/allow-overage: the owner's switch for a
// GitHub Copilot account. portal.Service decides who may; these tests pin the route,
// the body and the status of each refusal.
func TestVendorAccountAllowOverageOverHTTP(t *testing.T) {
	srv, routes, _ := newVendorDeviceConnectTestServer(t)
	acc := vaCreateSubscription(t, srv, vaOwnerSecret, "github_copilot", "Copilot")
	path := allowOveragePath(acc.ID)
	stored := func(id string) bool {
		t.Helper()
		a, err := routes.VendorAccountByID(context.Background(), id)
		if err != nil {
			t.Fatalf("VendorAccountByID: %v", err)
		}
		return a.AllowOverage
	}

	if acc.AllowOverage || stored(acc.ID) {
		t.Fatal("allow_overage defaults to on")
	}
	for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodPatch, http.MethodDelete} {
		rec := vaDo(t, srv, method, path, vaOwnerSecret, "")
		if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != http.MethodPut {
			t.Errorf("%s = %d (Allow %q), want 405 with Allow: PUT", method, rec.Code, rec.Header().Get("Allow"))
		}
	}
	requireStatusCode(t, "malformed body", vaDo(t, srv, http.MethodPut, path, vaOwnerSecret, `{"enabled":`), http.StatusBadRequest, codeRequestInvalidJSON)
	requireStatusCode(t, "missing enabled", vaDo(t, srv, http.MethodPut, path, vaOwnerSecret, `{}`), http.StatusBadRequest, codeRequestInvalidJSON)
	requireStatusCode(t, "stranger", vaDo(t, srv, http.MethodPut, path, vaOtherSecret, `{"enabled":true}`), http.StatusNotFound, "vendor_account.not_found")
	if stored(acc.ID) {
		t.Fatal("a refused PUT wrote the switch")
	}

	rec := vaDo(t, srv, http.MethodPut, path, vaOwnerSecret, `{"enabled":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("owner PUT = %d, body = %s", rec.Code, rec.Body.String())
	}
	if dto := vaDecode(t, rec); dto.ID != acc.ID || !dto.AllowOverage || !stored(acc.ID) {
		t.Errorf("owner PUT: dto %+v, stored %v, want allow_overage on", dto, stored(acc.ID))
	}
	rec = vaDo(t, srv, http.MethodPut, path, vaOwnerSecret, `{"enabled":false}`)
	if rec.Code != http.StatusOK || vaDecode(t, rec).AllowOverage || stored(acc.ID) {
		t.Errorf("owner PUT off = %d %s, stored %v", rec.Code, rec.Body.String(), stored(acc.ID))
	}

	openai := vaCreateSubscription(t, srv, vaOwnerSecret, "openai", "Plus")
	requireStatusCode(t, "openai account", vaDo(t, srv, http.MethodPut, allowOveragePath(openai.ID), vaOwnerSecret, `{"enabled":true}`), http.StatusBadRequest, "vendor_account.allow_overage_unsupported")
}

// A share-level raise of a Copilot account answers 409 vendor_account.not_shareable
// over HTTP (the service-level refusal has its own test).
func TestVendorAccountCopilotShareRaiseIs409(t *testing.T) {
	f := newAdminGroupsFixture(t)
	acc := vaCreateSubscription(t, f.srv, vaSystemSecret, "github_copilot", "Copilot")
	for _, level := range []string{routing.VendorShareLevelShared, routing.VendorShareLevelFull} {
		body := `{"level":"` + level + `","admin_group_ids":["` + f.ag + `"]}`
		requireStatusCode(t, "raise to "+level, vaDo(t, f.srv, http.MethodPut, shareLevelPath(acc.ID), vaSystemSecret, body), http.StatusConflict, "vendor_account.not_shareable")
	}
	requireShareLevelState(t, f.routes, acc.ID, routing.VendorShareLevelNone, "")
}
