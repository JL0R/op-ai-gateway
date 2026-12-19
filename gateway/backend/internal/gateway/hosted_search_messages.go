// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/compat"
	"op-ai-gateway/internal/inference"
	"op-ai-gateway/internal/mcpgw"
	"op-ai-gateway/internal/mcpgw/websearch"
	"op-ai-gateway/internal/provider"
	"strconv"
	"strings"
)

// What Claude Code sees of a hosted web search (spec §15.4): every executed
// search is a server_tool_use block (id srvtoolu_…, name web_search, input
// {query}) followed by a web_search_tool_result block whose web_search_result
// entries carry url, title, page_age when known and their own encrypted_content
// (sealSearchResult). usage.server_tool_use.web_search_requests counts them.

// messagesHostedRequest is the hosted web search candidate of a Messages
// request: nil unless the token names an instance and the body carries the
// web_search_20250305 tool. Earlier searches of the history (spec §15.5) are
// unsealed for the token's principal and become the noted messages, which the
// translate path uses only once the search runs.
func (s *Server) messagesHostedRequest(token auth.Token, raw []byte) *hostedRequest {
	if token.HostedWebSearchServerID == "" {
		return nil
	}
	spec := compat.AnthropicHostedWebSearch(raw)
	if !spec.Present {
		return nil
	}
	hr := hostedRequestFor(token, inference.APIFlavorAnthropicMessages, spec, nil)
	if hr == nil || !bytes.Contains(raw, []byte(`"web_search_tool_result"`)) && !bytes.Contains(raw, []byte(`"server_tool_use"`)) {
		return hr
	}
	replays := compat.AnthropicReplayedSearches(raw)
	if len(replays) == 0 {
		return hr
	}
	p := mcpgw.Principal{Token: token}
	texts := make(map[string]string, len(replays))
	for _, rs := range replays {
		var hits []websearch.Hit
		for _, sealed := range rs.Sealed {
			// A result of another principal, or one that does not open, is empty.
			if hit, ok := s.openSearchResult(p, sealed); ok {
				hits = append(hits, hit)
			}
		}
		if len(hits) > 0 {
			texts[rs.ToolUseID] = websearch.FormatHits(hits)
		}
	}
	if req, err := compat.ParseAnthropicMessagesReplaying(raw, texts); err == nil {
		hr.notes = req.Messages
	}
	return hr
}

// searchResultBlocks is the server_tool_use block and the web_search_tool_result
// block of one executed search.
func (s *Server) searchResultBlocks(p mcpgw.Principal, id string, out hostedOutcome) (use, result map[string]any) {
	use = map[string]any{"type": "server_tool_use", "id": id, "name": hostedToolSearch, "input": map[string]any{"query": out.Query}}
	var content any
	if out.IsError {
		content = map[string]any{"type": "web_search_tool_result_error", "error_code": "unavailable"}
	} else {
		results := make([]any, 0, len(out.Hits))
		for _, h := range out.Hits {
			enc, err := s.sealSearchResult(p, h)
			if err != nil {
				slog.Warn("hosted web search: a result could not be sealed and is left out", "error", err)
				continue
			}
			entry := map[string]any{"type": "web_search_result", "url": h.URL, "title": h.Title, "encrypted_content": enc}
			if h.PageAge != "" {
				entry["page_age"] = h.PageAge
			}
			results = append(results, entry)
		}
		content = results
	}
	result = map[string]any{"type": "web_search_tool_result", "tool_use_id": id, "content": content}
	return use, result
}

// hostedSearchBlockID is the id of the request's n-th server_tool_use block.
func hostedSearchBlockID(reqID string, n int) string {
	return "srvtoolu_" + reqID + "_" + strconv.Itoa(n)
}

// messagesBufferedSink collects the content blocks of a non-streaming answer:
// the thinking and text of a round that went on to search and the search
// blocks, in order, ahead of the final round's own content.
type messagesBufferedSink struct {
	s     *Server
	reqID string
	hs    *hostedSearch
	n     int
	items []any
	// started is the id of the block searchStarted opened.
	started string
}

func (k *messagesBufferedSink) roundEnd(resp provider.Response) {
	if resp.Reasoning != "" {
		k.items = append(k.items, compat.AnthropicThinkingBlock{Type: "thinking", Thinking: resp.Reasoning})
	}
	if resp.Text != "" {
		k.items = append(k.items, compat.AnthropicTextBlock{Type: "text", Text: resp.Text})
	}
}

