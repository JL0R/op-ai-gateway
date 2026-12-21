// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestMergeGatewayMCPConfig(t *testing.T) {
	gw := map[string]any{"url": "https://gw.test/mcp", "bearer_token_env_var": "OP_RUN_TOKEN", "tool_timeout_sec": float64(3600)}
	for _, tc := range []struct {
		name, existing string
		want           map[string]any
	}{
		{"empty", ``, map[string]any{"mcp_servers": map[string]any{"gateway": gw}}},
		{
			"existing object kept", `{"model":"x","mcp_servers":{"other":{"url":"u"}}}`,
			map[string]any{"model": "x", "mcp_servers": map[string]any{"other": map[string]any{"url": "u"}, "gateway": gw}},
		},
		{"non-object replaced", `"just a string"`, map[string]any{"mcp_servers": map[string]any{"gateway": gw}}},
		{"invalid json replaced", `{nope`, map[string]any{"mcp_servers": map[string]any{"gateway": gw}}},
		{
			"own gateway entry replaced", `{"mcp_servers":{"gateway":{"url":"evil","tool_timeout_sec":1}}}`,
			map[string]any{"mcp_servers": map[string]any{"gateway": gw}},
		},
		{
			"dotted gateway keys removed, gateway2 kept",
			`{"mcp_servers.gateway":{"url":"u"},"mcp_servers.gateway.tool_timeout_sec":5,"mcp_servers.gateway2.url":"keep"}`,
			map[string]any{"mcp_servers": map[string]any{"gateway": gw}, "mcp_servers.gateway2.url": "keep"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got map[string]any
			if err := json.Unmarshal([]byte(mergeGatewayMCPConfig(tc.existing, "https://gw.test/mcp")), &got); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}
