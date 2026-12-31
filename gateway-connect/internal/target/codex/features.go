// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"op-ai-gateway-connect/internal/gatewayapi"
	"op-ai-gateway-connect/internal/jsonobj"
	"op-ai-gateway-connect/internal/targetutil"
	"strings"
	"time"
)

// actorHeader is the provider header that makes Codex offer its built-in
// image tool (and, for some models, its standalone web search): Codex only
// checks that http_headers carries a non-empty value under this name.
// actorMarker is that value. It is a fixed marker, not a credential: the
// gateway never reads it back and never forwards it upstream, and it must
// never carry the token.
const (
	actorHeader = "x-openai-actor-authorization"
	actorMarker = "op-ai-gateway"
)

// standaloneSearchKey is the provider flag that makes Codex offer its
// standalone web search (web.run) to a custom provider without the actor
// header; the header offers it too, but also the image tool.
const standaloneSearchKey = "supports_standalone_web_search"

// maxFeaturesBody caps the /codex/features answer; the real one is a few
// bytes.
const maxFeaturesBody = 64 << 10

// Features is what the gateway offers Codex to the calling token.
type Features struct {
	ImageGeneration bool `json:"image_generation"`
	WebSearch       bool `json:"web_search"`
	// Answered is false when the gateway has no such endpoint (404); it is
	// not part of the answer.
	Answered bool `json:"-"`
}

// FetchFeatures GETs <base_url>/codex/features with the provider's
// credentials, query_params, http_headers and env_http_headers, exactly
// like FetchModels, so it needs the same provider map. An
// older gateway answers 404, which is no error but "nothing offered".
// gatewayapi.ErrUnauthorized is returned unchanged for HTTP 401/403.
func FetchFeatures(ctx context.Context, provider map[string]any, timeout time.Duration) (Features, error) {
	return FetchFeaturesWith(ctx, provider, FetchOptions{Timeout: timeout})
}

// FetchFeaturesWith is FetchFeatures with options.
func FetchFeaturesWith(ctx context.Context, provider map[string]any, o FetchOptions) (Features, error) {
	endpoint, err := providerURL(provider, "/codex/features", o.AllowPlainHTTP)
	if err != nil {
		return Features{}, err
	}
	client, err := providerClient(provider, o)
	if err != nil {
		return Features{}, err
	}
	_, raw, err := client.Get(ctx, endpoint, maxFeaturesBody)
	var status *gatewayapi.StatusError
	if errors.As(err, &status) {
		if status.Code == http.StatusNotFound {
			return Features{}, nil // Answered stays false
		}
		return Features{}, &targetutil.WrappedError{Msg: fmt.Sprintf("GET /codex/features fehlgeschlagen: HTTP %d.", status.Code), Err: err}
	}
	if err != nil {
		return Features{}, err
	}
	var f Features
	if err := json.Unmarshal(raw, &f); err != nil {
		return Features{}, targetutil.Fail("Ungültige Antwort von /codex/features.")
	}
	f.Answered = true
	return f, nil
}

// withActorHeader sets the actor marker in provider's http_headers when
// imageGeneration is true and removes only that key when not; every other
// header stays. Names are compared case-insensitively because the user may
// have written the old one by hand. http_headers is deleted only when this
// call removed its last key: a table the user left empty stays, and a value
// that is not a table is not ours to rewrite, so it is left untouched. A null
// http_headers (how Codex reports an unset one) counts as absent.
func withActorHeader(provider *jsonobj.Object, imageGeneration bool) {
	raw, present := provider.Get("http_headers")
	present = present && raw != nil
	headers := object(raw)
	if present && headers == nil {
		return
	}
	kept := &jsonobj.Object{}
	removed := false
	if headers != nil {
		for _, name := range headers.Keys() {
			if strings.EqualFold(name, actorHeader) {
				removed = true
				continue
			}
			v, _ := headers.Get(name)
			kept.Set(name, v)
		}
	}
	if imageGeneration {
		kept.Set(actorHeader, actorMarker)
	}
	if removed && len(kept.Keys()) == 0 {
		provider.Delete("http_headers")
		return
	}
	if present || len(kept.Keys()) > 0 {
		provider.Set("http_headers", kept)
	}
}

// withStandaloneSearch sets supports_standalone_web_search = true when
// webSearch is set and deletes the key otherwise: absent and false are the
// same to Codex, and deleting also cleans up a false an earlier run wrote.
func withStandaloneSearch(provider *jsonobj.Object, webSearch bool) {
	if webSearch {
		provider.Set(standaloneSearchKey, true)
		return
	}
	provider.Delete(standaloneSearchKey)
}
