// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package compat

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"op-ai-gateway/internal/inference"
	"strings"
)

// Fill-in-the-middle for POST /v1/completions (ADR-149): the request subset of
// OpenAI's legacy completions the gateway accepts, the body each FIM upstream
// is sent (llama.cpp's /infill, Ollama's /api/generate with a suffix), and the
// translation of each upstream's answer into OpenAI's text_completion. Every
// function here is pure: no I/O, no HTTP.

// The request-error codes ParseCompletionsRequest answers with. They are API
// surface: clients branch on them. codeCompletionsUpstreamError, the gateway's
// envelope for an upstream failure, lives with the relay.
const (
	CodeCompletionsModelRequired     = "completions.model_required"
	CodeCompletionsPromptRequired    = "completions.prompt_required"
	CodeCompletionsSuffixInvalid     = "completions.suffix_invalid"
	CodeCompletionsStreamUnsupported = "completions.stream_unsupported"
)

// The finish reasons of an OpenAI text_completion choice the translators emit.
const (
	completionsFinishStop   = "stop"
	completionsFinishLength = "length"
)

// CompletionsRequest is the part of an OpenAI legacy completions request the
// gateway reads. Prompt is the text before the cursor, Suffix the text after
// it ("" when the client sent none). A nil pointer is a sampling field the
// client left out, which no upstream body then carries. Stop is the client's
// stop list, a single string already turned into a one-element slice.
type CompletionsRequest struct {
	Model       string
	Prompt      string
	Suffix      string
	MaxTokens   *int
	Temperature *float64
	TopP        *float64
	Stop        []string
}

// ParseCompletionsRequest reads raw into a CompletionsRequest, refusing what
// the route cannot serve with one of the four request codes: a missing, blank
// or non-string model (completions.model_required); a missing, null or
// non-string prompt -- OpenAI's array and token-list prompts included
// (completions.prompt_required; an empty string is a valid prompt, the cursor
// at the start of a file); a suffix that is neither a string nor null
// (completions.suffix_invalid); and stream that is neither absent, null nor
// false (completions.stream_unsupported: the route answers one JSON document).
//
// The sampling fields are best effort: a max_tokens, temperature, top_p or stop
// of the wrong type is read as absent rather than refused, so the upstream's
// default applies. Every other field is ignored and reaches no upstream.
func ParseCompletionsRequest(raw []byte) (CompletionsRequest, *inference.Error) {
	var body struct {
		Model       json.RawMessage `json:"model"`
		Prompt      json.RawMessage `json:"prompt"`
		Suffix      json.RawMessage `json:"suffix"`
		Stream      json.RawMessage `json:"stream"`
		MaxTokens   json.RawMessage `json:"max_tokens"`
		Temperature json.RawMessage `json:"temperature"`
		TopP        json.RawMessage `json:"top_p"`
		Stop        json.RawMessage `json:"stop"`
	}
	_ = json.Unmarshal(raw, &body)
	var req CompletionsRequest
	if json.Unmarshal(body.Model, &req.Model) != nil || strings.TrimSpace(req.Model) == "" {
		return CompletionsRequest{}, &inference.Error{Code: CodeCompletionsModelRequired, Message: "model is required and must be a non-empty string"}
	}
	if isJSONAbsent(body.Prompt) || json.Unmarshal(body.Prompt, &req.Prompt) != nil {
		return CompletionsRequest{}, &inference.Error{Code: CodeCompletionsPromptRequired, Message: "prompt is required and must be a string"}
	}
	if !isJSONAbsent(body.Suffix) && json.Unmarshal(body.Suffix, &req.Suffix) != nil {
		return CompletionsRequest{}, &inference.Error{Code: CodeCompletionsSuffixInvalid, Message: "suffix must be a string"}
	}
	if !isJSONAbsent(body.Stream) {
		var stream bool
		if json.Unmarshal(body.Stream, &stream) != nil || stream {
			return CompletionsRequest{}, &inference.Error{Code: CodeCompletionsStreamUnsupported, Message: "completions do not stream; leave stream out or set it to false"}
		}
	}
	req.MaxTokens = optionalJSON[int](body.MaxTokens)
	req.Temperature = optionalJSON[float64](body.Temperature)
	req.TopP = optionalJSON[float64](body.TopP)
	req.Stop = parseCompletionsStop(body.Stop)
	return req, nil
}

// isJSONAbsent reports whether a decoded field was left out or sent as null.
func isJSONAbsent(raw json.RawMessage) bool {
	return len(raw) == 0 || string(raw) == "null"
}

