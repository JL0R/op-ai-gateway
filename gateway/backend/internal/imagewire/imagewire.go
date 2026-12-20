// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package imagewire holds the stateless helpers around the gateway's image
// endpoints that both the portal chat's image runs (internal/gateway) and the
// built-in MCP image tools (internal/mcpgw/images) share: the response shape of
// /v1/images/generations and /v1/images/edits, the media type an upstream's
// output_format may name, the content parts an image turn carries, and the
// error code of a failed loopback request. It is a leaf (apierror only).
package imagewire

import (
	"encoding/json"
	"errors"
	"op-ai-gateway/internal/apierror"
	"regexp"
	"strings"
)

// The two terminal codes PartsFrom and MediaType return as error text. They are
// CODES, not prose: the chat run stores them as its terminal error and the
// portal maps them to a localized label; the MCP image tools map them to their
// own wording.
const (
	// NoImageMessage: a 2xx that produced no usable image. This is an ERROR, not
	// an empty success -- the endpoint's own counter already logs a counted zero
	// on a 2xx at Error level, and committing a turn with no image would render
	// as a blank bubble the user cannot distinguish from a bug.
	NoImageMessage = "gateway.chat_run_no_image"
	// FormatUnknownMessage: a 2xx whose output_format is missing or is not a
	// media subtype this can safely name. The media type is the one thing about
	// the image that MUST come from the response; defaulting it would state an
	// unmeasured fact, and it would stay stated -- in the transcript, in the
	// download's file name, and in every later request the part is carried into.
	FormatUnknownMessage = "gateway.chat_run_image_format_unknown"
)

// Response is the upstream body this relay consumes:
// {"created":1,"output_format":"png","data":[{"b64_json":"..."}]}.
//
// This shape was originally taken from the repository's own fixtures
// (images_handler_test.go), which is a weak warrant, so it has since been
// measured against a real stable-diffusion.cpp server (FLUX.1-dev-FP16 GGUF,
// served as model `sd-cpp-local`; that build exposes no version endpoint).
// The server volunteers `output_format` at the top level WITHOUT being asked
// for it -- the gateway's chat image run sends only model/prompt/response_format -- and
// omits `revised_prompt` entirely, which PartsFrom already handles by
// emitting no text part.
//
// OutputFormat is what makes the data: URL's media type a REPORTED value
// rather than an assumption, and the measurement is what turns that from a
// principle into a necessity: asked for `jpeg` and for `webp` the same server
// answers `jpeg` and `webp`, and in all three cases the decoded bytes' magic
// number agrees with the field. So the value is genuinely variable, and
// hardcoding image/png would not merely be a fabricated measurement of the
// same class as a progress bar over an endpoint that reports no progress --
// it would be wrong for two formats this very server emits.
//
// Data is plural by design: imagesDataCounter's own doc comment
// (gateway/images_handler.go) says the billed quantity comes from the RESPONSE
// because "a partial failure makes those differ". One content part per item;
// never data[0].
type Response struct {
	OutputFormat string `json:"output_format"`
	Data         []Item `json:"data"`
}

// Item is one produced image of a Response.
type Item struct {
	B64JSON       string `json:"b64_json"`
	RevisedPrompt string `json:"revised_prompt"`
}

// textPart and urlPart are the two content parts an image turn
// emits. Declared types rather than map literals so the emitted key ORDER is
// the one the shape is documented and rendered in (`type` first), and so the
// shape is stated once here instead of at each append site.
type textPart struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type urlTarget struct {
	URL string `json:"url"`
}

type urlPart struct {
	Type     string    `json:"type"`
	ImageURL urlTarget `json:"image_url"`
}

