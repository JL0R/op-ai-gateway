// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"errors"
	"op-ai-gateway/internal/store"
	"strings"
)

// The values of a token's codex_search_mode: who answers Codex's standalone web
// search (POST /alpha/search).
const (
	// codexSearchModeAuto lets OpenAI search for subscription models and the
	// gateway's own hosted web search answer for every other model.
	codexSearchModeAuto = "auto"
	// codexSearchModeGateway always uses the gateway's hosted web search.
	codexSearchModeGateway = "gateway"
	// codexSearchModeVendor behaves like auto: the OpenAI subscription backend
	// when the model resolves to a subscription, otherwise the gateway's search.
	codexSearchModeVendor = "vendor"
	// codexSearchModeOff refuses the search.
	codexSearchModeOff = "off"
)

// ErrTokenCodexSearchModeInvalid: codex_search_mode is not auto, gateway,
// vendor or off (400 on the wire).
var ErrTokenCodexSearchModeInvalid = errors.New("token.codex_search_mode_invalid")

// codexSearchModeOrAuto is the stored value, with an unset one read as auto (a
// record written before migration 163 by a driver that keeps no default).
func codexSearchModeOrAuto(stored string) string {
	if stored == "" {
		return codexSearchModeAuto
	}
	return stored
}

// prepareCodexSearchMode validates a request's codex_search_mode for the token
// record (zero value while creating) and returns the value the record ends with.
// nil keeps the stored one (auto for a new token) and "" means auto. The value is
// a closed enum with nothing to resolve, so unlike codex_image_target there is no
// reach check, and an unrecognised value is always refused.
func prepareCodexSearchMode(record store.TokenRecord, req *string) (string, error) {
	if req == nil {
		return codexSearchModeOrAuto(record.CodexSearchMode), nil
	}
	switch mode := strings.TrimSpace(*req); mode {
	case "":
		return codexSearchModeAuto, nil
	case codexSearchModeAuto, codexSearchModeGateway, codexSearchModeVendor, codexSearchModeOff:
		return mode, nil
	}
	return "", ErrTokenCodexSearchModeInvalid
}
