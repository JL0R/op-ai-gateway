// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/usage"
	"op-ai-gateway/internal/vendorauth"
	"strings"
	"testing"
	"time"
)

// copilotModelImage is the image model of the 2026-12-13 live catalog (type
// image, endpoints /v1/images/generations and /v1/images/edits).
const copilotModelImage = "gpt-image-2.5-flare"

// copilotImageUsage is the copilot_usage of the live 1024x1024 generation:
// four token_details entries and 594 000 000 nano-AIU, i.e. USD 0.00594.
const copilotImageUsage = `{"token_details":[` +
	`{"model":"gpt-image-2.5-flare","token_type":"input","token_count":12,"batch_size":1000000,"cost_per_batch":5000},` +
	`{"model":"gpt-image-2.5-flare","token_type":"image_input","token_count":0,"batch_size":1000000,"cost_per_batch":8000},` +
	`{"model":"gpt-image-2.5-flare","token_type":"output","token_count":0,"batch_size":1000000,"cost_per_batch":10000},` +
	`{"model":"gpt-image-2.5-flare","token_type":"image_output","token_count":196,"batch_size":1000000,"cost_per_batch":3000000}` +
	`],"total_nano_aiu":594000000}`

const copilotImageUsageCost = 594000000.0 / 1e11

// copilotImageB64Len is the length of the one b64_json the live 1024x1024
// generation answered with (~866k characters, a ~0.9 MB body).
const copilotImageB64Len = 866_000

// copilotImageAnswer is the live generation answer's shape with a b64_json of
// copilotImageB64Len characters: copilot_usage comes LAST, after the large data
// array and the wire's own token usage.
func copilotImageAnswer() (body, b64 string) {
	b64 = strings.Repeat("iVBORw0KGgoAAAANSUhEUgAA", copilotImageB64Len/24+1)[:copilotImageB64Len]
	body = `{"created":1765620000,"background":"opaque","data":[{"b64_json":"` + b64 + `"}],"output_format":"png","quality":"low","size":"1024x1024",` +
		`"usage":{"input_tokens":12,"input_tokens_details":{"image_tokens":0,"text_tokens":12},"output_tokens":196,"output_tokens_details":{"image_tokens":196,"text_tokens":0},"total_tokens":208},` +
		`"copilot_usage":` + copilotImageUsage + `}`
	return body, b64
}

// newCopilotImagesE2E is newCopilotDispatchE2E with the image row beside the
// chat rows.
func newCopilotImagesE2E(t *testing.T) *copilotDispatchE2E {
	t.Helper()
	e := newCopilotDispatchE2E(t, freshCopilotTokens(), vendorauth.CopilotEndpoints{})
	ctx := context.Background()
	rows, err := e.routes.VendorAccountModels(ctx, copilotDispatchAccountID)
	if err != nil {
		t.Fatal(err)
	}
	rows = append(rows, routing.VendorAccountModel{
		AccountID: copilotDispatchAccountID, GatewayModel: copilotModelImage, UpstreamModel: copilotModelImage, APIFlavor: routing.APIFlavorOpenAI,
		Endpoints: []string{routing.CopilotEndpointImagesGenerations, routing.CopilotEndpointImagesEdits},
	})
	if err := e.routes.SetVendorAccountModels(ctx, copilotDispatchAccountID, rows); err != nil {
		t.Fatal(err)
	}
	return e
}

// assertCopilotImageRow checks the last usage row: a success on the Copilot
// account for reqPath via the same provider path, billed as one image, with
// Copilot's stated cost and no token columns (an image row is not
// token-metered, usage.ValidateBillingXOR).
func assertCopilotImageRow(t *testing.T, e *copilotDispatchE2E, reqPath string) {
	t.Helper()
	ev := lastCopilotRow(t, e, reqPath, reqPath)
	if ev.BillingUnit != usage.BillingUnitImage || ev.BillingQuantity != 1 {
		t.Fatalf("row billing = %q x %v, want %q x 1", ev.BillingUnit, ev.BillingQuantity, usage.BillingUnitImage)
	}
	if ev.VendorCostUSD == nil || *ev.VendorCostUSD != copilotImageUsageCost {
		t.Fatalf("recorded VendorCostUSD = %v, want Copilot's stated %v", ev.VendorCostUSD, copilotImageUsageCost)
	}
	if err := usage.ValidateBillingXOR(ev); err != nil {
		t.Fatalf("image row breaks the billing XOR: %v (%+v)", err, ev)
	}
}

