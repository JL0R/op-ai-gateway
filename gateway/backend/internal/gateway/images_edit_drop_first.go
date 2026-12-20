// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"op-ai-gateway/internal/apierror"
	"op-ai-gateway/internal/provider"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/usage"
	"slices"
	"strconv"
	"strings"
)

// The drop-first workaround. The stable-diffusion.cpp sd-server build
// sd-master-88411ef answers POST /v1/images/edits with the source image, in poor
// quality, as the FIRST data item; only the items after it are edits. An operator
// who runs that build turns the mapping's ImageEditDropFirst on, and an edit routed
// to it then asks for one image more than the client did and drops the first item
// of the answer. The switch is per mapping because no gateway signal tells an
// affected build from a fixed one.
//
// It applies only to an edit (never to a generation), to a self-hosted target
// (not GitHub Copilot, not sglang_omni), and to a client n that is absent or a
// base-10 integer >= 1; any other n reaches the upstream as the client sent it,
// for the upstream to answer. It never fails a request on its own: a mapping that
// cannot be read, or an answer that does not have the expected shape, leaves the
// request as it would have been without it.

// imageEditMaxBatch is sd-server's largest batch_count: the most images one edit
// can ask it for. The workaround asks for min(n+1, imageEditMaxBatch), so a client
// n of 8 or more is answered with 7 images.
const imageEditMaxBatch = 8

// maxImageEditNFieldBytes bounds how much of the client's n field the form parse
// keeps (readNField). An n longer than this is no usable count and keeps the
// workaround from applying; it is relayed as sent all the same.
const maxImageEditNFieldBytes = 64

// imageEditDropFirstMaxResponseBytes bounds the read of a 2xx edit answer the
// workaround rewrites (relayImageEditDropFirst): the answer has to be read whole
// before the first item can be dropped, and nothing about the upstream bounds it.
// It must hold the largest answer the workaround can ask for: imageEditMaxBatch
// images at sd-server's largest size, 4096 x 4096 (its capabilities document caps
// the edge, see maxImageEditMaskPixels), as base64 PNG. sd-server's images are
// 8-bit RGB, so one PNG that does not compress at all is about 48 MiB (the
// 50,331,648 pixel bytes plus one filter byte per row and zlib framing) and its
// base64 64 MiB; eight are 512 MiB. The cap adds 64 MiB for the JSON around them.
// An answer past it is refused as an upstream error, never truncated.
//
// The cap is a bound, not an allocation: an ordinary answer (eight 1024 x 1024
// PNGs are a few tens of MiB of base64) costs its own size, and the rewrite holds
// a few copies of it at once (the read, the parsed fields, the written body), per
// in-flight request.
const imageEditDropFirstMaxResponseBytes = 576 << 20

// imageEditDropFirst is what relayImageEdit hands proxyNative when the workaround
// applies (nativeRelay.dropFirstImage): the n the client asked for (1 when it sent
// none) and the n the rebuilt form asked the upstream for, both for the log line.
type imageEditDropFirst struct {
	requestedN int
	sentN      int
}

// requestedN is the number of images the client asked for, and whether it is one
// the workaround can work with: 1 for a form without an n field, the value of a
// single n field that is a base-10 integer >= 1 (surrounding whitespace trimmed),
// and false for anything else -- a repeated n, an overlong one, a non-integer, zero
// or a negative number.
func (f imageEditForm) requestedN() (int, bool) {
	if f.nParts == 0 {
		return 1, true
	}
	if f.nParts > 1 || len(f.n) > maxImageEditNFieldBytes {
		return 0, false
	}
	k, err := strconv.Atoi(strings.TrimSpace(f.n))
	if err != nil || k < 1 {
		return 0, false
	}
	return k, true
}

// imageEditDropFirstN decides the workaround for one edit: enabled says whether
// its target qualifies (imageEditDropFirstEnabled), and the form's n decides the
// rest (requestedN). When it applies, sendN is the n the rebuilt form carries:
// one more than the client asked for, at most imageEditMaxBatch.
func imageEditDropFirstN(form imageEditForm, enabled bool) (sendN int, apply bool) {
	if !enabled {
		return 0, false
	}
	k, ok := form.requestedN()
	if !ok {
		return 0, false
	}
	if k >= imageEditMaxBatch {
		return imageEditMaxBatch, true
	}
	return k + 1, true
}