// optionalJSON is raw decoded into a fresh T, or nil when it is absent, null or
// not a T.
func optionalJSON[T any](raw json.RawMessage) *T {
	if isJSONAbsent(raw) {
		return nil
	}
	v := new(T)
	if json.Unmarshal(raw, v) != nil {
		return nil
	}
	return v
}

// parseCompletionsStop reads OpenAI's stop: a string (one stop sequence) or an
// array of strings; anything else is no stop list.
func parseCompletionsStop(raw json.RawMessage) []string {
	if isJSONAbsent(raw) {
		return nil
	}
	var one string
	if json.Unmarshal(raw, &one) == nil {
		return []string{one}
	}
	var many []string
	if json.Unmarshal(raw, &many) == nil && len(many) > 0 {
		return many
	}
	return nil
}

// infillBody is llama.cpp's POST /infill body, in the order it is written.
// input_suffix is always sent (an empty one is a valid FIM context); model is
// sent when the upstream model is known, which llama-swap needs to pick the
// process and llama.cpp ignores.
type infillBody struct {
	InputPrefix string   `json:"input_prefix"`
	InputSuffix string   `json:"input_suffix"`
	NPredict    *int     `json:"n_predict,omitempty"`
	Temperature *float64 `json:"temperature,omitempty"`
	TopP        *float64 `json:"top_p,omitempty"`
	Stop        []string `json:"stop,omitempty"`
	Stream      bool     `json:"stream"`
	Model       string   `json:"model,omitempty"`
}

// BuildInfillBody is the llama.cpp (and llama-swap) /infill body for req:
// input_prefix and input_suffix from prompt and suffix, n_predict from
// max_tokens, the sampling fields and stop as sent, stream false, and model
// upstreamModel when it is not "". Absent optionals are left out.
func BuildInfillBody(req CompletionsRequest, upstreamModel string) []byte {
	// Marshal cannot fail on this type (strings, numbers and a string slice).
	out, _ := marshalNoEscape(infillBody{
		InputPrefix: req.Prompt,
		InputSuffix: req.Suffix,
		NPredict:    req.MaxTokens,
		Temperature: req.Temperature,
		TopP:        req.TopP,
		Stop:        req.Stop,
		Model:       upstreamModel,
	})
	return out
}

// ollamaGenerateBody is Ollama's POST /api/generate body. stream false is
// mandatory: Ollama streams NDJSON unless told otherwise.
type ollamaGenerateBody struct {
	Model   string                 `json:"model"`
	Prompt  string                 `json:"prompt"`
	Suffix  string                 `json:"suffix"`
	Stream  bool                   `json:"stream"`
	Options *ollamaGenerateOptions `json:"options,omitempty"`
}

// ollamaGenerateOptions is the sampling part of an /api/generate body.
type ollamaGenerateOptions struct {
	NumPredict  *int     `json:"num_predict,omitempty"`
	Temperature *float64 `json:"temperature,omitempty"`
	TopP        *float64 `json:"top_p,omitempty"`
	Stop        []string `json:"stop,omitempty"`
}

// BuildOllamaGenerateBody is the Ollama /api/generate body for req: model
// upstreamModel, prompt, suffix (always sent: it is what makes Ollama render
// the model's FIM template), stream false, and options with num_predict from
// max_tokens and the sampling fields and stop as sent -- options left out
// altogether when the client sent none of them.
func BuildOllamaGenerateBody(req CompletionsRequest, upstreamModel string) []byte {
	body := ollamaGenerateBody{Model: upstreamModel, Prompt: req.Prompt, Suffix: req.Suffix}
	if req.MaxTokens != nil || req.Temperature != nil || req.TopP != nil || len(req.Stop) > 0 {
		body.Options = &ollamaGenerateOptions{NumPredict: req.MaxTokens, Temperature: req.Temperature, TopP: req.TopP, Stop: req.Stop}
	}
	out, _ := marshalNoEscape(body)
	return out
}

// marshalNoEscape is json.Marshal without HTML escaping, so code text with <,
// > and & reaches the upstream as written, and without the trailing newline
// json.Encoder adds.
func marshalNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// errCompletionsAnswer marks an upstream answer the translators cannot read.
var errCompletionsAnswer = errors.New("completions upstream answer unreadable")

