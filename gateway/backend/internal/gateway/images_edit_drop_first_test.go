// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/capture"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/usage"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// enableImageEditDropFirst turns the drop-first switch on for mappingID.
func enableImageEditDropFirst(t *testing.T, srv *Server, mappingID string) {
	t.Helper()
	ctx := context.Background()
	m, err := srv.Routes.MappingByID(ctx, mappingID)
	if err != nil {
		t.Fatalf("MappingByID(%s): %v", mappingID, err)
	}
	m.ImageEditDropFirst = true
	if err := srv.Routes.UpdateMapping(ctx, m); err != nil {
		t.Fatalf("UpdateMapping(%s): %v", mappingID, err)
	}
}

// dropFirstAnswer is an sd-server edit answer with items data items, item i
// (1-based) carrying the b64_json "item<i>"; item1 plays the source image the
// affected build puts first.
func dropFirstAnswer(items int) string {
	parts := make([]string, items)
	for i := range parts {
		parts[i] = fmt.Sprintf(`{"b64_json":"item%d"}`, i+1)
	}
	return `{"created":1765620000,"data":[` + strings.Join(parts, ",") + `],"output_format":"png"}`
}

// batchUpstream is a stub sd-server for the drop-first tests. By default it
// answers as many items as the form's n asks for (1 when there is none, the way
// sd-server defaults it); fixedBody, when set, is answered instead.
type batchUpstream struct {
	mu          sync.Mutex
	calls       int
	contentType string
	body        []byte
	status      int
	fixedBody   string
	// short makes the stub declare a longer body than it writes, so the gateway's
	// read breaks off mid-body.
	short bool
}

func (u *batchUpstream) received() (calls int, contentType string, body []byte) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.calls, u.contentType, append([]byte(nil), u.body...)
}

func newBatchUpstream(t *testing.T, u *batchUpstream) *httptest.Server {
	t.Helper()
	if u.status == 0 {
		u.status = http.StatusOK
	}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		u.mu.Lock()
		u.calls++
		u.contentType, u.body = r.Header.Get("Content-Type"), b
		u.mu.Unlock()
		answer := u.fixedBody
		if answer == "" {
			n := 1
			if v, err := strconv.Atoi(strings.TrimSpace(formValue(r.Header.Get("Content-Type"), b, "n"))); err == nil {
				n = v
			}
			answer = dropFirstAnswer(n)
		}
		w.Header().Set("Content-Type", "application/json")
		if u.short {
			w.Header().Set("Content-Length", strconv.Itoa(len(answer)+100))
		}
		w.WriteHeader(u.status)
		_, _ = w.Write([]byte(answer))
	}))
	t.Cleanup(up.Close)
	return up
}

// formValue returns the value of the first field name in a multipart body, ""
// when there is none.
func formValue(contentType string, body []byte, name string) string {
	values := formValues(contentType, body, name)
	if len(values) == 0 {
		return ""
	}
	return values[0]
}

// formValues returns every value of field name in a multipart body, in order.
func formValues(contentType string, body []byte, name string) []string {
	_, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		return nil
	}
	mr := multipart.NewReader(bytes.NewReader(body), params["boundary"])
	var out []string
	for {
		p, err := mr.NextPart()
		if err != nil {
			return out
		}
		b, _ := io.ReadAll(p)
		if p.FormName() == name {
			out = append(out, string(b))
		}
	}
}

// answerItems decodes the client's answer: its data items' b64_json values and
// its other top-level fields' raw bytes.
func answerItems(t *testing.T, body []byte) (items []string, rest map[string]string) {
	t.Helper()
	var top map[string]json.RawMessage
	if err := json.Unmarshal(body, &top); err != nil {
		t.Fatalf("answer is not a JSON object: %v; body = %.300s", err, body)
	}
	var data []struct {
		B64 string `json:"b64_json"`
	}
	if err := json.Unmarshal(top["data"], &data); err != nil {
		t.Fatalf("answer data: %v; body = %.300s", err, body)
	}
	for _, d := range data {
		items = append(items, d.B64)
	}
	rest = map[string]string{}
	for k, v := range top {
		if k != "data" {
			rest[k] = string(v)
		}
	}
	return items, rest
}

