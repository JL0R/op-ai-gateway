// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package mcpconf is the shared vocabulary of MCP server instances: the
// kinds, the typed settings of each kind with their defaults and ranges, the
// domain filter of the web tools and the handling of secret settings. It is a
// leaf (standard library and golang.org/x/net/idna only) so the portal, the
// gateway and the MCP endpoint all read one definition.
package mcpconf

import "errors"

// The instance kinds.
const (
	KindWebSearch = "builtin_web_search"
	KindImages    = "builtin_images"
	KindFiles     = "builtin_files"
	KindContainer = "container"
)

// The approval values a client (the portal chat) applies before a tool call.
const (
	ApprovalAuto     = "auto"
	ApprovalRequired = "required"
)

// The save_to policies of the servers whose tools save a result into the file
// area (web search and images): SaveToFilesRules, the default, holds such a
// save to the rules of the files server (the caller needs an enabled
// builtin_files server, and the call waits for an approval when that server's
// writes need one); SaveToAreaRights lets the area's write right alone decide.
const (
	SaveToFilesRules = "files_rules"
	SaveToAreaRights = "area_rights"
)

// The errors carry their API error code as their text.
var (
	// ErrDomainInvalid is a domain filter entry that is not a bare host with
	// an optional path prefix.
	ErrDomainInvalid = errors.New("mcp.domain_invalid")
	// ErrSettingsInvalid is a settings document that is malformed or out of range.
	ErrSettingsInvalid = errors.New("mcp.settings_invalid")
	// ErrIdentityTransportInvalid is identity jwt on the stdio transport.
	ErrIdentityTransportInvalid = errors.New("mcp.identity_transport_invalid")
	// ErrCredentialsInvalid is a declared credential field that breaks a rule
	// (count, name, env pattern, OP_ prefix, duplicate or collision).
	ErrCredentialsInvalid = errors.New("mcp.credentials_invalid")
)

// BuiltinKind reports whether kind is one of the built-in kinds.
func BuiltinKind(kind string) bool {
	return kind == KindWebSearch || kind == KindImages || kind == KindFiles
}
