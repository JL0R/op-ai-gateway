// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"encoding/json"
	"fmt"
	"op-ai-gateway/internal/inference"
	"strconv"
	"strings"
	"time"
)

// responsesStreamWriter shapes the OpenAI Responses streaming event sequence
// for completeStreamResponses: response.created -> output_item.added ->
// content_part.added -> output_text.delta* -> output_text.done ->
// content_part.done -> output_item.done -> response.completed. Each event is a
// named SSE frame (`event: <type>` + `data: <json>`) carrying its own `type`
// and an incrementing `sequence_number`. Output items get a contiguous
// output_index in emission order. The reasoning item opens first, then the
// message, then function calls, each lazily, so a turn omits the items it
// doesn't produce (a tool-only turn puts its function_call at index 0).
//
// A hosted web search request streams several upstream rounds into one
// response: each round's reasoning and message items close at its end
// (endRound) and the next round opens fresh ones, with the round number as an
// id suffix; the first round's ids are those of a single-round stream.
type responsesStreamWriter struct {
	ss        *streamSession
	model     string
	id        string
	respID    string
	createdAt int64
	seq       int
	nextOut   int
	round     int
	output    []any
	// annotate, when set, gives a closing message text its annotations
	// (hosted web search: url_citation for cited result URLs).
	annotate func(text string) []any

	reasoningID     string
	reasoningOpened bool
	reasoningIdx    int
	reasoning       strings.Builder
	msgID           string
	messageOpened   bool
	msgIdx          int
	text            strings.Builder
}

func newResponsesStreamWriter(ss *streamSession, model, id string) *responsesStreamWriter {
	w := &responsesStreamWriter{ss: ss, model: model, id: id, respID: "resp_" + id, createdAt: time.Now().Unix(), output: []any{}}
	w.resetRound()
	return w
}

// resetRound starts the next round's reasoning and message items.
func (w *responsesStreamWriter) resetRound() {
	suffix := ""
	if w.round > 0 {
		suffix = "_" + strconv.Itoa(w.round)
	}
	w.reasoningID, w.msgID = "rs_"+w.id+suffix, "msg_"+w.id+suffix
	w.reasoningOpened, w.messageOpened = false, false
	w.reasoningIdx, w.msgIdx = 0, 0
	w.reasoning.Reset()
	w.text.Reset()
}

func (w *responsesStreamWriter) event(eventType string, payload map[string]any) error {
	payload["type"] = eventType
	payload["sequence_number"] = w.seq
	w.seq++
	data, _ := json.Marshal(payload)
	return w.ss.emit(fmt.Sprintf("event: %s\ndata: %s\n\n", eventType, data))
}

// responseObject builds the `response` envelope embedded in response.created /
// .in_progress / .completed / .failed; output and usage are filled only once known.
func (w *responsesStreamWriter) responseObject(status string, output []any, usage *inference.Usage) map[string]any {
	obj := map[string]any{
		"id":         w.respID,
		"object":     "response",
		"created_at": w.createdAt,
		"status":     status,
		"model":      w.model,
		"output":     output,
	}
	if usage != nil {
		obj["usage"] = map[string]any{
			"input_tokens":  usage.InputTokens,
			"output_tokens": usage.OutputTokens,
			"total_tokens":  usage.TotalTokens,
		}
	}
	return obj
}

func (w *responsesStreamWriter) messageItem(status string, content []any) map[string]any {
	return map[string]any{"id": w.msgID, "type": "message", "status": status, "role": "assistant", "content": content}
}

func outputTextPart(text string, annotations []any) map[string]any {
	if annotations == nil {
		annotations = []any{}
	}
	return map[string]any{"type": "output_text", "text": text, "annotations": annotations}
}

