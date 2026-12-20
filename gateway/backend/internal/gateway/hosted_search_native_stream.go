// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"cmp"
	"encoding/json"
	"op-ai-gateway/internal/inference"
	"op-ai-gateway/internal/provider"
	"slices"
	"strings"
)

// The flavors of the native passthrough loop (hosted_search_native.go): how a
// round's upstream events become the client's one response.

// eventResponseFailed is the Responses event a failed response ends with.
const eventResponseFailed = "response.failed"

// heldFrame is an upstream event kept back until the loop knows whether it
// reaches the client.
type heldFrame struct {
	event string
	m     map[string]json.RawMessage
}

// heldCall is a function call (Responses) or tool_use block (Messages) being
// streamed: its frames are held until it is complete, then dropped (an
// injected call) or forwarded (a client call).
type heldCall struct {
	frames         []heldFrame
	id, name, args string
	argsDelta      strings.Builder
	input          json.RawMessage
}

func (c *heldCall) call() inference.ToolCall {
	args := c.args
	if args == "" {
		args = c.argsDelta.String()
	}
	if strings.TrimSpace(args) == "" && len(c.input) > 0 {
		args = string(c.input)
	}
	return inference.ToolCall{ID: c.id, Name: c.name, Arguments: args}
}

// responsesNativeFlavor turns Responses rounds into one Responses stream (or
// one buffered response object).
type responsesNativeFlavor struct {
	run *hostedNativeRun
	cur *nativeRound
	// seq and next are the client's sequence number and output index.
	seq, next int
	// output is every client-visible completed item with its client
	// output_index (outputItems orders them).
	output []outputEntry
	respID string
	// terminal is the latest round's held terminal event (response.completed
	// or response.incomplete) and terminalEvent its event name.
	terminal      map[string]json.RawMessage
	terminalEvent string
	usage         map[string]any
	sawDone       bool
	// n counts the web_search_call items; openIdx and openID are the open one.
	n       int
	openIdx int
	openID  string
	idx     map[int]int
	held    map[int]*heldCall
	// callItems maps the item ids of the round's function calls to their
	// upstream output index, and dropped marks those of the injected calls
	// already dropped: an event that names its item only by item_id follows
	// its call.
	callItems map[string]int
	dropped   map[string]bool
}

// outputEntry is a completed item of the client's response and its client
// output_index.
type outputEntry struct {
	idx  int
	item any
}

func (t *responsesNativeFlavor) beginRound(r *nativeRound) {
	t.cur = r
	t.idx = map[int]int{}
	t.held = map[int]*heldCall{}
	t.callItems = map[string]int{}
	t.dropped = map[string]bool{}
}

func (t *responsesNativeFlavor) addOutput(idx int, item any) {
	t.output = append(t.output, outputEntry{idx: idx, item: item})
}

// outputItems is the response's output: every completed item in output_index
// order (an item completes after a later-started one when the upstream
// interleaves them).
func (t *responsesNativeFlavor) outputItems() []any {
	entries := slices.Clone(t.output)
	slices.SortStableFunc(entries, func(a, b outputEntry) int { return cmp.Compare(a.idx, b.idx) })
	out := make([]any, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.item)
	}
	return out
}

// clientResponse gives the response object of a forwarded created,
// in_progress or failed event the client's own tools back and round one's
// response id (a later round's failure names its own upstream response).
func (t *responsesNativeFlavor) clientResponse(m map[string]json.RawMessage) {
	resp := rawMembers(m["response"])
	if resp == nil {
		return
	}
	t.run.hn.echoClientTools(resp)
	if t.respID != "" {
		resp["id"] = mustRaw(t.respID)
	}
	m["response"] = mustRaw(resp)
}

// forward writes an upstream event with the client's sequence number.
func (t *responsesNativeFlavor) forward(event string, m map[string]json.RawMessage) {
	m["sequence_number"] = mustRaw(t.seq)
	t.seq++
	t.run.write(sseBytes(event, mustRaw(m)))
}