// TestCopilotImageGenerationRelay: POST /v1/images/generations for the Copilot
// image row reaches {host}/v1/images/generations with the Copilot bearer and
// headers and the client's body; the ~0.9 MB answer reaches the client whole
// but without copilot_usage, and the row is billed as one image at Copilot's
// stated cost.
func TestCopilotImageGenerationRelay(t *testing.T) {
	e := newCopilotImagesE2E(t)
	answer, b64 := copilotImageAnswer()
	e.up.setReply(replyByPath(map[string]string{routing.CopilotEndpointImagesGenerations: answer}))
	body := `{"model":"` + copilotModelImage + `","prompt":"a lighthouse at dusk","n":1,"size":"1024x1024"}`
	rec := e.post(t, "/v1/images/generations", body, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %.300s, want 200", rec.Code, rec.Body.String())
	}
	call := onlyCall(t, e)
	assertCopilotWire(t, call, routing.CopilotEndpointImagesGenerations, copilotInitiatorUser)
	requireJSONEqual(t, "upstream body", call.body, body)
	if strings.Contains(rec.Body.String(), "copilot_usage") || strings.Contains(rec.Body.String(), "nano_aiu") {
		t.Fatal("client body carries Copilot's usage")
	}
	var got struct {
		Data []struct {
			B64JSON string `json:"b64_json"`
		} `json:"data"`
		Usage map[string]any `json:"usage"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("client body is not JSON: %v", err)
	}
	if len(got.Data) != 1 || got.Data[0].B64JSON != b64 || got.Usage["total_tokens"] != float64(208) {
		t.Fatalf("client body lost the image or the wire's usage (data %d, b64 %d chars)", len(got.Data), len(got.Data[0].B64JSON))
	}
	if want := strings.Replace(answer, `,"copilot_usage":`+copilotImageUsage, "", 1); rec.Body.String() != want {
		t.Fatal("client body is not the upstream's bytes minus copilot_usage")
	}
	assertCopilotImageRow(t, e, "/v1/images/generations")
}

// TestCopilotImageGenerationUpstreamError: a Copilot refusal of a generation
// reaches the client with its own status and error, without copilot_usage, and
// the row keeps Copilot's stated cost (nothing produced: quantity 0).
func TestCopilotImageGenerationUpstreamError(t *testing.T) {
	e := newCopilotImagesE2E(t)
	e.up.setReply(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"message":"size not supported","type":"invalid_request_error","code":"invalid_size"},"copilot_usage":`+copilotImageUsage+`}`)
	})
	rec := e.post(t, "/v1/images/generations", `{"model":"`+copilotModelImage+`","prompt":"x","size":"3x3"}`, nil)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "invalid_size") {
		t.Fatalf("status = %d body = %s, want Copilot's 400 relayed", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "copilot_usage") || strings.Contains(rec.Body.String(), "nano_aiu") {
		t.Fatalf("client body carries Copilot's usage: %s", rec.Body.String())
	}
	assertCopilotWire(t, onlyCall(t, e), routing.CopilotEndpointImagesGenerations, copilotInitiatorUser)
	ev := lastUsageEvent(t, e.srv)
	if ev.AccountID != copilotDispatchAccountID || ev.Status != "error" || ev.BillingUnit != usage.BillingUnitImage || ev.BillingQuantity != 0 {
		t.Fatalf("usage row = %+v, want an image error row on the Copilot account", ev)
	}
	if ev.VendorCostUSD == nil || *ev.VendorCostUSD != copilotImageUsageCost {
		t.Fatalf("recorded VendorCostUSD = %v, want Copilot's stated %v", ev.VendorCostUSD, copilotImageUsageCost)
	}
}

