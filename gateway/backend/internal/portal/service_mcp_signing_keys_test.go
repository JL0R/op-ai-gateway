// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"encoding/json"
	"errors"
	"op-ai-gateway/internal/capture"
	"op-ai-gateway/internal/mcpjwt"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"path/filepath"
	"strings"
	"sync/atomic"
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

func setClock(x *mcpContainerFixture, now time.Time) {
	x.s.clock = func() time.Time { return now }
	x.s.mcpJWKS.Invalidate()
}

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
	// A manual rotation revokes: only the new key is left in the injected JWKS.
	oldKids := jwksKids(t, []byte(before.Env["OP_GATEWAY_JWKS"]))
	if kids := jwksKids(t, []byte(after.Env["OP_GATEWAY_JWKS"])); len(kids) != 1 || len(oldKids) != 1 || kids[0] == oldKids[0] {
		t.Fatalf("OP_GATEWAY_JWKS after rotation = %s, before %v", after.Env["OP_GATEWAY_JWKS"], oldKids)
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

// TestJWKSOverlapSevenDays: after a scheduled rotation the replaced key
// stays in the JWKS for 7 days after the switch, and the published document
// verifies its tokens meanwhile.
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
	due := now.Add(90 * 24 * time.Hour)
	if err := x.s.RotateMcpSigningKeyIfDue(x.ctx, due); err != nil {
		t.Fatal(err)
	}
	switchAt := due.Add(24 * time.Hour)
	setClock(x, switchAt)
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
	if !has(switchAt.Add(time.Hour), old.KID) || !has(switchAt.Add(7*24*time.Hour-time.Second), old.KID) {
		t.Error("the rotated key left the JWKS inside the 7-day overlap")
	}
	if has(switchAt.Add(7*24*time.Hour+time.Second), old.KID) {
		t.Error("the rotated key stayed past the overlap")
	}
	if !has(switchAt.Add(30*24*time.Hour), cur.KID) {
		t.Error("the active key is missing")
	}
	// The published document verifies a token of the old key during the overlap.
	at := switchAt.Add(-time.Minute)
	tok, _ := mcpjwt.Sign(old, mcpjwt.Claims{Iss: "i", Aud: "a", Sub: "s", Iat: at.Unix(), Exp: at.Add(time.Hour).Unix(), Jti: "j"})
	setClock(x, switchAt.Add(time.Minute))
	doc, _ := x.s.McpJWKS(x.ctx)
	if _, err := mcpjwt.Verify(tok, doc, "i", "a", switchAt.Add(time.Minute)); err != nil {
		t.Fatalf("old token in the overlap: %v", err)
	}
}

