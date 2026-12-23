// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"reflect"
	"strings"
	"sync"
	"testing"
)

// codexLocalStub records what a local image server (sd-server) is sent and
// answers answer(body, contentType) -- the default one data item.
type codexLocalStub struct {
	mu          sync.Mutex
	calls       int
	path        string
	contentType string
	body        []byte
	answer      func(body []byte, contentType string) string
}

func (s *codexLocalStub) last() (calls int, path, contentType string, body []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls, s.path, s.contentType, append([]byte(nil), s.body...)
}

// newCodexLocalE2E is the subscription e2e plus a recording local image mapping
// (map_local_img, model local-image) and an owner token whose codex_image_target
// is that mapping.
func newCodexLocalE2E(t *testing.T) (*copilotDispatchE2E, *codexLocalStub) {
	t.Helper()
	e := newOpenAISubscriptionImagesE2E(t)
	e.up.setReply(openAIImagesReply)
	stub := &codexLocalStub{}
	seedCodexImageLocalUpstream(t, e, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		stub.mu.Lock()
		stub.calls++
		stub.path, stub.contentType, stub.body = r.URL.Path, r.Header.Get("Content-Type"), b
		answer := stub.answer
		stub.mu.Unlock()
		reply := `{"created":1,"output_format":"png","data":[{"b64_json":"AA=="}]}`
		if answer != nil {
			reply = answer(b, r.Header.Get("Content-Type"))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(reply))
	}))
	setOwnerToken(t, e, func(tok *auth.Token) { tok.CodexImageTarget = "mapping:map_local_img" })
	return e, stub
}

func TestStripCodexOnlyImageFields(t *testing.T) {
	decode := func(t *testing.T, raw []byte) map[string]json.RawMessage {
		t.Helper()
		var m map[string]json.RawMessage
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("not JSON: %v (%s)", err, raw)
		}
		return m
	}
	t.Run("drops background, quality and size auto; keeps the rest raw", func(t *testing.T) {
		in := `{"model":"gpt-image-2","prompt":"p","n":2,"background":"opaque","quality":"auto","size":"auto","output_format":"webp","output_compression":80,"x":{"a":[1,2]}}`
		got := decode(t, stripCodexOnlyImageFields([]byte(in)))
		want := decode(t, []byte(`{"model":"gpt-image-2","prompt":"p","n":2,"output_format":"webp","output_compression":80,"x":{"a":[1,2]}}`))
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	})
	t.Run("keeps a concrete size", func(t *testing.T) {
		got := decode(t, stripCodexOnlyImageFields([]byte(`{"prompt":"p","size":"1024x1024","quality":"high"}`)))
		if string(got["size"]) != `"1024x1024"` || got["quality"] != nil {
			t.Fatalf("got %v", got)
		}
	})
	t.Run("a body that is not an object is returned as it was", func(t *testing.T) {
		for _, in := range []string{`[1]`, `nope`, ``} {
			if got := stripCodexOnlyImageFields([]byte(in)); string(got) != in {
				t.Fatalf("stripCodexOnlyImageFields(%q) = %q", in, got)
			}
		}
	})
}

func TestCodexLocalGenerationStripsCodexOnlyFields(t *testing.T) {
	e, stub := newCodexLocalE2E(t)
	body := `{"model":"gpt-image-2","prompt":"a cat","n":1,"background":"opaque","quality":"auto","size":"auto","output_format":"png","output_compression":90}`

	rec := e.post(t, "/v1/images/generations", body, nil)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %.300s, want 200", rec.Code, rec.Body.String())
	}
	_, path, _, sent := stub.last()
	if path != "/v1/images/generations" {
		t.Fatalf("path = %q", path)
	}
	var got map[string]any
	if err := json.Unmarshal(sent, &got); err != nil {
		t.Fatalf("stub body not JSON: %v", err)
	}
	for _, field := range []string{"background", "quality", "size"} {
		if _, has := got[field]; has {
			t.Errorf("stub was sent %q: %s", field, sent)
		}
	}
	if got["model"] != "local-image" || got["prompt"] != "a cat" || got["output_format"] != "png" || got["output_compression"] != float64(90) || got["n"] != float64(1) {
		t.Fatalf("stub body = %s, want model local-image and prompt, n, output_format, output_compression kept", sent)
	}
}

// A non-Codex request through the very same mapping is relayed as it is: only a
// request the token's setting routed is Codex's.
func TestCodexLocalGenerationLeavesANamedRequestAlone(t *testing.T) {
	e, stub := newCodexLocalE2E(t)

	rec := e.post(t, "/v1/images/generations", `{"model":"local-image","prompt":"a cat","size":"auto","quality":"high","background":"opaque"}`, nil)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %.300s, want 200", rec.Code, rec.Body.String())
	}
	_, _, _, sent := stub.last()
	var got map[string]any
	if err := json.Unmarshal(sent, &got); err != nil {
		t.Fatal(err)
	}
	if got["size"] != "auto" || got["quality"] != "high" || got["background"] != "opaque" {
		t.Fatalf("stub body = %s, want size, quality and background kept", sent)
	}
}