// postCopilotEdit sends a multipart edit with the owner's bearer.
func postCopilotEdit(t *testing.T, e *copilotDispatchE2E, body []byte, contentType string) *httptest.ResponseRecorder {
	t.Helper()
	return postEditRaw(t, e.srv, http.MethodPost, "/v1/images/edits", body, contentType, map[string]string{"Authorization": "Bearer " + vaOwnerSecret})
}

// TestCopilotImageEditMultipartIntact: POST /v1/images/edits for the Copilot
// image row reaches {host}/v1/images/edits with the client's multipart body
// byte for byte -- boundary, part order, binary image bytes and an OpenAI
// alpha mask included (the sd luminance conversion is for sd-server, not for an
// OpenAI-native upstream) -- under the client's own Content-Type, and the
// answer is relayed without copilot_usage and billed as one image.
func TestCopilotImageEditMultipartIntact(t *testing.T) {
	withMask := append(validEditParts(copilotModelImage)[:2],
		initPart(pngOf(t, sourceImage(8, 8))),
		maskPart(pngOf(t, openAIMask(8, 8, 4))),
	)
	for name, parts := range map[string][]editPart{"no mask": validEditParts(copilotModelImage), "openai mask": withMask} {
		t.Run(name, func(t *testing.T) {
			e := newCopilotImagesE2E(t)
			answer, _ := copilotImageAnswer()
			e.up.setReply(replyByPath(map[string]string{routing.CopilotEndpointImagesEdits: answer}))
			body, ct := buildEditMultipart(t, parts)
			rec := postCopilotEdit(t, e, body, ct)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d body = %.300s, want 200", rec.Code, rec.Body.String())
			}
			call := onlyCall(t, e)
			assertCopilotWire(t, call, routing.CopilotEndpointImagesEdits, copilotInitiatorUser)
			if !bytes.Equal(call.body, body) {
				t.Fatalf("upstream body (%d bytes) is not the client's multipart body (%d bytes)", len(call.body), len(body))
			}
			if got := call.header.Get("Content-Type"); got != ct {
				t.Fatalf("upstream Content-Type = %q, want the client's %q", got, ct)
			}
			if strings.Contains(rec.Body.String(), "copilot_usage") {
				t.Fatal("client body carries Copilot's usage")
			}
			assertCopilotImageRow(t, e, "/v1/images/edits")
		})
	}
}

// TestCopilotImageCostLimitRefuses (R19): the vendor cost gate applies to a
// Copilot image request exactly as to a Copilot chat request: once the
// account's spend -- Copilot's stated cost stored on its usage rows, no price
// table involved -- is past the account's total cap, a generation, an edit and
// a chat request are all refused with the cost limit's 429 before anything
// reaches Copilot.
func TestCopilotImageCostLimitRefuses(t *testing.T) {
	e := newCopilotImagesE2E(t)
	ctx := context.Background()
	if err := e.routes.SetVendorAccountCostLimit(ctx, routing.VendorAccountCostLimit{
		AccountID: copilotDispatchAccountID, Scope: routing.VendorCostLimitTotal, Amount: 1, Currency: "USD", Period: routing.LimitPeriodMonth, TolerancePct: 10,
	}); err != nil {
		t.Fatalf("SetVendorAccountCostLimit: %v", err)
	}
	stated := 2.0
	if err := e.srv.Usage.Record(usage.Event{
		ID: "evt_cp_stated", UserID: "usr_va_a", AccountID: copilotDispatchAccountID, Model: copilotModelGemini, ProviderModel: copilotModelGemini,
		InputTokens: 12, OutputTokens: 6, TotalTokens: 18, VendorCostUSD: &stated, CreatedAt: time.Now().UTC(), VendorWindowPct: -1,
	}); err != nil {
		t.Fatalf("Record: %v", err)
	}
	readings, err := e.srv.Portal.VendorLimitsFor(ctx, ownerBearerToken(t, e), copilotDispatchAccountID)
	if err != nil || len(readings) != 1 || readings[0].Status != portal.VendorLimitBlocked || readings[0].Spend != stated {
		t.Fatalf("VendorLimitsFor = %+v, %v; want one blocked reading of the stated 2 $", readings, err)
	}
	editBody, editCT := buildEditMultipart(t, validEditParts(copilotModelImage))
	refusals := map[string]*httptest.ResponseRecorder{
		"generation": e.post(t, "/v1/images/generations", `{"model":"`+copilotModelImage+`","prompt":"x"}`, nil),
		"edit":       postCopilotEdit(t, e, editBody, editCT),
		"chat":       e.post(t, "/v1/chat/completions", `{"model":"`+copilotModelGemini+`","messages":[{"role":"user","content":"hi"}]}`, nil),
	}
	for name, rec := range refusals {
		if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), codeLimitVendorCostExceeded) {
			t.Errorf("%s: status = %d body = %s, want the vendor cost limit's 429", name, rec.Code, rec.Body.String())
		}
	}
	if n := len(e.up.requests()); n != 0 {
		t.Fatalf("Copilot calls = %d, want 0", n)
	}
}

