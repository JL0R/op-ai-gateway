// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package compat

import (
	"encoding/json"
	"op-ai-gateway/internal/inference"
	"reflect"
	"testing"
)

func TestParseCompletionsRequest(t *testing.T) {
	cases := []struct {
		name     string
		body     string
		wantCode string
	}{
		{"missing model", `{"prompt":"a"}`, CodeCompletionsModelRequired},
		{"blank model", `{"model":"  ","prompt":"a"}`, CodeCompletionsModelRequired},
		{"non-string model", `{"model":7,"prompt":"a"}`, CodeCompletionsModelRequired},
		{"missing prompt", `{"model":"m"}`, CodeCompletionsPromptRequired},
		{"null prompt", `{"model":"m","prompt":null}`, CodeCompletionsPromptRequired},
		{"prompt array", `{"model":"m","prompt":["a","b"]}`, CodeCompletionsPromptRequired},
		{"suffix number", `{"model":"m","prompt":"a","suffix":3}`, CodeCompletionsSuffixInvalid},
		{"stream true", `{"model":"m","prompt":"a","stream":true}`, CodeCompletionsStreamUnsupported},
		{"stream non-bool", `{"model":"m","prompt":"a","stream":"yes"}`, CodeCompletionsStreamUnsupported},
		{"stream false", `{"model":"m","prompt":"a","stream":false}`, ""},
		{"stream null", `{"model":"m","prompt":"a","stream":null}`, ""},
		{"empty prompt at file start", `{"model":"m","prompt":""}`, ""},
		{"suffix null", `{"model":"m","prompt":"a","suffix":null}`, ""},
		{"not an object", `[1,2]`, CodeCompletionsModelRequired},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseCompletionsRequest([]byte(tc.body))
			if tc.wantCode == "" {
				if err != nil {
					t.Fatalf("err = %v, want none", err)
				}
				return
			}
			if err == nil || err.Code != tc.wantCode {
				t.Fatalf("err = %v, want code %s", err, tc.wantCode)
			}
		})
	}
}

func TestParseCompletionsRequestFields(t *testing.T) {
	req, err := ParseCompletionsRequest([]byte(`{"model":"coder","prompt":"func add(a, b int) int {\n\treturn","suffix":"\n}","max_tokens":64,"temperature":0.2,"top_p":0.9,"stop":"\n\n","n":3,"logprobs":2}`))
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	maxTokens, temp, topP := 64, 0.2, 0.9
	want := CompletionsRequest{Model: "coder", Prompt: "func add(a, b int) int {\n\treturn", Suffix: "\n}", MaxTokens: &maxTokens, Temperature: &temp, TopP: &topP, Stop: []string{"\n\n"}}
	if !reflect.DeepEqual(req, want) {
		t.Fatalf("req = %#v, want %#v", req, want)
	}

	req, err = ParseCompletionsRequest([]byte(`{"model":"coder","prompt":"x","stop":["a","b"]}`))
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if !reflect.DeepEqual(req.Stop, []string{"a", "b"}) || req.MaxTokens != nil || req.Temperature != nil || req.TopP != nil || req.Suffix != "" {
		t.Fatalf("req = %#v, want stop [a b] and no optionals", req)
	}
}

func TestBuildInfillBody(t *testing.T) {
	maxTokens, temp, topP := 128, 0.1, 0.95
	full := CompletionsRequest{Model: "coder", Prompt: "pre", Suffix: "suf", MaxTokens: &maxTokens, Temperature: &temp, TopP: &topP, Stop: []string{"\n\n"}}
	got := string(BuildInfillBody(full, "qwen2.5-coder-7b"))
	want := `{"input_prefix":"pre","input_suffix":"suf","n_predict":128,"temperature":0.1,"top_p":0.95,"stop":["\n\n"],"stream":false,"model":"qwen2.5-coder-7b"}`
	if got != want {
		t.Fatalf("body = %s\nwant   %s", got, want)
	}

	// Without max_tokens the request gets OpenAI's legacy default of 16.
	got = string(BuildInfillBody(CompletionsRequest{Model: "coder", Prompt: "pre"}, ""))
	want = `{"input_prefix":"pre","input_suffix":"","n_predict":16,"stream":false}`
	if got != want {
		t.Fatalf("body = %s\nwant   %s", got, want)
	}
}

func TestBuildOllamaGenerateBody(t *testing.T) {
	maxTokens, temp, topP := 128, 0.1, 0.95
	full := CompletionsRequest{Model: "coder", Prompt: "pre", Suffix: "suf", MaxTokens: &maxTokens, Temperature: &temp, TopP: &topP, Stop: []string{"\n\n"}}
	got := string(BuildOllamaGenerateBody(full, "qwen2.5-coder:1.5b"))
	want := `{"model":"qwen2.5-coder:1.5b","prompt":"pre","suffix":"suf","stream":false,"options":{"num_predict":128,"temperature":0.1,"top_p":0.95,"stop":["\n\n"]}}`
	if got != want {
		t.Fatalf("body = %s\nwant   %s", got, want)
	}

	// Without max_tokens the request gets OpenAI's legacy default of 16.
	got = string(BuildOllamaGenerateBody(CompletionsRequest{Model: "coder", Prompt: "pre"}, "qwen2.5-coder:1.5b"))
	want = `{"model":"qwen2.5-coder:1.5b","prompt":"pre","suffix":"","stream":false,"options":{"num_predict":16}}`
	if got != want {
		t.Fatalf("body = %s\nwant   %s", got, want)
	}
}