// emit writes an event the gateway makes.
func (t *responsesNativeFlavor) emit(eventType string, payload map[string]any) {
	payload["type"] = eventType
	payload["sequence_number"] = t.seq
	t.seq++
	t.run.write(sseBytes(eventType, mustRaw(payload)))
}

func (t *responsesNativeFlavor) frame(f sseFrame) error {
	if strings.TrimSpace(string(f.data)) == "[DONE]" {
		t.sawDone = true
		return nil
	}
	m := rawMembers(f.data)
	if m == nil {
		// Not a JSON object: nothing the loop reads; relayed as it came.
		t.run.write(sseBytes(f.event, f.data))
		return nil
	}
	typ := memberString(m["type"])
	if typ == "" {
		typ = f.event
	}
	if t.lifecycleFrame(f.event, typ, m) {
		return nil
	}
	oi, ok := memberInt(m["output_index"])
	if !ok {
		t.itemIDFrame(f.event, typ, m)
		return nil
	}
	t.indexedFrame(oi, f.event, typ, m)
	return nil
}

// lifecycleFrame handles a response lifecycle event (created, in_progress, a
// terminal or a failure event) and reports whether typ was one.
func (t *responsesNativeFlavor) lifecycleFrame(event, typ string, m map[string]json.RawMessage) bool {
	switch typ {
	case "response.created", "response.in_progress":
		// One created and one in_progress: round one's.
		if t.run.rounds != 1 {
			return true
		}
		if typ == "response.created" {
			t.respID = memberString(rawMembers(m["response"])["id"])
		}
		t.clientResponse(m)
		t.forward(event, m)
	case "response.completed", "response.incomplete":
		t.terminal, t.terminalEvent = m, event
		if t.terminalEvent == "" {
			t.terminalEvent = typ
		}
		t.usage = sumUsageObjects(t.usage, memberObject(rawMembers(m["response"])["usage"]))
		t.cur.terminal = true
	case eventResponseFailed, "error":
		t.cur.failed = true
		if typ == eventResponseFailed {
			t.clientResponse(m)
		}
		t.forward(event, m)
	default:
		return false
	}
	return true
}

// itemIDFrame handles an event that names its item only by item_id: a held
// call's is held with it, a dropped injected call's dropped, any other is
// forwarded.
func (t *responsesNativeFlavor) itemIDFrame(event, typ string, m map[string]json.RawMessage) {
	if id := memberString(m["item_id"]); id != "" {
		if coi, isCall := t.callItems[id]; isCall {
			if c, held := t.held[coi]; held {
				t.holdCall(coi, c, event, typ, m)
				return
			}
			if t.dropped[id] {
				return
			}
		}
	}
	t.forward(event, m)
}

// indexedFrame handles an event of output index oi: a held call's is held, the
// first event of a function call starts holding it, any other item's is
// forwarded at the client's next output index.
func (t *responsesNativeFlavor) indexedFrame(oi int, event, typ string, m map[string]json.RawMessage) {
	if c, held := t.held[oi]; held {
		t.holdCall(oi, c, event, typ, m)
		return
	}
	if _, known := t.idx[oi]; !known {
		if isResponsesCallStart(typ, m) {
			c := &heldCall{}
			t.held[oi] = c
			t.holdCall(oi, c, event, typ, m)
			return
		}
		t.idx[oi] = t.next
		t.next++
	}
	t.forwardItemEvent(oi, event, typ, m)
}

// isResponsesCallStart reports whether the first event of an output index
// opens a function_call item (the one item type an injected call can be).
func isResponsesCallStart(typ string, m map[string]json.RawMessage) bool {
	if strings.HasPrefix(typ, "response.function_call_arguments.") {
		return true
	}
	return typ == eventResponseOutputItemAdded && memberString(rawMembers(m["item"])["type"]) == "function_call"
}