func itemRange(from, to int) []string {
	var out []string
	for i := from; i <= to; i++ {
		out = append(out, fmt.Sprintf("item%d", i))
	}
	return out
}

// With the switch off nothing changes: the form reaches the upstream byte for
// byte, n included, and the answer comes back whole.
func TestImagesEditDropFirstOffRelaysVerbatim(t *testing.T) {
	u := &batchUpstream{}
	srv := newImageCapableTestServer(t, newBatchUpstream(t, u).URL)
	body, ct := buildEditMultipart(t, append(validEditParts("sd-turbo"), editPart{name: "n", body: []byte("3")}))

	rec := postEditRaw(t, srv, http.MethodPost, "/v1/images/edits", body, ct, map[string]string{"Authorization": "Bearer dev-secret"})

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body = %s", rec.Code, rec.Body.String())
	}
	_, upstreamCT, upstreamBody := u.received()
	if upstreamCT != ct || !bytes.Equal(upstreamBody, body) {
		t.Fatal("with the switch off the form must reach the upstream verbatim")
	}
	if rec.Body.String() != dropFirstAnswer(3) {
		t.Fatalf("answer = %s, want the upstream's unchanged", rec.Body.String())
	}
	if ev := lastUsageEvent(t, srv); ev.BillingQuantity != 3 {
		t.Fatalf("BillingQuantity = %v, want 3", ev.BillingQuantity)
	}
}

// With the switch on, the upstream is asked for one image more (capped at
// sd-server's batch maximum) and the client gets the answer without its first
// item; the other top-level fields keep their bytes, the rest of the form is
// unchanged, and the row bills what was delivered.
func TestImagesEditDropFirstAsksForOneMoreAndDropsTheFirst(t *testing.T) {
	cases := []struct {
		name      string
		n         *string
		wantSentN string
		wantItems []string
	}{
		{"n absent", nil, "2", itemRange(2, 2)},
		{"n=1", strPtr("1"), "2", itemRange(2, 2)},
		{"n=3", strPtr("3"), "4", itemRange(2, 4)},
		{"n=7", strPtr(" 7\r\n"), "8", itemRange(2, 8)},
		{"n=8", strPtr("8"), "8", itemRange(2, 8)},
		{"n=12", strPtr("12"), "8", itemRange(2, 8)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			u := &batchUpstream{}
			srv := newImageCapableTestServer(t, newBatchUpstream(t, u).URL)
			enableImageEditDropFirst(t, srv, "route-sd-turbo")
			parts := validEditParts("sd-turbo")
			if tc.n != nil {
				parts = append(parts, editPart{name: "n", body: []byte(*tc.n)})
			}

			rec := postImageEdit(t, srv, parts)

			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body = %s", rec.Code, rec.Body.String())
			}
			calls, upstreamCT, upstreamBody := u.received()
			if calls != 1 {
				t.Fatalf("upstream calls = %d, want 1", calls)
			}
			if got := formValues(upstreamCT, upstreamBody, "n"); len(got) != 1 || got[0] != tc.wantSentN {
				t.Fatalf("upstream n fields = %q, want exactly one %q", got, tc.wantSentN)
			}
			sent := readEditParts(t, upstreamBody, upstreamCT)
			if got := modelFieldOf(t, upstreamBody, upstreamCT); got != "sd-turbo" {
				t.Fatalf("upstream model = %q, want sd-turbo", got)
			}
			for _, p := range sent {
				switch p.name {
				case "prompt":
					if string(p.body) != "a cat in a hat" {
						t.Fatalf("upstream prompt = %q, want the client's", p.body)
					}
				case "image":
					if !bytes.Equal(p.body, editTestPNG) || p.filename != "cat.png" || p.contentType != "image/png" {
						t.Fatal("upstream image part differs from the client's")
					}
				}
			}
			items, rest := answerItems(t, rec.Body.Bytes())
			if strings.Join(items, ",") != strings.Join(tc.wantItems, ",") {
				t.Fatalf("answer items = %v, want %v", items, tc.wantItems)
			}
			if rest["created"] != "1765620000" || rest["output_format"] != `"png"` || len(rest) != 2 {
				t.Fatalf("answer's other fields = %v, want created and output_format unchanged", rest)
			}
			if got := rec.Header().Get("Content-Length"); got != strconv.Itoa(rec.Body.Len()) {
				t.Fatalf("Content-Length = %q, want %d", got, rec.Body.Len())
			}
			ev := lastUsageEvent(t, srv)
			if ev.Status != "success" || ev.BillingUnit != usage.BillingUnitImage || ev.BillingQuantity != float64(len(tc.wantItems)) {
				t.Fatalf("usage row = status %q unit %q quantity %v, want success, image, %d", ev.Status, ev.BillingUnit, ev.BillingQuantity, len(tc.wantItems))
			}
			if ev.ProviderPath != "/v1/images/edits" {
				t.Fatalf("usage ProviderPath = %q, want /v1/images/edits", ev.ProviderPath)
			}
		})
	}
}