// textCompletion is the OpenAI answer shape the translators produce.
type textCompletion struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	Created int64  `json:"created"`
	Model   string `json:"model"`
	Choices []struct {
		Index        int     `json:"index"`
		Text         string  `json:"text"`
		FinishReason string  `json:"finish_reason"`
		Logprobs     *string `json:"logprobs"`
	} `json:"choices"`
	Usage struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
		TotalTokens      int `json:"total_tokens"`
	} `json:"usage"`
}

func decodeTextCompletion(t *testing.T, raw []byte) textCompletion {
	t.Helper()
	var out textCompletion
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("answer %s does not parse: %v", raw, err)
	}
	if out.Object != "text_completion" || len(out.Choices) != 1 || out.Choices[0].Index != 0 {
		t.Fatalf("answer %s is not one text_completion choice", raw)
	}
	return out
}

func TestTranslateInfillAnswer(t *testing.T) {
	out, u, err := TranslateInfillAnswer([]byte(`{"content":" a + b;","stop_type":"eos","stopped_eos":true,"tokens_evaluated":12,"tokens_predicted":4,"timings":{}}`), "coder", "cmpl-req_1", 1765700000)
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	got := decodeTextCompletion(t, out)
	if got.ID != "cmpl-req_1" || got.Created != 1765700000 || got.Model != "coder" {
		t.Fatalf("id/created/model = %s/%d/%s", got.ID, got.Created, got.Model)
	}
	if got.Choices[0].Text != " a + b;" || got.Choices[0].FinishReason != "stop" {
		t.Fatalf("choice = %+v", got.Choices[0])
	}
	if got.Usage.PromptTokens != 12 || got.Usage.CompletionTokens != 4 || got.Usage.TotalTokens != 16 {
		t.Fatalf("usage = %+v, want 12/4/16", got.Usage)
	}
	if want := (inference.Usage{InputTokens: 12, OutputTokens: 4, TotalTokens: 16}); u != want {
		t.Fatalf("inference usage = %+v, want %+v", u, want)
	}
}

func TestTranslateInfillAnswerFinishReasonLength(t *testing.T) {
	for _, body := range []string{
		`{"content":"x","stop_type":"limit","tokens_evaluated":1,"tokens_predicted":128}`,
		// An older llama.cpp names the stop only through the stopped_* flags.
		`{"content":"x","stopped_limit":true,"tokens_evaluated":1,"tokens_predicted":128}`,
	} {
		out, _, err := TranslateInfillAnswer([]byte(body), "coder", "cmpl-1", 1)
		if err != nil {
			t.Fatalf("err = %v", err)
		}
		if got := decodeTextCompletion(t, out).Choices[0].FinishReason; got != "length" {
			t.Fatalf("%s: finish_reason = %q, want length", body, got)
		}
	}
}

func TestTranslateOllamaGenerateAnswer(t *testing.T) {
	out, u, err := TranslateOllamaGenerateAnswer([]byte(`{"model":"qwen2.5-coder:1.5b","created_at":"2026-12-14T10:00:00Z","response":"return a + b","done":true,"done_reason":"length","prompt_eval_count":20,"eval_count":128}`), "coder", "cmpl-req_2", 1765700001)
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	got := decodeTextCompletion(t, out)
	if got.ID != "cmpl-req_2" || got.Created != 1765700001 || got.Model != "coder" {
		t.Fatalf("id/created/model = %s/%d/%s", got.ID, got.Created, got.Model)
	}
	if got.Choices[0].Text != "return a + b" || got.Choices[0].FinishReason != "length" {
		t.Fatalf("choice = %+v", got.Choices[0])
	}
	if want := (inference.Usage{InputTokens: 20, OutputTokens: 128, TotalTokens: 148}); u != want {
		t.Fatalf("inference usage = %+v, want %+v", u, want)
	}

	out, _, err = TranslateOllamaGenerateAnswer([]byte(`{"response":"x","done":true,"done_reason":"stop"}`), "coder", "cmpl-3", 1)
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if got := decodeTextCompletion(t, out).Choices[0].FinishReason; got != "stop" {
		t.Fatalf("finish_reason = %q, want stop", got)
	}
}

func TestTranslateCompletionsAnswerMalformed(t *testing.T) {
	for _, body := range []string{``, `not json`, `[]`, `{"tokens_predicted":1}`, `{"content":3}`} {
		if _, _, err := TranslateInfillAnswer([]byte(body), "m", "id", 1); err == nil {
			t.Fatalf("infill %q: want an error", body)
		}
	}
	for _, body := range []string{``, `not json`, `[]`, `{"done":true}`, `{"response":3}`} {
		if _, _, err := TranslateOllamaGenerateAnswer([]byte(body), "m", "id", 1); err == nil {
			t.Fatalf("ollama %q: want an error", body)
		}
	}
}

