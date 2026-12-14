// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package copilotcli

import (
	"op-ai-gateway-connect/internal/copilotcat"
	"op-ai-gateway-connect/internal/fsx"
	"op-ai-gateway-connect/internal/gwurl"
	"op-ai-gateway-connect/internal/jsonobj"
	"op-ai-gateway-connect/internal/targetutil"
	"strings"
)

// The provider names gateway-connect manages in providers.json, one per
// wire. Copilot CLI references a model as <provider>/<id>.
const (
	providerMessages  = "op-ai-gateway-messages"
	providerResponses = "op-ai-gateway-responses"
	providerChat      = "op-ai-gateway-chat"
)

// providerOrder is the order the gateway providers are written in.
var providerOrder = []string{providerMessages, providerResponses, providerChat}

const (
	msgShape      = "providers.json: providers und models müssen Listen sein; nichts geändert."
	msgNotSetUp   = "providers.json enthält keinen Gateway-Provider; zuerst gateway-connect copilot-cli setup ausführen."
	msgOneGateway = "Die Gateway-Provider in providers.json nennen verschiedene Gateways oder Tokens; gateway-connect copilot-cli setup erneut ausführen."
)

// connection is the gateway root (the Claude root, without /v1) and token.
type connection struct {
	root, token string
}

func providerName(wire string) string {
	switch wire {
	case copilotcat.WireMessages:
		return providerMessages
	case copilotcat.WireResponses:
		return providerResponses
	}
	return providerChat
}

func isManaged(name any) bool {
	s, _ := name.(string)
	return s == providerMessages || s == providerResponses || s == providerChat
}

// readProviders decodes providers.json (missing: empty object) and checks
// that providers and models, where present, are lists.
func readProviders(snap fsx.Snapshot) (*jsonobj.Object, error) {
	current, err := targetutil.ObjectOf(snap)
	if err != nil {
		return nil, err
	}
	for _, key := range []string{"providers", "models"} {
		if v, ok := current.Get(key); ok {
			if _, isList := v.([]any); !isList {
				return nil, targetutil.Fail(msgShape)
			}
		}
	}
	return current, nil
}

// list returns obj[key] as a list (nil when absent).
func list(obj *jsonobj.Object, key string) []any {
	l, _ := targetutil.Get(obj, key).([]any)
	return l
}

// field returns entry[key] when entry is an object.
func field(entry any, key string) any {
	obj, ok := entry.(*jsonobj.Object)
	if !ok {
		return nil
	}
	return targetutil.Get(obj, key)
}

// storedConnection reads the gateway root and token back from the gateway
// providers; they must all name the same gateway and token.
func storedConnection(current *jsonobj.Object) (connection, error) {
	var found []connection
	for _, p := range list(current, "providers") {
		name := field(p, "name")
		if !isManaged(name) {
			continue
		}
		token, _ := field(p, "bearerToken").(string)
		base, _ := field(p, "baseUrl").(string)
		if name != providerMessages {
			// The OpenAI-type providers point at <root>/v1. Trim exactly that
			// before ClaudeRoot: for a root ending in /anthropic, ClaudeRoot
			// would strip /anthropic/v1 and yield a different root than the
			// messages provider's.
			base = strings.TrimSuffix(strings.TrimRight(base, "/"), "/v1")
		}
		root, err := gwurl.ClaudeRoot(base)
		if err != nil {
			return connection{}, err
		}
		found = append(found, connection{root: root, token: token})
	}
	if len(found) == 0 {
		return connection{}, targetutil.Fail(msgNotSetUp)
	}
	for _, c := range found[1:] {
		if c != found[0] {
			return connection{}, targetutil.Fail(msgOneGateway)
		}
	}
	if !validToken(found[0].token) {
		return connection{}, targetutil.Fail(msgBadToken)
	}
	return found[0], nil
}

// hasGateway reports whether providers.json declares a gateway provider.
func hasGateway(current *jsonobj.Object) bool {
	for _, p := range list(current, "providers") {
		if isManaged(field(p, "name")) {
			return true
		}
	}
	return false
}

