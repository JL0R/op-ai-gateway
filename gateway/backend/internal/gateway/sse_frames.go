// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"bytes"
	"encoding/json"
	"errors"
	"strconv"
)

// Generic helpers of the native passthrough hosted web search loop
// (hosted_search_native.go): server-sent event framing, JSON member access on
// raw objects, and the summing of usage objects as the client sees them.

// sseFrame is one server-sent event: its event name (empty without an event
// line) and its data lines joined.
type sseFrame struct {
	event string
	data  []byte
}

// sseParser splits a byte stream into server-sent events (a blank line ends
// one; CRLF line ends are accepted; comment lines and events without data are
// skipped). scanned is how much of buf is known to hold no event end, so a
// frame that grows over many chunks is scanned once, not once per chunk.
type sseParser struct {
	buf     []byte
	scanned int
}

func (p *sseParser) push(chunk []byte) ([]sseFrame, error) {
	p.buf = append(p.buf, chunk...)
	var out []sseFrame
	for {
		// an event end ("\r\n\r\n" at most) may straddle the scanned edge
		from := max(0, p.scanned-3)
		i, n := sseFrameEnd(p.buf[from:])
		if i < 0 {
			p.scanned = len(p.buf)
			break
		}
		i += from
		if f, ok := parseSSEFrame(p.buf[:i]); ok {
			out = append(out, f)
		}
		p.buf, p.scanned = p.buf[i+n:], 0
	}
	if len(p.buf) > hostedFrameMaxBytes {
		return out, errors.New("hosted web search: an upstream event exceeds the frame limit")
	}
	if len(p.buf) == 0 {
		p.buf = nil
	}
	return out, nil
}

// flush parses what is left when the stream ends (an event without its
// closing blank line).
func (p *sseParser) flush() []sseFrame {
	rest := p.buf
	p.buf, p.scanned = nil, 0
	if f, ok := parseSSEFrame(rest); ok {
		return []sseFrame{f}
	}
	return nil
}

func sseFrameEnd(b []byte) (int, int) {
	i := bytes.Index(b, []byte("\n\n"))
	j := bytes.Index(b, []byte("\r\n\r\n"))
	switch {
	case j >= 0 && (i < 0 || j < i):
		return j, 4
	case i >= 0:
		return i, 2
	}
	return -1, 0
}

func parseSSEFrame(b []byte) (sseFrame, bool) {
	var f sseFrame
	var data [][]byte
	for _, line := range bytes.Split(b, []byte("\n")) {
		line = bytes.TrimRight(line, "\r")
		if len(line) == 0 || line[0] == ':' {
			continue
		}
		field, value, _ := bytes.Cut(line, []byte(":"))
		value = bytes.TrimPrefix(value, []byte(" "))
		switch string(field) {
		case "event":
			f.event = string(value)
		case "data":
			data = append(data, value)
		}
	}
	if data == nil {
		return f, false
	}
	f.data = bytes.Join(data, []byte("\n"))
	return f, true
}

// sseBytes is one event on the wire.
func sseBytes(event string, data []byte) []byte {
	var b bytes.Buffer
	if event != "" {
		b.WriteString("event: ")
		b.WriteString(event)
		b.WriteByte('\n')
	}
	b.WriteString("data: ")
	b.Write(data)
	b.WriteString("\n\n")
	return b.Bytes()
}

// memberString reads a JSON string member ("" when absent or not a string).
func memberString(raw json.RawMessage) string {
	var s string
	_ = json.Unmarshal(raw, &s)
	return s
}

// memberInt reads a JSON integer member.
func memberInt(raw json.RawMessage) (int, bool) {
	if len(raw) == 0 {
		return 0, false
	}
	var n int
	if json.Unmarshal(raw, &n) != nil {
		return 0, false
	}
	return n, true
}

// memberIntOr0 is an integer member, 0 when absent.
func memberIntOr0(raw json.RawMessage) int {
	n, _ := memberInt(raw)
	return n
}

// memberObject decodes an object member, numbers kept as json.Number (nil when
// absent or not an object).
func memberObject(raw json.RawMessage) map[string]any {
	if len(raw) == 0 {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var m map[string]any
	if dec.Decode(&m) != nil {
		return nil
	}
	return m
}

// rawMembers decodes an object member into its members (nil when absent or not
// an object).
func rawMembers(raw json.RawMessage) map[string]json.RawMessage {
	var m map[string]json.RawMessage
	if len(raw) == 0 || json.Unmarshal(raw, &m) != nil {
		return nil
	}
	return m
}

func mustRaw(v any) json.RawMessage {
	b, err := marshalNoEscape(v)
	if err != nil {
		return json.RawMessage("null")
	}
	return b
}

// sumUsageObjects adds two rounds' usage objects as the client sees them: a
// number both carry is summed, a nested object both carry is summed member by
// member, anything else is b's (the later round's). Either may be nil.
func sumUsageObjects(a, b map[string]any) map[string]any {
	out := make(map[string]any, len(a)+len(b))
	for k, v := range a {
		out[k] = v
	}
	for k, bv := range b {
		av, ok := out[k]
		if !ok {
			out[k] = bv
			continue
		}
		switch bt := bv.(type) {
		case json.Number:
			if at, ok := av.(json.Number); ok {
				out[k] = addJSONNumbers(at, bt)
				continue
			}
		case map[string]any:
			if at, ok := av.(map[string]any); ok {
				out[k] = sumUsageObjects(at, bt)
				continue
			}
		}
		out[k] = bv
	}
	return out
}

func addJSONNumbers(a, b json.Number) json.Number {
	if x, err := a.Int64(); err == nil {
		if y, err := b.Int64(); err == nil {
			return json.Number(strconv.FormatInt(x+y, 10))
		}
	}
	x, _ := a.Float64()
	y, _ := b.Float64()
	return json.Number(strconv.FormatFloat(x+y, 'f', -1, 64))
}

// overlayObject is a with b's members laid over it (the Messages round usage:
// message_start's, then message_delta's cumulative figures).
func overlayObject(a, b map[string]any) map[string]any {
	out := make(map[string]any, len(a)+len(b))
	for k, v := range a {
		out[k] = v
	}
	for k, v := range b {
		out[k] = v
	}
	return out
}
