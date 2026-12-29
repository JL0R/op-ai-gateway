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

// mcpFileSources is what the built-ins read a file source from and save a
// result through: the gateway's fileSources.
type mcpFileSources interface {
	filesrc.Resolver
	filesrc.Saver
}

// newMCPBuiltins is the in-process server of every built-in kind, keyed by kind.
// cipher opens the sealed secret settings; listenAddrs are the gateway's own
// listen addresses, which web_fetch and the https source of edit_image refuse
// even though they are public. img carries the image server's relay, model
// listing, store and sealer; its address guard and file sources are filled in
// here. fileBackend serves the file tools (builtin_files); nil leaves that kind out.
// sources reads the chat file references and file-area paths edit_image and
// the files write tool take as sources and writes the save_to of web_fetch,
// generate_image and edit_image; nil (no file backend) makes those tools
// refuse both.
func newMCPBuiltins(cipher *capture.Cipher, client *http.Client, listenAddrs []string, img images.Options, fileBackend files.Backend, sources mcpFileSources) map[string]mcpgw.Builtin {
	img.Fetch.DenyAddrs = safefetch.OwnAddrs(listenAddrs)
	var (
		saver    filesrc.Saver
		resolver filesrc.Resolver
	)
	if sources != nil {
		img.Files, img.Saver, saver, resolver = sources, sources, sources, sources
	}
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
		b[mcpconf.KindFiles] = files.New(fileBackend, files.Options{Files: resolver})
	}
	return b
}

// mcpSearchTester runs the test search of a web search instance with client.
func mcpSearchTester(client *http.Client) func(context.Context, mcpconf.WebSearchSettings) error {
	return func(ctx context.Context, set mcpconf.WebSearchSettings) error {
		return websearch.Test(ctx, client, set)
	}
}
