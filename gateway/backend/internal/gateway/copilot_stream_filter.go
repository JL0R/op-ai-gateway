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
// hygiene. Unlike a one-shot body (copilotJSONFilter), an event is not known to
// carry copilot_usage last (live message_delta has it first), so past the bound
// there is no short tail to hold instead.
const copilotEventMaxBytes = copilotJSONBodyMaxBytes

// copilotJSONBodyMaxBytes bounds the non-stream body copilotJSONFilter holds
// whole to strip its top-level copilot_usage. A larger body is relayed as it
// streams, all but its last top-level member, which is held (up to
// copilotJSONTailMaxBytes) and stripped there: Copilot puts copilot_usage last.
// Unlike relayDecisionsResponse, which must rewrite its body and so refuses one
// past its bound, this filter only removes an accounting field Copilot adds, so
// it never fails a complete, already-paid answer over its size.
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
// for an event whose only data member is copilot_usage and, on a Messages
// stream, for [DONE]; an event with copilot_usage among other members without
// that member (stripCopilotUsage, so every other payload byte stays); the event
// unchanged otherwise. Every copilot_usage it removes that parses becomes the
// stated usage (the last one wins).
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
	if isEmptyJSONObject(stripped) {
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
	if bytes.ContainsAny(payload, "\r\n") {
		payload = bytes.ReplaceAll(payload, []byte("\n"), []byte(" "))
		payload = bytes.ReplaceAll(payload, []byte("\r"), []byte(" "))
	}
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

// isEmptyJSONObject reports whether obj, a well-formed JSON object (what
// stripCopilotUsage answers), has no members: only whitespace between its braces.
// It reads the bytes in place instead of decoding a body that may be megabytes.
func isEmptyJSONObject(obj []byte) bool {
	inner := bytes.TrimSpace(obj)
	if len(inner) < 2 || inner[0] != '{' || inner[len(inner)-1] != '}' {
		return false
	}
	return len(bytes.TrimSpace(inner[1:len(inner)-1])) == 0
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
		key, value, end, ok := readJSONMember(dec)
		if !ok {
			return nil, nil, false
		}
		if key != provider.CopilotUsageField {
			first = false
			continue
		}
		if first {
			end = endAfterFollowingComma(body, end)
		}
		spans = append(spans, [2]int{start, end})
		cutEnd = end
		raw, found = value, true
	}
	if !closesAsSingleObject(dec) {
		return nil, nil, false
	}
	return spans, raw, found
}

// readJSONMember reads the next object member from dec: its key token, its
// raw value and the input offset just after the value.
func readJSONMember(dec *json.Decoder) (key json.Token, value json.RawMessage, end int, ok bool) {
	key, err := dec.Token()
	if err != nil {
		return nil, nil, 0, false
	}
	if err := dec.Decode(&value); err != nil {
		return nil, nil, 0, false
	}
	return key, value, int(dec.InputOffset()), true
}

// endAfterFollowingComma moves end past the comma that follows the member ending
// at end, when there is one. The caller uses it for the first member, which has
// no leading comma to cut, so the next member becomes first.
func endAfterFollowingComma(body []byte, end int) int {
	rest := bytes.TrimLeft(body[end:], " \t\r\n")
	if len(rest) > 0 && rest[0] == ',' {
		return len(body) - len(rest) + 1
	}
	return end
}

// closesAsSingleObject reports whether dec is at the closing brace of the
// top-level object with nothing after it.
func closesAsSingleObject(dec *json.Decoder) bool {
	if tok, err := dec.Token(); err != nil || tok != json.Delim('}') {
		return false
	}
	_, err := dec.Token()
	return err == io.EOF
}

// copilotJSONTailMaxBytes bounds the trailing top-level member copilotJSONFilter
// holds once a body has outgrown copilotJSONBodyMaxBytes. Live, copilot_usage is
// the last top-level member of a Copilot answer and about a kilobyte; the bound
// keeps a large member before it (an images data array) from being held whole.
const copilotJSONTailMaxBytes = 1 << 20

// copilotJSONFilter strips the top-level copilot_usage of a Copilot target's
// non-stream JSON body before a byte of it reaches the client.
//
// A body up to copilotJSONBodyMaxBytes is held whole and stripped at flush
// (stripCopilotUsage). A larger one -- an images answer with a large n or size
// -- is relayed as it streams, except for its last top-level member: the filter
// follows the body's JSON structure byte by byte (jsonTopScan), so it knows
// where each top-level member begins even after the body's start has been
// released, and holds the bytes from the most recent top-level comma on, up to
// copilotJSONTailMaxBytes. At flush that tail -- the body's last member and the
// closing brace -- is stripped of a copilot_usage member (stripCopilotUsageTail),
// which is where Copilot puts it. A member it does not hold (one before the last,
// or larger than the tail bound) passes unchanged and its cost is not read, as
// does every byte of a body that is not one well-formed JSON object.
type copilotJSONFilter struct {
	buf []byte
	// tail is true once the body has outgrown the hold: buf then holds only the
	// current trailing member, from its top-level comma, while holding is true.
	tail    bool
	holding bool
	// member is the offset in buf of the most recent top-level comma while the
	// body is held whole (-1 for none yet).
	member   int
	scan     jsonTopScan
	stated   provider.CopilotUsage
	statedOK bool
}

func (f *copilotJSONFilter) push(chunk []byte) []byte {
	if !f.tail {
		return f.pushHeld(chunk)
	}
	return f.pushTail(chunk)
}

