// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/mcpconf"
	"op-ai-gateway/internal/mcpgw"
	"op-ai-gateway/internal/mcpgw/images"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"op-ai-gateway/internal/usage"
	"slices"
	"strings"
	"testing"
	"time"
)

// relayProbe is a stand-in for the gateway's own image endpoints: it records the
// headers of the request the relay sends.
func relayProbe(t *testing.T) (*Server, <-chan http.Header) {
	t.Helper()
	seen := make(chan http.Header, 4)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		h := r.Header.Clone()
		h.Set(":path", r.URL.Path)
		seen <- h
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(ts.Close)
	return &Server{selfBaseURL: ts.URL, internalAuthSecret: "hop-secret"}, seen
}

func TestRelayHeadersByPrincipalKind(t *testing.T) {
	cases := map[string]struct {
		p    mcpgw.Principal
		want map[string]string // "" means absent
	}{
		"user with a token": {
			mcpgw.Principal{Token: auth.Token{ID: "tok_1", UserID: "usr_1"}, Bearer: "Bearer user-secret"},
			map[string]string{internalAuthHeaderName: "hop-secret", internalUserHeaderName: "usr_1", runAsHeaderName: "tok_1", "Authorization": ""},
		},
		"user with the full grant": {
			mcpgw.Principal{Token: auth.Token{UserID: "usr_1"}, FullGrant: true},
			map[string]string{internalAuthHeaderName: "hop-secret", internalUserHeaderName: "usr_1", runAsHeaderName: "", "Authorization": ""},
		},
		"service": {
			mcpgw.Principal{Token: auth.Token{ID: "tok_s", ServiceID: "svc_1", Kind: "service"}, Bearer: "Bearer svc-secret"},
			map[string]string{internalAuthHeaderName: "hop-secret", internalUserHeaderName: "", runAsHeaderName: "", "Authorization": "Bearer svc-secret"},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			srv, seen := relayProbe(t)
			relay := mcpImageRelay{s: srv}
			status, _, err := relay.Generate(context.Background(), tc.p, "images", []byte(`{"prompt":"x"}`))
			if err != nil || status != http.StatusAccepted {
				t.Fatalf("Generate = %d, %v", status, err)
			}
			h := <-seen
			if h.Get(":path") != "/v1/images/generations" || h.Get("Content-Type") != "application/json" {
				t.Fatalf("path %q, content type %q", h.Get(":path"), h.Get("Content-Type"))
			}
			if h.Get(sessionHeaderName) != "mcp:images" || h.Get(mcpSourceHeaderName) != "1" {
				t.Fatalf("session %q, marker %q", h.Get(sessionHeaderName), h.Get(mcpSourceHeaderName))
			}
			for k, v := range tc.want {
				if got := h.Get(k); got != v {
					t.Errorf("header %s = %q, want %q", k, got, v)
				}
			}
			// The edit hop keeps the caller's multipart content type.
			if _, _, err := relay.Edit(context.Background(), tc.p, "images", "multipart/form-data; boundary=x", []byte("--x--")); err != nil {
				t.Fatal(err)
			}
			h = <-seen
			if h.Get(":path") != "/v1/images/edits" || h.Get("Content-Type") != "multipart/form-data; boundary=x" {
				t.Fatalf("edit path %q, content type %q", h.Get(":path"), h.Get("Content-Type"))
			}
		})
	}
}

func TestRelayRefusesWithoutACredential(t *testing.T) {
	srv, seen := relayProbe(t)
	svc := mcpgw.Principal{Token: auth.Token{ServiceID: "svc_1", Kind: "service"}} // no bearer
	if _, _, err := (mcpImageRelay{s: srv}).Generate(context.Background(), svc, "images", nil); err == nil {
		t.Fatal("want an error for a service principal without a bearer")
	}
	noToken := mcpgw.Principal{Token: auth.Token{UserID: "usr_1"}} // neither a token nor the full grant
	if _, _, err := (mcpImageRelay{s: srv}).Generate(context.Background(), noToken, "images", nil); err == nil {
		t.Fatal("want an error for a user principal with no token and no full grant")
	}
	bare := &Server{selfBaseURL: srv.selfBaseURL}
	if _, _, err := (mcpImageRelay{s: bare}).Generate(context.Background(), mcpgw.Principal{Token: auth.Token{UserID: "u"}}, "images", nil); err == nil {
		t.Fatal("want an error without the internal secret")
	}
	select {
	case h := <-seen:
		t.Fatalf("a request went out: %v", h)
	default:
	}
}

