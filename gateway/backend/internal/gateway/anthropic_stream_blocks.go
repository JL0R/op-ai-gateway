// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"op-ai-gateway/internal/inference"
	"strings"
)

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

	// collect makes handler keep what the round streamed in roundText and
	// roundReasoning (the hosted loop reads them; a plain stream does not).
	collect                   bool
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
			return b.textDelta(ev)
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

// textDelta streams one delta's reasoning, then its text.
func (b *anthropicStreamBlocks) textDelta(ev inference.StreamEvent) error {
	if err := b.reasoningDelta(ev.Reasoning); err != nil {
		return err
	}
	return b.answerDelta(ev.Text)
}

func (b *anthropicStreamBlocks) reasoningDelta(reasoning string) error {
	if reasoning == "" {
		return nil
	}
	if b.collect {
		b.roundReasoning.WriteString(reasoning)
	}
	b.openThinking() // ensure the thinking block exists before its first delta
	return b.emit("content_block_delta", map[string]any{"index": b.thinkingIdx, "delta": map[string]any{"type": "thinking_delta", "thinking": reasoning}})
}

func (b *anthropicStreamBlocks) answerDelta(text string) error {
	if text == "" {
		return nil
	}
	if b.collect {
		b.roundText.WriteString(text)
	}
	b.openText() // ensure the text block exists (closing any thinking block first)
	return b.emit("content_block_delta", map[string]any{"index": b.textIdx, "delta": map[string]any{"type": "text_delta", "text": text}})
}
