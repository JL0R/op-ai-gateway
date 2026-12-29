// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mcpgw

import (
	"context"
	"errors"
	"log/slog"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// keepFiles hands the binary blocks of an agent session's tools/call answer to
// Options.KeepFile and rewrites res in place (see KeepFileFunc). It runs on
// the wire result, so a built-in's answer and an aggregated container server's
// are treated alike. Outside an agent session's chat, or without KeepFile, res
// is left alone. names are the built-in's names of the blocks (callState):
// a named block is kept under its Name, as FileName prefers it.
func (g *Gateway) keepFiles(ctx context.Context, p Principal, res mcp.Result, names map[mcp.Content]string) {
	out, ok := res.(*mcp.CallToolResult)
	chatID := ChatIDFrom(ctx)
	if !ok || out == nil || g.o.KeepFile == nil || p.Token.AgentSessionID == "" || chatID == "" {
		return
	}
	kept := make([]mcp.Content, 0, len(out.Content))
	for _, block := range out.Content {
		c, binary := binaryContent(block)
		if !binary {
			kept = append(kept, block)
			continue
		}
		c.Name = names[block]
		line, err := g.o.KeepFile(ctx, p, chatID, c)
		if err != nil {
			level := slog.LevelWarn
			if errors.Is(err, ErrKeepRefused) {
				level = slog.LevelDebug
			}
			g.logger().Log(ctx, level, "mcp: keeping a binary tool result in the chat failed; it stays inline",
				"code", "mcp.keep_file_failed", "principal", p, "chat_id", chatID, "type", c.Type, "error", err)
		}
		switch {
		case err != nil || line.Text == "":
			kept = append(kept, block)
		case c.Type == "image":
			kept = append(kept, block, &mcp.TextContent{Text: line.Text})
		default:
			kept = append(kept, &mcp.TextContent{Text: line.Text})
		}
	}
	out.Content = kept
}

// binaryContent is a wire block as the Content KeepFile takes, and whether it
// is one KeepFile keeps: an image, audio, or an embedded resource with a blob,
// each with at least one byte. Text, a textual resource and a resource link are
// not.
func binaryContent(block mcp.Content) (Content, bool) {
	var c Content
	switch b := block.(type) {
	case *mcp.ImageContent:
		c = Content{Type: "image", Data: b.Data, MimeType: b.MIMEType}
	case *mcp.AudioContent:
		c = Content{Type: "audio", Data: b.Data, MimeType: b.MIMEType}
	case *mcp.EmbeddedResource:
		if b.Resource == nil {
			return Content{}, false
		}
		c = Content{Type: "resource", Data: b.Resource.Blob, MimeType: b.Resource.MIMEType, URI: b.Resource.URI}
	default:
		return Content{}, false
	}
	return c, len(c.Data) > 0
}