// mcpImageEnv is the full path: the image server over the real relay into a real
// images endpoint with a stub image app, and the MCP server row the ids hang on.
func mcpImageEnv(t *testing.T) (*Server, *images.Server, routing.McpServer) {
	t.Helper()
	upstream, _ := imagesUpstream(t, http.StatusOK, `{"created":1,"output_format":"png","data":[{"b64_json":"iVBORw0KGgo="},{"b64_json":"iVBORw0KGgo="}]}`)
	srv, dir, _, _ := newImageRunTestServer(t, upstream.URL)
	now := time.Date(2026, 9, 18, 12, 0, 0, 0, time.UTC)
	if err := dir.CreatePlainToken(context.Background(), store.TokenRecord{
		ID: "tok_mcp", UserID: "usr_dev", Name: "MCP", Status: store.TokenStatusActive,
		Scopes: `["gateway:use"]`, CreatedAt: now, UpdatedAt: now,
	}, "mcp-secret"); err != nil {
		t.Fatal(err)
	}
	imgSrv := routing.McpServer{ID: "srv_img", Slug: "images", Name: "Images", Kind: mcpconf.KindImages, Enabled: true, Settings: json.RawMessage(`{}`)}
	if _, err := srv.Routes.CreateMcpServer(context.Background(), imgSrv); err != nil {
		t.Fatal(err)
	}
	return srv, images.New(srv.mcpImageOptions(srv.Routes, srv.Portal)), imgSrv
}

func TestMCPImageUsageIsAttributed(t *testing.T) {
	srv, img, imgSrv := mcpImageEnv(t)
	p := mcpgw.Principal{Token: auth.Token{ID: "tok_mcp", UserID: "usr_dev", Scopes: []string{"gateway:use"}}}

	res, err := img.Call(context.Background(), p, imgSrv, "generate_image", json.RawMessage(`{"prompt":"a cat","n":2}`))
	if err != nil || res.IsError || len(res.Content) != 3 {
		t.Fatalf("generate_image = %+v, %v", res, err)
	}
	head := res.Content[0].Text
	if !strings.HasPrefix(head, "model: sd-turbo\ncount: 2\nimage ids: img_") {
		t.Fatalf("text = %q", head)
	}
	assertMCPUsage := func(ev usage.Event, quantity float64) {
		t.Helper()
		if ev.SessionSource != "mcp" || ev.SessionID != "mcp:images" {
			t.Fatalf("session = %q / %q, want mcp / mcp:images", ev.SessionSource, ev.SessionID)
		}
		if ev.BillingUnit != usage.BillingUnitImage || ev.BillingQuantity != quantity {
			t.Fatalf("billing = %q x %v, want image x %v", ev.BillingUnit, ev.BillingQuantity, quantity)
		}
		if ev.UserID != "usr_dev" || ev.TokenID != "tok_mcp" || ev.Model != "sd-turbo" || ev.Status != "success" {
			t.Fatalf("event = %+v, want the caller's own token and model", ev)
		}
	}
	assertMCPUsage(lastUsageEvent(t, srv), 2)

	// The id feeds an edit; that is the caller's own image request as well.
	id := strings.SplitN(strings.SplitN(head, "image ids: ", 2)[1], ",", 2)[0]
	before := len(srv.Usage.All())
	res, err = img.Call(context.Background(), p, imgSrv, "edit_image", json.RawMessage(`{"prompt":"a hat","image":"`+id+`"}`))
	if err != nil || res.IsError {
		t.Fatalf("edit_image = %+v, %v", res, err)
	}
	if len(srv.Usage.All()) != before+1 {
		t.Fatalf("usage rows = %d, want %d", len(srv.Usage.All()), before+1)
	}
	assertMCPUsage(lastUsageEvent(t, srv), 2)
}

