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
	"unicode/utf8"
)

// What Claude Code sees of a hosted web search (MCP Gateway §12): every executed
// search is a server_tool_use block (id srvtoolu_…, name web_search, input
// {query}) followed by a web_search_tool_result block whose web_search_result
// entries carry url, title, page_age when known and their own encrypted_content
// (sealSearchResult). usage.server_tool_use.web_search_requests counts them.

// messagesHostedRequest is the hosted web search candidate of a Messages
// request: nil unless the token names an instance and the body carries the
// web_search_20250305 tool. Earlier searches of the history (MCP Gateway §12) are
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
	// Unsealing waits until the search is known to run on the resolved target.
	hr.lazyNotes = func() []inference.Message { return s.replayedMessages(token, raw, replays) }
	return hr
}

// replayedMessages is the request's messages with its earlier searches as a
// web_search call and its result, the results unsealed for the token's
// principal (nil when the history does not parse).
func (s *Server) replayedMessages(token auth.Token, raw []byte, replays []compat.ReplayedSearch) []inference.Message {
	req, err := compat.ParseAnthropicMessagesReplaying(raw, s.replayedSearchTexts(token, replays))
	if err != nil {
		return nil
	}
	return req.Messages
}

// replayedSearchTexts maps each earlier search's server_tool_use id to the
// formatted hits of its results, unsealed for the token's principal. A result
// of another principal, or one that does not open, is left out; a search left
// without hits has no entry (an empty result). The translate path and the
// native passthrough's history edit (hostedHistory) both read it.
func (s *Server) replayedSearchTexts(token auth.Token, replays []compat.ReplayedSearch) map[string]string {
	p := mcpgw.Principal{Token: token}
	texts := make(map[string]string, len(replays))
	for _, rs := range replays {
		var hits []websearch.Hit
		for _, sealed := range rs.Sealed {
			if hit, ok := s.openSearchResult(p, sealed); ok {
				hits = append(hits, hit)
			}
		}
		if len(hits) > 0 {
			texts[rs.ToolUseID] = websearch.FormatHits(hits)
		}
	}
	return texts
}

// anthropicSearchErrorCode is the error_code of the web_search_tool_result_error
// of a failed search: the vendor's code for the instance's tool error, so the
// client can show the real reason (Claude Code prints it).
func anthropicSearchErrorCode(out hostedOutcome) string {
	switch out.ErrorCode {
	case hostedLimitReachedCode:
		return "max_uses_exceeded"
	case "rate_limited", "provider_rate_limited": // the instance's rate limit, the provider's
		return "too_many_requests"
	case "invalid_arguments":
		if utf8.RuneCountInString(out.Query) > websearch.MaxQueryChars {
			return "query_too_long"
		}
		return "invalid_tool_input"
	}
	return "unavailable"
}

// searchResultBlocks is the server_tool_use block and the web_search_tool_result
// block of one executed search.
func (s *Server) searchResultBlocks(p mcpgw.Principal, id string, out hostedOutcome) (use, result map[string]any) {
	use = map[string]any{"type": "server_tool_use", "id": id, "name": hostedToolSearch, "input": map[string]any{"query": out.Query}}
	var content any
	if out.IsError {
		content = map[string]any{"type": "web_search_tool_result_error", "error_code": anthropicSearchErrorCode(out)}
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
	s        *Server
	reqID    string
	hs       *hostedSearch
	n        int
	itemList []any
	// started is the id of the block searchStarted opened.
	started string
}

func (k *messagesBufferedSink) roundEnd(resp provider.Response) {
	if resp.Reasoning != "" {
		k.itemList = append(k.itemList, compat.AnthropicThinkingBlock{Type: "thinking", Thinking: resp.Reasoning})
	}
	if resp.Text != "" {
		k.itemList = append(k.itemList, compat.AnthropicTextBlock{Type: "text", Text: resp.Text})
	}
}

func (k *messagesBufferedSink) items() []any { return k.itemList }

func (k *messagesBufferedSink) searchStarted(hostedOutcome) {
	k.n++
	k.started = hostedSearchBlockID(k.reqID, k.n)
}

func (k *messagesBufferedSink) searchDone(out hostedOutcome) {
	use, result := k.s.searchResultBlocks(k.hs.principal, k.started, out)
	k.itemList = append(k.itemList, use, result)
}

func (k *messagesBufferedSink) searchRefused(out hostedOutcome) {
	k.searchStarted(out)
	k.searchDone(out)
}

// answerText is a no-op: the buffered answer renders the loop's final text.
func (k *messagesBufferedSink) answerText(string) {
	// Nothing to collect: the buffered body carries the loop's final text.
}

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
		blocks.collect = true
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

func (k *messagesStreamSink) searchRefused(out hostedOutcome) {
	k.searchStarted(out)
	k.searchDone(out)
}

// answerText streams the limit answer into the message's text block.
func (k *messagesStreamSink) answerText(text string) {
	k.b.openText()
	k.b.roundText.WriteString(text)
	_ = k.b.emit("content_block_delta", map[string]any{"index": k.b.textIdx, "delta": map[string]any{"type": "text_delta", "text": text}})
}
