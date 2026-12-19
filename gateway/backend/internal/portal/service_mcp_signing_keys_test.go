// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"encoding/json"
	"errors"
	"op-ai-gateway/internal/mcpjwt"
	"op-ai-gateway/internal/routing"
	"strings"
	"testing"
	"time"
)

func jwksKids(t *testing.T, raw []byte) []string {
	t.Helper()
	var doc struct {
		Keys []struct {
			Kid string `json:"kid"`
		} `json:"keys"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	kids := []string{}
	for _, k := range doc.Keys {
		kids = append(kids, k.Kid)
	}
	return kids
}

func setClock(x *mcpContainerFixture, now time.Time) { x.s.clock = func() time.Time { return now } }

func TestJwtCreateNeedsPublicURL(t *testing.T) {
	x := newMcpContainerFixture(t)
	x.s.SetMcpPublicURL("http://localhost:8080")
	c := x.container(t, routing.WorkloadTypeMcp, nil)
	if _, err := x.createServer(x.wlCM, c.ID, "needs-url", `{"identity":"jwt"}`); !errors.Is(err, ErrMcpPublicURLRequired) {
		t.Fatalf("jwt create on the default URL = %v, want ErrMcpPublicURLRequired", err)
	}
	// Other identities do not need it.
	if _, err := x.createServer(x.wlCM, c.ID, "none-ok", `{"identity":"none"}`); err != nil {
		t.Fatalf("identity none = %v", err)
	}
	// Switching to jwt does, and an already-jwt server stays editable.
	srvs, _ := x.s.routes.McpServers(x.ctx)
	var id string
	for _, s := range srvs {
		if s.Slug == "none-ok" {
			id = s.ID
		}
	}
	if _, err := x.s.UpdateMcpServer(x.ctx, x.wlCM, id, McpServerRequest{Settings: json.RawMessage(`{"identity":"jwt"}`)}); !errors.Is(err, ErrMcpPublicURLRequired) {
		t.Fatalf("switch to jwt on the default URL = %v", err)
	}
	x.s.SetMcpPublicURL("https://gw.example")
	if _, err := x.s.UpdateMcpServer(x.ctx, x.wlCM, id, McpServerRequest{Settings: json.RawMessage(`{"identity":"jwt"}`)}); err != nil {
		t.Fatal(err)
	}
	x.s.SetMcpPublicURL("")
	if _, err := x.s.UpdateMcpServer(x.ctx, x.wlCM, id, McpServerRequest{Settings: json.RawMessage(`{"identity":"jwt","max_instances":3}`)}); err != nil {
		t.Fatalf("editing a jwt server after the URL went away = %v", err)
	}
	// The document fails closed instead of emitting a container without its env.
	if _, err := x.s.AgentWorkloadDocument(x.ctx, x.wl.ID); !errors.Is(err, ErrMcpPublicURLRequired) {
		t.Fatalf("document without a public URL = %v, want ErrMcpPublicURLRequired", err)
	}
}

func TestJwtContainerEnv(t *testing.T) {
	x := newMcpContainerFixture(t)
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	setClock(x, now)
	c := x.container(t, routing.WorkloadTypeMcp, nil)
	if _, err := x.createServer(x.wlCM, c.ID, "jwtsrv", `{"identity":"jwt"}`); err != nil {
		t.Fatal(err)
	}
	before := mustDocEntry(t, x, c.ID)
	env := before.Env
	if env["OP_GATEWAY_ISSUER"] != "https://gw.example" || env["OP_GATEWAY_AUDIENCE"] != "https://gw.example/mcp/jwtsrv" ||
		env["OP_GATEWAY_JWKS_URL"] != "https://gw.example/.well-known/jwks.json" {
		t.Fatalf("env = %v", env)
	}
	if kids := jwksKids(t, []byte(env["OP_GATEWAY_JWKS"])); len(kids) != 1 {
		t.Fatalf("OP_GATEWAY_JWKS = %s", env["OP_GATEWAY_JWKS"])
	}
	if again := mustDocEntry(t, x, c.ID); again.SpecHash != before.SpecHash {
		t.Fatal("the spec hash is not stable across derivations")
	}
	// A different (none) container does not get the env.
	n := x.container(t, routing.WorkloadTypeMcp, nil)
	if _, err := x.createServer(x.wlCM, n.ID, "plain", `{"identity":"none"}`); err != nil {
		t.Fatal(err)
	}
	if e := mustDocEntry(t, x, n.ID); e.Env["OP_GATEWAY_JWKS"] != "" {
		t.Fatalf("none server got the jwt env: %v", e.Env)
	}

	changes := x.docChanges.Load()
	if err := x.s.RotateMcpSigningKey(x.ctx, x.f.owner); err != nil {
		t.Fatal(err)
	}
	if x.docChanges.Load() == changes {
		t.Error("rotation did not announce a document change")
	}
	after := mustDocEntry(t, x, c.ID)
	if after.SpecHash == before.SpecHash {
		t.Fatal("rotation did not change the spec hash")
	}
	if kids := jwksKids(t, []byte(after.Env["OP_GATEWAY_JWKS"])); len(kids) != 2 {
		t.Fatalf("OP_GATEWAY_JWKS after rotation = %s", after.Env["OP_GATEWAY_JWKS"])
	}
	// A key that cannot be read fails the document, never a container without env.
	x.s.cipher = nil
	if _, err := x.s.AgentWorkloadDocument(x.ctx, x.wl.ID); err == nil {
		t.Fatal("document built with an unreadable signing key")
	}
}

func TestSigningKeyStoredSealed(t *testing.T) {
	x := newMcpContainerFixture(t)
	k, err := x.s.CurrentMcpSigningKey(x.ctx)
	if err != nil {
		t.Fatal(err)
	}
	rows, _ := x.s.routes.McpSigningKeys(x.ctx)
	if len(rows) != 1 || !strings.HasPrefix(rows[0].PrivateKey, "enc:") || strings.Contains(rows[0].PrivateKey, "PRIVATE KEY") {
		t.Fatalf("stored key = %+v", rows)
	}
	if rows[0].KID != k.KID {
		t.Fatalf("kid %q != %q", rows[0].KID, k.KID)
	}
	if again, err := x.s.CurrentMcpSigningKey(x.ctx); err != nil || again.KID != k.KID {
		t.Fatalf("second call = %v, %v; want the same key", again.KID, err)
	}
	// The admin list carries no key material and needs the admin scope.
	list, err := x.s.ListMcpSigningKeys(x.ctx, x.f.owner)
	if err != nil || len(list) != 1 || !list[0].Active || !list[0].Published {
		t.Fatalf("list = %+v, %v", list, err)
	}
	if raw, _ := json.Marshal(list); strings.Contains(string(raw), "PRIVATE") || strings.Contains(string(raw), "enc:") {
		t.Fatalf("the list leaks key material: %s", raw)
	}
	if _, err := x.s.ListMcpSigningKeys(x.ctx, x.f.stranger); !errors.Is(err, ErrPrincipalForbidden) {
		t.Fatalf("stranger list = %v", err)
	}
	if err := x.s.RotateMcpSigningKey(x.ctx, x.f.stranger); !errors.Is(err, ErrPrincipalForbidden) {
		t.Fatalf("stranger rotate = %v", err)
	}
}

func TestJWKSOverlapSevenDays(t *testing.T) {
	x := newMcpContainerFixture(t)
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	setClock(x, now)
	if doc, err := x.s.McpJWKS(x.ctx); err != nil || string(doc) != `{"keys":[]}` {
		t.Fatalf("empty jwks = %s, %v", doc, err)
	}
	old, err := x.s.CurrentMcpSigningKey(x.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := x.s.RotateMcpSigningKey(x.ctx, x.f.owner); err != nil {
		t.Fatal(err)
	}
	cur, _ := x.s.CurrentMcpSigningKey(x.ctx)
	if cur.KID == old.KID {
		t.Fatal("rotation kept the key")
	}
	has := func(when time.Time, kid string) bool {
		setClock(x, when)
		doc, err := x.s.McpJWKS(x.ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, k := range jwksKids(t, doc) {
			if k == kid {
				return true
			}
		}
		return false
	}
	if !has(now.Add(time.Hour), old.KID) || !has(now.Add(7*24*time.Hour-time.Second), old.KID) {
		t.Error("the rotated key left the JWKS inside the 7-day overlap")
	}
	if has(now.Add(7*24*time.Hour+time.Second), old.KID) {
		t.Error("the rotated key stayed past the overlap")
	}
	if !has(now.Add(30*24*time.Hour), cur.KID) {
		t.Error("the active key is missing")
	}
	// The published document verifies a token of the old key during the overlap.
	tok, _ := mcpjwt.Sign(old, mcpjwt.Claims{Iss: "i", Aud: "a", Sub: "s", Exp: now.Add(time.Hour).Unix(), Jti: "j"})
	setClock(x, now.Add(time.Hour))
	doc, _ := x.s.McpJWKS(x.ctx)
	if _, err := mcpjwt.Verify(tok, doc, "i", "a", now); err != nil {
		t.Fatalf("old token in the overlap: %v", err)
	}
}

func TestRotationDueAt90Days(t *testing.T) {
	x := newMcpContainerFixture(t)
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	setClock(x, now)
	if err := x.s.RotateMcpSigningKeyIfDue(x.ctx, now); err != nil {
		t.Fatalf("no key yet: %v", err)
	}
	if rows, _ := x.s.routes.McpSigningKeys(x.ctx); len(rows) != 0 {
		t.Fatal("the due check created a key")
	}
	first, _ := x.s.CurrentMcpSigningKey(x.ctx)
	if err := x.s.RotateMcpSigningKeyIfDue(x.ctx, now.Add(90*24*time.Hour-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if cur, _ := x.s.CurrentMcpSigningKey(x.ctx); cur.KID != first.KID {
		t.Fatal("rotated before 90 days")
	}
	c := x.container(t, routing.WorkloadTypeMcp, nil)
	if _, err := x.createServer(x.wlCM, c.ID, "due", `{"identity":"jwt"}`); err != nil {
		t.Fatal(err)
	}
	changes := x.docChanges.Load()
	due := now.Add(90 * 24 * time.Hour)
	if err := x.s.RotateMcpSigningKeyIfDue(x.ctx, due); err != nil {
		t.Fatal(err)
	}
	cur, _ := x.s.CurrentMcpSigningKey(x.ctx)
	if cur.KID == first.KID {
		t.Fatal("not rotated at 90 days")
	}
	if x.docChanges.Load() == changes {
		t.Error("the automatic rotation announced no document change")
	}
	// A week later the old key is deleted.
	if err := x.s.RotateMcpSigningKeyIfDue(x.ctx, due.Add(7*24*time.Hour+time.Minute)); err != nil {
		t.Fatal(err)
	}
	rows, _ := x.s.routes.McpSigningKeys(x.ctx)
	if len(rows) != 1 || rows[0].KID != cur.KID {
		t.Fatalf("rows after the overlap = %+v", rows)
	}
}
