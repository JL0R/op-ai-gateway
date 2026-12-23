// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"errors"
	"op-ai-gateway/internal/routing"
	"testing"
)

// seedCodexImageMapping creates an active server named serverID with one active
// sd-server application and one mapping (gateway name "local-img"). The server
// joins resource group rgID (empty: none). With image set the mapping carries a
// yes verdict for the image capability. flavors defaults to openai + images.
func (m *mcpFixture) seedCodexImageMapping(t *testing.T, serverID, rgID string, image bool, flavors ...string) string {
	t.Helper()
	if len(flavors) == 0 {
		flavors = []string{routing.APIFlavorOpenAI, routing.APIFlavorOpenAIImages}
	}
	now := m.e.now
	rs := m.s.routes
	if err := rs.CreateAIServer(m.ctx, routing.AIServer{ID: serverID, Name: serverID, Domain: serverID + ".test", Status: routing.ServerStatusActive, HealthStatus: routing.HealthHealthy, SystemGroupID: m.f.sg.ID, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatalf("CreateAIServer: %v", err)
	}
	appID, mapID := "app-"+serverID, "map-"+serverID
	if err := rs.CreateApplication(m.ctx, routing.Application{ID: appID, ServerID: serverID, Type: routing.ProviderStableDiffusionCpp, Port: 8000, Scheme: "http", APIFlavors: flavors, Status: routing.ServerStatusActive, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatalf("CreateApplication: %v", err)
	}
	if err := rs.CreateMapping(m.ctx, routing.ModelMapping{ID: mapID, ApplicationID: appID, GatewayModelName: "local-img", AppModelName: "local-img", Status: routing.ServerStatusActive, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatalf("CreateMapping: %v", err)
	}
	verdict := routing.CapabilityYes
	if !image {
		verdict = routing.CapabilityNo
	}
	if err := rs.UpsertMappingCapabilities(m.ctx, mapID, []routing.CapabilityRow{{Capability: routing.CapabilityImage, Verdict: verdict, Source: routing.CapabilitySourceManual, CheckedAt: now}}); err != nil {
		t.Fatalf("UpsertMappingCapabilities: %v", err)
	}
	if rgID != "" {
		if err := rs.SetResourceGroupServer(m.ctx, rgID, serverID); err != nil {
			t.Fatalf("SetResourceGroupServer: %v", err)
		}
	}
	return mapID
}

func TestCodexImageTargetDefaultsToAuto(t *testing.T) {
	m := newMcpFixture(t)
	dto := m.newUserToken(t, CreateTokenRequest{})
	if dto.CodexImageTarget != "auto" || !dto.CodexImageTargetActive {
		t.Fatalf("default dto = %q active=%v, want auto/true", dto.CodexImageTarget, dto.CodexImageTargetActive)
	}
}

func TestCodexImageTargetValidation(t *testing.T) {
	m := newMcpFixture(t)
	ok := m.seedCodexImageMapping(t, "srv_ok", m.rgLinked.ID, true)
	foreign := m.seedCodexImageMapping(t, "srv_foreign", m.rgOther.ID, true)
	noImage := m.seedCodexImageMapping(t, "srv_noimg", m.rgLinked.ID, false)
	noFlavor := m.seedCodexImageMapping(t, "srv_noflavor", m.rgLinked.ID, true, routing.APIFlavorOpenAI)
	owner := token("usr_pdirect")
	mk := func(v string) (CreateTokenResponse, error) {
		return m.s.CreateToken(m.ctx, owner, CreateTokenRequest{Name: "n-" + v, Scopes: []string{"gateway:use"}, CodexImageTarget: sp(v)})
	}

	for v, want := range map[string]error{
		"bogus":               ErrTokenCodexImageTargetInvalid,
		"OFF":                 ErrTokenCodexImageTargetInvalid,
		"mapping:":            ErrTokenCodexImageTargetInvalid,
		"mapping: " + ok:      ErrTokenCodexImageTargetInvalid,
		"mapping:map-nowhere": ErrTokenCodexImageMappingInvalid,
		"mapping:" + foreign:  ErrTokenCodexImageMappingInvalid,
		"mapping:" + noImage:  ErrTokenCodexImageMappingInvalid,
		"mapping:" + noFlavor: ErrTokenCodexImageMappingInvalid,
	} {
		if _, err := mk(v); !errors.Is(err, want) {
			t.Errorf("create %q = %v, want %v", v, err, want)
		}
	}
	for v, want := range map[string]string{"": "auto", "auto": "auto", "off": "off", "mapping:" + ok: "mapping:" + ok} {
		resp, err := mk(v)
		if err != nil || resp.Token.CodexImageTarget != want || !resp.Token.CodexImageTargetActive {
			t.Errorf("create %q = %+v, %v; want %q active", v, resp.Token, err, want)
		}
	}

	// Update: nil keeps, "" returns to auto, a bad change is refused.
	dto := m.newUserToken(t, CreateTokenRequest{Name: "upd", CodexImageTarget: sp("mapping:" + ok)})
	if upd, err := m.s.UpdateToken(m.ctx, owner, dto.ID, UpdateTokenRequest{}); err != nil || upd.CodexImageTarget != "mapping:"+ok {
		t.Fatalf("keep = %+v, %v", upd, err)
	}
	if _, err := m.s.UpdateToken(m.ctx, owner, dto.ID, UpdateTokenRequest{CodexImageTarget: sp("mapping:" + foreign)}); !errors.Is(err, ErrTokenCodexImageMappingInvalid) {
		t.Fatalf("update foreign = %v", err)
	}
	if _, err := m.s.UpdateToken(m.ctx, owner, dto.ID, UpdateTokenRequest{CodexImageTarget: sp("nope")}); !errors.Is(err, ErrTokenCodexImageTargetInvalid) {
		t.Fatalf("update bogus = %v", err)
	}
	if upd, err := m.s.UpdateToken(m.ctx, owner, dto.ID, UpdateTokenRequest{CodexImageTarget: sp("")}); err != nil || upd.CodexImageTarget != "auto" {
		t.Fatalf("clear = %+v, %v", upd, err)
	}

	// A stored value that has since lapsed is accepted when written back
	// unchanged, so a plain rename never fails; changing it to another bad
	// value is still refused.
	if _, err := m.s.UpdateToken(m.ctx, owner, dto.ID, UpdateTokenRequest{CodexImageTarget: sp("mapping:" + ok)}); err != nil {
		t.Fatal(err)
	}
	if err := m.s.routes.DeleteMapping(m.ctx, ok); err != nil {
		t.Fatal(err)
	}
	name := "renamed"
	upd, err := m.s.UpdateToken(m.ctx, owner, dto.ID, UpdateTokenRequest{Name: &name, CodexImageTarget: sp("mapping:" + ok)})
	if err != nil || upd.Name != name || upd.CodexImageTarget != "mapping:"+ok || upd.CodexImageTargetActive {
		t.Fatalf("lapsed write-back = %+v, %v", upd, err)
	}
	if _, err := m.s.UpdateToken(m.ctx, owner, dto.ID, UpdateTokenRequest{CodexImageTarget: sp("mapping:" + noImage)}); !errors.Is(err, ErrTokenCodexImageMappingInvalid) {
		t.Fatalf("lapsed -> non-image = %v", err)
	}

	// Service tokens follow the same rules against the service's reach.
	m.ensureService(t)
	sys := m.f.system
	good := m.seedCodexImageMapping(t, "srv_svc", m.rgLinked.ID, true)
	if _, err := m.s.CreateServiceToken(m.ctx, sys, "svc_linked", CreateServiceTokenRequest{Name: "bad", CodexImageTarget: sp("mapping:" + foreign)}); !errors.Is(err, ErrTokenCodexImageMappingInvalid) {
		t.Fatalf("service create foreign = %v", err)
	}
	if _, err := m.s.CreateServiceToken(m.ctx, sys, "svc_linked", CreateServiceTokenRequest{Name: "bad2", CodexImageTarget: sp("zzz")}); !errors.Is(err, ErrTokenCodexImageTargetInvalid) {
		t.Fatalf("service create bogus = %v", err)
	}
	st, err := m.s.CreateServiceToken(m.ctx, sys, "svc_linked", CreateServiceTokenRequest{Name: "ok", CodexImageTarget: sp("mapping:" + good)})
	if err != nil || st.Token.CodexImageTarget != "mapping:"+good || !st.Token.CodexImageTargetActive {
		t.Fatalf("service create ok = %+v, %v", st.Token, err)
	}
	if _, err := m.s.UpdateServiceToken(m.ctx, sys, "svc_linked", st.Token.ID, UpdateServiceTokenRequest{CodexImageTarget: sp("mapping:" + noImage)}); !errors.Is(err, ErrTokenCodexImageMappingInvalid) {
		t.Fatalf("service update non-image = %v", err)
	}
	if upd, err := m.s.UpdateServiceToken(m.ctx, sys, "svc_linked", st.Token.ID, UpdateServiceTokenRequest{CodexImageTarget: sp("off")}); err != nil || upd.CodexImageTarget != "off" {
		t.Fatalf("service off = %+v, %v", upd, err)
	}
}

// TestCodexImageTargetActiveFlag pins Review Focus 4: a mapping:<id> target
// whose mapping later lapses (deleted, image capability withdrawn, the owner
// loses the server) stays stored but the DTO reports it inactive, so the
// portal can show it as lapsed and routing never silently falls to another
// model.
func TestCodexImageTargetActiveFlag(t *testing.T) {
	m := newMcpFixture(t)
	owner := token("usr_pdirect")
	activeOf := func(id string) (target string, active bool) {
		t.Helper()
		list, err := m.s.ListTokens(m.ctx, owner)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range list.Data {
			if d.ID == id {
				return d.CodexImageTarget, d.CodexImageTargetActive
			}
		}
		t.Fatalf("token %s not listed", id)
		return "", false
	}

	// Deleted mapping.
	id1 := m.seedCodexImageMapping(t, "srv_del", m.rgLinked.ID, true)
	tok1 := m.newUserToken(t, CreateTokenRequest{Name: "t1", CodexImageTarget: sp("mapping:" + id1)})
	if target, active := activeOf(tok1.ID); target != "mapping:"+id1 || !active {
		t.Fatalf("before delete = %q active=%v", target, active)
	}
	if err := m.s.routes.DeleteMapping(m.ctx, id1); err != nil {
		t.Fatal(err)
	}
	if target, active := activeOf(tok1.ID); target != "mapping:"+id1 || active {
		t.Fatalf("deleted mapping = %q active=%v, want kept and inactive", target, active)
	}

	// Image capability withdrawn.
	id2 := m.seedCodexImageMapping(t, "srv_cap", m.rgLinked.ID, true)
	tok2 := m.newUserToken(t, CreateTokenRequest{Name: "t2", CodexImageTarget: sp("mapping:" + id2)})
	if err := m.s.routes.DeleteMappingCapability(m.ctx, id2, routing.CapabilityImage); err != nil {
		t.Fatal(err)
	}
	if _, active := activeOf(tok2.ID); active {
		t.Fatal("a mapping without the image capability must read as lapsed")
	}

	// The owner loses the server: it moves into a group the owner is not in.
	id3 := m.seedCodexImageMapping(t, "srv_prov", m.rgLinked.ID, true)
	tok3 := m.newUserToken(t, CreateTokenRequest{Name: "t3", CodexImageTarget: sp("mapping:" + id3)})
	if _, active := activeOf(tok3.ID); !active {
		t.Fatal("reachable mapping must be active")
	}
	if err := m.s.routes.RemoveResourceGroupServer(m.ctx, m.rgLinked.ID, "srv_prov"); err != nil {
		t.Fatal(err)
	}
	if err := m.s.routes.SetResourceGroupServer(m.ctx, m.rgOther.ID, "srv_prov"); err != nil {
		t.Fatal(err)
	}
	if _, active := activeOf(tok3.ID); active {
		t.Fatal("a server the owner may no longer use must read as lapsed")
	}

	// auto and off have nothing to lapse.
	for _, v := range []string{"auto", "off"} {
		d := m.newUserToken(t, CreateTokenRequest{Name: "t-" + v, CodexImageTarget: sp(v)})
		if _, active := activeOf(d.ID); !active {
			t.Fatalf("%s must read as active", v)
		}
	}
}
