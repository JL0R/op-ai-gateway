// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"bytes"
	"encoding/json"
	"io"
	"op-ai-gateway/internal/inference"
	"op-ai-gateway/internal/provider"
	"op-ai-gateway/internal/usage"
	"strings"
)

// copilotEventMaxBytes bounds the one SSE event copilotStreamFilter buffers: the
// same bound as the one-shot JSON hold (copilotJSONBodyMaxBytes). A Responses
// response.completed carries the whole response object, so a long answer makes
// the event, with its copilot_usage, far larger than a usage object; it must be
// held to be stripped. An event past the bound is released as it streams,
// unchanged (its copilot_usage is neither stripped nor read): availability over
// hygiene, as for the one-shot body.
const copilotEventMaxBytes = copilotJSONBodyMaxBytes

// copilotJSONBodyMaxBytes bounds the non-stream body copilotJSONFilter buffers
// to strip its top-level copilot_usage. A larger body is relayed as it streams,
// unchanged (and its stated cost is not read): availability over hygiene. Unlike
// relayDecisionsResponse, which must rewrite its body and so refuses one past its
// bound, this filter only removes an accounting field Copilot adds; failing a
// complete, already-paid answer to keep that field from the caller would cost the
// client far more than the field leaks. No Copilot one-shot answer seen comes near
// the bound.
const copilotJSONBodyMaxBytes = 16 << 20

// copilotStreamFilter sits between a GitHub Copilot target's SSE body and the
// client on a native passthrough. Copilot adds two things no client of the
// protocol expects: a top-level copilot_usage member (its stated usage and
// cost) in one event's data object -- live, inside message_delta on Messages and
// response.completed on Responses -- and on a Messages stream a trailing
// `data: [DONE]`. The filter removes the member (an event whose only member it
// was is dropped whole) and drops [DONE], keeps the last copilot_usage it
// removed for usage(), and passes every other byte unchanged and in order.
//
// It buffers each event up to its blank-line boundary (LF or CRLF line ends; a
// CR alone does not count as content), so an event is written once complete
// rather than as its pieces arrive. One buffered event is bounded by
// copilotEventMaxBytes: past it the event is released and the rest of it passes
// straight through until its boundary. A partial event the body ends in is
// released unchanged by flush.
type copilotStreamFilter struct {
	dropDone bool
	// buf holds the current event's bytes while it is buffered.
	buf []byte
	// passing is true while the rest of an oversized event streams through.
	passing bool
	// lineLen counts the current line's bytes other than CR; an LF that ends an
	// empty line ends the event.
	lineLen int

	stated   provider.CopilotUsage
	statedOK bool
}

// newCopilotStreamFilter answers the filter for a Copilot stream of fineFlavor:
// `[DONE]` is dropped only from an anthropic_messages stream, where Anthropic
// never sends it; on a chat-completions stream it is standard and kept.
func newCopilotStreamFilter(fineFlavor string) *copilotStreamFilter {
	return &copilotStreamFilter{dropDone: fineFlavor == inference.APIFlavorAnthropicMessages}
}

// push takes one upstream chunk and answers the bytes to write to the client now.
func (f *copilotStreamFilter) push(chunk []byte) []byte {
	var out []byte
	from := 0 // first byte of chunk not yet written or buffered (passing only)
	for i, b := range chunk {
		if !f.passing {
			f.buf = append(f.buf, b)
		}
		ended := f.endOfEvent(b)
		switch {
		case f.passing && ended:
			out = append(out, chunk[from:i+1]...)
			f.passing = false
			from = i + 1
		case ended:
			out = append(out, f.finishEvent()...)
		case !f.passing && len(f.buf) > copilotEventMaxBytes:
			out = append(out, f.buf...)
			f.buf = nil
			f.passing = true
			from = i + 1
		}
	}
	if f.passing {
		out = append(out, chunk[from:]...)
	}
	return out
}

// flush answers the bytes of a partial event still buffered when the body ends,
// unchanged: only a complete event is ever dropped.
func (f *copilotStreamFilter) flush() []byte {
	out := f.buf
	f.buf = nil
	return out
}

// usage answers the last copilot_usage the stream stated, if any.
func (f *copilotStreamFilter) usage() (provider.CopilotUsage, bool) {
	return f.stated, f.statedOK
}