func TestCodexLocalEditJSONArrivesAsMultipart(t *testing.T) {
	e, stub := newCodexLocalE2E(t)

	rec := e.post(t, "/v1/images/edits", codexEditJSON(t, editJSONDataURL(editJSONPNG), editJSONDataURL(editTestPNG)), nil)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %.300s, want 200", rec.Code, rec.Body.String())
	}
	calls, path, ct, sent := stub.last()
	if calls != 1 || path != "/v1/images/edits" || !strings.HasPrefix(ct, "multipart/form-data; boundary=") {
		t.Fatalf("calls = %d path = %q content type = %q", calls, path, ct)
	}
	parts := readEditParts(t, sent, ct)
	var images [][]byte
	fields := map[string]string{}
	for _, p := range parts {
		switch p.name {
		case "image[]":
			if p.filename != "image.png" || p.contentType != "image/png" {
				t.Fatalf("image part = %q %q", p.filename, p.contentType)
			}
			images = append(images, p.body)
		default:
			fields[p.name] = string(p.body)
		}
	}
	if len(images) != 2 || !bytes.Equal(images[0], editJSONPNG) || !bytes.Equal(images[1], editTestPNG) {
		t.Fatalf("image parts = %d, want the two decoded PNGs in order", len(images))
	}
	if fields["model"] != "local-image" || fields["prompt"] != "Recolor the red square to blue." {
		t.Fatalf("fields = %v", fields)
	}
	for _, name := range []string{"size", "quality", "background"} {
		if _, has := fields[name]; has {
			t.Errorf("stub was sent %q (%v)", name, fields)
		}
	}
}

func TestCodexLocalEditJSONSingleImageUsesImagePart(t *testing.T) {
	e, stub := newCodexLocalE2E(t)

	rec := e.post(t, "/v1/images/edits", `{"model":"gpt-image-2","prompt":"p","n":2,"size":"512x512","images":[{"image_url":"`+editJSONDataURL(editJSONPNG)+`"}]}`, nil)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %.300s, want 200", rec.Code, rec.Body.String())
	}
	_, _, ct, sent := stub.last()
	fields := map[string]string{}
	var image []byte
	for _, p := range readEditParts(t, sent, ct) {
		if p.name == "image" {
			image = p.body
		} else {
			fields[p.name] = string(p.body)
		}
	}
	if !bytes.Equal(image, editJSONPNG) || fields["n"] != "2" || fields["size"] != "512x512" {
		t.Fatalf("image ok = %v fields = %v", bytes.Equal(image, editJSONPNG), fields)
	}
}

func TestCodexLocalEditMultipartThroughTheMapping(t *testing.T) {
	e, stub := newCodexLocalE2E(t)
	body, ct := buildEditMultipart(t, validEditParts("gpt-image-2"))

	rec := postEditRaw(t, e.srv, http.MethodPost, "/v1/images/edits", body, ct, map[string]string{"Authorization": "Bearer " + vaOwnerSecret})

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %.300s, want 200", rec.Code, rec.Body.String())
	}
	calls, path, sct, sent := stub.last()
	if calls != 1 || path != "/v1/images/edits" || modelFieldOf(t, sent, sct) != "local-image" {
		t.Fatalf("calls = %d path = %q model = %q", calls, path, modelFieldOf(t, sent, sct))
	}
	if n := len(e.up.requests()); n != 0 {
		t.Fatalf("subscription calls = %d, want 0", n)
	}
}

func TestCodexLocalEditJSONFileIDRefused(t *testing.T) {
	e, stub := newCodexLocalE2E(t)

	rec := e.post(t, "/v1/images/edits", `{"model":"gpt-image-2","prompt":"p","images":[{"file_id":"file-abc"}]}`, nil)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d body = %.300s, want 400", rec.Code, rec.Body.String())
	}
	requireErrorCode(t, rec.Body.String(), "images.edit_file_id_unsupported")
	if calls, _, _, _ := stub.last(); calls != 0 {
		t.Fatalf("local calls = %d, want 0", calls)
	}
}