func TestCompletionsDefaultMaxTokensIsOpenAIs(t *testing.T) {
	if CompletionsDefaultMaxTokens != 16 {
		t.Fatalf("CompletionsDefaultMaxTokens = %d, want OpenAI's legacy default 16", CompletionsDefaultMaxTokens)
	}
}

func TestBuildCopilotCompletionsBody(t *testing.T) {
	maxTokens, temp, topP := 128, 0.1, 0.95
	full := CompletionsRequest{Model: "ghost", Prompt: "if a < b &&", Suffix: "\n}", MaxTokens: &maxTokens, Temperature: &temp, TopP: &topP, Stop: []string{"\n\n"}}
	got := string(BuildCopilotCompletionsBody(full, "gpt-41-copilot"))
	want := `{"prompt":"if a < b &&","suffix":"\n}","max_tokens":128,"temperature":0.1,"top_p":0.95,"n":1,"stop":["\n\n"],"stream":false,"model":"gpt-41-copilot"}`
	if got != want {
		t.Fatalf("body = %s\nwant   %s", got, want)
	}
	got = string(BuildCopilotCompletionsBody(CompletionsRequest{Model: "ghost", Prompt: "pre"}, "gpt-41-copilot"))
	want = `{"prompt":"pre","suffix":"","max_tokens":16,"n":1,"stream":false,"model":"gpt-41-copilot"}`
	if got != want {
		t.Fatalf("body = %s\nwant   %s", got, want)
	}
}

func TestTranslateCopilotCompletionsAnswer(t *testing.T) {
	plain := `{"id":"cmpl-up","object":"text_completion","created":1,"model":"gpt-41-copilot","choices":[{"index":0,"text":"return a + b","finish_reason":"stop","logprobs":null}],"usage":{"prompt_tokens":30,"completion_tokens":5,"total_tokens":35}}`
	out, u, err := TranslateCopilotCompletionsAnswer([]byte(plain), "ghost", "cmpl-req_9", 1765700002)
	if err != nil {
		t.Fatalf("plain: err = %v", err)
	}
	got := decodeTextCompletion(t, out)
	if got.ID != "cmpl-req_9" || got.Created != 1765700002 || got.Model != "ghost" || got.Choices[0].Text != "return a + b" || got.Choices[0].FinishReason != "stop" {
		t.Fatalf("plain: answer = %+v", got)
	}
	if want := (inference.Usage{InputTokens: 30, OutputTokens: 5, TotalTokens: 35}); u != want {
		t.Fatalf("plain: usage = %+v, want %+v", u, want)
	}

	sse := "data: {\"id\":\"c\",\"choices\":[{\"index\":0,\"text\":\"a\",\"finish_reason\":null}]}\n\n" +
		"data: {\"id\":\"c\",\"choices\":[{\"index\":0,\"text\":\" + b\",\"finish_reason\":null}]}\n\n" +
		"data: {\"id\":\"c\",\"choices\":[{\"index\":0,\"text\":\"\",\"finish_reason\":\"length\"}]}\n\n" +
		"data: [DONE]\n\n"
	out, u, err = TranslateCopilotCompletionsAnswer([]byte(sse), "ghost", "cmpl-req_10", 1)
	if err != nil {
		t.Fatalf("sse: err = %v", err)
	}
	got = decodeTextCompletion(t, out)
	if got.Choices[0].Text != "a + b" || got.Choices[0].FinishReason != "length" {
		t.Fatalf("sse: choice = %+v, want one collapsed text with finish length", got.Choices[0])
	}
	// No usage on the wire: zero counts, no estimate.
	if u != (inference.Usage{}) || got.Usage.PromptTokens != 0 || got.Usage.CompletionTokens != 0 {
		t.Fatalf("sse: usage = %+v / %+v, want zero", u, got.Usage)
	}

	withUsage := "data: {\"choices\":[{\"index\":0,\"text\":\"x\"}]}\r\n\r\n" +
		"data: {\"choices\":[{\"index\":0,\"text\":\"\",\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":7,\"completion_tokens\":1}}\r\n\r\ndata: [DONE]\r\n"
	if _, u, err = TranslateCopilotCompletionsAnswer([]byte(withUsage), "ghost", "id", 1); err != nil || u != (inference.Usage{InputTokens: 7, OutputTokens: 1, TotalTokens: 8}) {
		t.Fatalf("sse with usage: usage = %+v err = %v", u, err)
	}
}

func TestTranslateCopilotCompletionsAnswerMalformed(t *testing.T) {
	for _, body := range []string{``, `not json`, `[]`, `{"choices":[]}`, `{"usage":{}}`, `{"choices":[{"text":3}]}`, "data: [DONE]\n\n", "data: not-json\n\n", "event: ping\n\n"} {
		if _, _, err := TranslateCopilotCompletionsAnswer([]byte(body), "m", "id", 1); err == nil {
			t.Fatalf("copilot %q: want an error", body)
		}
	}
}
