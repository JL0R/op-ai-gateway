// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"strings"
	"testing"
)

// editJSONPNG is a small PNG-signed payload; the gateway never decodes it.
var editJSONPNG = append([]byte("\x89PNG\r\n\x1a\n"), bytes.Repeat([]byte{7}, 32)...)

func realEditPNG(t *testing.T, side int) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewNRGBA(image.Rect(0, 0, side, side))); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func editJSONDataURL(data []byte) string {
	return "data:image/png;base64," + base64.StdEncoding.EncodeToString(data)
}

// codexEditJSON is Codex's captured edit body shape (ADR-185) around the images.
func codexEditJSON(t *testing.T, urls ...string) string {
	t.Helper()
	images := make([]map[string]string, 0, len(urls))
	for _, u := range urls {
		images = append(images, map[string]string{"image_url": u})
	}
	b, err := json.Marshal(map[string]any{
		"images": images, "prompt": "Recolor the red square to blue.", "background": "opaque",
		"model": "gpt-image-2", "quality": "auto", "size": "auto",
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestOpenAISubscriptionImageEditJSONRelay(t *testing.T) {
	e := newOpenAISubscriptionImagesE2E(t)
	e.up.setReply(openAIImagesReply)
	url := editJSONDataURL(editJSONPNG)
	body := codexEditJSON(t, url)

	rec := e.post(t, "/v1/images/edits", body, map[string]string{"Openai-Beta": "client-beta"})

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %.300s, want 200", rec.Code, rec.Body.String())
	}
	call := onlyCall(t, e)
	if call.path != "/backend-api/codex/images/edits" {
		t.Fatalf("upstream path = %q, want /backend-api/codex/images/edits", call.path)
	}
	if ct := call.header.Get("Content-Type"); ct != "application/json" {
		t.Fatalf("upstream content-type = %q, want application/json", ct)
	}
	var got imageEditJSON
	if err := json.Unmarshal(call.body, &got); err != nil {
		t.Fatalf("upstream body not JSON: %v", err)
	}
	if len(got.Images) != 1 || got.Images[0].ImageURL != url {
		t.Fatalf("upstream images = %+v, want the one data URL unchanged", got.Images)
	}
	requireJSONEqual(t, "upstream body", call.body, body)
}

func TestOpenAISubscriptionImageEditMultipartBecomesJSON(t *testing.T) {
	e := newOpenAISubscriptionImagesE2E(t)
	e.up.setReply(openAIImagesReply)
	// Real PNGs: with a mask present the gateway decodes the source for the
	// mask conversion before it ever reaches the dispatch.
	first, second := realEditPNG(t, 2), realEditPNG(t, 3)
	var maskPNG bytes.Buffer
	maskImg := image.NewNRGBA(image.Rect(0, 0, 2, 2))
	maskImg.SetNRGBA(0, 0, color.NRGBA{A: 255})
	if err := png.Encode(&maskPNG, maskImg); err != nil {
		t.Fatal(err)
	}
	mask := editPart{name: "mask", filename: "mask.png", contentType: "image/png", body: maskPNG.Bytes()}
	body, ct := buildEditMultipart(t, []editPart{
		{name: "model", body: []byte("gpt-image-2")},
		{name: "prompt", body: []byte("a cat in a hat")},
		{name: "response_format", body: []byte("b64_json")},
		{name: "size", body: []byte("1024x1024")},
		{name: "n", body: []byte("1")},
		{name: "output_format", body: []byte("webp")},
		{name: "image[]", filename: "image.png", contentType: "image/png", body: first},
		{name: "image[]", filename: "image.png", contentType: "image/png", body: second},
		mask,
	})

	rec := e.post(t, "/v1/images/edits", string(body), map[string]string{"Content-Type": ct})

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %.300s, want 200", rec.Code, rec.Body.String())
	}
	call := onlyCall(t, e)
	if call.path != "/backend-api/codex/images/edits" || call.header.Get("Content-Type") != "application/json" {
		t.Fatalf("upstream = %q %q, want the edits path as JSON", call.path, call.header.Get("Content-Type"))
	}
	var rawBody struct {
		Images []map[string]json.RawMessage `json:"images"`
	}
	if err := json.Unmarshal(call.body, &rawBody); err != nil {
		t.Fatalf("upstream body not JSON: %v", err)
	}
	for i, img := range rawBody.Images {
		if _, has := img["file_id"]; has {
			t.Errorf("upstream images[%d] carries an empty file_id key: %.200s", i, call.body)
		}
	}
	var got imageEditJSON
	if err := json.Unmarshal(call.body, &got); err != nil {
		t.Fatalf("upstream body not JSON: %v", err)
	}
	if len(got.Images) != 2 || got.Images[0].ImageURL != editJSONDataURL(first) || got.Images[1].ImageURL != editJSONDataURL(second) {
		t.Fatalf("upstream images = %+v, want one data URL per file part in order", got.Images)
	}
	if got.Model != "gpt-image-2" || got.Prompt != "a cat in a hat" || got.Size != "1024x1024" || got.N == nil || *got.N != 1 {
		t.Fatalf("upstream fields = %+v, want the text fields copied", got)
	}
	if got.OutputFormat != "webp" {
		t.Fatalf("upstream output_format = %q, want the form's webp carried over", got.OutputFormat)
	}
	if bytes.Contains(call.body, []byte("mask")) || bytes.Contains(call.body, []byte("response_format")) {
		t.Fatalf("upstream body %.300s carries a mask or a field the backend does not read", call.body)
	}
}

func TestImageEditJSONFiveLargeImages(t *testing.T) {
	big := bytes.Repeat([]byte{1}, 1_200_000)
	urls := make([]string, 5)
	for i := range urls {
		urls[i] = editJSONDataURL(append([]byte("\x89PNG\r\n\x1a\n"), big...))
	}
	t.Run("five 1.2 MB images fit", func(t *testing.T) {
		e := newOpenAISubscriptionImagesE2E(t)
		e.up.setReply(openAIImagesReply)
		rec := e.post(t, "/v1/images/edits", codexEditJSON(t, urls...), nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d body = %.300s, want 200", rec.Code, rec.Body.String())
		}
		if call := onlyCall(t, e); len(call.body) < 5*1_200_000 {
			t.Fatalf("upstream body = %d bytes, want all five images", len(call.body))
		}
	})
	t.Run("past the cap", func(t *testing.T) {
		e := newOpenAISubscriptionImagesE2E(t)
		e.srv.maxImageEditBodyBytes = 1 << 20
		rec := e.post(t, "/v1/images/edits", codexEditJSON(t, urls...), nil)
		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("status = %d, want 413", rec.Code)
		}
		requireErrorCode(t, rec.Body.String(), "request.body_too_large")
		if n := len(e.up.requests()); n != 0 {
			t.Fatalf("upstream calls = %d, want 0", n)
		}
	})
}