func TestCodexLocalEditJSONBadBase64Refused(t *testing.T) {
	e, stub := newCodexLocalE2E(t)

	rec := e.post(t, "/v1/images/edits", `{"model":"gpt-image-2","prompt":"p","images":[{"image_url":"data:image/png;base64,@@@@"}]}`, nil)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d body = %.300s, want 400", rec.Code, rec.Body.String())
	}
	requireErrorCode(t, rec.Body.String(), invalidImageEditRequest)
	if calls, _, _, _ := stub.last(); calls != 0 {
		t.Fatalf("local calls = %d, want 0", calls)
	}
}

func TestCodexLocalEditJSONDropFirstStillApplies(t *testing.T) {
	e, stub := newCodexLocalE2E(t)
	enableImageEditDropFirst(t, e.srv, "map_local_img")
	stub.answer = func(body []byte, ct string) string {
		n := 1
		if got := formValues(ct, body, "n"); len(got) == 1 && got[0] == "2" {
			n = 2
		}
		return dropFirstAnswer(n)
	}

	rec := e.post(t, "/v1/images/edits", codexEditJSON(t, editJSONDataURL(editJSONPNG)), nil)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %.300s, want 200", rec.Code, rec.Body.String())
	}
	_, _, ct, sent := stub.last()
	if got := formValues(ct, sent, "n"); len(got) != 1 || got[0] != "2" {
		t.Fatalf("stub n = %q, want one 2", got)
	}
	items, _ := answerItems(t, rec.Body.Bytes())
	if strings.Join(items, ",") != "item2" {
		t.Fatalf("answer items = %v, want [item2] (data[0] dropped)", items)
	}
}

// A GitHub Copilot image row reads an edit as multipart, so a Codex JSON edit
// for it is converted too.
func TestCopilotImageEditFromJSONArrivesAsMultipart(t *testing.T) {
	e := newCopilotImagesE2E(t)
	answer, _ := copilotImageAnswer()
	e.up.setReply(replyByPath(map[string]string{routing.CopilotEndpointImagesEdits: answer}))
	body := `{"model":"` + copilotModelImage + `","prompt":"p","images":[{"image_url":"` + editJSONDataURL(editJSONPNG) + `"}]}`

	rec := e.post(t, "/v1/images/edits", body, nil)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %.300s, want 200", rec.Code, rec.Body.String())
	}
	call := onlyCall(t, e)
	ct := call.header.Get("Content-Type")
	if !strings.HasPrefix(ct, "multipart/form-data; boundary=") {
		t.Fatalf("upstream Content-Type = %q, want multipart", ct)
	}
	var image []byte
	for _, p := range readEditParts(t, call.body, ct) {
		if p.name == "image" {
			image = p.body
		}
	}
	if !bytes.Equal(image, editJSONPNG) {
		t.Fatal("upstream image part is not the decoded PNG")
	}
}

// A mapping that cannot be read leaves the allowlist verdict
// to the resolver, which refuses it as no-route; the gate does not fall back to
// judging gpt-image-2 (403 model.not_allowed).
func TestCodexImageTargetDeletedMappingForServiceTokenIsNoRoute(t *testing.T) {
	e := newOpenAISubscriptionImagesE2E(t)
	e.up.setReply(openAIImagesReply)
	local := codexImageLocalUpstream(t, e)
	setOwnerToken(t, e, func(tok *auth.Token) {
		tok.Kind = "service"
		tok.ServiceID = "svc_img"
		tok.AllowedModels = []string{"local-image"}
		tok.CodexImageTarget = "mapping:map_local_img"
	})
	if err := e.routes.DeleteMapping(context.Background(), "map_local_img"); err != nil {
		t.Fatal(err)
	}

	rec := e.post(t, "/v1/images/generations", codexImageBody, nil)

	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "routing.no_model_route") {
		t.Fatalf("status = %d body = %.200s, want 404 routing.no_model_route", rec.Code, rec.Body.String())
	}
	if local.Load() != 0 || len(e.up.requests()) != 0 {
		t.Fatal("a lapsed mapping reached an upstream")
	}
}

// The setting concerns the images endpoints only. A chat
// request that happens to name gpt-image-2 is answered the same whatever the
// token's setting is.
func TestCodexImageTargetOffDoesNotTouchOtherFlavors(t *testing.T) {
	post := func(target string) (int, string) {
		e := newOpenAISubscriptionImagesE2E(t)
		setOwnerToken(t, e, func(tok *auth.Token) { tok.CodexImageTarget = target })
		rec := e.post(t, "/v1/chat/completions", `{"model":"gpt-image-2","messages":[{"role":"user","content":"hi"}]}`, nil)
		return rec.Code, rec.Body.String()
	}
	autoCode, autoBody := post("auto")
	offCode, offBody := post("off")
	mapCode, mapBody := post("mapping:map_nowhere")
	if offCode != autoCode || offBody != autoBody || mapCode != autoCode || mapBody != autoBody {
		t.Fatalf("auto = %d %.200s; off = %d %.200s; mapping = %d %.200s; want all alike", autoCode, autoBody, offCode, offBody, mapCode, mapBody)
	}
}

