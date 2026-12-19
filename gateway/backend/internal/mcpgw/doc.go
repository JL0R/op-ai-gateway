// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package mcpgw is the MCP gateway core and the only package that imports the MCP Go
// SDK (archtest enforces the confinement). The blank import keeps the SDK requirement
// in go.mod until the package uses it for real.
package mcpgw

import (
	// Keeps the SDK requirement in go.mod until the package uses it for real.
	_ "github.com/modelcontextprotocol/go-sdk/mcp"
)
