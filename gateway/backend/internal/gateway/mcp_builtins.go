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
	"op-ai-gateway/internal/safefetch"
)

// newMCPProviderClient is the plain client of the search providers: the
// provider URL is operator-set and exempt from the public-address rule.
func newMCPProviderClient() *http.Client { return &http.Client{Timeout: websearch.ProviderTimeout} }

// newMCPBuiltins is the in-process server of every built-in kind, keyed by kind.
// cipher opens the sealed secret settings; listenAddrs are the gateway's own
// listen addresses, which web_fetch refuses even though they are public.
func newMCPBuiltins(cipher *capture.Cipher, client *http.Client, listenAddrs []string) map[string]mcpgw.Builtin {
	return map[string]mcpgw.Builtin{
		mcpconf.KindWebSearch: websearch.New(websearch.Options{
			ProviderClient: client,
			Open:           func(v string) (string, error) { return capture.OpenSecret(cipher, v) },
			Version:        websearch.DefaultVersion,
			Fetch:          websearch.FetchOptions{DenyAddrs: safefetch.OwnAddrs(listenAddrs)},
		}),
	}
}

// mcpSearchTester runs the test search of a web search instance with client.
func mcpSearchTester(client *http.Client) func(context.Context, mcpconf.WebSearchSettings) error {
	return func(ctx context.Context, set mcpconf.WebSearchSettings) error {
		return websearch.Test(ctx, client, websearch.DefaultVersion, set)
	}
}
