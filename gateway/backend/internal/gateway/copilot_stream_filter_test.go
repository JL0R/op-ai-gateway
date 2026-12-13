// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"bytes"
	"encoding/json"
	"op-ai-gateway/internal/inference"
	"reflect"
	"strings"
	"testing"
)

// copilotUsageSample is the copilot_usage object of the 2026-12-13 spike's
// gpt-5.3-codex answer: 10 500 000 nano-AIU, i.e. USD 0.000105.
const copilotUsageSample = `{"token_details":[` +
	`{"model":"gpt-5.3-codex","token_type":"input","token_count":12,"batch_size":1000000,"cost_per_batch":175},` +
	`{"model":"gpt-5.3-codex","token_type":"output","token_count":6,"batch_size":1000000,"cost_per_batch":1400}` +
	`],"total_nano_aiu":10500000}`

const copilotUsageSampleCost = 10500000.0 / 1e11

// The spike's Messages stream tail, event by event: everything Copilot sends
// after the last content delta. Only copilotTailUsage and copilotTailDone are
// Copilot's own.
const (
	copilotTailBlockStop = "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n"
	copilotTailDelta     = "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\",\"stop_sequence\":null},\"usage\":{\"output_tokens\":6}}\n\n"
	copilotTailUsage     = "data: {\"copilot_usage\":" + copilotUsageSample + "}\n\n"
	copilotTailStop      = "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	copilotTailDone      = "data: [DONE]\n\n"
)

const (
	copilotMessagesTail     = copilotTailBlockStop + copilotTailDelta + copilotTailUsage + copilotTailStop + copilotTailDone
	copilotMessagesTailWant = copilotTailBlockStop + copilotTailDelta + copilotTailStop
)

// runCopilotFilter feeds stream to a fresh filter in chunks of size n (the
// whole stream at once when n <= 0) and answers the bytes written plus the
// filter's usage.
func runCopilotFilter(t *testing.T, flavor, stream string, n int) (string, *copilotStreamFilter) {
	t.Helper()
	f := newCopilotStreamFilter(flavor)
	var out bytes.Buffer
	if n <= 0 {
		n = len(stream)
	}
	for i := 0; i < len(stream); i += n {
		out.Write(f.push([]byte(stream[i:min(i+n, len(stream))])))
	}
	out.Write(f.flush())
	return out.String(), f
}

func assertSampleUsage(t *testing.T, f *copilotStreamFilter) {
	t.Helper()
	u, ok := f.usage()
	if !ok {
		t.Fatal("usage(): not ok, want the stream's copilot_usage")
	}
	if u.CostUSD != copilotUsageSampleCost || u.InputTokens != 12 || u.OutputTokens != 6 {
		t.Fatalf("usage() = %+v, want cost %v and 12/6 tokens", u, copilotUsageSampleCost)
	}
}

func TestCopilotStreamFilterDropsUsageEvent(t *testing.T) {
	got, f := runCopilotFilter(t, inference.APIFlavorAnthropicMessages, copilotMessagesTail, 0)
	if got != copilotMessagesTailWant {
		t.Fatalf("filtered stream =\n%q\nwant\n%q", got, copilotMessagesTailWant)
	}
	assertSampleUsage(t, f)
}

func TestCopilotStreamFilterSplitAcrossChunks(t *testing.T) {
	for _, n := range []int{1, 2, 7, 13, 64} {
		got, f := runCopilotFilter(t, inference.APIFlavorAnthropicMessages, copilotMessagesTail, n)
		if got != copilotMessagesTailWant {
			t.Fatalf("chunk size %d: filtered stream =\n%q\nwant\n%q", n, got, copilotMessagesTailWant)
		}
		assertSampleUsage(t, f)
	}
}

func TestCopilotStreamFilterOneChunk(t *testing.T) {
	stream := copilotTailStop + copilotTailUsage + copilotTailDone
	f := newCopilotStreamFilter(inference.APIFlavorAnthropicMessages)
	got := string(f.push([]byte(stream))) + string(f.flush())
	if got != copilotTailStop {
		t.Fatalf("filtered = %q, want only message_stop", got)
	}
	assertSampleUsage(t, f)
}