// imageEditDropFirstEnabled reports whether target qualifies for the workaround: a
// self-hosted target (no vendor, not sglang_omni) whose mapping has
// ImageEditDropFirst on. The mapping is read live, so an operator's change applies
// to the next edit. A mapping that cannot be read is logged at Warn and answers
// false: the workaround never fails a request on its own.
func (s *Server) imageEditDropFirstEnabled(ctx context.Context, target routing.Target) bool {
	if target.Vendor != "" || isSGLangOmniTarget(target) || s.Routes == nil || target.RouteID == "" {
		return false
	}
	mapping, err := s.Routes.MappingByID(ctx, target.RouteID)
	if err != nil {
		slog.Warn("image edit: reading the mapping's drop-first switch failed; relaying without the workaround",
			"mapping", target.RouteID, "err", err)
		return false
	}
	return mapping.ImageEditDropFirst
}

// dropFirstImageEditItem removes the first item of body's data array when the
// array has two items or more. Every other top-level field is kept with its value's
// bytes as the upstream wrote them (the keys are written in sorted order, which
// JSON does not make significant), and so is every remaining data item. items is
// the length of the upstream's data array, -1 when body is not a JSON object with
// a data array; dropped says whether out differs from body. A body it does not
// change is returned as it came.
func dropFirstImageEditItem(body []byte) (out []byte, items int, dropped bool) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(body, &top); err != nil || top == nil {
		return body, -1, false
	}
	raw, ok := top["data"]
	if !ok {
		return body, -1, false
	}
	var data []json.RawMessage
	if err := json.Unmarshal(raw, &data); err != nil || data == nil {
		return body, -1, false
	}
	if len(data) < 2 {
		return body, len(data), false
	}
	delete(top, "data")
	var buf bytes.Buffer
	buf.Grow(len(body))
	buf.WriteString(`{"data":[`)
	for i, item := range data[1:] {
		if i > 0 {
			buf.WriteByte(',')
		}
		buf.Write(item)
	}
	buf.WriteByte(']')
	keys := make([]string, 0, len(top))
	for k := range top {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		// Marshal cannot fail on a string.
		name, _ := json.Marshal(k)
		buf.WriteByte(',')
		buf.Write(name)
		buf.WriteByte(':')
		buf.Write(top[k])
	}
	buf.WriteByte('}')
	return buf.Bytes(), len(data), true
}

// imageEditResponseLimit is the read cap of relayImageEditDropFirst in force:
// imageEditDropFirstMaxResponseBytes, unless a test lowered it.
func (s *Server) imageEditResponseLimit() int64 {
	if s.imageEditResponseBytes > 0 {
		return s.imageEditResponseBytes
	}
	return imageEditDropFirstMaxResponseBytes
}

// imageEditCountChunk is the slice size relayImageEditDropFirst feeds the images
// counter with, so the counter's own window copy stays small however large the
// written body is.
const imageEditCountChunk = 64 << 10