// endOfEvent advances the line state by one byte and reports whether it ended the
// event (an LF ending an empty line; a CR does not count as content).
func (f *copilotStreamFilter) endOfEvent(b byte) bool {
	switch b {
	case '\n':
		ended := f.lineLen == 0
		f.lineLen = 0
		return ended
	case '\r':
		return false
	default:
		f.lineLen++
		return false
	}
}

// finishEvent answers the client's bytes for the complete buffered event: none
// for an event whose only data member is copilot_usage (whose usage it keeps)
// and, on a Messages stream, for [DONE]; an event with copilot_usage among
// other members without that member (stripCopilotUsageField, so every other
// payload byte stays); the event unchanged otherwise.
func (f *copilotStreamFilter) finishEvent() []byte {
	event := f.buf
	f.buf = nil
	data, ok := sseEventData(event)
	if !ok {
		return event
	}
	if f.dropDone && strings.TrimSpace(data) == "[DONE]" {
		return nil
	}
	if !provider.MayCarryCopilotUsage(data) {
		return event
	}
	stripped, u, ok, found := stripCopilotUsage([]byte(data))
	if !found {
		// Not a JSON object, or no top-level copilot_usage: relayed as is.
		return event
	}
	// The member is vendor-internal and never reaches the client; a stated
	// cost is recorded only when it parses.
	if ok {
		f.stated, f.statedOK = u, true
	}
	var rest map[string]json.RawMessage
	if json.Unmarshal(stripped, &rest) == nil && len(rest) == 0 {
		return nil // Copilot's own usage event: copilot_usage was its only member
	}
	return replaceSSEData(event, stripped)
}

// replaceSSEData answers event with its data payload replaced by payload. The
// payload takes the place of the event's first data: line (that line's field
// prefix and line terminator kept); further data: lines are dropped, so a
// payload that was split over several data: lines leaves as one line (its
// line breaks, JSON whitespace, become spaces). Every other line stays, in order.
func replaceSSEData(event, payload []byte) []byte {
	payload = bytes.ReplaceAll(payload, []byte("\n"), []byte(" "))
	payload = bytes.ReplaceAll(payload, []byte("\r"), []byte(" "))
	var out []byte
	written := false
	for len(event) > 0 {
		line := event
		if i := bytes.IndexByte(event, '\n'); i >= 0 {
			line = event[:i+1]
		}
		event = event[len(line):]
		if !bytes.HasPrefix(line, []byte("data:")) {
			out = append(out, line...)
			continue
		}
		if written {
			continue
		}
		written = true
		prefix := len("data:")
		if bytes.HasPrefix(line[prefix:], []byte(" ")) {
			prefix++
		}
		out = append(out, line[:prefix]...)
		out = append(out, payload...)
		out = append(out, line[len(bytes.TrimRight(line, "\r\n")):]...)
	}
	return out
}

// sseEventData answers the data of one complete SSE event: its data: fields'
// values (one optional leading space removed) joined with LF, per the SSE
// spec. ok is false for an event with no data: field (a comment, a bare
// event: line).
func sseEventData(event []byte) (string, bool) {
	var parts []string
	for _, line := range strings.Split(string(event), "\n") {
		line = strings.TrimSuffix(line, "\r")
		value, isData := strings.CutPrefix(line, "data:")
		if !isData {
			continue
		}
		parts = append(parts, strings.TrimPrefix(value, " "))
	}
	if len(parts) == 0 {
		return "", false
	}
	return strings.Join(parts, "\n"), true
}

// stripCopilotUsageField removes the top-level copilot_usage member of a
// non-stream JSON object body and answers the body without it plus the usage
// it stated. Every other byte -- the other members, their order, formatting and
// whitespace -- is kept. ok reports a stated usage (ParseCopilotUsage); a member
// without one is removed all the same. A body that is not a JSON object, or has
// no such member, is answered unchanged with ok false.
func stripCopilotUsageField(body []byte) ([]byte, provider.CopilotUsage, bool) {
	out, u, ok, _ := stripCopilotUsage(body)
	return out, u, ok
}

// stripCopilotUsage is stripCopilotUsageField that also reports whether the
// member was present (found).
func stripCopilotUsage(body []byte) (out []byte, u provider.CopilotUsage, ok, found bool) {
	spans, raw, found := copilotUsageMemberSpans(body)
	if !found {
		return body, provider.CopilotUsage{}, false, false
	}
	out = make([]byte, 0, len(body))
	prev := 0
	for _, s := range spans {
		out = append(out, body[prev:s[0]]...)
		prev = s[1]
	}
	out = append(out, body[prev:]...)
	u, ok = provider.ParseCopilotUsage(raw)
	return out, u, ok, true
}

