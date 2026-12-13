// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"bytes"
	"strings"
	"testing"
)

// runCopilotJSONFilter feeds body to a fresh copilotJSONFilter in chunks of
// size n (the whole body at once when n <= 0) and answers the bytes written
// plus the filter.
func runCopilotJSONFilter(t *testing.T, body string, n int) (string, *copilotJSONFilter) {
	t.Helper()
	f := &copilotJSONFilter{}
	var out bytes.Buffer
	if n <= 0 {
		n = len(body)
	}
	for i := 0; i < len(body); i += n {
		out.Write(f.push([]byte(body[i:min(i+n, len(body))])))
	}
	out.Write(f.flush())
	return out.String(), f
}

// copilotLargeImageAnswer is copilotImageAnswer's shape with a b64_json past
// the 16 MiB hold (a large n or size), its last members replaced by tail.
func copilotLargeImageAnswer(tail string) string {
	b64 := strings.Repeat("iVBORw0KGgoAAAANSUhEUgAA", (copilotJSONBodyMaxBytes+(1<<20))/24)
	return `{"created":1765620000,"data":[{"b64_json":"` + b64 + `"},{"b64_json":"` + b64[:1000] + `"}],"output_format":"png",` +
		`"usage":{"input_tokens":12,"output_tokens":196,"total_tokens":208}` + tail + `}`
}

// copilotJSONChunkSizes are the chunkings every large-body case is fed in: the
// whole body, the copier's 32 KiB reads, odd sizes that split the members, and
// single bytes.
var copilotJSONChunkSizes = []int{0, 32 << 10, 4093, 1<<20 + 7, 1}

// TestCopilotJSONFilterStripsWithinHold: a body inside the hold loses its
// top-level copilot_usage, wherever it sits, in any chunking.
func TestCopilotJSONFilterStripsWithinHold(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{`{"a":1,"copilot_usage":` + copilotUsageSample + `}`, `{"a":1}`},
		{`{"copilot_usage":` + copilotUsageSample + `,"a":1}`, `{"a":1}`},
		{`{"a":{"copilot_usage":1},"b":2}`, `{"a":{"copilot_usage":1},"b":2}`},
	} {
		for _, n := range []int{0, 1, 5} {
			got, _ := runCopilotJSONFilter(t, tc.in, n)
			if got != tc.want {
				t.Errorf("chunk %d: filter(%s) = %s, want %s", n, tc.in, got, tc.want)
			}
		}
	}
}

// TestCopilotJSONFilterStripsUsagePastHold (I1): an images answer past the
// 16 MiB hold still loses its trailing top-level copilot_usage -- every other
// byte reaches the client unchanged and in order -- and its stated cost is
// read, in every chunking.
func TestCopilotJSONFilterStripsUsagePastHold(t *testing.T) {
	member := `,"copilot_usage":` + copilotImageUsage
	for _, tail := range []string{member, ` ,  "copilot_usage" : ` + copilotImageUsage + "\n"} {
		body := copilotLargeImageAnswer(tail)
		want := copilotLargeImageAnswer("")
		if strings.HasSuffix(tail, "\n") {
			want = copilotLargeImageAnswer(" \n")
		}
		if len(body) <= copilotJSONBodyMaxBytes {
			t.Fatalf("fixture is %d bytes, not past the hold", len(body))
		}
		for _, n := range copilotJSONChunkSizes {
			got, f := runCopilotJSONFilter(t, body, n)
			if got != want {
				t.Fatalf("chunk %d: client body (%d bytes) is not the upstream's minus copilot_usage (%d bytes); tail %q", n, len(got), len(want), got[max(0, len(got)-200):])
			}
			u, ok := f.usage()
			if !ok || u.CostUSD != copilotImageUsageCost {
				t.Fatalf("chunk %d: usage() = %+v, %v; want the stated %v", n, u, ok, copilotImageUsageCost)
			}
		}
	}
}

// TestCopilotJSONFilterPastHoldLeavesLookalikes: past the hold, copilot_usage
// that is not a top-level member -- text inside a string value, a key nested
// in an object or array, a member outside the tail window, a member after the
// top-level object -- stays where it is, and no cost is read.
func TestCopilotJSONFilterPastHoldLeavesLookalikes(t *testing.T) {
	big := strings.Repeat("x", 2<<20)
	hugeUsage := `{"token_details":[{"model":"` + big + `","token_type":"input","token_count":1,"batch_size":1,"cost_per_batch":1}],"total_nano_aiu":1}`
	for name, body := range map[string]string{
		"in a string value":  copilotLargeImageAnswer(`,"revised_prompt":"a, \",\"copilot_usage\":` + strings.ReplaceAll(copilotImageUsage, `"`, `\"`) + `"`),
		"in a string key":    copilotLargeImageAnswer(`,"x\",\"copilot_usage":` + copilotImageUsage),
		"nested object":      copilotLargeImageAnswer(`,"meta":{"a":1,"copilot_usage":` + copilotImageUsage + `}`),
		"nested array":       copilotLargeImageAnswer(`,"meta":[1,{"copilot_usage":` + copilotImageUsage + `}]`),
		"member past window": copilotLargeImageAnswer(`,"copilot_usage":` + hugeUsage),
		"first member":       `{"copilot_usage":` + copilotImageUsage + `,` + strings.TrimPrefix(copilotLargeImageAnswer(""), "{"),
		"after the object":   copilotLargeImageAnswer("") + ` {"a":1,"copilot_usage":` + copilotImageUsage + `}`,
		"array body":         `[` + copilotLargeImageAnswer("") + `,{"copilot_usage":` + copilotImageUsage + `}]`,
		"truncated body":     strings.TrimSuffix(copilotLargeImageAnswer(`,"copilot_usage":`+copilotImageUsage), "}"),
	} {
		for _, n := range []int{0, 32 << 10, 4093} {
			got, f := runCopilotJSONFilter(t, body, n)
			if got != body {
				t.Fatalf("%s, chunk %d: body changed (%d -> %d bytes)", name, n, len(body), len(got))
			}
			if _, ok := f.usage(); ok {
				t.Fatalf("%s, chunk %d: usage read from a lookalike", name, n)
			}
		}
	}
}
