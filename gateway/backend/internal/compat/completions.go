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
// is sent (llama.cpp's /infill, Ollama's /api/generate with a suffix, the
// GitHub Copilot proxy's /v1/engines/{model}/completions), and the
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

// CompletionsDefaultMaxTokens is the token budget a /v1/completions request
// gets when it names no max_tokens: OpenAI's legacy completions default, sent
// to every upstream (llama.cpp's n_predict, Ollama's options.num_predict,
// Copilot's max_tokens) so a ghost-text request without a budget cannot run to
// the upstream's own, much larger, default.
const CompletionsDefaultMaxTokens = 16

// completionsMaxTokens is req's max_tokens, or CompletionsDefaultMaxTokens
// when the client sent none.
func completionsMaxTokens(req CompletionsRequest) *int {
	if req.MaxTokens != nil {
		return req.MaxTokens
	}
	n := CompletionsDefaultMaxTokens
	return &n
}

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
// max_tokens (CompletionsDefaultMaxTokens when absent), the sampling fields and
// stop as sent, stream false, and model upstreamModel when it is not "".
// Absent optionals are left out.
func BuildInfillBody(req CompletionsRequest, upstreamModel string) []byte {
	// Marshal cannot fail on this type (strings, numbers and a string slice).
	out, _ := marshalNoEscape(infillBody{
		InputPrefix: req.Prompt,
		InputSuffix: req.Suffix,
		NPredict:    completionsMaxTokens(req),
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
// max_tokens (CompletionsDefaultMaxTokens when absent) and the sampling fields
// and stop as sent.
func BuildOllamaGenerateBody(req CompletionsRequest, upstreamModel string) []byte {
	body := ollamaGenerateBody{
		Model: upstreamModel, Prompt: req.Prompt, Suffix: req.Suffix,
		Options: &ollamaGenerateOptions{NumPredict: completionsMaxTokens(req), Temperature: req.Temperature, TopP: req.TopP, Stop: req.Stop},
	}
	out, _ := marshalNoEscape(body)
	return out
}

// copilotCompletionsBody is the GitHub Copilot proxy's POST
// /v1/engines/{model}/completions body: OpenAI's legacy completions with one
// choice. REVERSE-ENGINEERED / VERIFY-LIVE.
type copilotCompletionsBody struct {
	Prompt      string   `json:"prompt"`
	Suffix      string   `json:"suffix"`
	MaxTokens   *int     `json:"max_tokens"`
	Temperature *float64 `json:"temperature,omitempty"`
	TopP        *float64 `json:"top_p,omitempty"`
	N           int      `json:"n"`
	Stop        []string `json:"stop,omitempty"`
	Stream      bool     `json:"stream"`
	Model       string   `json:"model,omitempty"`
}

// copilotCompletionsStream is the stream value BuildCopilotCompletionsBody
// sends: true, because the proxy refuses anything else (live, 2026-12-14:
// 400 "non streaming requests are not supported by this proxy"). The gateway
// still answers its own client with one JSON document: the relay reads the
// whole SSE answer, bounded, and TranslateCopilotCompletionsAnswer joins it.
// REVERSE-ENGINEERED / VERIFY-LIVE.
const copilotCompletionsStream = true

// BuildCopilotCompletionsBody is the Copilot completions body for req: prompt
// and suffix, max_tokens (CompletionsDefaultMaxTokens when absent), the
// sampling fields and stop as sent, n 1, stream copilotCompletionsStream, and
// model upstreamModel when it is not "" (the path names the model too; the
// body's copy keeps the relay's model rewrite a no-op).
// REVERSE-ENGINEERED / VERIFY-LIVE.
func BuildCopilotCompletionsBody(req CompletionsRequest, upstreamModel string) []byte {
	out, _ := marshalNoEscape(copilotCompletionsBody{
		Prompt:      req.Prompt,
		Suffix:      req.Suffix,
		MaxTokens:   completionsMaxTokens(req),
		Temperature: req.Temperature,
		TopP:        req.TopP,
		N:           1,
		Stop:        req.Stop,
		Stream:      copilotCompletionsStream,
		Model:       upstreamModel,
	})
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

// copilotCompletionsChunk is one OpenAI legacy completions document as the
// Copilot proxy answers it: the whole answer, or one SSE data frame of a
// streamed one. Usage is a pointer so a frame without it is told apart.
type copilotCompletionsChunk struct {
	Choices []struct {
		Index        int     `json:"index"`
		Text         *string `json:"text"`
		FinishReason *string `json:"finish_reason"`
	} `json:"choices"`
	Usage *struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
	} `json:"usage"`
}

// TranslateCopilotCompletionsAnswer turns the Copilot proxy's completions
// answer into an OpenAI text_completion with id, created and model
// clientModel. It reads both shapes the proxy may answer with
// (REVERSE-ENGINEERED / VERIFY-LIVE): one JSON document, or an SSE body whose
// data frames each carry a piece of choice 0's text, ended by "data: [DONE]".
// The pieces of choice 0 are joined into the one text; finish_reason is
// "length" when the last one the answer names is "length", else "stop". The
// usage is the answer's usage (the last frame carrying one) and zero prompt
// and completion tokens when it has none -- the gateway does not estimate. An
// answer with no choice-0 text at all, or a frame that is not JSON, is an
// error.
func TranslateCopilotCompletionsAnswer(body []byte, clientModel, id string, created int64) ([]byte, inference.Usage, error) {
	chunks, err := copilotCompletionsChunks(body)
	if err != nil {
		return nil, inference.Usage{}, err
	}
	var f copilotCompletionsFold
	f.finish = completionsFinishStop
	for _, c := range chunks {
		f.add(c)
	}
	if !f.seen {
		return nil, inference.Usage{}, fmt.Errorf("%w: the Copilot answer has no completion text", errCompletionsAnswer)
	}
	return buildTextCompletion(clientModel, id, created, f.text.String(), f.finish, f.promptTokens, f.completionTokens)
}

// copilotCompletionsFold collects a Copilot completions answer, document by
// document (TranslateCopilotCompletionsAnswer): choice 0's text pieces, whether
// any was seen, the finish reason the last one named, and the last usage.
type copilotCompletionsFold struct {
	text                           strings.Builder
	seen                           bool
	finish                         string
	promptTokens, completionTokens int
}

// add folds one document: its choice-0 entries and its usage, when it has one.
func (f *copilotCompletionsFold) add(c copilotCompletionsChunk) {
	for _, ch := range c.Choices {
		if ch.Index == 0 {
			f.addChoice(ch.Text, ch.FinishReason)
		}
	}
	if c.Usage != nil {
		f.promptTokens, f.completionTokens = c.Usage.PromptTokens, c.Usage.CompletionTokens
	}
}

// addChoice folds one choice-0 entry: its text piece, and its finish reason
// ("length" stays length, any other named reason is stop; an absent or empty
// one keeps the earlier reason).
func (f *copilotCompletionsFold) addChoice(text, finishReason *string) {
	if text != nil {
		f.seen = true
		f.text.WriteString(*text)
	}
	if finishReason == nil || *finishReason == "" {
		return
	}
	f.finish = completionsFinishStop
	if *finishReason == completionsFinishLength {
		f.finish = completionsFinishLength
	}
}

// copilotCompletionsChunks decodes body as one JSON document when it starts
// with "{", else as an SSE stream: every "data:" line up to "data: [DONE]" is
// one document; other lines (event names, comments, blanks) are skipped.
func copilotCompletionsChunks(body []byte) ([]copilotCompletionsChunk, error) {
	trimmed := bytes.TrimSpace(body)
	if bytes.HasPrefix(trimmed, []byte("{")) {
		var c copilotCompletionsChunk
		if err := json.Unmarshal(trimmed, &c); err != nil {
			return nil, fmt.Errorf("%w: %v", errCompletionsAnswer, err)
		}
		return []copilotCompletionsChunk{c}, nil
	}
	var chunks []copilotCompletionsChunk
	for _, line := range strings.Split(string(trimmed), "\n") {
		data, ok := strings.CutPrefix(strings.TrimRight(line, "\r"), "data:")
		if !ok {
			continue
		}
		data = strings.TrimSpace(data)
		if data == "[DONE]" {
			break
		}
		var c copilotCompletionsChunk
		if err := json.Unmarshal([]byte(data), &c); err != nil {
			return nil, fmt.Errorf("%w: an SSE frame is not JSON: %v", errCompletionsAnswer, err)
		}
		chunks = append(chunks, c)
	}
	return chunks, nil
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
