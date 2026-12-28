// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mcpgw

import (
	"context"
	"encoding/json"
	"errors"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"time"
)

// ServerName is the server info name every endpoint reports.
const ServerName = "op-ai-gateway-mcp"

// The endpoints a tool call is recorded under.
const (
	EndpointAggregate       = "aggregate"
	EndpointServer          = "server"
	EndpointHostedResponses = "hosted_responses"
	EndpointHostedMessages  = "hosted_messages"
	EndpointChat            = "chat"
	// EndpointCodexSearch records the calls of Codex's standalone web search
	// (POST /v1/alpha/search) when the gateway answers it itself.
	EndpointCodexSearch = "codex_alpha_search"
)

// The outcomes of a tool call.
const (
	OutcomeOK            = "ok"
	OutcomeToolError     = "tool_error"
	OutcomeRefused       = "refused"
	OutcomeRateLimited   = "rate_limited"
	OutcomeUpstreamError = "upstream_error"
)

// The error codes the gateway itself puts on a tool error or a call record.
const (
	codeUnknownTool   = "unknown_tool"
	codeRateLimited   = "rate_limited"
	codeUpstreamError = "upstream_error"
)

// AllServers in the serverIDs of ListTools stands for every effective server.
const AllServers = "*"

// Tool is one tool a server offers, under its own (unprefixed) name.
// InputSchema must be a JSON object schema of type "object"; empty means
// {"type":"object"}.
type Tool struct {
	Name        string
	Title       string
	Description string
	InputSchema json.RawMessage
	ReadOnly    bool
	// Hints, when set, adds the destructive and idempotent hints to the
	// tool's MCP annotations. A tool without Hints keeps the annotations it
	// had: readOnlyHint for a ReadOnly tool, none otherwise.
	Hints *ToolHints
}

// ToolHints are the MCP annotations of a tool that may write: Destructive
// (destructiveHint) tells whether a call may change or delete what exists,
// Idempotent (idempotentHint) whether repeating a call has no further effect.
type ToolHints struct {
	Destructive bool
	Idempotent  bool
}

// Content is one block of a tool result. Type is "text", "image", "audio",
// "resource" or "resource_link" (a container server's link: URI, Text as its
// name, MimeType); Data is raw bytes (the SDK base64-encodes it on the wire). A
// "resource" carries Text or Data, not both: the wire form of a resource holds
// one of them, so with both set Data becomes the resource and Text a separate
// text block after it.
type Content struct {
	Type     string
	Text     string
	Data     []byte
	MimeType string
	URI      string
	// Name is the file name a built-in knows for binary content (web_fetch:
	// the Content-Disposition name). It never goes on the wire; FileName
	// prefers it when it is a clean name (ValidFileName).
	Name string
}

// Result is a tool's answer. ErrorCode names the failure of a tool error
// (IsError). Structured is not sent on the wire: built-ins may fill it for
// in-process callers (web search puts its hits there), and the SDK adapter
// never serialises it, so MCP clients see no structuredContent.
type Result struct {
	Content    []Content
	IsError    bool
	ErrorCode  string
	Structured any
	// refused marks a tool error the gateway answered instead of the server
	// (a service on a per-user container server): the call is recorded as
	// refused, not as a tool error.
	refused bool
}

// ToolError is a tool error result with one text block, "<code>" or
// "<code>: <detail>".
func ToolError(code, detail string) Result {
	text := code
	if detail != "" {
		text = code + ": " + detail
	}
	return Result{Content: []Content{{Type: "text", Text: text}}, IsError: true, ErrorCode: code}
}

// Builtin is a server implementation the gateway runs in-process, keyed by
// server kind in Options.Builtins. A returned error is an upstream failure: the
// call ends as outcome upstream_error with the tool error upstream_error.
type Builtin interface {
	Tools(ctx context.Context, p Principal, srv routing.McpServer) ([]Tool, error)
	Call(ctx context.Context, p Principal, srv routing.McpServer, tool string, args json.RawMessage) (Result, error)
}