// An n the workaround cannot work with is the upstream's to answer: the form is
// relayed verbatim and the answer comes back whole.
func TestImagesEditDropFirstLeavesAnUnusableNAlone(t *testing.T) {
	cases := map[string][]editPart{
		"not a number": {{name: "n", body: []byte("abc")}},
		"zero":         {{name: "n", body: []byte("0")}},
		"negative":     {{name: "n", body: []byte("-2")}},
		"empty":        {{name: "n", body: []byte("")}},
		"fraction":     {{name: "n", body: []byte("1.5")}},
		"overlong":     {{name: "n", body: []byte(strings.Repeat(" ", maxImageEditNFieldBytes) + "2")}},
		"repeated":     {{name: "n", body: []byte("2")}, {name: "n", body: []byte("2")}},
	}
	for name, extra := range cases {
		t.Run(name, func(t *testing.T) {
			u := &batchUpstream{fixedBody: dropFirstAnswer(3)}
			srv := newImageCapableTestServer(t, newBatchUpstream(t, u).URL)
			enableImageEditDropFirst(t, srv, "route-sd-turbo")
			body, ct := buildEditMultipart(t, append(validEditParts("sd-turbo"), extra...))

			rec := postEditRaw(t, srv, http.MethodPost, "/v1/images/edits", body, ct, map[string]string{"Authorization": "Bearer dev-secret"})

			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body = %s", rec.Code, rec.Body.String())
			}
			_, upstreamCT, upstreamBody := u.received()
			if upstreamCT != ct || !bytes.Equal(upstreamBody, body) {
				t.Fatal("an unusable n must leave the form verbatim")
			}
			if rec.Body.String() != dropFirstAnswer(3) {
				t.Fatalf("answer = %s, want the upstream's unchanged", rec.Body.String())
			}
		})
	}
}