// relayImageEditDropFirst finishes an edit whose upstream answered 2xx while the
// drop-first workaround applies (nativeRelay.dropFirstImage). Like
// relayTranscriptionResponse it is read, decide, write:
//
//  1. The body is read up to s.imageEditResponseLimit() through
//     io.LimitReader(limit+1), so exceeding the bound is detected rather than cut.
//     A body past it, or one that breaks off, is answered with the gateway's 502
//     images.upstream_error (failImageEditDropFirst) and nothing of it is written.
//  2. A JSON object whose data array has two items or more loses data[0]
//     (dropFirstImageEditItem); any other body goes out unchanged -- the workaround
//     never answers an empty result.
//  3. The result goes out under the upstream's status and Content-Type, and the row
//     is recorded the way the copier's success path records an images answer:
//     BillingQuantity from the images counter over the bytes actually written (the
//     delivered items; 0, logged at Error, when none can be counted), the capture
//     with the client's own request and the body written.
func (s *Server) relayImageEditDropFirst(w http.ResponseWriter, r *http.Request, ex nativeExchange, resp *provider.ProxyResponse, rel nativeRelay) {
	limit := s.imageEditResponseLimit()
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	switch {
	case readErr != nil:
		// The classification (client gone, copy error) the streaming path gives a
		// body that breaks off; an edit never arms the idle watchdog.
		_, errorCode := s.nativeTerminalStatus(r, resp.StatusCode, ex.req, ex.serverName, false, readErr, ex.start)
		s.failImageEditDropFirst(w, r, ex, errorCode, "the image upstream's response could not be read in full")
		return
	case int64(len(body)) > limit:
		slog.Error("image edit upstream response exceeds the buffer bound; refused instead of truncated", "id", ex.id, "path", r.URL.Path, "model", ex.req.Model, "server", ex.serverName, "limit_bytes", limit)
		s.failImageEditDropFirst(w, r, ex, imagesUpstreamErrorCode, "the image upstream's response is larger than the gateway buffers")
		return
	}

	out, items, dropped := dropFirstImageEditItem(body)
	delivered := items
	if dropped {
		delivered--
	}
	slog.Debug("image edit: sd-server drop-first workaround", "path", r.URL.Path, "model", ex.req.Model, "server", ex.serverName, "route_id", ex.target.RouteID,
		"requested_n", rel.dropFirstImage.requestedN, "sent_n", rel.dropFirstImage.sentN, "upstream_items", items, "delivered", delivered, "dropped", dropped)

	contentType := resp.Header.Get(contentTypeHeader)
	if contentType == "" {
		contentType = jsonContentType
	}
	markServedInstance(w, rel.pfReq, rel.target)
	w.Header().Set(contentTypeHeader, contentType)
	w.Header().Set(contentLengthHeader, strconv.Itoa(len(out)))
	w.WriteHeader(resp.StatusCode)
	written, writeErr := w.Write(out)

	status, errorCode := s.nativeTerminalStatus(r, resp.StatusCode, ex.req, ex.serverName, false, writeErr, ex.start)
	counter := newImagesDataCounter(ex.req.APIFlavor)
	for chunk := range slices.Chunk(out[:written], imageEditCountChunk) {
		counter.feed(chunk)
	}
	meta := usageMeta{ReqPath: r.URL.Path, HTTPStatus: resp.StatusCode, ContentType: contentType, BillingUnit: usage.BillingUnitImage, Endpoint: ex.endpoint}
	setImagesBillingQuantity(&meta, ex, counter, status)
	capIn := buildCaptureInput(ex.capturing, ex.token.UserID, ex.token.Secret, r, ex.raw, w.Header(), out, resp.StatusCode, ex.req.APIFlavor)
	if capIn != nil {
		capIn.RespBytes = int64(written)
	}
	// resp.Header is the upstream's, threaded in for the best-effort vendor
	// rate-limit scrape every native relay passes it for (a no-op: the workaround
	// never applies to a vendor target).
	s.recordUsage(ex.start, ex.token, ex.req, ex.target, provider.Response{}, errorCode, status, meta, ex.id, capIn, resp.Header)
}

// failImageEditDropFirst answers an edit whose 2xx answer could not be read whole
// -- over the buffer bound, or broken off mid-body -- with the gateway's own 502
// images.upstream_error, and records it as a failed relay: errorCode on the row, an
// image unit and quantity 0. Nothing of the upstream's body is written.
func (s *Server) failImageEditDropFirst(w http.ResponseWriter, r *http.Request, ex nativeExchange, errorCode, message string) {
	payload := writeJSONCaptured(w, http.StatusBadGateway, apierror.Body{Error: apierror.ErrorBody{
		Code:    imagesUpstreamErrorCode,
		Message: message,
		Type:    imagesUpstreamErrorType,
	}})
	s.recordUsage(ex.start, ex.token, ex.req, ex.target, provider.Response{}, errorCode, "error", usageMeta{ReqPath: r.URL.Path, HTTPStatus: http.StatusBadGateway, ContentType: jsonContentType, BillingUnit: usage.BillingUnitImage, Endpoint: ex.endpoint}, ex.id, buildCaptureInput(ex.capturing, ex.token.UserID, ex.token.Secret, r, ex.raw, w.Header(), payload, http.StatusBadGateway, ex.req.APIFlavor), nil)
}