// ownerBearerToken is the owner's token as the gateway authenticates it.
func ownerBearerToken(t *testing.T, e *copilotDispatchE2E) auth.Token {
	t.Helper()
	tok, ok := e.srv.Tokens.(*auth.TokenStore).LookupBearer("Bearer " + vaOwnerSecret)
	if !ok {
		t.Fatal("owner bearer not found")
	}
	return tok
}

// TestCopilotImageModelsListing: /api/portal/models flags image and image_edit
// on the Copilot image row and on no chat row.
func TestCopilotImageModelsListing(t *testing.T) {
	e := newCopilotImagesE2E(t)
	rec := vaDo(t, e.srv, http.MethodGet, "/api/portal/models", vaOwnerSecret, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("/api/portal/models status = %d body = %s", rec.Code, rec.Body.String())
	}
	var listing portal.ModelsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &listing); err != nil {
		t.Fatalf("decode: %v", err)
	}
	want := map[string]bool{copilotModelImage: true, copilotModelCodex: false, copilotModelClaude: false}
	for _, m := range listing.Data {
		image, ok := want[m.ID]
		if !ok {
			continue
		}
		delete(want, m.ID)
		if m.Image != image || m.ImageEdit != image {
			t.Errorf("%s image/image_edit = %v/%v, want %v/%v", m.ID, m.Image, m.ImageEdit, image, image)
		}
	}
	if len(want) != 0 {
		t.Fatalf("/api/portal/models misses %v", want)
	}
}

