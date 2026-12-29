// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/mcpgw"
	"op-ai-gateway/internal/portal"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// mcpContentBlock is one content block of a tools/call answer as the agent
// reads it.
type mcpContentBlock struct {
	Type     string `json:"type"`
	Text     string `json:"text"`
	Data     string `json:"data"`
	MimeType string `json:"mimeType"`
	Resource *struct {
		URI  string `json:"uri"`
		Blob string `json:"blob"`
	} `json:"resource"`
}

// mcpResultContent decodes the content of a tools/call answer, plain JSON or
// the first SSE data line.
func mcpResultContent(t *testing.T, r mcpCallResult) []mcpContentBlock {
	t.Helper()
	if r.status != http.StatusOK {
		t.Fatalf("call = %d %s", r.status, r.body)
	}
	body := r.body
	for line := range strings.SplitSeq(body, "\n") {
		if rest, ok := strings.CutPrefix(line, "data: "); ok {
			body = rest
			break
		}
	}
	var msg struct {
		Result struct {
			Content []mcpContentBlock `json:"content"`
			IsError bool              `json:"isError"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(body), &msg); err != nil {
		t.Fatalf("decode %s: %v", r.body, err)
	}
	if msg.Result.IsError {
		t.Fatalf("tool error: %s", r.body)
	}
	return msg.Result.Content
}

var (
	fileRefLinePattern  = regexp.MustCompile(`^\[file (blob_[0-9a-f]{32}) "([^"]*)" (\S+) (\d+) bytes\]$`)
	imageRefLinePattern = regexp.MustCompile(`^\[image (blob_[0-9a-f]{32})\]$`)
)

// keptBlob fetches a kept blob as the chat's owner reads it in the portal.
func (x *approvalEnv) keptBlob(t *testing.T, id string) (string, string) {
	t.Helper()
	rec := doJSON(t, x.srv, x.owner, http.MethodGet, "/api/portal/chat-blobs/"+id, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("blob %s = %d %s", id, rec.Code, rec.Body.String())
	}
	return rec.Body.String(), rec.Header().Get("Content-Type")
}

func TestAgentBinaryResultBecomesReference(t *testing.T) {
	x := newApprovalEnv(t, nil, nil)
	x.tool.result.Store(&mcpgw.Result{Content: []mcpgw.Content{
		{Type: "resource", URI: "op://files/r.pdf", MimeType: "application/pdf", Data: []byte("%PDF-")},
	}})
	content := mcpResultContent(t, waitCall(t, x.call(context.Background(), x.runToken, "auto_x")))
	if len(content) != 1 || content[0].Type != "text" {
		t.Fatalf("content = %+v; want one text block", content)
	}
	m := fileRefLinePattern.FindStringSubmatch(content[0].Text)
	if m == nil || m[2] != "r.pdf" || m[3] != "application/pdf" || m[4] != "5" {
		t.Fatalf("line = %q; want the pdf's reference", content[0].Text)
	}
	if body, ct := x.keptBlob(t, m[1]); body != "%PDF-" || ct != "application/pdf" {
		t.Fatalf("kept blob = %q %q", body, ct)
	}
}

// A built-in's name for a file (web_fetch: the Content-Disposition name) names
// the agent's kept file, though the URI says otherwise and the name has no
// wire form.
func TestAgentKeptFileTakesTheBuiltinsName(t *testing.T) {
	x := newApprovalEnv(t, nil, nil)
	x.tool.result.Store(&mcpgw.Result{Content: []mcpgw.Content{
		{Type: "resource", URI: "https://x.test/download?id=5", MimeType: "application/pdf", Data: []byte("%PDF-"), Name: "report.pdf"},
	}})
	content := mcpResultContent(t, waitCall(t, x.call(context.Background(), x.runToken, "auto_x")))
	if len(content) != 1 {
		t.Fatalf("content = %+v; want one line", content)
	}
	if m := fileRefLinePattern.FindStringSubmatch(content[0].Text); m == nil || m[2] != "report.pdf" {
		t.Fatalf("line = %q; want the file named report.pdf", content[0].Text)
	}
}

func TestAgentImageResultStaysInlineWithReference(t *testing.T) {
	x := newApprovalEnv(t, nil, nil)
	png := []byte{0x89, 'P', 'N', 'G', '\r', '\n'}
	x.tool.result.Store(&mcpgw.Result{Content: []mcpgw.Content{{Type: "image", MimeType: "image/png", Data: png}}})
	content := mcpResultContent(t, waitCall(t, x.call(context.Background(), x.runToken, "auto_x")))
	if len(content) != 2 || content[0].Type != "image" || content[0].MimeType != "image/png" || content[0].Data == "" {
		t.Fatalf("content = %+v; want the image, then its line", content)
	}
	// The line is the chat run's for a stored image (portal.ImageRefLine): the
	// picture shows the rest.
	m := imageRefLinePattern.FindStringSubmatch(content[1].Text)
	if content[1].Type != "text" || m == nil {
		t.Fatalf("line = %+v; want the image's reference", content[1])
	}
	if body, _ := x.keptBlob(t, m[1]); body != string(png) {
		t.Fatalf("kept blob = %q", body)
	}
}

func TestNonAgentCallerGetsBinaryInline(t *testing.T) {
	x := newApprovalEnv(t, nil, nil)
	x.tool.result.Store(&mcpgw.Result{Content: []mcpgw.Content{
		{Type: "resource", URI: "op://files/r.pdf", MimeType: "application/pdf", Data: []byte("%PDF-")},
	}})
	// The parent's own API token: no agent session, no chat.
	content := mcpResultContent(t, waitCall(t, x.call(context.Background(), "own-secret", "auto_x")))
	if len(content) != 1 || content[0].Type != "resource" || content[0].Resource == nil || content[0].Resource.Blob == "" {
		t.Fatalf("content = %+v; want the resource inline", content)
	}
}

// A run token whose session's chat the user may not read is a call outside
// any chat: the tool sees no chat id and the bytes stay inline.
func TestAgentCallInUnreadableChatGetsBinaryInline(t *testing.T) {
	x := newApprovalEnv(t, nil, nil)
	ctx := context.Background()
	// A second session of the same user and parent token, bound to a chat of
	// another user, with a run token of its own.
	sess := x.session(t, x.sessID)
	sess.ID, sess.ChatID = "ags_"+strings.Repeat("c", 32), x.newChat(t, x.stranger)
	if _, err := x.srv.Routes.CreateAgentSession(ctx, sess); err != nil {
		t.Fatal(err)
	}
	rt, err := x.srv.Routes.AgentRunTokenByHash(ctx, auth.HashSecret(x.runToken))
	if err != nil {
		t.Fatal(err)
	}
	runToken := x.runToken[:len(x.runToken)-4] + "zzzz"
	rt.TokenHash, rt.SessionID = auth.HashSecret(runToken), sess.ID
	if err := x.srv.Routes.PutAgentRunToken(ctx, rt); err != nil {
		t.Fatal(err)
	}
	x.tool.result.Store(&mcpgw.Result{Content: []mcpgw.Content{
		{Type: "resource", URI: "op://files/r.pdf", MimeType: "application/pdf", Data: []byte("%PDF-")},
	}})
	content := mcpResultContent(t, waitCall(t, x.call(ctx, runToken, "auto_x")))
	if len(content) != 1 || content[0].Type != "resource" || content[0].Resource == nil || content[0].Resource.Blob == "" {
		t.Fatalf("content = %+v; want the resource inline", content)
	}
	if got := x.tool.chats.all(); !slices.Equal(got, []string{""}) {
		t.Fatalf("the tool ran in chats %q, want none", got)
	}
}

// tooLargePortal refuses every kept file as over the per-blob cap.
type tooLargePortal struct{ portal.API }

func (tooLargePortal) KeepToolFile(context.Context, auth.Token, string, string, string, []byte) (string, error) {
	return "", portal.ErrChatBlobTooLarge
}

// A file over the cap is the too-large note for audio and a binary resource;
// an image, which the agent still gets inline, gets no line.
func TestAgentFileOverCapIsOmitted(t *testing.T) {
	s := &Server{Portal: tooLargePortal{}}
	p := mcpgw.Principal{Token: auth.Token{ID: "tok_run", UserID: "usr_a", AgentSessionID: "ags_1"}}
	for _, typ := range []string{"audio", "resource"} {
		got, err := s.keepAgentToolFile(context.Background(), p, "chat_1", mcpgw.Content{Type: typ, MimeType: "audio/wav", Data: []byte{1}})
		if err != nil || got.Type != "text" || got.Text != "[file omitted: too large]" {
			t.Fatalf("%s over the cap = %+v, %v", typ, got, err)
		}
	}
	got, err := s.keepAgentToolFile(context.Background(), p, "chat_1", mcpgw.Content{Type: "image", MimeType: "image/png", Data: []byte{1}})
	if err != nil || got.Text != "" {
		t.Fatalf("image over the cap = %+v, %v; want no line", got, err)
	}
}

// readerKeepPortal refuses every kept file as the chat's reader-only member.
type readerKeepPortal struct{ portal.API }

func (readerKeepPortal) KeepToolFile(context.Context, auth.Token, string, string, string, []byte) (string, error) {
	return "", portal.ErrPrincipalForbidden
}

// A reader-only member's keep is the expected refusal the core logs at debug.
func TestAgentFileOfReaderIsRefusedQuietly(t *testing.T) {
	s := &Server{Portal: readerKeepPortal{}}
	p := mcpgw.Principal{Token: auth.Token{ID: "tok_run", UserID: "usr_r", AgentSessionID: "ags_1"}}
	_, err := s.keepAgentToolFile(context.Background(), p, "chat_1", mcpgw.Content{Type: "audio", MimeType: "audio/wav", Data: []byte{1}})
	if !errors.Is(err, mcpgw.ErrKeepRefused) || !errors.Is(err, portal.ErrPrincipalForbidden) {
		t.Fatalf("reader keep = %v; want ErrKeepRefused wrapping ErrPrincipalForbidden", err)
	}
}