// copilotUsageMemberSpans walks body's top-level object and answers the byte
// ranges to cut for each copilot_usage member (with the comma that separates
// it from its neighbour) and the last such member's value. found is false
// when body is not one well-formed JSON object or has no such member.
func copilotUsageMemberSpans(body []byte) (spans [][2]int, raw json.RawMessage, found bool) {
	dec := json.NewDecoder(bytes.NewReader(body))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, nil, false
	}
	first := true
	cutEnd := 0
	for dec.More() {
		start := max(int(dec.InputOffset()), cutEnd) // after '{', the previous value or the previous cut
		key, err := dec.Token()
		if err != nil {
			return nil, nil, false
		}
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return nil, nil, false
		}
		end := int(dec.InputOffset())
		if key == provider.CopilotUsageField {
			if first {
				// The first member has no leading comma: cut the one that follows it,
				// which leaves the next member first.
				rest := bytes.TrimLeft(body[end:], " \t\r\n")
				if len(rest) > 0 && rest[0] == ',' {
					end = len(body) - len(rest) + 1
				}
			}
			spans = append(spans, [2]int{start, end})
			cutEnd = end
			raw, found = value, true
			continue
		}
		first = false
	}
	if tok, err := dec.Token(); err != nil || tok != json.Delim('}') {
		return nil, nil, false
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, nil, false
	}
	return spans, raw, found
}

// copilotJSONFilter buffers a Copilot target's non-stream JSON body whole (up to
// copilotJSONBodyMaxBytes) so flush can strip its top-level copilot_usage
// before a byte reaches the client. A body that outgrows the bound is released
// and passes through unchanged from there on.
type copilotJSONFilter struct {
	buf      []byte
	passing  bool
	stated   provider.CopilotUsage
	statedOK bool
}

func (f *copilotJSONFilter) push(chunk []byte) []byte {
	if f.passing {
		return chunk
	}
	f.buf = append(f.buf, chunk...)
	if len(f.buf) <= copilotJSONBodyMaxBytes {
		return nil
	}
	out := f.buf
	f.buf, f.passing = nil, true
	return out
}

func (f *copilotJSONFilter) flush() []byte {
	if f.passing || len(f.buf) == 0 {
		return nil
	}
	out, u, ok := stripCopilotUsageField(f.buf)
	f.buf = nil
	f.stated, f.statedOK = u, ok
	return out
}

func (f *copilotJSONFilter) usage() (provider.CopilotUsage, bool) {
	return f.stated, f.statedOK
}

// applyCopilotStatedUsage merges the usage a Copilot answer stated into usg for
// a request of fineFlavor. A token-metered row takes it whole
// (provider.CopilotUsage.ApplyTo: the cost, and the token counts where the wire
// reported none). A row billed in another unit (an image: billingUnitFor) takes
// the cost alone: its token columns must stay zero (usage.ValidateBillingXOR),
// and the token_details Copilot states for an image are its price breakdown,
// not the request's measure.
func applyCopilotStatedUsage(usg *inference.Usage, stated provider.CopilotUsage, fineFlavor string) {
	if billingUnitFor(fineFlavor) == usage.BillingUnitTokens {
		stated.ApplyTo(usg)
		return
	}
	cost := stated.CostUSD
	usg.VendorCostUSD = &cost
}

// copilotResponseFilter is the copier's view of either Copilot filter.
type copilotResponseFilter interface {
	push(chunk []byte) []byte
	flush() []byte
	usage() (provider.CopilotUsage, bool)
}

// newCopilotResponseFilter answers the filter for a Copilot target's response,
// chosen by what the upstream sent: an event stream gets copilotStreamFilter,
// a 2xx JSON body copilotJSONFilter, anything else (an error body, audio)
// none. nil for every non-Copilot target, so every other relay is unchanged.
func newCopilotResponseFilter(copilot bool, fineFlavor, contentType string, status int) copilotResponseFilter {
	if !copilot {
		return nil
	}
	mediaType := strings.ToLower(strings.TrimSpace(strings.Split(contentType, ";")[0]))
	switch {
	case mediaType == "text/event-stream":
		return newCopilotStreamFilter(fineFlavor)
	case status >= 200 && status < 300 && (mediaType == "" || strings.HasSuffix(mediaType, "json")):
		return &copilotJSONFilter{}
	}
	return nil
}