func (k *messagesBufferedSink) searchStarted(hostedOutcome) {
	k.n++
	k.started = hostedSearchBlockID(k.reqID, k.n)
}

func (k *messagesBufferedSink) searchDone(out hostedOutcome) {
	use, result := k.s.searchResultBlocks(k.hs.principal, k.started, out)
	k.items = append(k.items, use, result)
}

// answerText is a no-op: the buffered answer renders the loop's final text.
func (k *messagesBufferedSink) answerText(string) {}

// messagesBody puts the hosted search's blocks ahead of a non-streaming
// Messages body's own content and reports the searches in the usage. Without an
// active search the body is returned as it is.
func (hr *hostedRequest) messagesBody(body compat.AnthropicMessageResponseBody) any {
	if hr == nil || hr.search == nil {
		return body
	}
	body.Content = append(append([]any{}, hr.items...), body.Content...)
	if hr.search.used > 0 {
		body.Usage.ServerToolUse = &compat.AnthropicServerToolUse{WebSearchRequests: hr.search.used}
	}
	return body
}

// anthropicStreamBlocks assigns the content block indexes of an Anthropic
// Messages stream, contiguous in emission order, and opens the thinking and
// text blocks lazily so a turn omits the blocks it does not produce. Anthropic
// streams one block at a time, so a thinking block is fully stopped before the
// text block starts. A hosted search streams several rounds into one message:
// endRound closes the open blocks and the next round opens fresh ones.
type anthropicStreamBlocks struct {
	emit func(eventType string, payload map[string]any) error
	next int

	thinkingOpened, thinkingClosed bool
	thinkingIdx                    int
	textOpened                     bool
	textIdx                        int

	// roundText and roundReasoning are what the current round streamed, for the
	// hosted loop.
	roundText, roundReasoning strings.Builder
}

func (b *anthropicStreamBlocks) openThinking() {
	if b.thinkingOpened {
		return
	}
	b.thinkingOpened = true
	b.thinkingIdx = b.next
	b.next++
	_ = b.emit("content_block_start", map[string]any{"index": b.thinkingIdx, "content_block": map[string]any{"type": "thinking", "thinking": ""}})
}

func (b *anthropicStreamBlocks) closeThinking() {
	if !b.thinkingOpened || b.thinkingClosed {
		return
	}
	b.thinkingClosed = true
	// Anthropic thinking blocks carry a signature; on the translate path we mint
	// none, so emit an empty signature_delta before the stop (mirroring llama.cpp).
	_ = b.emit("content_block_delta", map[string]any{"index": b.thinkingIdx, "delta": map[string]any{"type": "signature_delta", "signature": ""}})
	_ = b.emit("content_block_stop", map[string]any{"index": b.thinkingIdx})
}

func (b *anthropicStreamBlocks) openText() {
	if b.textOpened {
		return
	}
	b.closeThinking() // a thinking block must be fully closed before the text block starts
	b.textOpened = true
	b.textIdx = b.next
	b.next++
	_ = b.emit("content_block_start", map[string]any{"index": b.textIdx, "content_block": map[string]any{"type": "text", "text": ""}})
}

func (b *anthropicStreamBlocks) closeText() {
	_ = b.emit("content_block_stop", map[string]any{"index": b.textIdx})
}

// endRound closes the round's open blocks and readies the next round's.
func (b *anthropicStreamBlocks) endRound() {
	b.closeThinking()
	if b.textOpened {
		b.closeText()
	}
	b.thinkingOpened, b.thinkingClosed, b.textOpened = false, false, false
}