// infillAnswer is the part of llama.cpp's /infill answer the translator reads.
// stop_type ("eos", "limit", "word", "none") is the current field; the
// stopped_* flags are what older builds answer with.
type infillAnswer struct {
	Content         *string `json:"content"`
	StopType        string  `json:"stop_type"`
	StoppedLimit    bool    `json:"stopped_limit"`
	TokensEvaluated int     `json:"tokens_evaluated"`
	TokensPredicted int     `json:"tokens_predicted"`
}

// TranslateInfillAnswer turns llama.cpp's /infill answer into an OpenAI
// text_completion with id, created and model clientModel: content is the
// choice's text, finish_reason "length" when generation hit n_predict
// (stop_type "limit", or stopped_limit on an older build) and "stop" otherwise,
// and the usage is tokens_evaluated / tokens_predicted, returned too for the
// usage row. A body that is not a JSON object with a string content is an
// error.
func TranslateInfillAnswer(body []byte, clientModel, id string, created int64) ([]byte, inference.Usage, error) {
	var a infillAnswer
	if err := json.Unmarshal(body, &a); err != nil {
		return nil, inference.Usage{}, fmt.Errorf("%w: %v", errCompletionsAnswer, err)
	}
	if a.Content == nil {
		return nil, inference.Usage{}, fmt.Errorf("%w: the llama.cpp answer has no content", errCompletionsAnswer)
	}
	finish := completionsFinishStop
	if a.StopType == "limit" || (a.StopType == "" && a.StoppedLimit) {
		finish = completionsFinishLength
	}
	return buildTextCompletion(clientModel, id, created, *a.Content, finish, a.TokensEvaluated, a.TokensPredicted)
}

// ollamaGenerateAnswer is the part of Ollama's non-streamed /api/generate
// answer the translator reads.
type ollamaGenerateAnswer struct {
	Response        *string `json:"response"`
	DoneReason      string  `json:"done_reason"`
	PromptEvalCount int     `json:"prompt_eval_count"`
	EvalCount       int     `json:"eval_count"`
}

// TranslateOllamaGenerateAnswer is TranslateInfillAnswer for Ollama's
// /api/generate answer: response is the text, finish_reason "length" when
// done_reason is "length" and "stop" otherwise, and the usage is
// prompt_eval_count / eval_count. A body that is not a JSON object with a
// string response is an error.
func TranslateOllamaGenerateAnswer(body []byte, clientModel, id string, created int64) ([]byte, inference.Usage, error) {
	var a ollamaGenerateAnswer
	if err := json.Unmarshal(body, &a); err != nil {
		return nil, inference.Usage{}, fmt.Errorf("%w: %v", errCompletionsAnswer, err)
	}
	if a.Response == nil {
		return nil, inference.Usage{}, fmt.Errorf("%w: the Ollama answer has no response", errCompletionsAnswer)
	}
	finish := completionsFinishStop
	if a.DoneReason == completionsFinishLength {
		finish = completionsFinishLength
	}
	return buildTextCompletion(clientModel, id, created, *a.Response, finish, a.PromptEvalCount, a.EvalCount)
}

// textCompletionAnswer is OpenAI's legacy completions answer with one choice.
type textCompletionAnswer struct {
	ID      string                 `json:"id"`
	Object  string                 `json:"object"`
	Created int64                  `json:"created"`
	Model   string                 `json:"model"`
	Choices []textCompletionChoice `json:"choices"`
	Usage   textCompletionUsage    `json:"usage"`
}

// textCompletionChoice is one choice; logprobs is always null (none is asked
// of the upstream), which OpenAI's shape states rather than omits.
type textCompletionChoice struct {
	Index        int     `json:"index"`
	Text         string  `json:"text"`
	Logprobs     *string `json:"logprobs"`
	FinishReason string  `json:"finish_reason"`
}

// textCompletionUsage is the answer's token usage.
type textCompletionUsage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

// buildTextCompletion builds the OpenAI answer and the usage the row records.
func buildTextCompletion(clientModel, id string, created int64, text, finish string, promptTokens, completionTokens int) ([]byte, inference.Usage, error) {
	out, err := marshalNoEscape(textCompletionAnswer{
		ID:      id,
		Object:  "text_completion",
		Created: created,
		Model:   clientModel,
		Choices: []textCompletionChoice{{Index: 0, Text: text, FinishReason: finish}},
		Usage:   textCompletionUsage{PromptTokens: promptTokens, CompletionTokens: completionTokens, TotalTokens: promptTokens + completionTokens},
	})
	if err != nil {
		return nil, inference.Usage{}, err
	}
	return out, inference.Usage{InputTokens: promptTokens, OutputTokens: completionTokens, TotalTokens: promptTokens + completionTokens}, nil
}