// forwardItemEvent relays an event of a reasoning, message or other item: the
// round's text and reasoning are kept, a cited result URL gets its
// url_citation, and the completed item joins the response's output.
func (t *responsesNativeFlavor) forwardItemEvent(oi int, event, typ string, m map[string]json.RawMessage) {
	idx := t.idx[oi]
	m["output_index"] = mustRaw(idx)
	switch typ {
	case "response.output_text.delta":
		t.cur.text.WriteString(memberString(m["delta"]))
	case "response.reasoning_text.delta", "response.reasoning_summary_text.delta":
		t.cur.reasoning.WriteString(memberString(m["delta"]))
	case "response.output_text.done":
		for i, a := range t.annotations(memberString(m["text"])) {
			t.emit("response.output_text.annotation.added", map[string]any{"item_id": memberString(m["item_id"]), "output_index": idx, "content_index": memberIntOr0(m["content_index"]), "annotation_index": i, "annotation": a})
		}
	case "response.content_part.done":
		if part := rawMembers(m["part"]); part != nil && memberString(part["type"]) == "output_text" {
			if anns := t.annotations(memberString(part["text"])); len(anns) > 0 {
				part["annotations"] = mustRaw(anns)
				m["part"] = mustRaw(part)
			}
		}
	case eventResponseOutputItemDone:
		item := m["item"]
		switch itemType := memberString(rawMembers(item)["type"]); {
		case itemType == "reasoning" || itemType == "message":
			t.cur.said = append(t.cur.said, append(json.RawMessage{}, item...))
		case strings.HasSuffix(itemType, "_call"):
			// Any other tool call item (a custom_tool_call, a local_shell_call
			// ...) is the client's to run: it ends the loop like a client
			// function call.
			t.cur.calls = append(t.cur.calls, t.clientItemCall(itemType, rawMembers(item)))
		}
		item = t.annotateItem(item)
		m["item"] = item
		t.addOutput(idx, item)
	}
	t.forward(event, m)
}

// clientItemCall is a tool call item other than a function call as the loop's
// client call: its call id and name (its type when it has none, or when the
// name is one of the injected tools, which only a function call can call).
func (t *responsesNativeFlavor) clientItemCall(itemType string, item map[string]json.RawMessage) inference.ToolCall {
	id := memberString(item["call_id"])
	if id == "" {
		id = memberString(item["id"])
	}
	name := memberString(item["name"])
	if name == "" || t.run.hn.h.injected[name] {
		name = itemType
	}
	return inference.ToolCall{ID: id, Name: name, Arguments: memberString(item["input"])}
}

// annotations is the url_citation annotations of text for the request's hits
// (none before the first search).
func (t *responsesNativeFlavor) annotations(text string) []any {
	hits := t.run.hn.h.hostedHits()
	if len(hits) == 0 || text == "" {
		return nil
	}
	return hostedAnnotations(hits, text)
}

// annotateItem gives a completed message item's output_text parts their
// url_citation annotations.
func (t *responsesNativeFlavor) annotateItem(item json.RawMessage) json.RawMessage {
	m := rawMembers(item)
	if memberString(m["type"]) != "message" {
		return item
	}
	var parts []map[string]json.RawMessage
	if json.Unmarshal(m["content"], &parts) != nil {
		return item
	}
	changed := false
	for _, p := range parts {
		if memberString(p["type"]) != "output_text" {
			continue
		}
		if anns := t.annotations(memberString(p["text"])); len(anns) > 0 {
			p["annotations"] = mustRaw(anns)
			changed = true
		}
	}
	if !changed {
		return item
	}
	m["content"] = mustRaw(parts)
	return mustRaw(m)
}

// holdCall keeps a function call's event until the call is complete; then an
// injected call is dropped (the loop runs it) and a client call is forwarded
// at the next output index.
func (t *responsesNativeFlavor) holdCall(oi int, c *heldCall, event, typ string, m map[string]json.RawMessage) {
	c.frames = append(c.frames, heldFrame{event: event, m: m})
	if id := memberString(m["item_id"]); id != "" {
		t.callItems[id] = oi
	}
	switch typ {
	case eventResponseOutputItemAdded:
		t.readHeldItem(oi, c, rawMembers(m["item"]))
	case "response.function_call_arguments.delta":
		c.argsDelta.WriteString(memberString(m["delta"]))
	case "response.function_call_arguments.done":
		if v := memberString(m["arguments"]); v != "" {
			c.args = v
		}
	case eventResponseOutputItemDone:
		t.readHeldItem(oi, c, rawMembers(m["item"]))
		t.releaseCall(oi, c, m["item"])
	}
}

