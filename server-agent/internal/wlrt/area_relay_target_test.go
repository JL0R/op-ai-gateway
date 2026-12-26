// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package wlrt

import (
	"net/http"
	"testing"
)

// The gateway serves its area relay at /api/agent/v1/area-relay/<area>/...
// (portal.AgentAreaRelayPath, sent as the document's relay_url). The target
// the agent builds from its gateway URL plus that path must be exactly that
// root: the area client adds "/<area>" below it.
func TestRelayTargetJoinsTheGatewayURLAndTheRelayPath(t *testing.T) {
	const relayURL = "/api/agent/v1/area-relay"
	for name, c := range map[string]struct{ gateway, want string }{
		"plain":               {"https://gw.example", "https://gw.example/api/agent/v1/area-relay"},
		"trailing slash":      {"https://gw.example/", "https://gw.example/api/agent/v1/area-relay"},
		"base path":           {"https://gw.example/op", "https://gw.example/op/api/agent/v1/area-relay"},
		"base path and slash": {"https://gw.example/op/", "https://gw.example/op/api/agent/v1/area-relay"},
		"plain http":          {"http://127.0.0.1:8080", "http://127.0.0.1:8080/api/agent/v1/area-relay"},
	} {
		r := &Runtime{o: Options{GatewayURL: c.gateway, GatewayClient: &http.Client{}}}
		got, ok := r.relayTarget(InstanceArea{RelayURL: relayURL, Secret: "s"})
		if !ok || got.BaseURL != c.want || !got.Relay || got.Secret != "s" || got.TLS != (c.gateway[:5] == "https") {
			t.Fatalf("%s: %+v (ok %t), want base %q", name, got, ok, c.want)
		}
	}
	r := &Runtime{o: Options{GatewayURL: "https://gw.example", GatewayClient: &http.Client{}}}
	if _, ok := r.relayTarget(InstanceArea{}); ok {
		t.Fatal("an area without a relay path got a relay target")
	}
}
