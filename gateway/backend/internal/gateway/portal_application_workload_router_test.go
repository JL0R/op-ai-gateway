// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway/internal/portal"
	"testing"
)

// An application port on the server's in-use workload router port answers
// 409 application.port_workload_router on the wire, not the 500 fallback.
func TestPortalApplicationErrorMapsWorkloadRouterPort(t *testing.T) {
	rec := httptest.NewRecorder()
	writePortalApplicationError(rec, fmt.Errorf("create: %w", portal.ErrApplicationPortWorkloadRouter))
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409, body = %s", rec.Code, rec.Body.String())
	}
	if code := errorBodyOf(t, rec); code != "application.port_workload_router" {
		t.Fatalf("error code = %q, want application.port_workload_router", code)
	}
}