// readHeldItem takes a held call's ids, name and arguments from its item.
func (t *responsesNativeFlavor) readHeldItem(oi int, c *heldCall, item map[string]json.RawMessage) {
	if v := memberString(item["id"]); v != "" {
		t.callItems[v] = oi
	}
	if v := memberString(item["call_id"]); v != "" {
		c.id = v
	}
	if v := memberString(item["name"]); v != "" {
		c.name = v
	}
	if v := memberString(item["arguments"]); v != "" {
		c.args = v
	}
}

// releaseCall ends holding a completed call: an injected call is dropped (the
// loop runs it), a client call's held events are forwarded at the next output
// index.
func (t *responsesNativeFlavor) releaseCall(oi int, c *heldCall, item json.RawMessage) {
	delete(t.held, oi)
	call := c.call()
	t.cur.calls = append(t.cur.calls, call)
	if t.run.hn.h.injected[call.Name] {
		for id, o := range t.callItems {
			if o == oi {
				t.dropped[id] = true
			}
		}
		return
	}
	idx := t.next
	t.next++
	t.idx[oi] = idx
	for _, fr := range c.frames {
		fr.m["output_index"] = mustRaw(idx)
		t.forward(fr.event, fr.m)
	}
	t.addOutput(idx, item)
}

func (t *responsesNativeFlavor) searchStarted(out hostedOutcome) {
	t.n++
	t.openID = hostedItemID(t.run.id, t.n)
	t.openIdx = t.next
	t.next++
	t.emit(eventResponseOutputItemAdded, map[string]any{"output_index": t.openIdx, "item": webSearchCallItem(t.openID, "in_progress", out)})
	t.emit("response.web_search_call.in_progress", map[string]any{"output_index": t.openIdx, "item_id": t.openID})
	t.emit("response.web_search_call.searching", map[string]any{"output_index": t.openIdx, "item_id": t.openID})
}

// searchRefused shows nothing: a call past the cap produces no item.
func (t *responsesNativeFlavor) searchRefused(hostedOutcome) {
	// Responses has no item for a refused call, so there is nothing to stream.
}

func (t *responsesNativeFlavor) searchDone(out hostedOutcome) {
	t.emit("response.web_search_call.completed", map[string]any{"output_index": t.openIdx, "item_id": t.openID})
	done := webSearchCallItem(t.openID, "completed", out)
	t.emit(eventResponseOutputItemDone, map[string]any{"output_index": t.openIdx, "item": done})
	t.addOutput(t.openIdx, done)
}

// answerText adds a whole message item with text (the limit answer of a round
// that produced none).
func (t *responsesNativeFlavor) answerText(text string) {
	id := "msg_" + t.run.id + "_limit"
	idx := t.next
	t.next++
	part := outputTextPart(text, nil)
	t.emit(eventResponseOutputItemAdded, map[string]any{"output_index": idx, "item": map[string]any{"id": id, "type": "message", "status": "in_progress", "role": "assistant", "content": []any{}}})
	t.emit("response.content_part.added", map[string]any{"item_id": id, "output_index": idx, "content_index": 0, "part": outputTextPart("", nil)})
	t.emit("response.output_text.delta", map[string]any{"item_id": id, "output_index": idx, "content_index": 0, "delta": text})
	t.emit("response.output_text.done", map[string]any{"item_id": id, "output_index": idx, "content_index": 0, "text": text})
	t.emit("response.content_part.done", map[string]any{"item_id": id, "output_index": idx, "content_index": 0, "part": part})
	item := map[string]any{"id": id, "type": "message", "status": "completed", "role": "assistant", "content": []any{part}}
	t.emit(eventResponseOutputItemDone, map[string]any{"output_index": idx, "item": item})
	t.addOutput(idx, item)
}