// handler is the stream handler of one round: reasoning and text stream live
// (reasoning first, as a thinking block, so Claude Code records the
// chain-of-thought and replays it next turn), tool calls are buffered into
// calls, and the completed event fills usage and finish.
func (b *anthropicStreamBlocks) handler(calls *[]inference.ToolCall, usage *inference.Usage, finish *string) func(inference.StreamEvent) error {
	return func(ev inference.StreamEvent) error {
		switch ev.Type {
		case inference.StreamEventTextDelta:
			if ev.Reasoning != "" {
				b.roundReasoning.WriteString(ev.Reasoning)
				b.openThinking() // ensure the thinking block exists before its first delta
				if err := b.emit("content_block_delta", map[string]any{"index": b.thinkingIdx, "delta": map[string]any{"type": "thinking_delta", "thinking": ev.Reasoning}}); err != nil {
					return err
				}
			}
			if ev.Text != "" {
				b.roundText.WriteString(ev.Text)
				b.openText() // ensure the text block exists (closing any thinking block first)
				if err := b.emit("content_block_delta", map[string]any{"index": b.textIdx, "delta": map[string]any{"type": "text_delta", "text": ev.Text}}); err != nil {
					return err
				}
			}
		case inference.StreamEventToolCall:
			// Buffered; emitted as tool_use blocks after the text block closes.
			if ev.ToolCall != nil {
				*calls = append(*calls, *ev.ToolCall)
			}
		case inference.StreamEventCompleted:
			if ev.Usage != nil {
				*usage = *ev.Usage
			}
			*finish = ev.FinishReason
		}
		return nil
	}
}

// streamHostedMessages runs the hosted search loop of a streaming Messages
// request: each round streams through blocks (text live, tool calls
// buffered), each executed search becomes a server_tool_use block and a
// web_search_tool_result block. It returns the final round's answer (client
// tool calls only) with the usage of every round summed.
func (s *Server) streamHostedMessages(ss *streamSession, blocks *anthropicStreamBlocks, hs *hostedSearch, req inference.Request) (provider.Response, error) {
	sink := &messagesStreamSink{s: s, ss: ss, b: blocks, hs: hs, reqID: ss.id}
	round := func(rq *inference.Request) (provider.Response, error) {
		var calls []inference.ToolCall
		var u inference.Usage
		var finish string
		blocks.roundText.Reset()
		blocks.roundReasoning.Reset()
		_, err := ss.streamRound(*rq, blocks.handler(&calls, &u, &finish))
		*rq = ss.req
		return provider.Response{Text: blocks.roundText.String(), Reasoning: blocks.roundReasoning.String(), ToolCalls: calls, Usage: u, FinishReason: finish}, err
	}
	return hs.run(ss.r.Context(), s, req, round, sink)
}

// messagesStreamSink frames the loop's blocks as Messages SSE events.
type messagesStreamSink struct {
	s       *Server
	ss      *streamSession
	b       *anthropicStreamBlocks
	hs      *hostedSearch
	reqID   string
	n       int
	started string
}

func (k *messagesStreamSink) roundEnd(provider.Response) {
	k.b.endRound()
	k.ss.holdWatchdog()
}

// searchStarted streams the server_tool_use block, which also keeps the stream
// alive while the search runs. The query rides on the start (as the spec's
// block shows it) and on an input_json_delta (which is where clients that
// start the input empty read it from).
func (k *messagesStreamSink) searchStarted(out hostedOutcome) {
	k.n++
	k.started = hostedSearchBlockID(k.reqID, k.n)
	idx := k.b.next
	k.b.next++
	input := map[string]any{"query": out.Query}
	args, _ := json.Marshal(input)
	_ = k.b.emit("content_block_start", map[string]any{"index": idx, "content_block": map[string]any{"type": "server_tool_use", "id": k.started, "name": hostedToolSearch, "input": input}})
	_ = k.b.emit("content_block_delta", map[string]any{"index": idx, "delta": map[string]any{"type": "input_json_delta", "partial_json": string(args)}})
	_ = k.b.emit("content_block_stop", map[string]any{"index": idx})
}

func (k *messagesStreamSink) searchDone(out hostedOutcome) {
	_, result := k.s.searchResultBlocks(k.hs.principal, k.started, out)
	idx := k.b.next
	k.b.next++
	_ = k.b.emit("content_block_start", map[string]any{"index": idx, "content_block": result})
	_ = k.b.emit("content_block_stop", map[string]any{"index": idx})
}

// answerText streams the limit answer into the message's text block.
func (k *messagesStreamSink) answerText(text string) {
	k.b.openText()
	k.b.roundText.WriteString(text)
	_ = k.b.emit("content_block_delta", map[string]any{"index": k.b.textIdx, "delta": map[string]any{"type": "text_delta", "text": text}})
}