// gatewayModelCount counts the models declared on gateway providers.
func gatewayModelCount(current *jsonobj.Object) int {
	n := 0
	for _, m := range list(current, "models") {
		if isManaged(field(m, "provider")) {
			n++
		}
	}
	return n
}

// withGateway returns a copy of current whose gateway providers and models
// are replaced by one provider per wire in use and one entry per model;
// every other key and entry keeps its place.
func withGateway(current *jsonobj.Object, conn connection, models []copilotcat.Model) *jsonobj.Object {
	updated, _ := jsonobj.DeepCopy(current).(*jsonobj.Object)
	providers := keep(list(updated, "providers"), "name")
	entries := keep(list(updated, "models"), "provider")
	used := map[string]bool{}
	for _, m := range models {
		name := providerName(m.Wire)
		used[name] = true
		entries = append(entries, modelEntry(m, name))
	}
	for _, name := range providerOrder {
		if used[name] {
			providers = append(providers, providerEntry(name, conn))
		}
	}
	updated.Set("providers", providers)
	updated.Set("models", entries)
	return updated
}

// keep drops the entries whose key names a gateway provider.
func keep(entries []any, key string) []any {
	out := make([]any, 0, len(entries))
	for _, e := range entries {
		if !isManaged(field(e, key)) {
			out = append(out, e)
		}
	}
	return out
}

// ProviderSpec is how a gateway wire is declared as a provider: its type
// (anthropic or openai), the OpenAI wire API (empty for anthropic) and the
// base URL.
type ProviderSpec struct {
	Type, WireAPI, BaseURL string
}

// WireProvider returns the provider declaration for a copilotcat wire on the
// gateway Claude root (no /v1). Other Copilot targets reuse it so every
// client gets the same values.
func WireProvider(wire, root string) ProviderSpec {
	switch wire {
	case copilotcat.WireMessages:
		// The client appends /v1/messages, like Claude Code.
		return ProviderSpec{Type: "anthropic", BaseURL: root}
	case copilotcat.WireResponses:
		return ProviderSpec{Type: "openai", WireAPI: "responses", BaseURL: root + "/v1"}
	}
	return ProviderSpec{Type: "openai", WireAPI: "completions", BaseURL: root + "/v1"}
}

func providerEntry(name string, conn connection) *jsonobj.Object {
	wire := copilotcat.WireChatCompletions
	switch name {
	case providerMessages:
		wire = copilotcat.WireMessages
	case providerResponses:
		wire = copilotcat.WireResponses
	}
	spec := WireProvider(wire, conn.root)
	p := &jsonobj.Object{}
	p.Set("name", name)
	p.Set("type", spec.Type)
	if spec.WireAPI != "" {
		p.Set("wireApi", spec.WireAPI)
	}
	p.Set("baseUrl", spec.BaseURL)
	p.Set("bearerToken", conn.token)
	return p
}

func modelEntry(m copilotcat.Model, provider string) *jsonobj.Object {
	e := &jsonobj.Object{}
	e.Set("id", m.ID)
	e.Set("provider", provider)
	e.Set("name", m.Name)
	if m.ContextLength > 0 {
		e.Set("maxContextWindowTokens", m.ContextLength)
	}
	supports := &jsonobj.Object{}
	supports.Set("toolCalls", true)
	supports.Set("streaming", true)
	supports.Set("vision", m.Vision)
	if len(m.ReasoningLevels) > 0 {
		// The CLI expects the list of effort levels; a boolean makes it
		// ignore the entry's reasoning effort.
		levels := make([]any, len(m.ReasoningLevels))
		for i, l := range m.ReasoningLevels {
			levels[i] = l
		}
		supports.Set("reasoning_effort", levels)
	}
	caps := &jsonobj.Object{}
	caps.Set("supports", supports)
	e.Set("capabilities", caps)
	return e
}