// Validation never lets mapping: with an empty id be stored (the store
// reads it back as auto), but a token value the gate does see that way is no
// mapping: the request resolves by name like an auto token's.
func TestCodexImageTargetEmptyMappingIDActsAsAuto(t *testing.T) {
	e := newOpenAISubscriptionImagesE2E(t)
	e.up.setReply(openAIImagesReply)
	local := codexImageLocalUpstream(t, e)
	setOwnerToken(t, e, func(tok *auth.Token) { tok.CodexImageTarget = "mapping:" })

	rec := e.post(t, "/v1/images/generations", codexImageBody, nil)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %.200s, want 200", rec.Code, rec.Body.String())
	}
	if got := len(e.up.requests()); got != 1 || local.Load() != 0 {
		t.Fatalf("subscription calls = %d, local calls = %d; want 1 and 0", got, local.Load())
	}
}

// A Codex edit through the setting keeps the encoding it asked for; quality and
// background are the fields sd-server does not read and are dropped.
func TestCodexLocalEditJSONKeepsOutputFormat(t *testing.T) {
	e, stub := newCodexLocalE2E(t)
	body := `{"model":"gpt-image-2","prompt":"p","quality":"high","background":"opaque","size":"auto","output_format":"webp","output_compression":70,"images":[{"image_url":"` + editJSONDataURL(editJSONPNG) + `"}]}`

	rec := e.post(t, "/v1/images/edits", body, nil)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %.300s, want 200", rec.Code, rec.Body.String())
	}
	_, _, ct, sent := stub.last()
	fields := map[string]string{}
	for _, p := range readEditParts(t, sent, ct) {
		fields[p.name] = string(p.body)
	}
	if fields["output_format"] != "webp" || fields["output_compression"] != "70" {
		t.Fatalf("fields = %v, want output_format webp and output_compression 70", fields)
	}
	for _, name := range []string{"quality", "background", "size"} {
		if _, has := fields[name]; has {
			t.Errorf("stub was sent %q (%v)", name, fields)
		}
	}
}

// An OpenAI-native upstream (Copilot) reads quality and background too, so a JSON
// edit keeps them as it would a multipart one.
func TestCopilotImageEditFromJSONKeepsOutputFields(t *testing.T) {
	e := newCopilotImagesE2E(t)
	answer, _ := copilotImageAnswer()
	e.up.setReply(replyByPath(map[string]string{routing.CopilotEndpointImagesEdits: answer}))
	body := `{"model":"` + copilotModelImage + `","prompt":"p","quality":"high","background":"opaque","output_format":"webp","output_compression":70,"images":[{"image_url":"` + editJSONDataURL(editJSONPNG) + `"}]}`

	rec := e.post(t, "/v1/images/edits", body, nil)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %.300s, want 200", rec.Code, rec.Body.String())
	}
	call := onlyCall(t, e)
	fields := map[string]string{}
	for _, p := range readEditParts(t, call.body, call.header.Get("Content-Type")) {
		fields[p.name] = string(p.body)
	}
	want := map[string]string{"output_format": "webp", "output_compression": "70", "quality": "high", "background": "opaque"}
	for k, v := range want {
		if fields[k] != v {
			t.Errorf("field %s = %q, want %q (%v)", k, fields[k], v, fields)
		}
	}
}

// TestJSONEditToMultipartOutputCompressionString: a JSON string "70" is written
// as 70, not with its quotes; a number is written unchanged.
func TestJSONEditToMultipartOutputCompressionString(t *testing.T) {
	for raw, want := range map[string]string{`"70"`: "70", `70`: "70"} {
		edit := imageEditJSON{
			Model: "m", Prompt: "p", Images: []imageEditJSONRef{{ImageURL: editJSONDataURL(editJSONPNG)}},
			OutputCompression: json.RawMessage(raw),
		}
		body, ct, err := jsonEditToMultipart(edit, false)
		if err != nil {
			t.Fatal(err)
		}
		_, params, err := mime.ParseMediaType(ct)
		if err != nil {
			t.Fatal(err)
		}
		mr := multipart.NewReader(bytes.NewReader(body), params["boundary"])
		found := false
		for {
			part, err := mr.NextPart()
			if err != nil {
				break
			}
			if part.FormName() == "output_compression" {
				b, _ := io.ReadAll(part)
				found = true
				if string(b) != want {
					t.Errorf("output_compression from %s = %q, want %q", raw, b, want)
				}
			}
		}
		if !found {
			t.Errorf("output_compression from %s missing", raw)
		}
	}
}
