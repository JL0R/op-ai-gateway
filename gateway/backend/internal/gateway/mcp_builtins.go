// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"net/http"
	"op-ai-gateway/internal/capture"
	"op-ai-gateway/internal/mcpconf"
	"op-ai-gateway/internal/mcpgw"
	"op-ai-gateway/internal/mcpgw/files"
	"op-ai-gateway/internal/mcpgw/filesrc"
	"op-ai-gateway/internal/mcpgw/images"
	"op-ai-gateway/internal/mcpgw/websearch"
	"op-ai-gateway/internal/safefetch"
)

// newMCPProviderClient is the plain client of the search providers: the
// provider URL is operator-set and exempt from the public-address rule.
func newMCPProviderClient() *http.Client { return &http.Client{Timeout: websearch.ProviderTimeout} }

// newMCPBuiltins is the in-process server of every built-in kind, keyed by kind.
// cipher opens the sealed secret settings; listenAddrs are the gateway's own
// listen addresses, which web_fetch and the https source of edit_image refuse
// even though they are public. img carries the image server's relay, model
// listing, store and sealer; its address guard and upload limit are filled in
// here. fileBackend serves the file tools (builtin_files); nil leaves that kind out.
// saver writes the save_to of web_fetch into the file area; nil (no file
// backend) makes web_fetch refuse every save_to.
func newMCPBuiltins(cipher *capture.Cipher, client *http.Client, listenAddrs []string, img images.Options, fileBackend files.Backend, saver filesrc.Saver) map[string]mcpgw.Builtin {
	img.Fetch.DenyAddrs = safefetch.OwnAddrs(listenAddrs)
	b := map[string]mcpgw.Builtin{
		mcpconf.KindImages: images.New(img),
		mcpconf.KindWebSearch: websearch.New(websearch.Options{
			ProviderClient: client,
			Open:           func(v string) (string, error) { return capture.OpenSecret(cipher, v) },
			Version:        websearch.DefaultVersion,
			Fetch:          websearch.FetchOptions{DenyAddrs: safefetch.OwnAddrs(listenAddrs)},
			Saver:          saver,
		}),
	}
	if fileBackend != nil {
		b[mcpconf.KindFiles] = files.New(fileBackend)
	}
	return b
}

// mcpSearchTester runs the test search of a web search instance with client.
func mcpSearchTester(client *http.Client) func(context.Context, mcpconf.WebSearchSettings) error {
	return func(ctx context.Context, set mcpconf.WebSearchSettings) error {
		return websearch.Test(ctx, client, set)
	}
}
