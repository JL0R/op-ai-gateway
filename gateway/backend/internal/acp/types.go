// Package acp is the wire layer of the Agent Client Protocol (v1): JSON-RPC 2.0 over
// newline-delimited streams (conn.go) and the message types the gateway's ACP hub and its
// external ACP endpoint use (this file). It imports the standard library alone.
//
// ACP uses camelCase JSON keys and snake_case discriminator values. Where the gateway
// forwards a message verbatim, the open parts are kept as json.RawMessage so unknown
// fields survive.
package acp

import "encoding/json"

// ProtocolVersion is the only ACP protocol version the gateway speaks.
const ProtocolVersion = 1

// ACP method names.
const (
	MethodInitialize        = "initialize"
	MethodAuthenticate      = "authenticate"
	MethodSessionNew        = "session/new"
	MethodSessionLoad       = "session/load"
	MethodSessionResume     = "session/resume"
	MethodSessionList       = "session/list"
	MethodSessionClose      = "session/close"
	MethodSessionPrompt     = "session/prompt"
	MethodSessionCancel     = "session/cancel"
	MethodSessionUpdate     = "session/update"
	MethodSessionSetConfig  = "session/set_config_option"
	MethodSessionSetMode    = "session/set_mode"
	MethodRequestPermission = "session/request_permission"
)

// Stop reasons of a prompt turn.
const (
	StopEndTurn         = "end_turn"
	StopMaxTokens       = "max_tokens"
	StopMaxTurnRequests = "max_turn_requests"
	StopRefusal         = "refusal"
	StopCancelled       = "cancelled"
)

// Permission option kinds.
const (
	OptionAllowOnce    = "allow_once"
	OptionAllowAlways  = "allow_always"
	OptionRejectOnce   = "reject_once"
	OptionRejectAlways = "reject_always"
)

// Permission outcome discriminators.
const (
	OutcomeSelected  = "selected"
	OutcomeCancelled = "cancelled"
)

// Implementation names and versions a peer.
type Implementation struct {
	Name    string `json:"name"`
	Title   string `json:"title,omitempty"`
	Version string `json:"version,omitempty"`
}

// ClientCapabilities is what a client offers. The gateway offers neither fs nor terminal;
// Auth carries the gateway extension flag in its _meta.
type ClientCapabilities struct {
	FS       *FSCapabilities `json:"fs,omitempty"`
	Terminal bool            `json:"terminal,omitempty"`
	Auth     *AuthCaps       `json:"auth,omitempty"`
	Meta     json.RawMessage `json:"_meta,omitempty"`
}

// FSCapabilities are the optional file-system methods a client serves.
type FSCapabilities struct {
	ReadTextFile  bool `json:"readTextFile,omitempty"`
	WriteTextFile bool `json:"writeTextFile,omitempty"`
}

// AuthCaps are the client's authentication capabilities.
type AuthCaps struct {
	Terminal bool            `json:"terminal,omitempty"`
	Meta     json.RawMessage `json:"_meta,omitempty"`
}

// InitializeRequest opens an ACP connection.
type InitializeRequest struct {
	ProtocolVersion    int                `json:"protocolVersion"`
	ClientCapabilities ClientCapabilities `json:"clientCapabilities"`
	ClientInfo         *Implementation    `json:"clientInfo,omitempty"`
	Meta               json.RawMessage    `json:"_meta,omitempty"`
}

// MCPCapabilities are the MCP transports an agent can use.
type MCPCapabilities struct {
	HTTP bool `json:"http,omitempty"`
	SSE  bool `json:"sse,omitempty"`
}

// PromptCapabilities are the content kinds an agent accepts in a prompt.
type PromptCapabilities struct {
	Image           bool `json:"image,omitempty"`
	Audio           bool `json:"audio,omitempty"`
	EmbeddedContext bool `json:"embeddedContext,omitempty"`
}

// SessionCapabilities are the optional session methods an agent offers. Each is an object
// in the protocol (possibly empty); nil means not offered.
type SessionCapabilities struct {
	List   *json.RawMessage `json:"list,omitempty"`
	Resume *json.RawMessage `json:"resume,omitempty"`
	Close  *json.RawMessage `json:"close,omitempty"`
}

// AgentCapabilities is what an agent offers.
type AgentCapabilities struct {
	LoadSession         bool                `json:"loadSession,omitempty"`
	MCPCapabilities     MCPCapabilities     `json:"mcpCapabilities"`
	PromptCapabilities  PromptCapabilities  `json:"promptCapabilities"`
	SessionCapabilities SessionCapabilities `json:"sessionCapabilities"`
	Meta                json.RawMessage     `json:"_meta,omitempty"`
}

