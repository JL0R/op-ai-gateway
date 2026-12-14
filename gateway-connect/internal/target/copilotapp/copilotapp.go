// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package copilotapp covers the GitHub Copilot desktop app. Whether the app
// reads a providers file is unverified, so setup only checks the token
// against the gateway and prints the provider values to enter by hand in
// Settings → Model providers; it writes nothing and never prints the token.
package copilotapp

import (
	"context"
	"fmt"
	"op-ai-gateway-connect/internal/copilotcat"
	"op-ai-gateway-connect/internal/gatewayapi"
	"op-ai-gateway-connect/internal/gwurl"
	"op-ai-gateway-connect/internal/target"
	"op-ai-gateway-connect/internal/target/copilotcli"
	"op-ai-gateway-connect/internal/targetutil"
	"strings"
)

const (
	msgNoModels = "Das Gateway bietet keine Chat-Modelle an; nichts auszugeben."
	msgManual   = "Die Copilot App wird von Hand eingerichtet; gateway-connect copilot-app setup gibt die Werte erneut aus."
	msgSignIn   = "Die Copilot App verlangt eine GitHub-Anmeldung; GitHub-Modelle bleiben dort auswählbar."
	msgIntro    = "In der Copilot App unter Einstellungen → Model providers je Protokoll einen Provider anlegen:"
	msgKey      = "API-Schlüssel: Gateway-Token als API-Schlüssel eintragen (wird hier nicht angezeigt)."
	detail      = "Einrichtung von Hand in der App, von gateway-connect nicht prüfbar; Werte mit setup ausgeben"
)

// wires lists the provider kind the app offers per wire, in print order.
var wires = []struct{ wire, title string }{
	{copilotcat.WireMessages, "Anthropic"},
	{copilotcat.WireResponses, "OpenAI (Responses)"},
	{copilotcat.WireChatCompletions, "OpenAI (Chat Completions)"},
}

type app struct{}

// New returns the GitHub Copilot app target.
func New() target.Target { return app{} }

func (app) ID() string { return "copilot-app" }

func (app) Title() string { return "GitHub Copilot App" }

// Supports reports setup only: everything else is manual.
func (app) Supports(a target.Action) bool { return a == target.ActionSetup }

func (app) Flags() []target.FlagSpec { return nil }

func (app) NeedsCredentials(a target.Action, _ target.Options) bool {
	return a == target.ActionSetup
}

// Status cannot see the app's settings, so it claims no state: not
// configured, with a detail that says the app is set up by hand.
func (app) Status(context.Context, target.Env, target.Options) target.Status {
	return target.Status{Detail: detail}
}

// Setup fetches the chat models with the token and prints, per wire, the
// provider type, base URL and model ids. Nothing is written.
func (app) Setup(ctx context.Context, _ target.Env, c target.Connection, o target.Options) (target.Result, error) {
	root, err := gwurl.ClaudeRoot(c.Root)
	if err != nil {
		return target.Result{}, err
	}
	models, warnings, err := copilotcat.Fetch(ctx, gatewayapi.New(c.Token, gatewayapi.Bearer, o.Timeout), root)
	if err != nil {
		return target.Result{}, err
	}
	if len(models) == 0 {
		return target.Result{}, targetutil.Fail(msgNoModels)
	}
	return target.Result{Warnings: warnings, Message: render(root, models)}, nil
}

func render(root string, models []copilotcat.Model) string {
	var b strings.Builder
	b.WriteString(msgIntro + "\n")
	for _, w := range wires {
		var ids []string
		for _, m := range models {
			if m.Wire == w.wire {
				ids = append(ids, m.ID)
			}
		}
		if len(ids) == 0 {
			continue
		}
		spec := copilotcli.WireProvider(w.wire, root)
		fmt.Fprintf(&b, "\n%s\n  Typ: %s\n  Basis-URL: %s\n  Modelle: %s\n", w.title, spec.Type, spec.BaseURL, strings.Join(ids, ", "))
	}
	b.WriteString("\n" + msgKey + "\n" + msgSignIn)
	return b.String()
}

// Switch and Update are a defensive fallback: Supports is setup only, so the
// CLI never reaches them.
func (app) Switch(context.Context, target.Env, bool, target.Options) (target.Result, error) {
	return target.Result{}, targetutil.Fail(msgManual)
}

func (app) Update(context.Context, target.Env, target.Options) (target.Result, error) {
	return target.Result{}, targetutil.Fail(msgManual)
}