// Directory answers which servers a principal may use right now, which it is
// granted (hosted web search reaches its instance through the grant, not
// through mcp_access), and whether the MCP module is switched on.
// *portal.Service satisfies it.
type Directory interface {
	McpEffectiveServers(ctx context.Context, principal auth.Token, fullGrant bool) ([]routing.McpServer, error)
	McpGrantedServers(ctx context.Context, principal auth.Token) ([]routing.McpServer, error)
	McpModuleEnabled(ctx context.Context) (bool, error)
}

// CallStore persists the call record.
type CallStore interface {
	InsertMcpToolCall(ctx context.Context, c routing.McpToolCall) error
}

// Options configure a Gateway. Directory and Calls are required. Settings maps
// a server to its calls-per-minute limit and approval setting; nil, or a
// non-positive limit, means the default of 30 calls per minute, and nil or an
// empty approval means the stored setting with the kind's default
// (mcpconf.ApprovalOf). Remote turns on
// container servers (kind container); without it they offer nothing.
type Options struct {
	Directory           Directory
	Calls               CallStore
	Builtins            map[string]Builtin
	Version             string
	MaxRequestBodyBytes int64
	Now                 func() time.Time
	Settings            func(routing.McpServer) (callsPerMinute int, approval string)
	Remote              *RemoteOptions
	// Approval, when set, is asked before a tools/call of an agent session (a principal
	// whose token carries an AgentSessionID) to a server whose approval setting is
	// required runs. See ApprovalFunc.
	Approval ApprovalFunc
	// KeepFile, when set, keeps the binary results of an agent session's calls in
	// the session's chat. See KeepFileFunc.
	KeepFile KeepFileFunc
}

// KeepFileFunc keeps one binary content block (an image, audio, or a resource
// with Data) of a tools/call answer in chatID as a chat file and returns the text
// that stands for it: the reference line, or the too-large note. It is asked only
// for a principal whose token carries an AgentSessionID and a call that runs in
// a chat (ChatIDFrom), after the call returned. Audio and a binary resource are
// replaced by the returned text; an image stays inline (agent models view images)
// and gets the text after it. An empty Text leaves the block as it came, and so
// does an error, which is logged: the bytes then reach the agent inline, as they
// reach any caller outside a chat. An error that wraps ErrKeepRefused is
// expected and logged at debug level; any other at warn.
type KeepFileFunc func(ctx context.Context, p Principal, chatID string, c Content) (Content, error)

// ErrKeepRefused is what a KeepFileFunc wraps when the principal may not keep
// files in the chat (a reader-only member of a shared chat): every binary block
// of such a session's calls is refused, so it is no failure worth a warning.
var ErrKeepRefused = errors.New("mcpgw: keeping the file in the chat is not allowed")

// ApprovalFunc decides a tools/call that needs a person's approval. It blocks until there
// is a decision and returns "" to let the call run, or the tool error code to answer it
// with (ApprovalDenied, ApprovalCanceled or ApprovalTimeout). It must not return "" when
// it cannot decide.
type ApprovalFunc func(ctx context.Context, p Principal, srv routing.McpServer, tool string, args json.RawMessage) string

// Tool error codes of an approval that did not allow the call.
const (
	ApprovalDenied   = "denied_by_user"
	ApprovalCanceled = "canceled"
	ApprovalTimeout  = "approval_timeout"
)

// approvalDetail is the hint that comes with an approval tool error.
var approvalDetail = map[string]string{
	ApprovalDenied:   "the user rejected this call",
	ApprovalCanceled: "the call was canceled before a decision",
	ApprovalTimeout:  "no decision in time; ask again",
}

// NamedTool is a tool as an in-process caller sees it: under its prefixed
// name, with the server it belongs to (its id, slug and kind), the approval
// the tool needs and the server's save_to policy (mcpconf.SaveToOf, "" for a
// kind whose tools save nothing).
type NamedTool struct {
	Name       string
	ServerID   string
	ServerSlug string
	ServerKind string
	Approval   string
	SaveTo     string
	Tool       Tool
}

// Change describes what changed for NotifyChanged: servers (enabled, disabled,
// linked or unlinked), tokens (selection or access changed), or everything.
type Change struct {
	ServerIDs []string
	TokenIDs  []string
	All       bool
}

// defaultCallsPerMinute is the rate limit when Settings gives none.
const defaultCallsPerMinute = 30
