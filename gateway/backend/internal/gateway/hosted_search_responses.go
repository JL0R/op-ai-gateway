// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"op-ai-gateway/internal/compat"
	"op-ai-gateway/internal/inference"
	"op-ai-gateway/internal/mcpgw/websearch"
	"op-ai-gateway/internal/provider"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// What Codex sees of a hosted web search (MCP Gateway §11.3): every executed call is
// a web_search_call output item, as OpenAI's own search produces, with the
// action it took ({type:"search",query} or {type:"open_page",url}). Results
// are never sent to the client; the answer's text carries url_citation
// annotations for result URLs it cites.

// webSearchCallItem is the web_search_call output item of one executed call.
func webSearchCallItem(id, status string, out hostedOutcome) map[string]any {
	action := map[string]any{"type": "search", "query": out.Query}
	if out.Action == hostedToolOpenPage {
		action = map[string]any{"type": "open_page", "url": out.URL}
	}
	return map[string]any{"id": id, "type": "web_search_call", "status": status, "action": action}
}

// hostedItemID is the id of the request's n-th web_search_call item.
func hostedItemID(reqID string, n int) string {
	return "ws_" + reqID + "_" + strconv.Itoa(n)
}

// streamHostedResponses runs the hosted search loop of a streaming Responses
// request on the session: each round streams through rw (text live, tool
// calls buffered), each executed call becomes a web_search_call item framed by
// its progress events, which also keep the stream alive between rounds. It
// returns the final round's answer (client tool calls only) with the usage of
// every round summed.
func (s *Server) streamHostedResponses(ss *streamSession, rw *responsesStreamWriter, hs *hostedSearch, req inference.Request) (provider.Response, error) {
	rw.annotate = func(text string) []any { return hostedAnnotations(hs.hostedHits(), text) }
	sink := &responsesStreamSink{rw: rw, ss: ss}
	round := func(rq *inference.Request) (provider.Response, error) {
		var calls []inference.ToolCall
		u, err := ss.streamRound(*rq, rw.handler(&calls, nil))
		*rq = ss.req
		return provider.Response{Text: rw.text.String(), Reasoning: rw.reasoning.String(), ToolCalls: calls, Usage: u}, err
	}
	return hs.run(ss.r.Context(), s, req, round, sink)
}

// responsesStreamSink frames the loop's items as Responses SSE events.
type responsesStreamSink struct {
	rw      *responsesStreamWriter
	ss      *streamSession
	n       int
	openIdx int
	openID  string
}

func (k *responsesStreamSink) roundEnd(provider.Response) {
	k.rw.endRound()
	k.ss.holdWatchdog()
}

func (k *responsesStreamSink) searchStarted(out hostedOutcome) {
	k.n++
	k.openID = hostedItemID(k.rw.id, k.n)
	k.openIdx = k.rw.nextOut
	k.rw.nextOut++
	_ = k.rw.event(eventResponseOutputItemAdded, map[string]any{"output_index": k.openIdx, "item": webSearchCallItem(k.openID, "in_progress", out)})
	_ = k.rw.event("response.web_search_call.in_progress", map[string]any{"output_index": k.openIdx, "item_id": k.openID})
	_ = k.rw.event("response.web_search_call.searching", map[string]any{"output_index": k.openIdx, "item_id": k.openID})
}

// answerText streams text into the round's message item, as a delta.
func (k *responsesStreamSink) answerText(text string) {
	k.rw.openMessage()
	k.rw.text.WriteString(text)
	_ = k.rw.event("response.output_text.delta", map[string]any{"item_id": k.rw.msgID, "output_index": k.rw.msgIdx, "content_index": 0, "delta": text})
}

// searchRefused shows nothing: a call past the cap produces no item.
func (k *responsesStreamSink) searchRefused(hostedOutcome) {
	// Responses has no item for a refused call, so there is nothing to stream.
}

func (k *responsesStreamSink) searchDone(out hostedOutcome) {
	_ = k.rw.event("response.web_search_call.completed", map[string]any{"output_index": k.openIdx, "item_id": k.openID})
	done := webSearchCallItem(k.openID, "completed", out)
	_ = k.rw.event(eventResponseOutputItemDone, map[string]any{"output_index": k.openIdx, "item": done})
	k.rw.output = append(k.rw.output, done)
}