// TestManualRotationRevokesAtOnce: "rotate now" is the response to a key that
// may be compromised, so every replaced key leaves the JWKS (and the store,
// sealed private half included) at once and its tokens stop verifying; the
// change is announced so jwt containers get the new OP_GATEWAY_JWKS. That
// holds in the pre-publish window of a scheduled rotation too, and for a key
// still inside its overlap.
func TestManualRotationRevokesAtOnce(t *testing.T) {
	kidsNow := func(t *testing.T, x *mcpContainerFixture) []string {
		t.Helper()
		x.s.mcpJWKS.Invalidate()
		doc, err := x.s.McpJWKS(x.ctx)
		if err != nil {
			t.Fatal(err)
		}
		return jwksKids(t, doc)
	}
	rotateNow := func(t *testing.T, x *mcpContainerFixture, at time.Time) mcpjwt.Key {
		t.Helper()
		setClock(x, at)
		if err := x.s.RotateMcpSigningKey(x.ctx, x.f.owner); err != nil {
			t.Fatal(err)
		}
		cur, err := x.s.CurrentMcpSigningKey(x.ctx)
		if err != nil {
			t.Fatal(err)
		}
		if kids := kidsNow(t, x); len(kids) != 1 || kids[0] != cur.KID {
			t.Fatalf("jwks after rotate now = %v, want only the new key %s", kids, cur.KID)
		}
		if rows, _ := x.s.routes.McpSigningKeys(x.ctx); len(rows) != 1 || rows[0].KID != cur.KID {
			t.Fatalf("stored keys after rotate now = %+v, want only the new key", rows)
		}
		return cur
	}
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)

	t.Run("signing key", func(t *testing.T) {
		x := newMcpContainerFixture(t)
		setClock(x, now)
		c := x.container(t, routing.WorkloadTypeMcp, nil)
		if _, err := x.createServer(x.wlCM, c.ID, "rev", `{"identity":"jwt"}`); err != nil {
			t.Fatal(err)
		}
		old, _ := x.s.CurrentMcpSigningKey(x.ctx)
		tok, _ := mcpjwt.Sign(old, mcpjwt.Claims{Iss: "i", Aud: "a", Sub: "s", Iat: now.Unix(), Exp: now.Add(5 * time.Minute).Unix(), Jti: "j"})
		changes := x.docChanges.Load()
		cur := rotateNow(t, x, now.Add(time.Second))
		if cur.KID == old.KID {
			t.Fatal("a manual rotation did not switch at once")
		}
		if x.docChanges.Load() == changes {
			t.Error("the revocation announced no document change")
		}
		doc, _ := x.s.McpJWKS(x.ctx)
		if _, err := mcpjwt.Verify(tok, doc, "i", "a", now.Add(2*time.Second)); err == nil {
			t.Fatal("a token of the replaced key still verifies after rotate now")
		}
	})
	t.Run("in the pre-publish window", func(t *testing.T) {
		x := newMcpContainerFixture(t)
		setClock(x, now)
		_, _ = x.s.CurrentMcpSigningKey(x.ctx)
		due := now.Add(90 * 24 * time.Hour)
		if err := x.s.RotateMcpSigningKeyIfDue(x.ctx, due); err != nil {
			t.Fatal(err)
		}
		rotateNow(t, x, due.Add(time.Hour))
	})
	t.Run("a key inside its overlap", func(t *testing.T) {
		x := newMcpContainerFixture(t)
		setClock(x, now)
		_, _ = x.s.CurrentMcpSigningKey(x.ctx)
		due := now.Add(90 * 24 * time.Hour)
		if err := x.s.RotateMcpSigningKeyIfDue(x.ctx, due); err != nil {
			t.Fatal(err)
		}
		rotateNow(t, x, due.Add(48*time.Hour))
	})
}

// failMarkOnceStore fails the first mark of a replaced key, the step after the
// successor is stored.
type failMarkOnceStore struct {
	routing.Store
	failed *atomic.Bool
}

func (f failMarkOnceStore) MarkMcpSigningKeyRotated(ctx context.Context, kid string, at time.Time) error {
	if f.failed.CompareAndSwap(false, true) {
		return errors.New("mark down")
	}
	return f.Store.MarkMcpSigningKeyRotated(ctx, kid, at)
}