// finish writes the one terminal event: the last round's, with every round's
// items as its output, the summed usage and round one's response id. A
// buffered request gets that response object as its body.
func (t *responsesNativeFlavor) finish(provider.Response) error {
	resp := rawMembers(t.terminal["response"])
	if resp == nil {
		resp = map[string]json.RawMessage{"object": mustRaw("response"), "status": mustRaw("completed")}
	}
	resp["output"] = mustRaw(t.outputItems())
	if t.usage != nil {
		resp["usage"] = mustRaw(t.usage)
	}
	if t.respID != "" {
		resp["id"] = mustRaw(t.respID)
	}
	t.run.hn.echoClientTools(resp)
	if !t.run.live {
		return t.run.writeBody(resp)
	}
	t.terminal["response"] = mustRaw(resp)
	t.forward(t.terminalEvent, t.terminal)
	if t.sawDone {
		t.run.write([]byte("data: [DONE]\n\n"))
	}
	return nil
}

// fail ends the stream with response.failed.
func (t *responsesNativeFlavor) fail(message string) {
	t.emit(eventResponseFailed, map[string]any{"response": map[string]any{"id": t.respID, "object": "response", "status": "failed", "output": t.outputItems(), "error": map[string]any{"code": "provider.error", "message": message}}})
}

// messagesNativeFlavor turns Messages rounds into one Messages stream (or one
// buffered message).
type messagesNativeFlavor struct {
	run *hostedNativeRun
	cur *nativeRound
	// next is the client's content block index.
	next int
	// content is every client-visible completed block, in index order.
	content []any
	// message is round one's message_start message (the buffered body's base).
	message map[string]json.RawMessage
	// delta is the latest round's message_delta event.
	delta map[string]json.RawMessage
	// startUsage is the round's message_start usage; usage the summed usage.
	startUsage map[string]any
	usage      map[string]any
	n          int
	started    string
	idx        map[int]int
	held       map[int]*heldCall
	open       map[int]*openBlock
}

// openBlock is a forwarded content block being assembled (for the buffered
// body and the round's own blocks).
type openBlock struct {
	block                     map[string]json.RawMessage
	text, thinking, signature strings.Builder
}

func (b *openBlock) build() json.RawMessage {
	switch memberString(b.block["type"]) {
	case "text":
		b.block["text"] = mustRaw(memberString(b.block["text"]) + b.text.String())
	case "thinking":
		b.block["thinking"] = mustRaw(memberString(b.block["thinking"]) + b.thinking.String())
		b.block["signature"] = mustRaw(memberString(b.block["signature"]) + b.signature.String())
	}
	return mustRaw(b.block)
}

func (t *messagesNativeFlavor) beginRound(r *nativeRound) {
	t.cur = r
	t.idx = map[int]int{}
	t.held = map[int]*heldCall{}
	t.open = map[int]*openBlock{}
	t.startUsage = nil
	t.delta = nil
}

func (t *messagesNativeFlavor) forward(event string, m map[string]json.RawMessage) {
	t.run.write(sseBytes(event, mustRaw(m)))
}

func (t *messagesNativeFlavor) emit(eventType string, payload map[string]any) {
	payload["type"] = eventType
	t.run.write(sseBytes(eventType, mustRaw(payload)))
}

func (t *messagesNativeFlavor) frame(f sseFrame) error {
	m := rawMembers(f.data)
	if m == nil {
		t.run.write(sseBytes(f.event, f.data))
		return nil
	}
	typ := memberString(m["type"])
	if typ == "" {
		typ = f.event
	}
	event := f.event
	switch typ {
	case "message_start":
		msg := rawMembers(m["message"])
		t.startUsage = memberObject(msg["usage"])
		// One message_start: round one's.
		if t.run.rounds == 1 {
			t.message = msg
			t.forward(event, m)
		}
		return nil
	case "message_delta":
		t.delta = m
		return nil
	case "message_stop":
		var du map[string]any
		if t.delta != nil {
			du = memberObject(t.delta["usage"])
		}
		t.usage = sumUsageObjects(t.usage, overlayObject(t.startUsage, du))
		t.cur.terminal = true
		return nil
	case "error":
		t.cur.failed = true
		t.forward(event, m)
		return nil
	case "content_block_start", "content_block_delta", "content_block_stop":
		t.blockEvent(event, typ, m)
		return nil
	}
	t.forward(event, m)
	return nil
}

