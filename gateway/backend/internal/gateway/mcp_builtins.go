// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"net/http"
	"op-ai-gateway/internal/capture"
	"op-ai-gateway/internal/mcpconf"
	"op-ai-gateway/internal/mcpgw"
	"op-ai-gateway/internal/mcpgw/websearch"
	"time"
)

// mcpProviderTimeout bounds one request to a search provider. The provider URL
// is operator-set and exempt from the public-address rule, so this is a plain
// client.
const mcpProviderTimeout = 15 * time.Second

// mcpBuiltinVersion stands in for the gateway version in the User-Agent of the
// built-ins' outbound requests; the gateway carries no build version yet.
const mcpBuiltinVersion = "dev"

func newMCPProviderClient() *http.Client { return &http.Client{Timeout: mcpProviderTimeout} }

// newMCPBuiltins is the in-process server of every built-in kind, keyed by kind.
// cipher opens the sealed secret settings.
func newMCPBuiltins(cipher *capture.Cipher, client *http.Client) map[string]mcpgw.Builtin {
	return map[string]mcpgw.Builtin{
		mcpconf.KindWebSearch: websearch.New(websearch.Options{
			ProviderClient: client,
			Open:           func(v string) (string, error) { return capture.OpenSecret(cipher, v) },
			Version:        mcpBuiltinVersion,
			Now:            time.Now,
		}),
	}
}

// mcpSearchTester runs the test search of a web search instance with client.
func mcpSearchTester(client *http.Client) func(context.Context, mcpconf.WebSearchSettings) error {
	return func(ctx context.Context, set mcpconf.WebSearchSettings) error {
		return websearch.Test(ctx, client, set)
	}
}