func TestCopilotStreamFilterKeepsDoneOnChat(t *testing.T) {
	chunk := "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\n"
	stream := chunk + copilotTailUsage + copilotTailDone
	for _, n := range []int{0, 7} {
		got, f := runCopilotFilter(t, "openai_chat", stream, n)
		if got != chunk+copilotTailDone {
			t.Fatalf("chunk size %d: filtered = %q, want the chunk and [DONE]", n, got)
		}
		assertSampleUsage(t, f)
	}
}

// TestCopilotStreamFilterFraming: CRLF line ends, a data: field without the
// space, an event: line naming the usage event, and a usage object split over
// two data: lines are all recognized and dropped whole; every other event
// passes byte for byte.
func TestCopilotStreamFilterFraming(t *testing.T) {
	keep := "event: message_stop\r\ndata:{\"type\":\"message_stop\"}\r\n\r\n"
	for name, usageEvent := range map[string]string{
		"crlf":       "data: {\"copilot_usage\":" + copilotUsageSample + "}\r\n\r\n",
		"no space":   "data:{\"copilot_usage\":" + copilotUsageSample + "}\n\n",
		"event line": "event: copilot_usage\ndata: {\"copilot_usage\":" + copilotUsageSample + "}\n\n",
		"multi data": "data: {\"copilot_usage\":\ndata: " + copilotUsageSample + "}\n\n",
		"id + crlf":  "id: 7\r\nevent: x\r\ndata: {\"copilot_usage\":" + copilotUsageSample + "}\r\n\r\n",
	} {
		for _, n := range []int{0, 1, 5} {
			done := "data:[DONE]\r\n\r\n"
			got, f := runCopilotFilter(t, inference.APIFlavorAnthropicMessages, keep+usageEvent+keep+done, n)
			if got != keep+keep {
				t.Fatalf("%s/%d: filtered = %q, want %q", name, n, got, keep+keep)
			}
			assertSampleUsage(t, f)
		}
	}
}

// TestCopilotStreamFilterKeepsLookalikes: a comment, an event without data, a non-JSON data
// field and a [DONE] on a Responses stream all pass unchanged; no usage.
func TestCopilotStreamFilterKeepsLookalikes(t *testing.T) {
	stream := ": keepalive\n\n" +
		"event: ping\n\n" +
		"data: copilot_usage\n\n" +
		"data: {\"copilot_usage_v2\":{}}\n\n" +
		copilotTailDone
	for _, n := range []int{0, 3} {
		got, f := runCopilotFilter(t, inference.APIFlavorOpenAIResponses, stream, n)
		if got != stream {
			t.Fatalf("chunk %d: filtered = %q, want unchanged", n, got)
		}
		if u, ok := f.usage(); ok {
			t.Fatalf("usage() = %+v, ok; want none", u)
		}
	}
}

// TestCopilotStreamFilterFlushesPartialEvent: bytes of an event the body ends
// in the middle of are relayed unchanged at EOF.
func TestCopilotStreamFilterFlushesPartialEvent(t *testing.T) {
	partial := "event: message_delta\ndata: {\"type\":\"message_de"
	got, _ := runCopilotFilter(t, inference.APIFlavorAnthropicMessages, copilotTailStop+partial, 4)
	if got != copilotTailStop+partial {
		t.Fatalf("filtered = %q, want the partial event kept", got)
	}
	// A partial usage event (no blank line yet) is relayed as it stands too:
	// the filter never drops bytes it has not seen end as a usage event.
	half := "data: {\"copilot_usage\":" + copilotUsageSample + "}\n"
	got, _ = runCopilotFilter(t, inference.APIFlavorAnthropicMessages, half, 0)
	if got != half {
		t.Fatalf("filtered = %q, want the unterminated event kept", got)
	}
}

