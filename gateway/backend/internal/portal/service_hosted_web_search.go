// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"errors"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/mcpconf"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"strings"
)

// ErrTokenHostedWebSearchKindInvalid: hosted_web_search_server_id names a
// granted server that is not a built-in web search server (400 on the wire).
var ErrTokenHostedWebSearchKindInvalid = errors.New("token.hosted_web_search_kind_invalid")

// McpGrantedServer returns the server serverID when it is enabled and in the
// set principal is granted (see McpGrantedServers), and ErrMcpServerNotFound
// otherwise: unknown, disabled and ungranted are indistinguishable. A store
// error is returned as is and never grants.
func (s *Service) McpGrantedServer(ctx context.Context, principal auth.Token, serverID string) (routing.McpServer, error) {
	serverID = strings.TrimSpace(serverID)
	if serverID == "" {
		return routing.McpServer{}, ErrMcpServerNotFound
	}
	granted, err := s.McpGrantedServers(ctx, principal)
	if err != nil {
		return routing.McpServer{}, err
	}
	for _, srv := range granted {
		if srv.ID == serverID {
			return srv, nil
		}
	}
	return routing.McpServer{}, ErrMcpServerNotFound
}

// prepareHostedWebSearch validates a request's hosted_web_search_server_id for
// the token record (zero ID while creating) and returns the value the record
// ends with. nil keeps the stored one and "" clears it. The grant and the kind
// are checked only when the value CHANGES: writing the stored id back (even a
// lapsed one) is accepted, so a plain rename never fails. The setting is
// independent of mcp_access: the grant is that of the token's principal.
func (s *Service) prepareHostedWebSearch(ctx context.Context, record store.TokenRecord, req *string) (string, error) {
	if req == nil {
		return record.HostedWebSearchServerID, nil
	}
	id := strings.TrimSpace(*req)
	if id == "" || id == record.HostedWebSearchServerID {
		return id, nil
	}
	srv, err := s.McpGrantedServer(ctx, tokenMcpPrincipal(record), id)
	if errors.Is(err, ErrMcpServerNotFound) {
		return "", ErrTokenMcpServerNotGranted
	}
	if err != nil {
		return "", err
	}
	if srv.Kind != mcpconf.KindWebSearch {
		return "", ErrTokenHostedWebSearchKindInvalid
	}
	return id, nil
}

// hostedWebSearchActive reports whether a token's stored setting is in force: a
// server is set and is still enabled, granted and a web search server. A store
// error fails the read, like tokenMcpView.
func (s *Service) hostedWebSearchActive(ctx context.Context, record store.TokenRecord) (bool, error) {
	if record.HostedWebSearchServerID == "" {
		return false, nil
	}
	srv, err := s.McpGrantedServer(ctx, tokenMcpPrincipal(record), record.HostedWebSearchServerID)
	if errors.Is(err, ErrMcpServerNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return srv.Kind == mcpconf.KindWebSearch, nil
}