func TestImageEditJSONValidation(t *testing.T) {
	url := editJSONDataURL(editJSONPNG)
	cases := map[string]string{
		"missing prompt":    `{"model":"gpt-image-2","images":[{"image_url":"` + url + `"}]}`,
		"zero images":       `{"model":"gpt-image-2","prompt":"p","images":[]}`,
		"no images key":     `{"model":"gpt-image-2","prompt":"p"}`,
		"not a data URL":    `{"model":"gpt-image-2","prompt":"p","images":[{"image_url":"https://example.test/a.png"}]}`,
		"gif data URL":      `{"model":"gpt-image-2","prompt":"p","images":[{"image_url":"data:image/gif;base64,AAAA"}]}`,
		"both fields":       `{"model":"gpt-image-2","prompt":"p","images":[{"image_url":"` + url + `","file_id":"file_1"}]}`,
		"neither field":     `{"model":"gpt-image-2","prompt":"p","images":[{}]}`,
		"too many images":   `{"model":"gpt-image-2","prompt":"p","images":[` + strings.TrimSuffix(strings.Repeat(`{"file_id":"f"},`, 17), ",") + `]}`,
		"not a JSON object": `[1]`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			e := newOpenAISubscriptionImagesE2E(t)
			rec := e.post(t, "/v1/images/edits", body, nil)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d body = %.300s, want 400", rec.Code, rec.Body.String())
			}
			requireErrorCode(t, rec.Body.String(), invalidImageEditRequest)
			if n := len(e.up.requests()); n != 0 {
				t.Fatalf("upstream calls = %d, want 0", n)
			}
		})
	}
	t.Run("missing model", func(t *testing.T) {
		e := newOpenAISubscriptionImagesE2E(t)
		rec := e.post(t, "/v1/images/edits", `{"prompt":"p","images":[{"file_id":"f"}]}`, nil)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400", rec.Code)
		}
		requireErrorCode(t, rec.Body.String(), "images.model_required")
	})
}

// stream is refused on a JSON edit exactly as on a multipart one (the relay is
// buffered whatever the shape), while false and null describe what the endpoint
// already does.
func TestImageEditJSONStream(t *testing.T) {
	url := editJSONDataURL(editJSONPNG)
	base := func(stream string) string {
		return `{"model":"gpt-image-2","prompt":"p","stream":` + stream + `,"images":[{"image_url":"` + url + `"}]}`
	}
	for _, stream := range []string{"true", `"yes"`, "1"} {
		t.Run("refused "+stream, func(t *testing.T) {
			e := newOpenAISubscriptionImagesE2E(t)
			rec := e.post(t, "/v1/images/edits", base(stream), nil)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d body = %.300s, want 400", rec.Code, rec.Body.String())
			}
			requireErrorCode(t, rec.Body.String(), imagesStreamUnsupported)
			if n := len(e.up.requests()); n != 0 {
				t.Fatalf("upstream calls = %d, want 0", n)
			}
		})
	}
	for _, stream := range []string{"false", "null"} {
		t.Run("accepted "+stream, func(t *testing.T) {
			e := newOpenAISubscriptionImagesE2E(t)
			e.up.setReply(openAIImagesReply)
			rec := e.post(t, "/v1/images/edits", base(stream), nil)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d body = %.300s, want 200", rec.Code, rec.Body.String())
			}
		})
	}
}

// TestImageEditJSONRefOmitsTheUnsetKey: a ref carries exactly one of image_url
// and file_id; the other key is absent, not an empty string.
func TestImageEditJSONRefOmitsTheUnsetKey(t *testing.T) {
	b, err := json.Marshal(imageEditJSONRef{FileID: "file_1"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "image_url") {
		t.Errorf("file_id-only ref = %s, want no image_url key", b)
	}
	b, err = json.Marshal(imageEditJSONRef{ImageURL: "data:image/png;base64,AA=="})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "file_id") {
		t.Errorf("image_url-only ref = %s, want no file_id key", b)
	}
}