// TestCopilotStreamFilterBoundsOneEvent: an event larger than the bound is
// released as it streams, never buffered whole, and arrives unchanged.
func TestCopilotStreamFilterBoundsOneEvent(t *testing.T) {
	big := "data: {\"type\":\"response.completed\",\"pad\":\"" + strings.Repeat("x", 3*copilotEventMaxBytes) + "\"}\n\n"
	f := newCopilotStreamFilter(inference.APIFlavorOpenAIResponses)
	var out bytes.Buffer
	const n = 4096
	for i := 0; i < len(big); i += n {
		out.Write(f.push([]byte(big[i:min(i+n, len(big))])))
		if len(f.buf) > copilotEventMaxBytes+n {
			t.Fatalf("filter holds %d bytes, want at most the bound", len(f.buf))
		}
	}
	out.Write(f.flush())
	if out.String() != big+"" {
		t.Fatal("oversized event not relayed unchanged")
	}
	// The stream after it is filtered again.
	got := string(f.push([]byte(copilotTailUsage + copilotTailStop)))
	if got != copilotTailStop {
		t.Fatalf("after the oversized event: %q", got)
	}
}

// TestStripCopilotUsageField: the spike's non-stream Messages body loses its
// top-level copilot_usage and nothing else; a body without one is returned
// as is.
func TestStripCopilotUsageField(t *testing.T) {
	body := `{"id":"msg_1","type":"message","role":"assistant","model":"claude-sonnet-4.5",` +
		`"content":[{"type":"text","text":"ok, \"copilot_usage\": not a key"}],"stop_reason":"end_turn",` +
		`"usage":{"input_tokens":12,"output_tokens":6},"copilot_usage":` + copilotUsageSample + `}`
	got, u, ok := stripCopilotUsageField([]byte(body))
	if !ok || u.CostUSD != copilotUsageSampleCost || u.InputTokens != 12 || u.OutputTokens != 6 {
		t.Fatalf("usage = %+v, %v", u, ok)
	}
	var gotMap, wantMap map[string]any
	if err := json.Unmarshal(got, &gotMap); err != nil {
		t.Fatalf("stripped body is not JSON: %v\n%s", err, got)
	}
	_ = json.Unmarshal([]byte(body), &wantMap)
	delete(wantMap, "copilot_usage")
	if !reflect.DeepEqual(gotMap, wantMap) {
		t.Fatalf("stripped body = %s", got)
	}

	// Position-independent: first, middle, last, only member, whitespace.
	for _, tc := range []struct{ in, want string }{
		{`{"copilot_usage":` + copilotUsageSample + `,"a":1}`, `{"a":1}`},
		{`{"a":1, "copilot_usage" : ` + copilotUsageSample + ` ,"b":2}`, `{"a":1 ,"b":2}`},
		{`{"a":1,"copilot_usage":` + copilotUsageSample + `}`, `{"a":1}`},
		{` { "copilot_usage":` + copilotUsageSample + ` } `, ` {  } `},
	} {
		got, _, ok := stripCopilotUsageField([]byte(tc.in))
		if !ok || string(got) != tc.want {
			t.Errorf("strip(%s) = %s, %v; want %s", tc.in, got, ok, tc.want)
		}
	}

	// Nothing to strip, or not a JSON object: unchanged, not ok.
	for _, in := range []string{`{"a":1}`, `[1,2]`, `{"a":`, `not json`, ``, `{"a":{"copilot_usage":` + copilotUsageSample + `}}`} {
		got, _, ok := stripCopilotUsageField([]byte(in))
		if ok || string(got) != in {
			t.Errorf("strip(%q) = %q, %v; want unchanged, not ok", in, got, ok)
		}
	}
}