// AuthMethod is one way to authenticate with an agent. Type is empty for the default
// agent-handled method.
type AuthMethod struct {
	ID          string          `json:"id"`
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Type        string          `json:"type,omitempty"`
	Meta        json.RawMessage `json:"_meta,omitempty"`
}

// InitializeResponse answers initialize. AuthMethods always encodes (never null).
type InitializeResponse struct {
	ProtocolVersion   int               `json:"protocolVersion"`
	AgentCapabilities AgentCapabilities `json:"agentCapabilities"`
	AgentInfo         *Implementation   `json:"agentInfo,omitempty"`
	AuthMethods       []AuthMethod      `json:"authMethods"`
	Meta              json.RawMessage   `json:"_meta,omitempty"`
}

// AuthenticateRequest selects an authentication method. The method's data travels in _meta.
type AuthenticateRequest struct {
	MethodID string          `json:"methodId"`
	Meta     json.RawMessage `json:"_meta,omitempty"`
}

// NameValue is an HTTP header or environment variable.
type NameValue struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// McpServerHTTP is the http variant of an MCP server a session is given.
type McpServerHTTP struct {
	Type    string      `json:"type"` // "http"
	Name    string      `json:"name"`
	URL     string      `json:"url"`
	Headers []NameValue `json:"headers"`
}

// NewSessionRequest starts a session. MCPServers always encodes (never null).
type NewSessionRequest struct {
	CWD        string          `json:"cwd"`
	MCPServers []McpServerHTTP `json:"mcpServers"`
	Meta       json.RawMessage `json:"_meta,omitempty"`
}

// NewSessionResponse carries the new session id; modes and config options are kept raw.
type NewSessionResponse struct {
	SessionID     string          `json:"sessionId"`
	ConfigOptions json.RawMessage `json:"configOptions,omitempty"`
	Modes         json.RawMessage `json:"modes,omitempty"`
	Meta          json.RawMessage `json:"_meta,omitempty"`
}

// LoadSessionRequest re-attaches to (and replays) an existing session. The same shape serves
// session/resume.
type LoadSessionRequest struct {
	SessionID  string          `json:"sessionId"`
	CWD        string          `json:"cwd"`
	MCPServers []McpServerHTTP `json:"mcpServers"`
	Meta       json.RawMessage `json:"_meta,omitempty"`
}

// ContentBlock is a piece of prompt or message content. The common fields of text and
// resource_link are modelled for reading; the original bytes of every block are kept in Raw
// and re-emitted unchanged unless the block was built or modified in code (Raw empty).
type ContentBlock struct {
	Type        string `json:"type"`
	Text        string `json:"text,omitempty"`
	URI         string `json:"uri,omitempty"`
	Name        string `json:"name,omitempty"`
	Description string `json:"description,omitempty"`
	MimeType    string `json:"mimeType,omitempty"`

	// Raw holds the original bytes of a decoded block. Clear it after changing a field.
	Raw json.RawMessage `json:"-"`
}

// UnmarshalJSON decodes the modelled fields and keeps the original bytes.
func (b *ContentBlock) UnmarshalJSON(data []byte) error {
	type plain ContentBlock
	var p plain
	if err := json.Unmarshal(data, &p); err != nil {
		return err
	}
	*b = ContentBlock(p)
	b.Raw = append(json.RawMessage(nil), data...)
	return nil
}

// MarshalJSON re-encodes a decoded block verbatim and a built one from its fields. A text
// block always carries its text, even when empty.
func (b ContentBlock) MarshalJSON() ([]byte, error) {
	if len(b.Raw) > 0 {
		return b.Raw, nil
	}
	if b.Type == "text" {
		return json.Marshal(struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}{b.Type, b.Text})
	}
	type plain ContentBlock
	return json.Marshal(plain(b))
}

// PromptRequest sends one user turn.
type PromptRequest struct {
	SessionID string          `json:"sessionId"`
	Prompt    []ContentBlock  `json:"prompt"`
	Meta      json.RawMessage `json:"_meta,omitempty"`
}

// PromptResponse ends a turn.
type PromptResponse struct {
	StopReason string          `json:"stopReason"`
	Meta       json.RawMessage `json:"_meta,omitempty"`
}

// CancelNotification (session/cancel) asks the agent to stop the running turn.
type CancelNotification struct {
	SessionID string `json:"sessionId"`
}

// SessionNotification (session/update) carries one update; the update is forwarded verbatim.
type SessionNotification struct {
	SessionID string          `json:"sessionId"`
	Update    json.RawMessage `json:"update"`
	Meta      json.RawMessage `json:"_meta,omitempty"`
}