// functionCallItem builds a Responses function_call output item. call_id is the
// correlation key the client echoes back in the next function_call_output; the
// item id is a distinct "fc_"-prefixed id; arguments is passed verbatim (the
// caller uses "" for the added event and the full JSON string when done).
func functionCallItem(status string, tc inference.ToolCall, arguments string) map[string]any {
	callID := tc.ID
	if callID == "" {
		callID = "call_" + tc.Name
	}
	return map[string]any{
		"type":      "function_call",
		"id":        "fc_" + callID,
		"call_id":   callID,
		"name":      tc.Name,
		"arguments": arguments,
		"status":    status,
	}
}

// reasoningItem builds a Responses `reasoning` output item, matching llama.cpp's
// shape: id, empty summary, a reasoning_text content block (empty until known),
// empty encrypted_content. Codex records it and replays it next turn.
func (w *responsesStreamWriter) reasoningItem(text string) map[string]any {
	content := []any{}
	if text != "" {
		content = append(content, map[string]any{"type": "reasoning_text", "text": text})
	}
	return map[string]any{"id": w.reasoningID, "type": "reasoning", "summary": []any{}, "content": content, "encrypted_content": ""}
}

func (w *responsesStreamWriter) openReasoning() {
	if w.reasoningOpened {
		return
	}
	w.reasoningOpened = true
	w.reasoningIdx = w.nextOut
	w.nextOut++
	_ = w.event(eventResponseOutputItemAdded, map[string]any{"output_index": w.reasoningIdx, "item": w.reasoningItem("")})
}

func (w *responsesStreamWriter) openMessage() {
	if w.messageOpened {
		return
	}
	w.messageOpened = true
	w.msgIdx = w.nextOut
	w.nextOut++
	_ = w.event(eventResponseOutputItemAdded, map[string]any{"output_index": w.msgIdx, "item": w.messageItem("in_progress", []any{})})
	_ = w.event("response.content_part.added", map[string]any{"item_id": w.msgID, "output_index": w.msgIdx, "content_index": 0, "part": outputTextPart("", nil)})
}

// begin emits the opening frames: the response is created + in_progress. The
// message item is announced later, on demand (see openMessage).
func (w *responsesStreamWriter) begin() {
	_ = w.event("response.created", map[string]any{"response": w.responseObject("in_progress", []any{}, nil)})
	_ = w.event("response.in_progress", map[string]any{"response": w.responseObject("in_progress", []any{}, nil)})
}

// handler is the provider-stream callback of one round. Reasoning (the model's
// analysis channel) streams as its own `reasoning` item, emitted BEFORE the
// answer (matching llama.cpp) so Codex records the chain-of-thought and
// replays it next turn. Tool calls are buffered into calls: they are emitted
// as function_call items after the message item closes (Codex reconstructs the
// call from the output_item.done item). usage, when not nil, receives the
// completed event's usage.
func (w *responsesStreamWriter) handler(calls *[]inference.ToolCall, usage *inference.Usage) func(inference.StreamEvent) error {
	return func(ev inference.StreamEvent) error {
		switch ev.Type {
		case inference.StreamEventTextDelta:
			return w.textDelta(ev)
		case inference.StreamEventToolCall:
			if ev.ToolCall != nil {
				*calls = append(*calls, *ev.ToolCall)
			}
		case inference.StreamEventCompleted:
			if ev.Usage != nil && usage != nil {
				*usage = *ev.Usage
			}
		}
		return nil
	}
}

// textDelta streams one delta's reasoning, then its text.
func (w *responsesStreamWriter) textDelta(ev inference.StreamEvent) error {
	if err := w.reasoningDelta(ev.Reasoning); err != nil {
		return err
	}
	return w.answerDelta(ev.Text)
}

func (w *responsesStreamWriter) reasoningDelta(reasoning string) error {
	if reasoning == "" {
		return nil
	}
	w.openReasoning()
	w.reasoning.WriteString(reasoning)
	return w.event("response.reasoning_text.delta", map[string]any{"item_id": w.reasoningID, "output_index": w.reasoningIdx, "content_index": 0, "delta": reasoning})
}

