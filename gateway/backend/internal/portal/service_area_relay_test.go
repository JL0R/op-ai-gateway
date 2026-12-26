// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"op-ai-gateway/internal/store"
	"testing"
)

// extraSecrets adds grant rows to what a file area store reports, standing in
// for the grants of agent sessions and workloads.
type extraSecrets struct {
	FileAreaStore
	extra []store.FileAreaSecret
}

func (e *extraSecrets) FileAreaSecrets(ctx context.Context, areaID string) ([]store.FileAreaSecret, error) {
	rows, err := e.FileAreaStore.FileAreaSecrets(ctx, areaID)
	if err != nil || len(rows) == 0 {
		return rows, err
	}
	return append(rows, e.extra...), nil
}

func secretRow(principal, bearer string) store.FileAreaSecret {
	sum := sha256.Sum256([]byte(bearer))
	return store.FileAreaSecret{Principal: principal, Access: "rw", SecretSHA256: hex.EncodeToString(sum[:])}
}

func TestAreaRelayTargetAcceptsOnlyAgentGrants(t *testing.T) {
	e := newAreaEnv(t)
	area, err := e.svc.EnsureUserArea(e.ctx, "usr_a", AreaScopeAll, "")
	if err != nil {
		t.Fatal(err)
	}
	setStorageListening(t, e, "srv_files")
	// The gateway's own secret, to be refused like any other.
	adminSecret, err := e.svc.areaGatewaySecret(e.ctx, area.ID)
	if err != nil {
		t.Fatal(err)
	}
	extra := &extraSecrets{FileAreaStore: e.svc.fileAreas, extra: []store.FileAreaSecret{
		secretRow("agent_session:ses_1", "agent-bearer"),
		secretRow("workload:wl_1", "workload-bearer"),
		secretRow("user:usr_a", "user-principal-bearer"),
	}}
	e.svc.fileAreas = extra

	for _, bearer := range []string{"agent-bearer", "workload-bearer"} {
		target, err := e.svc.AreaRelayTarget(e.ctx, area.ID, bearer)
		if err != nil || target.BaseURL != "http://127.0.0.1:7443" || target.Secret != "" {
			t.Fatalf("%s: target %+v, %v", bearer, target, err)
		}
	}
	for name, c := range map[string][2]string{
		"gateway admin secret": {area.ID, adminSecret},
		"another principal":    {area.ID, "user-principal-bearer"},
		"unknown bearer":       {area.ID, "nope"},
		"empty bearer":         {area.ID, ""},
		"unknown area":         {"far_missing", "agent-bearer"},
		"empty area":           {"", "agent-bearer"},
	} {
		if _, err := e.svc.AreaRelayTarget(e.ctx, c[0], c[1]); !errors.Is(err, ErrAreaRelayUnauthorized) {
			t.Fatalf("%s: %v, want ErrAreaRelayUnauthorized", name, err)
		}
	}

	// A revoked grant stops at once: no cache sits in between.
	extra.extra = extra.extra[1:]
	if _, err := e.svc.AreaRelayTarget(e.ctx, area.ID, "agent-bearer"); !errors.Is(err, ErrAreaRelayUnauthorized) {
		t.Fatalf("revoked grant: %v", err)
	}
	// A soft-deleted area is refused even with a live grant.
	if err := e.areas.SoftDeleteFileArea(e.ctx, area.ID, e.now); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.AreaRelayTarget(e.ctx, area.ID, "workload-bearer"); !errors.Is(err, ErrAreaRelayUnauthorized) {
		t.Fatalf("soft-deleted area: %v", err)
	}
}

func TestAreaRelayTargetReportsAnUnreachableStorageServer(t *testing.T) {
	e := newAreaEnv(t)
	area, err := e.svc.EnsureUserArea(e.ctx, "usr_a", AreaScopeAll, "")
	if err != nil {
		t.Fatal(err)
	}
	e.svc.fileAreas = &extraSecrets{FileAreaStore: e.svc.fileAreas, extra: []store.FileAreaSecret{secretRow("agent_session:ses_1", "agent-bearer")}}
	if _, err := e.svc.AreaRelayTarget(e.ctx, area.ID, "agent-bearer"); !errors.Is(err, ErrStorageAgentUnreachable) {
		t.Fatalf("server that does not listen: %v, want ErrStorageAgentUnreachable", err)
	}
}

func TestMatchAreaRelaySecret(t *testing.T) {
	rows := []store.FileAreaSecret{
		secretRow("gateway", "gateway-secret"),
		secretRow("agent_session:ses_1", "agent-bearer"),
		secretRow("workload:wl_1", "workload-bearer"),
		secretRow("user:usr_a", "user-bearer"),
		{Principal: "agent_session:ses_bad", SecretSHA256: "not hex"},
	}
	for bearer, want := range map[string]bool{
		"agent-bearer":    true,
		"workload-bearer": true,
		"gateway-secret":  false, // not an agent principal
		"user-bearer":     false,
		"nope":            false,
		"":                false,
	} {
		if got := MatchAreaRelaySecret(rows, bearer); got != want {
			t.Fatalf("bearer %q: %v, want %v", bearer, got, want)
		}
	}
	if MatchAreaRelaySecret(nil, "agent-bearer") {
		t.Fatal("no rows matched")
	}
}
