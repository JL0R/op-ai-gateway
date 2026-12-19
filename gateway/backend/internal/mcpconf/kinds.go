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
	KindContainer = "container"
)

// The approval values a client (the portal chat) applies before a tool call.
const (
	ApprovalAuto     = "auto"
	ApprovalRequired = "required"
)

// The errors carry their API error code as their text.
var (
	// ErrDomainInvalid is a domain filter entry that is not a bare host with
	// an optional path prefix.
	ErrDomainInvalid = errors.New("mcp.domain_invalid")
	// ErrSettingsInvalid is a settings document that is malformed or out of range.
	ErrSettingsInvalid = errors.New("mcp.settings_invalid")
)

// BuiltinKind reports whether kind is one of the built-in kinds.
func BuiltinKind(kind string) bool {
	return kind == KindWebSearch || kind == KindImages
}