// UpdateKind reads the sessionUpdate discriminator of a session update, "" when absent.
func UpdateKind(raw json.RawMessage) string {
	var k struct {
		SessionUpdate string `json:"sessionUpdate"`
	}
	if json.Unmarshal(raw, &k) != nil {
		return ""
	}
	return k.SessionUpdate
}

// PermissionOption is one choice offered with a permission request.
type PermissionOption struct {
	OptionID string `json:"optionId"`
	Name     string `json:"name"`
	Kind     string `json:"kind"`
}

// RequestPermissionRequest asks the client to approve a tool call. The tool call update is
// kept raw for verbatim forwarding.
type RequestPermissionRequest struct {
	SessionID string             `json:"sessionId"`
	ToolCall  json.RawMessage    `json:"toolCall"`
	Options   []PermissionOption `json:"options"`
	Meta      json.RawMessage    `json:"_meta,omitempty"`
}

// PermissionOutcome is the decision: {"outcome":"selected","optionId":…} or
// {"outcome":"cancelled"}.
type PermissionOutcome struct {
	Outcome  string `json:"outcome"`
	OptionID string `json:"optionId,omitempty"`
}

// RequestPermissionResponse answers a permission request.
type RequestPermissionResponse struct {
	Outcome PermissionOutcome `json:"outcome"`
	Meta    json.RawMessage   `json:"_meta,omitempty"`
}

// SetConfigOptionRequest (session/set_config_option) changes one session option. Value is
// raw because it is a string id or, for boolean options, a boolean next to type "boolean".
type SetConfigOptionRequest struct {
	SessionID string          `json:"sessionId"`
	ConfigID  string          `json:"configId"`
	Type      string          `json:"type,omitempty"`
	Value     json.RawMessage `json:"value"`
}

// SetModeRequest (session/set_mode) switches the session's mode.
type SetModeRequest struct {
	SessionID string `json:"sessionId"`
	ModeID    string `json:"modeId"`
}

// SessionInfo describes one listed session.
type SessionInfo struct {
	SessionID string          `json:"sessionId"`
	CWD       string          `json:"cwd,omitempty"`
	Title     string          `json:"title,omitempty"`
	UpdatedAt string          `json:"updatedAt,omitempty"`
	Meta      json.RawMessage `json:"_meta,omitempty"`
}

// ListSessionsResponse answers session/list. Sessions always encodes (never null).
type ListSessionsResponse struct {
	Sessions   []SessionInfo `json:"sessions"`
	NextCursor string        `json:"nextCursor,omitempty"`
}

// MarshalJSON encodes a nil AuthMethods as [] (the protocol requires an array).
func (r InitializeResponse) MarshalJSON() ([]byte, error) {
	type plain InitializeResponse
	if r.AuthMethods == nil {
		r.AuthMethods = []AuthMethod{}
	}
	return json.Marshal(plain(r))
}

// MarshalJSON encodes a nil MCPServers as [] (the protocol requires an array).
func (r NewSessionRequest) MarshalJSON() ([]byte, error) {
	type plain NewSessionRequest
	if r.MCPServers == nil {
		r.MCPServers = []McpServerHTTP{}
	}
	return json.Marshal(plain(r))
}

// MarshalJSON encodes a nil MCPServers as [] (the protocol requires an array).
func (r LoadSessionRequest) MarshalJSON() ([]byte, error) {
	type plain LoadSessionRequest
	if r.MCPServers == nil {
		r.MCPServers = []McpServerHTTP{}
	}
	return json.Marshal(plain(r))
}

// MarshalJSON encodes a nil Sessions as [] (the protocol requires an array).
func (r ListSessionsResponse) MarshalJSON() ([]byte, error) {
	type plain ListSessionsResponse
	if r.Sessions == nil {
		r.Sessions = []SessionInfo{}
	}
	return json.Marshal(plain(r))
}

// MarshalJSON encodes nil Headers as [] (the protocol requires an array).
func (s McpServerHTTP) MarshalJSON() ([]byte, error) {
	type plain McpServerHTTP
	if s.Headers == nil {
		s.Headers = []NameValue{}
	}
	return json.Marshal(plain(s))
}

// MarshalJSON encodes a nil Prompt as [] (the protocol requires an array).
func (r PromptRequest) MarshalJSON() ([]byte, error) {
	type plain PromptRequest
	if r.Prompt == nil {
		r.Prompt = []ContentBlock{}
	}
	return json.Marshal(plain(r))
}

// MarshalJSON encodes nil Options as [] and a missing toolCall as {}.
func (r RequestPermissionRequest) MarshalJSON() ([]byte, error) {
	type plain RequestPermissionRequest
	if r.Options == nil {
		r.Options = []PermissionOption{}
	}
	if len(r.ToolCall) == 0 {
		r.ToolCall = json.RawMessage(`{}`)
	}
	return json.Marshal(plain(r))
}