// An answer the workaround cannot drop from -- one item, an empty data array, no
// data array, no JSON object -- goes out exactly as it came; the row bills what
// it delivered.
func TestImagesEditDropFirstPassesAnAnswerItCannotDropFromThrough(t *testing.T) {
	cases := []struct {
		name     string
		answer   string
		quantity float64
	}{
		{"one item", dropFirstAnswer(1), 1},
		{"empty data", `{"created":1,"data":[]}`, 0},
		{"data not an array", `{"created":1,"data":{"b64_json":"x"}}`, 1},
		{"not JSON", `not json at all`, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			u := &batchUpstream{fixedBody: tc.answer}
			srv := newImageCapableTestServer(t, newBatchUpstream(t, u).URL)
			enableImageEditDropFirst(t, srv, "route-sd-turbo")

			rec := postImageEdit(t, srv, validEditParts("sd-turbo"))

			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body = %s", rec.Code, rec.Body.String())
			}
			_, upstreamCT, upstreamBody := u.received()
			if got := formValue(upstreamCT, upstreamBody, "n"); got != "2" {
				t.Fatalf("upstream n = %q, want 2", got)
			}
			if rec.Body.String() != tc.answer {
				t.Fatalf("answer = %s, want the upstream's %s unchanged", rec.Body.String(), tc.answer)
			}
			ev := lastUsageEvent(t, srv)
			if ev.Status != "success" || ev.BillingQuantity != tc.quantity {
				t.Fatalf("usage row = status %q quantity %v, want success, %v", ev.Status, ev.BillingQuantity, tc.quantity)
			}
		})
	}
}

// A non-2xx answer keeps the images error normalisation.
func TestImagesEditDropFirstUpstreamErrorIsNormalised(t *testing.T) {
	u := &batchUpstream{status: http.StatusInternalServerError, fixedBody: `{"error":"out of memory"}`}
	srv := newImageCapableTestServer(t, newBatchUpstream(t, u).URL)
	enableImageEditDropFirst(t, srv, "route-sd-turbo")

	rec := postImageEdit(t, srv, validEditParts("sd-turbo"))

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want the upstream's 500; body = %s", rec.Code, rec.Body.String())
	}
	requireErrorCode(t, rec.Body.String(), imagesUpstreamErrorCode)
	ev := lastUsageEvent(t, srv)
	if ev.Status != "error" || ev.ErrorCode != "upstream.500" || ev.BillingUnit != usage.BillingUnitImage || ev.BillingQuantity != 0 {
		t.Fatalf("usage row = status %q code %q unit %q quantity %v, want an unbilled upstream.500 image row", ev.Status, ev.ErrorCode, ev.BillingUnit, ev.BillingQuantity)
	}
}

// A 2xx answer past the read bound, or one that breaks off, is not delivered in
// part: the gateway answers 502 images.upstream_error and bills nothing.
func TestImagesEditDropFirstRefusesAnAnswerItCannotReadWhole(t *testing.T) {
	cases := []struct {
		name     string
		upstream *batchUpstream
		limit    int64
		wantCode string
	}{
		{"past the bound", &batchUpstream{}, 16, imagesUpstreamErrorCode},
		{"broken off", &batchUpstream{short: true}, 0, "provider.stream_copy_error"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newImageCapableTestServer(t, newBatchUpstream(t, tc.upstream).URL)
			srv.imageEditResponseBytes = tc.limit
			enableImageEditDropFirst(t, srv, "route-sd-turbo")

			rec := postImageEdit(t, srv, validEditParts("sd-turbo"))

			if rec.Code != http.StatusBadGateway {
				t.Fatalf("status = %d, want 502; body = %s", rec.Code, rec.Body.String())
			}
			requireErrorCode(t, rec.Body.String(), imagesUpstreamErrorCode)
			if strings.Contains(rec.Body.String(), "item") {
				t.Fatalf("answer = %s, must carry nothing of the upstream's body", rec.Body.String())
			}
			ev := lastUsageEvent(t, srv)
			if ev.Status != "error" || ev.ErrorCode != tc.wantCode || ev.HTTPStatus != http.StatusBadGateway || ev.BillingUnit != usage.BillingUnitImage || ev.BillingQuantity != 0 {
				t.Fatalf("usage row = status %q code %q http %d unit %q quantity %v, want an unbilled %s 502 image row", ev.Status, ev.ErrorCode, ev.HTTPStatus, ev.BillingUnit, ev.BillingQuantity, tc.wantCode)
			}
		})
	}
}