// blockEvent handles one content block event: a tool_use block is held until
// it stops, every other block is forwarded at its client index and assembled.
func (t *messagesNativeFlavor) blockEvent(event, typ string, m map[string]json.RawMessage) {
	i, ok := memberInt(m["index"])
	if !ok {
		t.forward(event, m)
		return
	}
	if c, held := t.held[i]; held {
		t.holdBlock(i, c, event, typ, m)
		return
	}
	if _, known := t.idx[i]; !known && t.startBlock(i, event, typ, m) {
		return
	}
	ob := t.open[i]
	switch typ {
	case "content_block_delta":
		t.blockDelta(ob, rawMembers(m["delta"]))
	case "content_block_stop":
		t.blockStop(i, ob)
	}
	m["index"] = mustRaw(t.idx[i])
	t.forward(event, m)
}

// startBlock handles the first event of block index i: a tool_use block
// starts being held (startBlock reports true, the event is held with it);
// any other block gets the client's next index and is opened for assembly.
func (t *messagesNativeFlavor) startBlock(i int, event, typ string, m map[string]json.RawMessage) bool {
	block := rawMembers(m["content_block"])
	if typ == "content_block_start" && memberString(block["type"]) == "tool_use" {
		c := &heldCall{id: memberString(block["id"]), name: memberString(block["name"]), input: block["input"]}
		t.held[i] = c
		t.holdBlock(i, c, event, typ, m)
		return true
	}
	t.idx[i] = t.next
	t.next++
	if block == nil {
		block = map[string]json.RawMessage{"type": mustRaw("text")}
	}
	t.open[i] = &openBlock{block: block}
	return false
}

// blockDelta keeps a delta's text or thinking for the round and, with ob
// non-nil, for the assembled block.
func (t *messagesNativeFlavor) blockDelta(ob *openBlock, d map[string]json.RawMessage) {
	switch memberString(d["type"]) {
	case "text_delta":
		s := memberString(d["text"])
		t.cur.text.WriteString(s)
		if ob != nil {
			ob.text.WriteString(s)
		}
	case "thinking_delta":
		s := memberString(d["thinking"])
		t.cur.reasoning.WriteString(s)
		if ob != nil {
			ob.thinking.WriteString(s)
		}
	case "signature_delta":
		if ob != nil {
			ob.signature.WriteString(memberString(d["signature"]))
		}
	}
}

// blockStop assembles a stopped block into the message's content (a text or
// thinking block is also the round's own output).
func (t *messagesNativeFlavor) blockStop(i int, ob *openBlock) {
	if ob == nil {
		return
	}
	block := ob.build()
	switch memberString(ob.block["type"]) {
	case "text", "thinking":
		t.cur.said = append(t.cur.said, block)
	}
	t.content = append(t.content, block)
	delete(t.open, i)
}

// holdBlock keeps a tool_use block's events until it stops; then an injected
// call is dropped and a client call forwarded at the next index.
func (t *messagesNativeFlavor) holdBlock(i int, c *heldCall, event, typ string, m map[string]json.RawMessage) {
	c.frames = append(c.frames, heldFrame{event: event, m: m})
	if typ == "content_block_delta" {
		if d := rawMembers(m["delta"]); memberString(d["type"]) == "input_json_delta" {
			c.argsDelta.WriteString(memberString(d["partial_json"]))
		}
		return
	}
	if typ != "content_block_stop" {
		return
	}
	delete(t.held, i)
	call := c.call()
	t.cur.calls = append(t.cur.calls, call)
	if t.run.hn.h.injected[call.Name] {
		return
	}
	idx := t.next
	t.next++
	t.idx[i] = idx
	for _, fr := range c.frames {
		fr.m["index"] = mustRaw(idx)
		t.forward(fr.event, fr.m)
	}
	t.content = append(t.content, map[string]any{"type": "tool_use", "id": call.ID, "name": call.Name, "input": toolInput(call.Arguments)})
}