// responsesBufferedSink collects the items of a non-streaming answer: the
// reasoning and text of a round that went on to search (as its own reasoning
// and message items, as the stream shows them) and the web_search_call items,
// in order, ahead of the final round's output. The body's top-level
// output_text stays the final round's text.
type responsesBufferedSink struct {
	reqID    string
	hs       *hostedSearch
	n        int
	itemList []any
}

func (k *responsesBufferedSink) roundEnd(resp provider.Response) {
	if resp.Reasoning != "" {
		k.itemList = append(k.itemList, compat.OpenAIResponsesReasoning{
			Type:    "reasoning",
			ID:      "rs_" + k.reqID + "_" + strconv.Itoa(k.hs.rounds),
			Summary: []any{},
			Content: []compat.OpenAIResponsesReasoningText{{Type: "reasoning_text", Text: resp.Reasoning}},
		})
	}
	if resp.Text == "" {
		return
	}
	k.itemList = append(k.itemList, compat.OpenAIResponsesMessage{
		Type:    "message",
		ID:      "msg_" + k.reqID + "_" + strconv.Itoa(k.hs.rounds),
		Status:  "completed",
		Role:    "assistant",
		Content: []compat.OpenAIResponsesContentBlock{{Type: "output_text", Text: resp.Text, Annotations: hostedAnnotations(k.hs.hostedHits(), resp.Text)}},
	})
}

func (k *responsesBufferedSink) searchStarted(hostedOutcome) {
	// The buffered answer shows only finished calls; searchDone adds the item.
}

// searchRefused shows nothing: a call past the cap produces no item.
func (k *responsesBufferedSink) searchRefused(hostedOutcome) {
	// Responses has no item for a refused call, so there is nothing to collect.
}

func (k *responsesBufferedSink) items() []any { return k.itemList }

// answerText is a no-op: the buffered answer renders the loop's final text.
func (k *responsesBufferedSink) answerText(string) {
	// Nothing to collect: the buffered body carries the loop's final text.
}

func (k *responsesBufferedSink) searchDone(out hostedOutcome) {
	k.n++
	k.itemList = append(k.itemList, webSearchCallItem(hostedItemID(k.reqID, k.n), "completed", out))
}

// responsesBody puts the hosted search's items ahead of a non-streaming
// Responses body's own output and annotates its message text. Without an
// active search the body is returned as it is.
func (hr *hostedRequest) responsesBody(body compat.OpenAIResponsesResponseBody) any {
	if hr == nil || hr.search == nil {
		return body
	}
	hits := hr.search.hostedHits()
	for i, item := range body.Output {
		msg, ok := item.(compat.OpenAIResponsesMessage)
		if !ok {
			continue
		}
		for j := range msg.Content {
			if a := hostedAnnotations(hits, msg.Content[j].Text); len(a) > 0 {
				msg.Content[j].Annotations = a
			}
		}
		body.Output[i] = msg
	}
	body.Output = append(append([]any{}, hr.items...), body.Output...)
	return body
}

// hostedAnnotations is the url_citation annotations of text: one for the first
// place each result URL (or the URL without its trailing slash) appears, with
// the result's title, ordered by position. Indices count characters. An empty
// list is an empty (not nil) slice.
func hostedAnnotations(hits []websearch.Hit, text string) []any {
	type cite struct {
		start, end int
		hit        websearch.Hit
	}
	var cites []cite
	seen := map[string]bool{}
	for _, h := range hits {
		if h.URL == "" || seen[h.URL] {
			continue
		}
		seen[h.URL] = true
		u := h.URL
		i := strings.Index(text, u)
		if i < 0 {
			u = strings.TrimRight(h.URL, "/")
			if u == "" {
				continue
			}
			if i = strings.Index(text, u); i < 0 {
				continue
			}
		}
		start := utf8.RuneCountInString(text[:i])
		cites = append(cites, cite{start: start, end: start + utf8.RuneCountInString(u), hit: h})
	}
	sort.SliceStable(cites, func(a, b int) bool { return cites[a].start < cites[b].start })
	out := make([]any, 0, len(cites))
	for _, c := range cites {
		out = append(out, map[string]any{"type": "url_citation", "url": c.hit.URL, "title": c.hit.Title, "start_index": c.start, "end_index": c.end})
	}
	return out
}