func (w *responsesStreamWriter) answerDelta(text string) error {
	if text == "" {
		return nil
	}
	w.openMessage() // ensure the message item exists before its first delta
	w.text.WriteString(text)
	return w.event("response.output_text.delta", map[string]any{"item_id": w.msgID, "output_index": w.msgIdx, "content_index": 0, "delta": text})
}

// closeItems closes the round's reasoning item (lowest index) when the model
// produced any, then its message item when it was opened or forceMessage is set
// (a plain, possibly empty, text turn keeps its message item; a tool-only turn
// omits it so the function_call takes the message's slot).
func (w *responsesStreamWriter) closeItems(forceMessage bool) {
	if w.reasoningOpened {
		rtext := w.reasoning.String()
		_ = w.event("response.reasoning_text.done", map[string]any{"item_id": w.reasoningID, "output_index": w.reasoningIdx, "content_index": 0, "text": rtext})
		reasoningDone := w.reasoningItem(rtext)
		_ = w.event(eventResponseOutputItemDone, map[string]any{"output_index": w.reasoningIdx, "item": reasoningDone})
		w.output = append(w.output, reasoningDone)
	}
	if w.messageOpened || forceMessage {
		w.openMessage() // no-op if already opened; opens an empty item for an empty answer
		text := w.text.String()
		var annotations []any
		if w.annotate != nil {
			annotations = w.annotate(text)
		}
		for i, a := range annotations {
			_ = w.event("response.output_text.annotation.added", map[string]any{"item_id": w.msgID, "output_index": w.msgIdx, "content_index": 0, "annotation_index": i, "annotation": a})
		}
		_ = w.event("response.output_text.done", map[string]any{"item_id": w.msgID, "output_index": w.msgIdx, "content_index": 0, "text": text})
		_ = w.event("response.content_part.done", map[string]any{"item_id": w.msgID, "output_index": w.msgIdx, "content_index": 0, "part": outputTextPart(text, annotations)})
		completedItem := w.messageItem("completed", []any{outputTextPart(text, annotations)})
		_ = w.event(eventResponseOutputItemDone, map[string]any{"output_index": w.msgIdx, "item": completedItem})
		w.output = append(w.output, completedItem)
	}
}

// endRound closes a round that continues with another one: its items close
// (no empty message is forced) and the next round's ids are prepared.
func (w *responsesStreamWriter) endRound() {
	w.closeItems(false)
	w.round++
	w.resetRound()
}

// functionCalls emits each tool call as a function_call item. Codex
// reconstructs the call from output_item.done; the arguments delta/done are
// emitted for other Responses clients that accumulate them (added carries
// empty arguments).
func (w *responsesStreamWriter) functionCalls(toolCalls []inference.ToolCall) {
	for _, tc := range toolCalls {
		outIdx := w.nextOut
		w.nextOut++
		args := tc.Arguments
		if strings.TrimSpace(args) == "" {
			args = "{}"
		}
		added := functionCallItem("in_progress", tc, "")
		itemID := added["id"]
		_ = w.event(eventResponseOutputItemAdded, map[string]any{"output_index": outIdx, "item": added})
		_ = w.event("response.function_call_arguments.delta", map[string]any{"item_id": itemID, "output_index": outIdx, "delta": args})
		_ = w.event("response.function_call_arguments.done", map[string]any{"item_id": itemID, "output_index": outIdx, "name": tc.Name, "arguments": args})
		doneItem := functionCallItem("completed", tc, args)
		_ = w.event(eventResponseOutputItemDone, map[string]any{"output_index": outIdx, "item": doneItem})
		w.output = append(w.output, doneItem)
	}
}

// completed emits the terminal response.completed with every closed item.
func (w *responsesStreamWriter) completed(usage inference.Usage) {
	_ = w.event("response.completed", map[string]any{"response": w.responseObject("completed", w.output, &usage)})
}

// failed emits the terminal response.failed with code and message.
func (w *responsesStreamWriter) failed(code, message string) {
	failed := w.responseObject("failed", []any{}, nil)
	failed["error"] = map[string]any{"code": code, "message": message}
	_ = w.event(eventResponseFailed, map[string]any{"response": failed})
}
