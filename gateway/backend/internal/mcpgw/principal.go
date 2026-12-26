// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mcpgw

import (
	"context"
	"fmt"
	"log/slog"
	"op-ai-gateway/internal/auth"
)

// Principal is the caller of an MCP request: the token (a user's or a
// service's), whether it holds the full grant (the portal chat, which has no
// token record), the presented bearer, the OAuth client and grant it came
// through, and the client's self-reported name and version. Bearer is never
// logged: LogValue leaves it out.
type Principal struct {
	Token         auth.Token
	FullGrant     bool
	Bearer        string
	OAuthClientID string
	OAuthGrantID  string
	ClientName    string
	ClientVersion string
}

// Key identifies the acting principal for rate limits and image ownership:
// "user:<id>" or "service:<id>".
func (p Principal) Key() string {
	if p.Token.IsService() {
		return "service:" + p.Token.ServiceID
	}
	return "user:" + p.Token.UserID
}

// LogValue renders the principal for slog without the bearer.
func (p Principal) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("key", p.Key()),
		slog.String("token_id", p.Token.ID),
		slog.Bool("full_grant", p.FullGrant),
		slog.String("oauth_client_id", p.OAuthClientID),
	)
}

// redactedBearer replaces a set bearer when a Principal is formatted.
const redactedBearer = "[redacted]"

// principalFields is Principal without its methods, so Format can hand a
// masked copy to fmt without recursing.
type principalFields Principal

// Format prints the principal for every fmt verb (%v, %+v, %#v, %s) with a
// set Bearer replaced by "[redacted]".
func (p Principal) Format(f fmt.State, verb rune) {
	if p.Bearer != "" {
		p.Bearer = redactedBearer
	}
	_, _ = fmt.Fprintf(f, fmt.FormatString(f, verb), principalFields(p))
}

type principalKey struct{}

type chatIDKey struct{}

// WithChatID returns ctx carrying the id of the chat a tool call belongs to,
// for the built-ins that act on the chat's own data (the file tools).
func WithChatID(ctx context.Context, chatID string) context.Context {
	return context.WithValue(ctx, chatIDKey{}, chatID)
}

// ChatIDFrom returns the chat id WithChatID stored in ctx, or "" when none is set.
func ChatIDFrom(ctx context.Context) string {
	id, _ := ctx.Value(chatIDKey{}).(string)
	return id
}

// WithPrincipal returns ctx carrying p, for Handler and the built-ins.
func WithPrincipal(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, principalKey{}, p)
}

// PrincipalFrom returns the principal WithPrincipal stored in ctx.
func PrincipalFrom(ctx context.Context) (Principal, bool) {
	p, ok := ctx.Value(principalKey{}).(Principal)
	return p, ok
}
