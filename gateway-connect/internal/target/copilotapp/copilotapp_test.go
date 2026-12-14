// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package copilotapp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway-connect/internal/target"
	"strings"
	"testing"
)

const testToken = "tok-secret-123"

func gatewayWith(t *testing.T, rows []map[string]any) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" || r.Header.Get("Authorization") != "Bearer "+testToken {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": rows})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func chat(id, native string) map[string]any {
	return map[string]any{"id": id, "kind": "chat", "api": []string{native}, "native_api": native}
}

func setup(t *testing.T, rows []map[string]any) (res target.Result, url string, err error) {
	srv := gatewayWith(t, rows)
	res, err = New().Setup(context.Background(), target.Env{Home: t.TempDir()},
		target.Connection{Root: srv.URL, Token: testToken}, target.Options{})
	return res, srv.URL, err
}

func TestSetupPrintsValuesPerWire(t *testing.T) {
	res, url, err := setup(t, []map[string]any{
		chat("claude-x", "messages"), chat("gpt-x", "responses"), chat("gh/qwen", "chat_completions"), chat("gpt-y", "responses"),
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"Anthropic\n  Typ: anthropic\n", "Basis-URL: " + url + "\n", "Modelle: claude-x",
		"OpenAI (Responses)\n  Typ: openai\n", "Basis-URL: " + url + "/v1\n", "Modelle: gpt-x, gpt-y",
		"OpenAI (Chat Completions)\n  Typ: openai\n", "Modelle: gh/qwen",
		"Gateway-Token als API-Schlüssel eintragen",
		"Die Copilot App verlangt eine GitHub-Anmeldung; GitHub-Modelle bleiben dort auswählbar.",
	} {
		if !strings.Contains(res.Message, want) {
			t.Errorf("message lacks %q:\n%s", want, res.Message)
		}
	}
	if len(res.Changed) != 0 {
		t.Errorf("Changed = %v, want none", res.Changed)
	}
}

func TestSetupOmitsWireWithoutModels(t *testing.T) {
	res, _, err := setup(t, []map[string]any{chat("claude-x", "messages")})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(res.Message, "OpenAI") {
		t.Errorf("message names a wire without models:\n%s", res.Message)
	}
}

func TestSetupNeverPrintsToken(t *testing.T) {
	res, _, err := setup(t, []map[string]any{chat("claude-x", "messages")})
	if err != nil {
		t.Fatal(err)
	}
	all := res.Message + strings.Join(res.Warnings, "\n")
	if strings.Contains(all, testToken) {
		t.Fatalf("token printed:\n%s", all)
	}
}

func TestSetupRejectsWrongTokenAndNoModels(t *testing.T) {
	srv := gatewayWith(t, nil)
	_, err := New().Setup(context.Background(), target.Env{}, target.Connection{Root: srv.URL, Token: "wrong"}, target.Options{})
	if err == nil {
		t.Fatal("wrong token accepted")
	}
	_, _, err = setup(t, []map[string]any{})
	if err == nil || !strings.Contains(err.Error(), "keine Chat-Modelle") {
		t.Fatalf("err = %v, want the no-models refusal", err)
	}
}

func TestManualActionsAndStatus(t *testing.T) {
	app := New()
	if !app.NeedsCredentials(target.ActionSetup, target.Options{}) || app.NeedsCredentials(target.ActionUpdate, target.Options{}) {
		t.Error("only setup needs credentials")
	}
	for _, on := range []bool{true, false} {
		if _, err := app.Switch(context.Background(), target.Env{}, on, target.Options{}); err == nil || !strings.Contains(err.Error(), "Einrichtung von Hand") {
			t.Errorf("Switch(%v) err = %v", on, err)
		}
	}
	if _, err := app.Update(context.Background(), target.Env{}, target.Options{}); err == nil || !strings.Contains(err.Error(), "gateway-connect copilot-app setup") {
		t.Errorf("Update err = %v", err)
	}
	st := app.Status(context.Background(), target.Env{}, target.Options{})
	if st.Configured || st.Active || !strings.Contains(st.Detail, "Einrichtung von Hand") {
		t.Errorf("status = %+v", st)
	}
}