// copilotLiveTokenDetails and copilotLiveRest are the 2026-12-13 live
// message_delta event's copilot_usage value and its other members: the
// copilot_usage member comes first, inside the protocol's own event.
const (
	copilotLiveTokenDetails = `{"token_details":[` +
		`{"model":"claude-sonnet-4.5","token_type":"input","token_count":9,"batch_size":1000000,"cost_per_batch":300},` +
		`{"model":"claude-sonnet-4.5","token_type":"output","token_count":4,"batch_size":1000000,"cost_per_batch":1500},` +
		`{"model":"claude-sonnet-4.5","token_type":"cache_read","token_count":0,"batch_size":1000000,"cost_per_batch":30},` +
		`{"model":"claude-sonnet-4.5","token_type":"cache_write","token_count":0,"batch_size":1000000,"cost_per_batch":375}` +
		`],"total_nano_aiu":2900000}`
	copilotLiveRest = `"delta":{"container":null,"stop_details":null,"stop_reason":"end_turn","stop_sequence":null},"type":"message_delta","usage":{"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"input_tokens":9,"output_tokens":4}}`
)

func assertEmbeddedUsage(t *testing.T, f *copilotStreamFilter, cost float64) {
	t.Helper()
	u, ok := f.usage()
	if !ok || u.CostUSD != cost {
		t.Fatalf("usage() = %+v, %v; want cost %v", u, ok, cost)
	}
}

func TestCopilotStreamFilterStripsEmbeddedUsageMessages(t *testing.T) {
	in := "event: message_delta\ndata: {\"copilot_usage\":" + copilotLiveTokenDetails + "," + copilotLiveRest + "\n\n"
	want := "event: message_delta\ndata: {" + copilotLiveRest + "\n\n"
	for _, n := range []int{0, 1, 7} {
		got, f := runCopilotFilter(t, inference.APIFlavorAnthropicMessages, in, n)
		if got != want {
			t.Fatalf("chunk %d: got\n%q\nwant\n%q", n, got, want)
		}
		assertEmbeddedUsage(t, f, 2.9e-05)
	}
}

func TestCopilotStreamFilterStripsEmbeddedUsageResponses(t *testing.T) {
	rest := `"response":{"id":"resp_1","status":"completed","usage":{"input_tokens":9}},"sequence_number":2,"type":"response.completed"}`
	in := "event: response.completed\ndata: {\"copilot_usage\":" + copilotLiveTokenDetails + "," + rest + "\n\n"
	got, f := runCopilotFilter(t, inference.APIFlavorOpenAIResponses, in, 0)
	want := "event: response.completed\ndata: {" + rest + "\n\n"
	if got != want {
		t.Fatalf("got\n%q\nwant\n%q", got, want)
	}
	if !json.Valid([]byte(strings.TrimPrefix(strings.TrimSuffix(got, "\n\n"), "event: response.completed\ndata: "))) {
		t.Fatal("stripped payload is not valid JSON")
	}
	assertEmbeddedUsage(t, f, 2.9e-05)
}

// TestCopilotStreamFilterStripsEmbeddedUsagePositions: the member first, in the
// middle and last, with CRLF line ends, extra event lines, a no-space data:
// field and spacing inside the object; only the member and its comma go.
func TestCopilotStreamFilterStripsEmbeddedUsagePositions(t *testing.T) {
	cu := `"copilot_usage":` + copilotLiveTokenDetails
	for _, tc := range []struct{ name, in, want string }{
		{"first", "data: {" + cu + ",\"a\":1,\"b\":2}\n\n", "data: {\"a\":1,\"b\":2}\n\n"},
		{"first spaced", "data: { " + cu + " , \"a\": 1 }\n\n", "data: {  \"a\": 1 }\n\n"},
		{"middle", "data: {\"a\":1," + cu + ",\"b\":2}\n\n", "data: {\"a\":1,\"b\":2}\n\n"},
		{"last", "data: {\"a\":1,\"b\":2," + cu + "}\n\n", "data: {\"a\":1,\"b\":2}\n\n"},
		{"crlf", "event: x\r\nid: 7\r\ndata: {\"a\":1," + cu + "}\r\n\r\n", "event: x\r\nid: 7\r\ndata: {\"a\":1}\r\n\r\n"},
		{"lines kept in order", ": c\nevent: x\ndata:{\"a\":1," + cu + "}\nid: 7\n\n", ": c\nevent: x\ndata:{\"a\":1}\nid: 7\n\n"},
		{"multi data lines", "event: x\ndata: {\"a\":1,\ndata: " + cu + "}\nid: 7\n\n", "event: x\ndata: {\"a\":1}\nid: 7\n\n"},
		{"only member", "event: x\ndata: {" + cu + "}\n\n", ""},
	} {
		for _, n := range []int{0, 1} {
			got, f := runCopilotFilter(t, inference.APIFlavorOpenAIResponses, tc.in, n)
			if got != tc.want {
				t.Fatalf("%s chunk %d: got %q want %q", tc.name, n, got, tc.want)
			}
			assertEmbeddedUsage(t, f, 2.9e-05)
		}
	}
}