// A service principal's forwarded bearer authenticates at the real images
// endpoint (no user header), and the usage row lands on the service.
func TestMCPImageServicePrincipalThroughTheRelay(t *testing.T) {
	srv, img, imgSrv := mcpImageEnv(t)
	srv.Tokens.(*auth.TokenStore).AddPlainToken(auth.Token{ID: "tok_svc", ServiceID: "svc_1", ServiceName: "Svc", Kind: "service", Active: true, Scopes: []string{scopeLLMInvoke}}, "svc-secret")
	p := mcpgw.Principal{Token: auth.Token{ID: "tok_svc", ServiceID: "svc_1", Kind: "service", Scopes: []string{scopeLLMInvoke}}, Bearer: "Bearer svc-secret"}
	res, err := img.Call(context.Background(), p, imgSrv, "generate_image", json.RawMessage(`{"prompt":"a cat","model":"sd-turbo"}`))
	if err != nil || res.IsError {
		t.Fatalf("generate_image = %+v, %v", res, err)
	}
	ev := lastUsageEvent(t, srv)
	if ev.ServiceID != "svc_1" || ev.TokenID != "tok_svc" || ev.SessionSource != "mcp" || ev.SessionID != "mcp:images" || ev.BillingUnit != usage.BillingUnitImage {
		t.Fatalf("event = %+v", ev)
	}
}

func TestMCPImageRefusesTheCallersForbiddenModel(t *testing.T) {
	_, img, imgSrv := mcpImageEnv(t)
	p := mcpgw.Principal{Token: auth.Token{ID: "tok_mcp", UserID: "usr_dev", Scopes: []string{"gateway:use"}}}
	res, err := img.Call(context.Background(), p, imgSrv, "generate_image", json.RawMessage(`{"prompt":"a cat","model":"not-a-model"}`))
	if err != nil || !res.IsError || res.ErrorCode != "model_not_allowed" {
		t.Fatalf("result = %+v, %v", res, err)
	}
}

func TestMCPImageModelsFollowTheCallersRights(t *testing.T) {
	srv, _, _ := mcpImageEnv(t)
	token := auth.Token{ID: "tok_mcp", UserID: "usr_dev", Scopes: []string{"gateway:use"}}
	image, edit, err := srv.ImageModels(context.Background(), token)
	if err != nil || !slices.Contains(image, "sd-turbo") || !slices.Contains(edit, "sd-turbo") {
		t.Fatalf("image models = %v, edit %v, %v", image, edit, err)
	}
	if _, _, err := (&Server{}).ImageModels(context.Background(), auth.Token{}); err == nil {
		t.Fatal("want an error without a portal")
	}
}

func TestSessionSourceMcpNeedsInternalSecret(t *testing.T) {
	h := func(kv ...string) http.Header {
		out := http.Header{}
		for i := 0; i < len(kv); i += 2 {
			out.Set(kv[i], kv[i+1])
		}
		return out
	}
	cases := map[string]struct {
		h    http.Header
		want string
	}{
		"marker with the secret":   {h(sessionHeaderName, "mcp:images", mcpSourceHeaderName, "1", internalAuthHeaderName, "s"), "mcp"},
		"marker without a secret":  {h(sessionHeaderName, "mcp:images", mcpSourceHeaderName, "1"), "header"},
		"secret without a marker":  {h(sessionHeaderName, "chat_1", internalAuthHeaderName, "s"), "chat"},
		"client header, no marker": {h(sessionHeaderName, "mine"), "header"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := extractClientSession(tc.h, nil, endpointImages).Source; got != tc.want {
				t.Fatalf("source = %q, want %q", got, tc.want)
			}
		})
	}
}
