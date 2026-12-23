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

// maxFeaturesBody caps the /codex/features answer; the real one is a few
// bytes.
const maxFeaturesBody = 64 << 10

// Features is what the gateway offers Codex to the calling token.
type Features struct {
	ImageGeneration bool `json:"image_generation"`
	WebSearch       bool `json:"web_search"`
}

// FetchFeatures GETs <base_url>/codex/features with the provider's
// credentials, query parameters and headers, exactly like FetchModels. An
// older gateway answers 404, which is no error but "nothing offered".
// gatewayapi.ErrUnauthorized is returned unchanged for HTTP 401/403.
func FetchFeatures(ctx context.Context, provider map[string]any, timeout time.Duration) (Features, error) {
	endpoint, err := providerURL(provider, "/codex/features")
	if err != nil {
		return Features{}, err
	}
	client, err := providerClient(provider, timeout)
	if err != nil {
		return Features{}, err
	}
	_, raw, err := client.Get(ctx, endpoint, maxFeaturesBody)
	var status *gatewayapi.StatusError
	if errors.As(err, &status) {
		if status.Code == http.StatusNotFound {
			return Features{}, nil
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
	return f, nil
}

// withActorHeader sets the actor marker in provider's http_headers when
// imageGeneration is true and removes it (and an http_headers left empty
// by that) when not; every other header stays. Header names are compared
// case-insensitively because the user may have written the old one by hand.
func withActorHeader(provider *jsonobj.Object, imageGeneration bool) {
	headers := object(field(provider, "http_headers"))
	kept := &jsonobj.Object{}
	if headers != nil {
		for _, name := range headers.Keys() {
			if !strings.EqualFold(name, actorHeader) {
				v, _ := headers.Get(name)
				kept.Set(name, v)
			}
		}
	}
	if imageGeneration {
		kept.Set(actorHeader, actorMarker)
	}
	if len(kept.Keys()) == 0 {
		provider.Delete("http_headers")
		return
	}
	provider.Set("http_headers", kept)
}