// TestCopilotStreamFilterEmbeddedUsageEdgeCases: a nested copilot_usage is not
// touched; non-JSON data passes unchanged.
func TestCopilotStreamFilterEmbeddedUsageEdgeCases(t *testing.T) {
	for _, in := range []string{
		"data: {\"response\":{\"copilot_usage\":" + copilotLiveTokenDetails + "},\"type\":\"x\"}\n\n",
		"data: {\"copilot_usage\":" + copilotLiveTokenDetails + ",\"a\":\n\n",
		"data: not json copilot_usage\n\n",
	} {
		got, f := runCopilotFilter(t, inference.APIFlavorOpenAIResponses, in, 0)
		if got != in {
			t.Fatalf("got %q want unchanged %q", got, in)
		}
		if u, ok := f.usage(); ok {
			t.Fatalf("usage() = %+v, want none for %q", u, in)
		}
	}
}

// TestCopilotStreamFilterUnparseableUsageNeverReachesClient: a top-level
// copilot_usage that does not parse is vendor-internal all the same: stripped
// when embedded, the event dropped when it is the only member; no cost recorded.
func TestCopilotStreamFilterUnparseableUsageNeverReachesClient(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"data: {\"copilot_usage\":\"junk\",\"a\":1}\n\n", "data: {\"a\":1}\n\n"},
		{"data: {\"a\":1,\"copilot_usage\":[1]}\n\n", "data: {\"a\":1}\n\n"},
		{"event: x\ndata: {\"copilot_usage\":\"junk\"}\n\n", ""},
	} {
		got, f := runCopilotFilter(t, inference.APIFlavorOpenAIResponses, tc.in, 0)
		if got != tc.want {
			t.Fatalf("got %q want %q", got, tc.want)
		}
		if u, ok := f.usage(); ok {
			t.Fatalf("usage() = %+v, want none", u)
		}
	}
}

// TestCopilotStreamFilterHoldsLargeEvent: a response.completed event far past
// 64 KiB (a long answer) is still held whole, its copilot_usage stripped and
// recorded; one past the hold bound is released unchanged.
func TestCopilotStreamFilterHoldsLargeEvent(t *testing.T) {
	text := strings.Repeat("x", 200<<10)
	rest := `"response":{"id":"r","output":[{"text":"` + text + `"}]},"type":"response.completed"}`
	in := "event: response.completed\ndata: {\"copilot_usage\":" + copilotLiveTokenDetails + "," + rest + "\n\n"
	want := "event: response.completed\ndata: {" + rest + "\n\n"
	got, f := runCopilotFilter(t, inference.APIFlavorOpenAIResponses, in, 30000)
	if got != want {
		t.Fatalf("large event not stripped: len got %d want %d", len(got), len(want))
	}
	assertEmbeddedUsage(t, f, 2.9e-05)

	huge := "data: {\"copilot_usage\":" + copilotLiveTokenDetails + ",\"t\":\"" + strings.Repeat("y", copilotEventMaxBytes+1) + "\"}\n\n"
	got, f = runCopilotFilter(t, inference.APIFlavorOpenAIResponses, huge, 1<<20)
	if got != huge {
		t.Fatal("event past the hold bound must be released unchanged")
	}
	if _, ok := f.usage(); ok {
		t.Fatal("usage read from a released event")
	}
}
