// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"encoding/json"
	"testing"
)

// TestAgentInstanceEnvCatalogAllowHTTP: the template switch reaches the
// container as OP_CATALOG_ALLOW_HTTP=1 and is absent while it is off.
func TestAgentInstanceEnvCatalogAllowHTTP(t *testing.T) {
	x := newVaultFixture(t)
	env, err := x.s.AgentInstanceEnv(x.ctx, x.sess, "run-token", "http://gw.example.test:8080", nil)
	if err != nil {
		t.Fatal(err)
	}
	if v, ok := env[EnvCatalogAllowHTTP]; ok {
		t.Fatalf("switch off: %s = %q, want unset", EnvCatalogAllowHTTP, v)
	}
	tpl, err := x.s.routes.AgentTemplateByID(x.ctx, x.sess.TemplateID)
	if err != nil {
		t.Fatal(err)
	}
	tpl.CatalogAllowHTTP = true
	if _, err := x.s.routes.UpdateAgentTemplate(x.ctx, tpl); err != nil {
		t.Fatal(err)
	}
	env, err = x.s.AgentInstanceEnv(x.ctx, x.sess, "run-token", "http://gw.example.test:8080", nil)
	if err != nil {
		t.Fatal(err)
	}
	if env[EnvCatalogAllowHTTP] != "1" || EnvCatalogAllowHTTP != "OP_CATALOG_ALLOW_HTTP" {
		t.Fatalf("switch on: %s = %q, want 1", EnvCatalogAllowHTTP, env[EnvCatalogAllowHTTP])
	}
}

// TestAgentTemplateCatalogAllowHTTP: the switch defaults to off, is stored from
// the input, is kept by an update that omits it and shows in the DTO.
func TestAgentTemplateCatalogAllowHTTP(t *testing.T) {
	x := newAgentTemplateFixture(t)
	dto := x.create(t, x.wlCM, x.input("plain"))
	if dto.CatalogAllowHTTP {
		t.Fatal("default catalog_allow_http = true, want false")
	}
	on := true
	in := x.input("http")
	in.CatalogAllowHTTP = &on
	dto = x.create(t, x.wlCM, in)
	if !dto.CatalogAllowHTTP {
		t.Fatal("create with catalog_allow_http=true stored false")
	}
	// The DTO as an update body keeps the switch.
	upd := dto.Input()
	upd.Name = "renamed"
	got, err := x.s.UpdateAgentTemplate(x.ctx, x.wlCM, dto.ID, upd)
	if err != nil || !got.CatalogAllowHTTP {
		t.Fatalf("update from DTO input = %+v, %v; want the switch kept", got.CatalogAllowHTTP, err)
	}
	off := false
	upd.CatalogAllowHTTP = &off
	if got, err = x.s.UpdateAgentTemplate(x.ctx, x.wlCM, dto.ID, upd); err != nil || got.CatalogAllowHTTP {
		t.Fatalf("update to off = %v, %v", got.CatalogAllowHTTP, err)
	}
	// A PATCH decodes its body over the stored template's Input(): a body that omits the field
	// keeps the stored value, in both states. (A nil pointer reaching the service means false.)
	for _, stored := range []bool{false, true} {
		set := x.input("set")
		set.CatalogAllowHTTP = &stored
		cur, err := x.s.UpdateAgentTemplate(x.ctx, x.wlCM, dto.ID, set)
		if err != nil {
			t.Fatal(err)
		}
		patch := cur.Input()
		if err := json.Unmarshal([]byte(`{"name":"omit"}`), &patch); err != nil {
			t.Fatal(err)
		}
		if got, err = x.s.UpdateAgentTemplate(x.ctx, x.wlCM, dto.ID, patch); err != nil || got.CatalogAllowHTTP != stored {
			t.Fatalf("patch omitting the field with %v stored = %v, %v", stored, got.CatalogAllowHTTP, err)
		}
	}
}