// A generation is never touched by the edit workaround.
func TestImagesGenerationIgnoresTheDropFirstSwitch(t *testing.T) {
	u := &batchUpstream{fixedBody: dropFirstAnswer(2)}
	srv := newImageCapableTestServer(t, newBatchUpstream(t, u).URL)
	enableImageEditDropFirst(t, srv, "route-sd-turbo")

	rec := postImages(t, srv, `{"model":"sd-turbo","prompt":"a cat","n":2}`)

	if rec.Code != http.StatusOK || rec.Body.String() != dropFirstAnswer(2) {
		t.Fatalf("status = %d body = %s, want the upstream's two items unchanged", rec.Code, rec.Body.String())
	}
	_, _, upstreamBody := u.received()
	if !strings.Contains(string(upstreamBody), `"n":2`) {
		t.Fatalf("upstream body = %s, want the client's n", upstreamBody)
	}
}

// The capture records the client's own request (no n field added) and the body
// actually written (without the dropped item).
func TestImagesEditDropFirstCaptureRecordsTheWrittenBody(t *testing.T) {
	u := &batchUpstream{}
	srv := newImageCapableTestServer(t, newBatchUpstream(t, u).URL)
	enableImageEditDropFirst(t, srv, "route-sd-turbo")
	cipher, err := capture.New(testCaptureKey)
	if err != nil {
		t.Fatalf("capture.New: %v", err)
	}
	cs := &fakeCaptureStore{}
	srv.Captures, srv.Cipher = cs, cipher
	srv.Tokens.(*auth.TokenStore).AddPlainToken(auth.Token{
		ID: "tok_cap", UserID: "usr_dev", Name: "Capture Token", Active: true,
		Scopes: []string{"gateway:use"}, LogCommunication: true,
	}, "cap-secret")
	body, ct := buildEditMultipart(t, validEditParts("sd-turbo"))

	rec := postEditRaw(t, srv, http.MethodPost, "/v1/images/edits", body, ct, map[string]string{"Authorization": "Bearer cap-secret"})

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body = %s", rec.Code, rec.Body.String())
	}
	if items, _ := answerItems(t, rec.Body.Bytes()); len(items) != 1 || items[0] != "item2" {
		t.Fatalf("answer items = %v, want [item2]", items)
	}
	saved, ok := cs.last()
	if !ok {
		t.Fatal("no capture saved")
	}
	env := decryptCapture(t, saved.Blob)
	doc := decodeCapturedMultipart(t, env.ReqBody)
	for _, p := range doc.Parts {
		if p.Name == "n" {
			t.Fatalf("captured request = %q, want the CLIENT's form, which has no n field", env.ReqBody)
		}
	}
	if len(doc.Parts) != 3 {
		t.Fatalf("captured request has %d parts, want the client's 3", len(doc.Parts))
	}
	if env.RespBody != rec.Body.String() {
		t.Fatalf("captured response = %s, want the written %s", env.RespBody, rec.Body.String())
	}
}