// pushHeld takes a chunk while the body is still held whole, and releases it
// (all but the trailing member) once it has outgrown the hold.
func (f *copilotJSONFilter) pushHeld(chunk []byte) []byte {
	if len(f.buf) == 0 {
		f.member = -1
	}
	base := len(f.buf)
	f.buf = append(f.buf, chunk...)
	for i, b := range chunk {
		if f.scan.step(b) {
			f.member = base + i
		}
	}
	if len(f.buf) <= copilotJSONBodyMaxBytes {
		return nil
	}
	// Past the hold: release all but the trailing member, if it is in bounds.
	f.tail = true
	if f.member >= 0 && len(f.buf)-f.member <= copilotJSONTailMaxBytes {
		out := f.buf[:f.member]
		f.buf, f.holding = bytes.Clone(f.buf[f.member:]), true
		return out
	}
	out := f.buf
	f.buf = nil
	return out
}

// pushTail takes a chunk once the body has outgrown the hold: it relays
// everything except the current trailing member.
func (f *copilotJSONFilter) pushTail(chunk []byte) []byte {
	var out []byte
	from := 0 // first byte of chunk not yet released or held
	for i, b := range chunk {
		if !f.scan.step(b) {
			continue
		}
		// A new top-level member begins: the held one was not the last.
		out = append(out, f.buf...)
		out = append(out, chunk[from:i]...)
		f.buf, f.holding, from = f.buf[:0], true, i
	}
	if !f.holding {
		return append(out, chunk[from:]...)
	}
	f.buf = append(f.buf, chunk[from:]...)
	if len(f.buf) > copilotJSONTailMaxBytes {
		out = append(out, f.buf...)
		f.buf, f.holding = nil, false
	}
	return out
}

func (f *copilotJSONFilter) flush() []byte {
	held := f.buf
	f.buf = nil
	if len(held) == 0 {
		return nil
	}
	var out []byte
	switch {
	case !f.tail:
		out, f.stated, f.statedOK = stripCopilotUsageField(held)
	case f.holding && f.scan.wellFormedEnd():
		out, f.stated, f.statedOK = stripCopilotUsageTail(held)
	default:
		out = held
	}
	return out
}

func (f *copilotJSONFilter) usage() (provider.CopilotUsage, bool) {
	return f.stated, f.statedOK
}

// copilotTailPrefix opens the synthetic object stripCopilotUsageTail parses a
// held tail in: a stand-in first member, so every held member keeps its own
// leading comma and is cut with it.
const copilotTailPrefix = `{"":0`

// stripCopilotUsageTail strips a copilot_usage member from tail, the end of a
// JSON object body from one of its top-level commas on (copilotJSONFilter), and
// answers it otherwise unchanged plus the usage stated. The tail is parsed as
// the object copilotTailPrefix + tail, which is well-formed exactly when the
// tail is the object's complete trailing members, and the cut spans
// (copilotUsageMemberSpans) are mapped back onto tail. Anything else answers
// tail unchanged with ok false.
func stripCopilotUsageTail(tail []byte) ([]byte, provider.CopilotUsage, bool) {
	if len(tail) == 0 || tail[0] != ',' {
		return tail, provider.CopilotUsage{}, false
	}
	synthetic := make([]byte, 0, len(copilotTailPrefix)+len(tail))
	synthetic = append(append(synthetic, copilotTailPrefix...), tail...)
	spans, raw, found := copilotUsageMemberSpans(synthetic)
	if !found {
		return tail, provider.CopilotUsage{}, false
	}
	out := make([]byte, 0, len(tail))
	prev := 0
	for _, s := range spans {
		from, to := s[0]-len(copilotTailPrefix), s[1]-len(copilotTailPrefix)
		if from < 0 {
			return tail, provider.CopilotUsage{}, false
		}
		out = append(out, tail[prev:from]...)
		prev = to
	}
	out = append(out, tail[prev:]...)
	u, ok := provider.ParseCopilotUsage(raw)
	return out, u, ok
}

// jsonTopScan follows a JSON body byte by byte far enough to find the commas
// that separate the members of its top-level object: it tracks string and
// escape state and the container depth. It does not validate; a body that is
// not a single JSON object (another top-level value, bytes after the object)
// marks it bad, and step then never reports a comma again.
type jsonTopScan struct {
	depth    int
	inString bool
	escaped  bool
	started  bool // the top-level value has begun
	object   bool // ... and is an object
	closed   bool // ... and has ended
	bad      bool
}

// step advances the scan by one byte and reports whether b is a comma between
// two members of the top-level object.
func (s *jsonTopScan) step(b byte) bool {
	if s.bad {
		return false
	}
	if s.inString {
		switch {
		case s.escaped:
			s.escaped = false
		case b == '\\':
			s.escaped = true
		case b == '"':
			s.inString = false
		}
		return false
	}
	if s.closed {
		if !isJSONSpace(b) {
			s.bad = true
		}
		return false
	}
	if !s.started {
		if isJSONSpace(b) {
			return false
		}
		s.started = true
		s.object = b == '{'
		if !s.object {
			s.bad = true
			return false
		}
	}
	switch b {
	case '"':
		s.inString = true
	case '{', '[':
		s.depth++
	case '}', ']':
		s.depth--
		if s.depth == 0 {
			s.closed = true
		}
	case ',':
		return s.depth == 1
	}
	return false
}

// wellFormedEnd reports whether the scan ended after a complete top-level
// object (trailing whitespace allowed).
func (s *jsonTopScan) wellFormedEnd() bool {
	return s.object && s.closed && !s.bad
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