// subtypePattern bounds what may be interpolated into the data: URL's
// media type. output_format is upstream-controlled text, and it lands in a URL
// the browser loads and the download names a file from, so only a bare media
// SUBTYPE is accepted (png, jpeg, webp -- the values sd-server and OpenAI's
// own images API report). Anything else, including a full "image/png", is
// refused rather than repaired: the alternative is letting an upstream choose
// the whole media type (a forged "text/html;base64,..." would be saved and
// opened as markup), and a refusal here is loud where a repair would be a
// guess.
//
// The length is bounded too (32, ample for every real subtype), not just the
// alphabet: without it a multi-megabyte output_format would pass the
// character check and get interpolated into every data: URL the part
// produces, with the chat store's own 4 MiB content cap as the only
// backstop -- and a run whose commit is refused for exceeding THAT cap is
// exactly the silent-success failure mode finishRunWithParts now surfaces
// loudly (see commitFailureCode in chat_runs.go).
//
// Every subtype this accepts becomes "image/<subtype>" in a data: URL that the
// run commit then stores as a chat blob, and the commit refuses a media type
// outside the portal's chatBlobMediaTypes allow-list (service_chats_blobs.go).
// The two sets MUST stay in sync: a format the pipeline can emit that the
// allow-list lacks is a generated image lost at commit with a generic error.
var subtypePattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9+.-]{0,31}$`)

// UpstreamErrorCode pulls error.code out of the gateway's own error envelope,
// falling back to the status line when the body is not that shape.
//
// It exists because a non-2xx that is turned into "upstream status 400 Bad
// Request" DISCARDS every code the images endpoint was built to return --
// images.prompt_required, images.stream_unsupported,
// images.response_format_unsupported, images.upstream_error -- and the run is
// then the one place in the system that cannot say what went wrong. The
// envelope is apierror.Body rather than a local anonymous struct so this
// stays tied to the shape writeJSON actually emits.
//
// executeRun's non-200 branch (chat_runs.go) had the identical loss -- it read
// no body at all -- and reuses this function verbatim rather than a second
// copy of the same envelope-vs-fallback logic.
func UpstreamErrorCode(body []byte, status string) string {
	var envelope apierror.Body
	if json.Unmarshal(body, &envelope) == nil {
		if code := strings.TrimSpace(envelope.Error.Code); code != "" {
			return code
		}
	}
	return "upstream status " + status
}

// PartsFrom turns the upstream response into the assistant turn's
// content: one image_url part per produced image, each preceded by its own
// revised_prompt when the upstream reported one.
//
// A revised_prompt becomes an ORDINARY {"type":"text"} part rather than a new
// field on the image part: the existing text renderer then shows it and
// buildAPIHistory carries it forward, with no new shape for anything to learn.
//
// An item with no base64 payload is skipped -- it carries no image, and a
// data: URL with nothing behind it is the same blank bubble a zero-length
// data[] would be. A response that leaves no image part at all is an error,
// never an empty success.
// The two failures are checked in this order on purpose: "produced nothing"
// is the more fundamental fact, and a response with no image at all should
// not be reported as one whose media type could not be named.
//
// The media type named here (image/<output_format>) must be one the portal's
// chatBlobMediaTypes allow-list accepts, or the commit refuses the image: see
// subtypePattern.
func PartsFrom(resp Response) (json.RawMessage, error) {
	produced := 0
	for _, item := range resp.Data {
		if item.B64JSON != "" {
			produced++
		}
	}
	if produced == 0 {
		return nil, errors.New(NoImageMessage)
	}
	mediaType, err := MediaType(resp.OutputFormat)
	if err != nil {
		return nil, err
	}
	parts := make([]any, 0, produced*2)
	for _, item := range resp.Data {
		if item.B64JSON == "" {
			continue
		}
		if strings.TrimSpace(item.RevisedPrompt) != "" {
			parts = append(parts, textPart{Type: "text", Text: item.RevisedPrompt})
		}
		parts = append(parts, urlPart{
			Type:     "image_url",
			ImageURL: urlTarget{URL: "data:" + mediaType + ";base64," + item.B64JSON},
		})
	}
	return json.Marshal(parts)
}

// MediaType turns the response's own output_format ("png") into the data:
// URL's media type ("image/png"), and refuses rather than invents one when the
// response reported nothing usable. Lower-cased because a media type is
// case-insensitive and the portal's download names its file from this subtype.
func MediaType(outputFormat string) (string, error) {
	format := strings.TrimSpace(outputFormat)
	if !subtypePattern.MatchString(format) {
		return "", errors.New(FormatUnknownMessage)
	}
	return "image/" + strings.ToLower(format), nil
}