// Whether a target qualifies: a self-hosted, non-omni target whose mapping has
// the switch on. A vendor or sglang_omni target never does, whatever its route
// id names, and a mapping that cannot be read does not either.
func TestImageEditDropFirstEnabled(t *testing.T) {
	srv := newImageCapableTestServer(t, "http://127.0.0.1:1")
	enableImageEditDropFirst(t, srv, "route-sd-turbo")
	ctx := context.Background()
	omni := routing.Target{RouteID: "route-sd-turbo", Provider: routing.ProviderServerAgent, LiveProgressSpecType: string(routing.RuntimeSpecTypeSGLangOmni)}
	cases := []struct {
		name   string
		target routing.Target
		want   bool
	}{
		{"flagged self-hosted", routing.Target{RouteID: "route-sd-turbo", Provider: routing.ProviderVLLM}, true},
		{"flagged agent child", routing.Target{RouteID: "route-sd-turbo", Provider: routing.ProviderServerAgent}, true},
		{"copilot", routing.Target{RouteID: "route-sd-turbo", Vendor: routing.VendorGitHubCopilot}, false},
		{"sglang_omni", omni, false},
		{"switch off", routing.Target{RouteID: "route-1", Provider: routing.ProviderVLLM}, false},
		{"unknown mapping", routing.Target{RouteID: "route-missing", Provider: routing.ProviderVLLM}, false},
		{"no route id", routing.Target{Provider: routing.ProviderVLLM}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := srv.imageEditDropFirstEnabled(ctx, tc.target); got != tc.want {
				t.Fatalf("imageEditDropFirstEnabled = %v, want %v", got, tc.want)
			}
		})
	}
	if (&Server{}).imageEditDropFirstEnabled(ctx, routing.Target{RouteID: "route-sd-turbo"}) {
		t.Fatal("a Server without a routing store must not apply the workaround")
	}
}

func TestImageEditDropFirstN(t *testing.T) {
	cases := []struct {
		name      string
		form      imageEditForm
		enabled   bool
		wantSendN int
		wantApply bool
	}{
		{"disabled", imageEditForm{}, false, 0, false},
		{"absent", imageEditForm{}, true, 2, true},
		{"one", imageEditForm{n: "1", nParts: 1}, true, 2, true},
		{"three", imageEditForm{n: "3", nParts: 1}, true, 4, true},
		{"whitespace", imageEditForm{n: " \t5\n", nParts: 1}, true, 6, true},
		{"seven", imageEditForm{n: "7", nParts: 1}, true, 8, true},
		{"eight", imageEditForm{n: "8", nParts: 1}, true, 8, true},
		{"huge", imageEditForm{n: "9223372036854775807", nParts: 1}, true, 8, true},
		{"overflow", imageEditForm{n: "99999999999999999999", nParts: 1}, true, 0, false},
		{"zero", imageEditForm{n: "0", nParts: 1}, true, 0, false},
		{"negative", imageEditForm{n: "-1", nParts: 1}, true, 0, false},
		{"empty", imageEditForm{n: "", nParts: 1}, true, 0, false},
		{"text", imageEditForm{n: "two", nParts: 1}, true, 0, false},
		{"hex", imageEditForm{n: "0x2", nParts: 1}, true, 0, false},
		{"repeated", imageEditForm{n: "2", nParts: 2}, true, 0, false},
		{"overlong", imageEditForm{n: strings.Repeat("0", maxImageEditNFieldBytes) + "2", nParts: 1}, true, 0, false},
		{"disabled with n", imageEditForm{n: "3", nParts: 1}, false, 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, sendN, apply := imageEditDropFirstN(tc.form, tc.enabled)
			if sendN != tc.wantSendN || apply != tc.wantApply {
				t.Fatalf("imageEditDropFirstN = (%d, %v), want (%d, %v)", sendN, apply, tc.wantSendN, tc.wantApply)
			}
		})
	}
}

// The parse records n without refusing anything it would have relayed before.
func TestParseImageEditFormRecordsN(t *testing.T) {
	cases := []struct {
		name       string
		extra      []editPart
		wantN      string
		wantNParts int
	}{
		{"absent", nil, "", 0},
		{"one", []editPart{{name: "n", body: []byte(" 3 ")}}, " 3 ", 1},
		{"repeated", []editPart{{name: "n", body: []byte("1")}, {name: "n", body: []byte("2")}}, "2", 2},
		{"overlong is kept bounded", []editPart{{name: "n", body: bytes.Repeat([]byte("9"), 4096)}}, strings.Repeat("9", maxImageEditNFieldBytes+1), 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body, ct := buildEditMultipart(t, append(validEditParts("sd-turbo"), tc.extra...))
			form, err := parseImageEditForm(ct, body)
			if err != nil {
				t.Fatalf("parseImageEditForm: %v", err)
			}
			if form.n != tc.wantN || form.nParts != tc.wantNParts {
				t.Fatalf("form n = %q (%d parts), want %q (%d parts)", form.n, form.nParts, tc.wantN, tc.wantNParts)
			}
		})
	}
}