// TestScheduledCheckRepairsAFailedMark: a scheduled rotation whose mark of
// the old key failed left it unreplaced, so it would stay in the JWKS and the
// store forever. The next daily check marks it replaced at the successor's
// switch, and it leaves the JWKS and the store 7 days after that.
func TestScheduledCheckRepairsAFailedMark(t *testing.T) {
	x := newMcpContainerFixture(t)
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	setClock(x, now)
	old, _ := x.s.CurrentMcpSigningKey(x.ctx)
	real := x.s.routes
	x.s.routes = failMarkOnceStore{Store: real, failed: &atomic.Bool{}}
	due := now.Add(90 * 24 * time.Hour)
	if err := x.s.RotateMcpSigningKeyIfDue(x.ctx, due); err == nil {
		t.Fatal("the failed mark was swallowed")
	}
	x.s.routes = real
	if err := x.s.RotateMcpSigningKeyIfDue(x.ctx, due.Add(24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	switchAt := due.Add(24 * time.Hour)
	rows, _ := real.McpSigningKeys(x.ctx)
	for _, k := range rows {
		if k.KID == old.KID && (k.RotatedAt == nil || !k.RotatedAt.Equal(switchAt)) {
			t.Fatalf("old key after the repair: rotated_at %v, want %v", k.RotatedAt, switchAt)
		}
	}
	end := switchAt.Add(7*24*time.Hour + time.Minute)
	setClock(x, end)
	if err := x.s.RotateMcpSigningKeyIfDue(x.ctx, end); err != nil {
		t.Fatal(err)
	}
	if rows, _ := real.McpSigningKeys(x.ctx); len(rows) != 1 || rows[0].KID == old.KID {
		t.Fatalf("keys after the overlap = %+v, want only the successor", rows)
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
	if rows, _ := x.s.routes.McpSigningKeys(x.ctx); len(rows) != 1 {
		t.Fatal("rotated before 90 days")
	}
	c := x.container(t, routing.WorkloadTypeMcp, nil)
	if _, err := x.createServer(x.wlCM, c.ID, "due", `{"identity":"jwt"}`); err != nil {
		t.Fatal(err)
	}
	changes := x.docChanges.Load()
	due := now.Add(90 * 24 * time.Hour)
	setClock(x, due)
	if err := x.s.RotateMcpSigningKeyIfDue(x.ctx, due); err != nil {
		t.Fatal(err)
	}
	if x.docChanges.Load() == changes {
		t.Error("the scheduled rotation announced no document change")
	}
	rows, _ := x.s.routes.McpSigningKeys(x.ctx)
	if len(rows) != 2 {
		t.Fatalf("rows = %+v", rows)
	}
	// Not due again while the successor is pending.
	if err := x.s.RotateMcpSigningKeyIfDue(x.ctx, due.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if rows, _ := x.s.routes.McpSigningKeys(x.ctx); len(rows) != 2 {
		t.Fatal("rotated again while a successor is pending")
	}
	// Seven days after the switch the old key is deleted.
	switchAt := due.Add(24 * time.Hour)
	end := switchAt.Add(7*24*time.Hour + time.Minute)
	setClock(x, end)
	if err := x.s.RotateMcpSigningKeyIfDue(x.ctx, end); err != nil {
		t.Fatal(err)
	}
	rows, _ = x.s.routes.McpSigningKeys(x.ctx)
	if len(rows) != 1 || rows[0].KID == first.KID {
		t.Fatalf("rows after the overlap = %+v", rows)
	}
}

// A scheduled rotation publishes the successor at once but signs with the old
// key for 24 hours; the JWKS does not change at the switch.
func TestScheduledRotationPrePublishes(t *testing.T) {
	x := newMcpContainerFixture(t)
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	setClock(x, now)
	old, _ := x.s.CurrentMcpSigningKey(x.ctx)
	due := now.Add(90 * 24 * time.Hour)
	setClock(x, due)
	if err := x.s.RotateMcpSigningKeyIfDue(x.ctx, due); err != nil {
		t.Fatal(err)
	}
	kidsAt := func(at time.Time) []string {
		setClock(x, at)
		doc, err := x.s.McpJWKS(x.ctx)
		if err != nil {
			t.Fatal(err)
		}
		return jwksKids(t, doc)
	}
	before := kidsAt(due)
	if len(before) != 2 {
		t.Fatalf("jwks right after a scheduled rotation = %v, want both keys", before)
	}
	signs := func(at time.Time) string {
		setClock(x, at)
		k, err := x.s.CurrentMcpSigningKey(x.ctx)
		if err != nil {
			t.Fatal(err)
		}
		return k.KID
	}
	if signs(due) != old.KID || signs(due.Add(24*time.Hour-time.Second)) != old.KID {
		t.Fatal("the old key stopped signing before the 24 h pre-publish ended")
	}
	next := signs(due.Add(24 * time.Hour))
	if next == old.KID {
		t.Fatal("the new key did not take over at +24 h")
	}
	if after := kidsAt(due.Add(25 * time.Hour)); strings.Join(after, ",") != strings.Join(before, ",") {
		t.Fatalf("the JWKS changed at the switch: %v -> %v", before, after)
	}
	// The document hash did not change at the switch either.
	if kids := kidsAt(due.Add(24*time.Hour + 7*24*time.Hour - time.Minute)); len(kids) != 2 {
		t.Fatalf("old key left the JWKS before 7 days after the switch: %v", kids)
	}
	if kids := kidsAt(due.Add(24*time.Hour + 7*24*time.Hour + time.Minute)); len(kids) != 1 || kids[0] != next {
		t.Fatalf("jwks after the overlap = %v, want only %s", kids, next)
	}
	list, err := x.s.ListMcpSigningKeys(x.ctx, x.f.owner)
	if err != nil || len(list) != 2 || !list[0].Active {
		t.Fatalf("list = %+v, %v", list, err)
	}
}

// failDeleteStore fails the delete of rotated keys, the step after a committed rotation.
type failDeleteStore struct{ routing.Store }

func (failDeleteStore) DeleteMcpSigningKeysRotatedBefore(context.Context, time.Time) (int64, error) {
	return 0, errors.New("delete down")
}

// failContainerStore fails every container read.
type failContainerStore struct{ routing.Store }

func (failContainerStore) WorkloadContainer(context.Context, string) (routing.WorkloadContainer, error) {
	return routing.WorkloadContainer{}, errors.New("read down")
}

func TestCommittedRotationIsAnnouncedDespiteLaterFailures(t *testing.T) {
	for name, wrap := range map[string]func(routing.Store) routing.Store{
		"delete fails": func(s routing.Store) routing.Store { return failDeleteStore{s} },
	} {
		t.Run(name, func(t *testing.T) {
			x := newMcpContainerFixture(t)
			now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
			setClock(x, now)
			c := x.container(t, routing.WorkloadTypeMcp, nil)
			if _, err := x.createServer(x.wlCM, c.ID, "ann", `{"identity":"jwt"}`); err != nil {
				t.Fatal(err)
			}
			if _, err := x.s.CurrentMcpSigningKey(x.ctx); err != nil {
				t.Fatal(err)
			}
			real := x.s.routes
			x.s.routes = wrap(real)
			changes := x.docChanges.Load()
			due := now.Add(90 * 24 * time.Hour)
			setClock(x, due)
			err := x.s.RotateMcpSigningKeyIfDue(x.ctx, due)
			x.s.routes = real
			if err == nil {
				t.Fatal("the failure was swallowed")
			}
			if rows, _ := real.McpSigningKeys(x.ctx); len(rows) != 2 {
				t.Fatalf("the rotation did not commit: %+v", rows)
			}
			if x.docChanges.Load() == changes {
				t.Fatal("a committed rotation was not announced")
			}
		})
	}
	t.Run("a container read fails for one server", func(t *testing.T) {
		x := newMcpContainerFixture(t)
		c := x.container(t, routing.WorkloadTypeMcp, nil)
		if _, err := x.createServer(x.wlCM, c.ID, "ann2", `{"identity":"jwt"}`); err != nil {
			t.Fatal(err)
		}
		real := x.s.routes
		x.s.routes = failContainerStore{real}
		err := x.s.notifyJwtContainerDocuments(x.ctx)
		x.s.routes = real
		if err == nil {
			t.Fatal("the read failure was swallowed")
		}
	})
}

func TestMcpDefinitionRefusesReservedEnvNames(t *testing.T) {
	x := newMcpContainerFixture(t)
	withEnv := func(env map[string]string) func(*WorkloadContainerRequest) {
		return func(r *WorkloadContainerRequest) { r.Env = env }
	}
	req := validContainerRequest(x.wl.ID)
	req.Slug, req.WorkloadType, req.Env = "reserved-env", routing.WorkloadTypeMcp, map[string]string{"OP_GATEWAY_JWKS": "x"}
	if _, err := x.s.CreateWorkloadContainer(x.ctx, x.wlCM, req); !errors.Is(err, ErrContainerEnvInvalid) {
		t.Fatalf("create with OP_ env = %v, want ErrContainerEnvInvalid", err)
	}
	// A generic definition may use the name.
	req.Slug, req.WorkloadType = "generic-env", routing.WorkloadTypeGeneric
	if _, err := x.s.CreateWorkloadContainer(x.ctx, x.wlCM, req); err != nil {
		t.Fatalf("generic with OP_ env = %v", err)
	}
	c := x.container(t, routing.WorkloadTypeMcp, nil)
	if _, err := x.s.SetWorkloadContainerSecrets(x.ctx, x.wlCM, c.ID, map[string]string{"OP_GATEWAY_ISSUER": "evil"}, nil); !errors.Is(err, ErrContainerEnvInvalid) {
		t.Fatalf("secret OP_GATEWAY_ISSUER = %v, want ErrContainerEnvInvalid", err)
	}
	if _, err := x.s.SetWorkloadContainerSecrets(x.ctx, x.wlCM, c.ID, map[string]string{"API_KEY": "ok"}, nil); err != nil {
		t.Fatalf("ordinary secret = %v", err)
	}
	upd := validContainerRequest(x.wl.ID)
	upd.Slug, upd.WorkloadType = c.Slug, routing.WorkloadTypeMcp
	withEnv(map[string]string{"OP_USER_ID": "x"})(&upd)
	if _, err := x.s.UpdateWorkloadContainer(x.ctx, x.wlCM, c.ID, upd); !errors.Is(err, ErrContainerEnvInvalid) {
		t.Fatalf("update with OP_ env = %v", err)
	}
	// A generic definition that holds an OP_ secret cannot become mcp.
	g := x.container(t, routing.WorkloadTypeGeneric, nil)
	if _, err := x.s.SetWorkloadContainerSecrets(x.ctx, x.wlCM, g.ID, map[string]string{"OP_GATEWAY_JWKS": "x"}, nil); err != nil {
		t.Fatal(err)
	}
	sw := validContainerRequest(x.wl.ID)
	sw.Slug, sw.WorkloadType = g.Slug, routing.WorkloadTypeMcp
	if _, err := x.s.UpdateWorkloadContainer(x.ctx, x.wlCM, g.ID, sw); !errors.Is(err, ErrContainerEnvInvalid) {
		t.Fatalf("switch to mcp with an OP_ secret = %v", err)
	}
}

func TestMcpJWKSIsCachedAndInvalidated(t *testing.T) {
	x := newMcpContainerFixture(t)
	if _, err := x.s.CurrentMcpSigningKey(x.ctx); err != nil {
		t.Fatal(err)
	}
	first, _ := x.s.McpJWKS(x.ctx)
	real := x.s.routes
	x.s.routes = countingKeyStore{Store: real}
	again, err := x.s.McpJWKS(x.ctx)
	if err != nil || string(again) != string(first) {
		t.Fatalf("cached = %s, %v", again, err)
	}
	if countingKeyReads.Load() != 0 {
		t.Fatal("the cached JWKS read the store")
	}
	x.s.routes = real
	if err := x.s.RotateMcpSigningKey(x.ctx, x.f.owner); err != nil {
		t.Fatal(err)
	}
	if after, _ := x.s.McpJWKS(x.ctx); string(after) == string(first) {
		t.Fatal("rotation did not invalidate the cached JWKS")
	}
}

var countingKeyReads atomic.Int32

type countingKeyStore struct{ routing.Store }

func (c countingKeyStore) McpSigningKeys(ctx context.Context) ([]routing.McpSigningKey, error) {
	countingKeyReads.Add(1)
	return c.Store.McpSigningKeys(ctx)
}

// On a disk (non-volatile) SQL store the private key is stored sealed, and
// without a cipher no key is created instead of writing plain: text.
func TestSigningKeyStoredSealedOnDiskStore(t *testing.T) {
	st, err := store.OpenSQLite(filepath.Join(t.TempDir(), "gateway.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	sealed := &Service{routes: st, cipher: newTestCipher(t), settingsVolatile: false, clock: time.Now}
	k, err := sealed.CurrentMcpSigningKey(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rows, _ := st.McpSigningKeys(ctx)
	if len(rows) != 1 || !strings.HasPrefix(rows[0].PrivateKey, "enc:") || strings.Contains(rows[0].PrivateKey, "PRIVATE KEY") || rows[0].KID != k.KID {
		t.Fatalf("stored = %+v", rows)
	}
	// A restart reads the same key back.
	if again, err := (&Service{routes: st, cipher: sealed.cipher, clock: time.Now}).CurrentMcpSigningKey(ctx); err != nil || again.KID != k.KID {
		t.Fatalf("reload = %v, %v", again.KID, err)
	}
	// No cipher: nothing is stored.
	st2, err := store.OpenSQLite(filepath.Join(t.TempDir(), "gateway2.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	if err := st2.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	bare := &Service{routes: st2, settingsVolatile: false, clock: time.Now}
	if _, err := bare.CurrentMcpSigningKey(ctx); !errors.Is(err, capture.ErrKeyRequired) {
		t.Fatalf("no cipher = %v, want ErrKeyRequired", err)
	}
	if rows, _ := st2.McpSigningKeys(ctx); len(rows) != 0 {
		t.Fatalf("a key was stored without a cipher: %+v", rows)
	}
}
