// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package copilotcat reads the gateway's chat models for the GitHub Copilot
// clients: every chat row of both flavors with the wire each model is called
// on.
package copilotcat

import (
	"context"
	"op-ai-gateway-connect/internal/gatewayapi"
	"slices"
)

// The wires a Copilot client can call a gateway model on, as /v1/models
// names them in api and native_api.
const (
	WireMessages        = "messages"
	WireResponses       = "responses"
	WireChatCompletions = "chat_completions"
)

// msgNoWire is reported once per fetch when a row carries no known wire
// (an older gateway without protocol data, or only unknown wires).
const msgNoWire = "Für einige Modelle liefert das Gateway keine bekannte Protokollangabe; sie werden über Chat Completions angebunden."

// Model is one gateway chat model as a Copilot client declares it.
type Model struct {
	ID, Name string
	// Wire is WireMessages, WireResponses or WireChatCompletions.
	Wire string
	// ContextLength is the usable context window in tokens; 0 when unknown.
	ContextLength int
	Vision        bool
	// Reasoning reports capabilities.reasoning or non-empty reasoning levels.
	Reasoning bool
	// ReasoningLevels are the row's reasoning.levels in listing order; nil
	// when the row has none.
	ReasoningLevels []string
	// ReasoningDefault is the row's reasoning.default when it is one of the
	// levels, else empty.
	ReasoningDefault string
}

// Fetch GETs root+"/v1/models?flavors=all" and returns the chat models in
// listing order. Rows of another kind, generated Claude alias rows
// (original_model_id) and rows without an id or with a repeated id are
// skipped. The wire is chosen by pickWire; a row without any known wire (an
// older gateway without protocol data) is called on chat_completions and adds
// one warning for the whole fetch.
func Fetch(ctx context.Context, c *gatewayapi.Client, root string) (models []Model, warnings []string, err error) {
	cl := *c
	cl.Flavor = gatewayapi.FlavorOpenAI
	rows, err := cl.Rows(ctx, root+"/v1/models?flavors=all")
	if err != nil {
		return nil, nil, err
	}
	seen := map[string]bool{}
	fallback := false
	for _, row := range rows {
		id, _ := row["id"].(string)
		if id == "" || seen[id] || !isChat(row) || row["original_model_id"] != nil {
			continue
		}
		seen[id] = true
		wire, ok := pickWire(row)
		if !ok {
			wire, fallback = WireChatCompletions, true
		}
		models = append(models, model(row, id, wire))
	}
	if fallback {
		warnings = append(warnings, msgNoWire)
	}
	return models, warnings, nil
}

// isChat keeps rows of kind chat and rows without a kind (older gateways).
func isChat(row gatewayapi.Row) bool {
	kind, present := row["kind"]
	return !present || kind == "chat"
}

func knownWire(v any) (string, bool) {
	s, _ := v.(string)
	switch s {
	case WireMessages, WireResponses, WireChatCompletions:
		return s, true
	}
	return "", false
}

// pickWire returns native_api when it is a known wire. A model without a
// native wire is called on chat_completions when api offers it (the gateway
// then translates), else on the first known api entry (an anthropic-only row
// gets messages). It reports false when the row names no known wire at all.
func pickWire(row gatewayapi.Row) (string, bool) {
	if w, ok := knownWire(row["native_api"]); ok {
		return w, true
	}
	list, _ := row["api"].([]any)
	first := ""
	for _, v := range list {
		w, ok := knownWire(v)
		if !ok {
			continue
		}
		if w == WireChatCompletions {
			return w, true
		}
		if first == "" {
			first = w
		}
	}
	return first, first != ""
}

func model(row gatewayapi.Row, id, wire string) Model {
	m := Model{ID: id, Name: id, Wire: wire}
	if name, _ := row["display_name"].(string); name != "" {
		m.Name = name
	}
	if n, ok := gatewayapi.Int(row, "context_length"); ok {
		m.ContextLength = int(n)
	}
	caps, _ := row["capabilities"].(map[string]any)
	m.Vision, _ = gatewayapi.Bool(caps, "vision")
	m.Reasoning, _ = gatewayapi.Bool(caps, "reasoning")
	m.ReasoningLevels = reasoningLevels(row)
	reasoning, _ := row["reasoning"].(map[string]any)
	if def, _ := reasoning["default"].(string); slices.Contains(m.ReasoningLevels, def) {
		m.ReasoningDefault = def
	}
	m.Reasoning = m.Reasoning || len(m.ReasoningLevels) > 0
	return m
}

// reasoningLevels returns the non-empty string entries of reasoning.levels.
func reasoningLevels(row gatewayapi.Row) []string {
	reasoning, _ := row["reasoning"].(map[string]any)
	raw, _ := reasoning["levels"].([]any)
	var levels []string
	for _, v := range raw {
		if s, _ := v.(string); s != "" {
			levels = append(levels, s)
		}
	}
	return levels
}