func TestDropFirstImageEditItem(t *testing.T) {
	cases := []struct {
		name        string
		body        string
		want        string
		wantItems   int
		wantDropped bool
	}{
		{"drops the first", `{"created":1,"data":[{"b64_json":"a"},{"b64_json":"b"},{"b64_json":"c"}]}`, `{"data":[{"b64_json":"b"},{"b64_json":"c"}],"created":1}`, 3, true},
		{"keeps every other field's bytes", `{"z":{"x" : [1, 2]},"data":[1,{"b64_json":"b"}],"a":"<&>"}`, `{"data":[{"b64_json":"b"}],"a":"<&>","z":{"x" : [1, 2]}}`, 2, true},
		{"one item", `{"data":[{"b64_json":"a"}]}`, `{"data":[{"b64_json":"a"}]}`, 1, false},
		{"empty", `{"data":[]}`, `{"data":[]}`, 0, false},
		{"null data", `{"data":null}`, `{"data":null}`, -1, false},
		{"no data", `{"created":1}`, `{"created":1}`, -1, false},
		{"data not an array", `{"data":"x"}`, `{"data":"x"}`, -1, false},
		{"array", `[1,2]`, `[1,2]`, -1, false},
		{"null", `null`, `null`, -1, false},
		{"not JSON", `oops`, `oops`, -1, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, items, dropped := dropFirstImageEditItem([]byte(tc.body))
			if string(out) != tc.want || items != tc.wantItems || dropped != tc.wantDropped {
				t.Fatalf("dropFirstImageEditItem = (%s, %d, %v), want (%s, %d, %v)", out, items, dropped, tc.want, tc.wantItems, tc.wantDropped)
			}
			if dropped && !json.Valid(out) {
				t.Fatalf("rewritten body is not valid JSON: %s", out)
			}
		})
	}
}

// The rebuild replaces the n field's value in place, and appends one to a form
// that had none.
func TestRebuildImageEditBodySetsN(t *testing.T) {
	t.Run("replaces", func(t *testing.T) {
		body, ct := buildEditMultipart(t, append(validEditParts("sd-turbo"), editPart{name: "n", body: []byte("3")}, editPart{name: "size", body: []byte("512x512")}))
		form, err := parseImageEditForm(ct, body)
		if err != nil {
			t.Fatal(err)
		}
		out, outCT, err := rebuildImageEditBody(body, form.boundary, imageEditRebuild{n: "4"})
		if err != nil {
			t.Fatal(err)
		}
		parts := readEditParts(t, out, outCT)
		var names []string
		for _, p := range parts {
			names = append(names, p.name)
		}
		if strings.Join(names, ",") != "model,prompt,image,n,size" {
			t.Fatalf("rebuilt parts = %v, want the client's order", names)
		}
		if got := formValues(outCT, out, "n"); len(got) != 1 || got[0] != "4" {
			t.Fatalf("rebuilt n = %q, want one 4", got)
		}
	})
	t.Run("appends", func(t *testing.T) {
		body, ct := buildEditMultipart(t, validEditParts("sd-turbo"))
		form, err := parseImageEditForm(ct, body)
		if err != nil {
			t.Fatal(err)
		}
		out, outCT, err := rebuildImageEditBody(body, form.boundary, imageEditRebuild{n: "2"})
		if err != nil {
			t.Fatal(err)
		}
		if got := formValues(outCT, out, "n"); len(got) != 1 || got[0] != "2" {
			t.Fatalf("rebuilt n = %q, want one 2", got)
		}
	})
}