func (t *messagesNativeFlavor) searchStarted(out hostedOutcome) {
	t.n++
	t.started = hostedSearchBlockID(t.run.id, t.n)
	idx := t.next
	t.next++
	input := map[string]any{"query": out.Query}
	t.emit("content_block_start", map[string]any{"index": idx, "content_block": map[string]any{"type": "server_tool_use", "id": t.started, "name": hostedToolSearch, "input": input}})
	t.emit("content_block_delta", map[string]any{"index": idx, "delta": map[string]any{"type": "input_json_delta", "partial_json": string(mustRaw(input))}})
	t.emit("content_block_stop", map[string]any{"index": idx})
}

func (t *messagesNativeFlavor) searchDone(out hostedOutcome) {
	use, result := t.run.s.searchResultBlocks(t.run.hn.h.principal, t.started, out)
	idx := t.next
	t.next++
	t.emit("content_block_start", map[string]any{"index": idx, "content_block": result})
	t.emit("content_block_stop", map[string]any{"index": idx})
	t.content = append(t.content, use, result)
}

func (t *messagesNativeFlavor) searchRefused(out hostedOutcome) {
	t.searchStarted(out)
	t.searchDone(out)
}

// answerText adds a whole text block (the limit answer of a round that
// produced none).
func (t *messagesNativeFlavor) answerText(text string) {
	idx := t.next
	t.next++
	t.emit("content_block_start", map[string]any{"index": idx, "content_block": map[string]any{"type": "text", "text": ""}})
	t.emit("content_block_delta", map[string]any{"index": idx, "delta": map[string]any{"type": "text_delta", "text": text}})
	t.emit("content_block_stop", map[string]any{"index": idx})
	t.content = append(t.content, map[string]any{"type": "text", "text": text})
}

// finish writes the one message_delta (the last round's, with the summed usage
// and usage.server_tool_use.web_search_requests) and the message_stop. A loop
// that ended without client calls on a round whose calls were all injected
// stops with end_turn, not tool_use. A buffered request gets round one's
// message with every round's blocks as its body.
func (t *messagesNativeFlavor) finish(final provider.Response) error {
	delta := rawMembers(t.delta["delta"])
	if delta == nil {
		delta = map[string]json.RawMessage{"stop_reason": mustRaw("end_turn"), "stop_sequence": json.RawMessage("null")}
	}
	if len(final.ToolCalls) == 0 && memberString(delta["stop_reason"]) == "tool_use" {
		delta["stop_reason"] = mustRaw("end_turn")
	}
	usage := t.usage
	if h := t.run.hn.h; h.used > 0 {
		usage = overlayObject(usage, map[string]any{"server_tool_use": map[string]any{"web_search_requests": h.used}})
	}
	if !t.run.live {
		body := t.message
		if body == nil {
			body = map[string]json.RawMessage{"type": mustRaw("message"), "role": mustRaw("assistant")}
		}
		content := t.content
		if content == nil {
			content = []any{}
		}
		body["content"] = mustRaw(content)
		body["stop_reason"] = delta["stop_reason"]
		if seq, ok := delta["stop_sequence"]; ok {
			body["stop_sequence"] = seq
		}
		if usage != nil {
			body["usage"] = mustRaw(usage)
		}
		return t.run.writeBody(body)
	}
	ev := t.delta
	if ev == nil {
		ev = map[string]json.RawMessage{"type": mustRaw("message_delta")}
	}
	ev["delta"] = mustRaw(delta)
	if usage != nil {
		ev["usage"] = mustRaw(usage)
	}
	t.forward("message_delta", ev)
	t.emit("message_stop", map[string]any{})
	return nil
}

// fail ends the stream with an error event.
func (t *messagesNativeFlavor) fail(message string) {
	t.emit("error", map[string]any{"error": map[string]any{"type": "api_error", "message": message}})
}