// TestCopilotImageSpendAloneTripsCostLimit (R20): two real Copilot image
// generations are the account's only spend. Their stated cost shows in the
// account's cost report (as the image model's cost) and in its total limit
// reading, and once that spend is past the cap the next generation, edit and
// chat request are all refused with the cost limit's 429.
func TestCopilotImageSpendAloneTripsCostLimit(t *testing.T) {
	e := newCopilotImagesE2E(t)
	ctx := context.Background()
	answer, _ := copilotImageAnswer()
	e.up.setReply(replyByPath(map[string]string{routing.CopilotEndpointImagesGenerations: answer}))
	gen := `{"model":"` + copilotModelImage + `","prompt":"a lighthouse at dusk"}`
	for i := range 2 {
		if rec := e.post(t, "/v1/images/generations", gen, nil); rec.Code != http.StatusOK {
			t.Fatalf("generation %d: status = %d body = %.300s", i, rec.Code, rec.Body.String())
		}
	}
	spent := 2 * copilotImageUsageCost
	owner := ownerBearerToken(t, e)

	report, err := e.srv.Portal.VendorAccountCosts(ctx, owner, copilotDispatchAccountID, portal.VendorCostQuery{Period: "month", By: "model"})
	if err != nil {
		t.Fatalf("VendorAccountCosts: %v", err)
	}
	var image *portal.VendorCostBreakdownDTO
	for i := range report.Breakdown {
		if report.Breakdown[i].Key == copilotModelImage {
			image = &report.Breakdown[i]
		}
	}
	if image == nil || image.Requests != 2 || image.CostUnit != "USD" || math.Abs(image.Cost-spent) > 1e-12 || image.InputTokens != 0 || image.OutputTokens != 0 {
		t.Fatalf("cost report breakdown = %+v, want %s: 2 requests, %v USD, no tokens", report.Breakdown, copilotModelImage, spent)
	}
	var rowsCost float64
	for _, r := range report.Rows {
		rowsCost += r.Cost
	}
	if math.Abs(rowsCost-spent) > 1e-12 {
		t.Fatalf("cost report rows = %v USD, want %v", rowsCost, spent)
	}

	// A total cap of 0.01 $ (10 % tolerance: 0.011 $) is below the 0.01188 $ the
	// two images cost.
	tol := 10.0
	limits, err := e.srv.Portal.SetVendorAccountLimits(ctx, owner, copilotDispatchAccountID, portal.VendorAccountLimitsInput{
		Total: &portal.VendorCostLimitDTO{Amount: 0.01, Currency: "USD", Period: routing.LimitPeriodMonth, TolerancePct: &tol},
	})
	if err != nil {
		t.Fatalf("SetVendorAccountLimits: %v", err)
	}
	if r := limits.TotalReading; r == nil || r.Spend == nil || math.Abs(*r.Spend-spent) > 1e-12 || r.Status != string(portal.VendorLimitBlocked) {
		t.Fatalf("total reading = %+v, want the images' %v $ blocked", r, spent)
	}

	editBody, editCT := buildEditMultipart(t, validEditParts(copilotModelImage))
	refusals := map[string]*httptest.ResponseRecorder{
		"generation": e.post(t, "/v1/images/generations", gen, nil),
		"edit":       postCopilotEdit(t, e, editBody, editCT),
		"chat":       e.post(t, "/v1/chat/completions", `{"model":"`+copilotModelGemini+`","messages":[{"role":"user","content":"hi"}]}`, nil),
	}
	for name, rec := range refusals {
		if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), codeLimitVendorCostExceeded) {
			t.Errorf("%s: status = %d body = %s, want the vendor cost limit's 429", name, rec.Code, rec.Body.String())
		}
	}
	if n := len(e.up.requests()); n != 2 {
		t.Fatalf("Copilot calls = %d, want only the 2 generations before the cap", n)
	}
}

// TestCopilotImageGenerationPastHold (I1): an images answer past the 16 MiB
// hold (a large n or size) reaches the client whole but without its trailing
// copilot_usage, and its row carries Copilot's stated cost, so it counts in
// the account's vendor spend.
func TestCopilotImageGenerationPastHold(t *testing.T) {
	e := newCopilotImagesE2E(t)
	answer := copilotLargeImageAnswer(`,"copilot_usage":` + copilotImageUsage)
	e.up.setReply(replyByPath(map[string]string{routing.CopilotEndpointImagesGenerations: answer}))
	rec := e.post(t, "/v1/images/generations", `{"model":"`+copilotModelImage+`","prompt":"a lighthouse at dusk","n":2,"size":"1024x1024"}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %.300s, want 200", rec.Code, rec.Body.String())
	}
	if rec.Body.String() != copilotLargeImageAnswer("") {
		t.Fatalf("client body (%d bytes) is not the upstream's minus copilot_usage", rec.Body.Len())
	}
	ev := lastCopilotRow(t, e, "/v1/images/generations", "/v1/images/generations")
	if ev.BillingUnit != usage.BillingUnitImage || ev.BillingQuantity != 2 {
		t.Fatalf("row billing = %q x %v, want %q x 2", ev.BillingUnit, ev.BillingQuantity, usage.BillingUnitImage)
	}
	if ev.VendorCostUSD == nil || *ev.VendorCostUSD != copilotImageUsageCost {
		t.Fatalf("recorded VendorCostUSD = %v, want Copilot's stated %v", ev.VendorCostUSD, copilotImageUsageCost)
	}
	if !usage.IsVendorSpendRow(ev) {
		t.Fatalf("row %+v does not count in the vendor spend", ev)
	}
}
