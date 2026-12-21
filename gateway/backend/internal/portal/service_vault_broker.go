// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"errors"
	"net/url"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/storeerr"
	"slices"
	"strings"
)

// Brokered use of the vault: the gateway adds an entry's credential to a
// request on the server side, so the agent never sees the value. Candidates
// come only from SessionVaultEntries (selection, grant and usability, with the
// one name resolution of resolveVaultNames); nothing here resolves a name or
// filters entries on its own. Brokering does not need release_allowed.

// Brokered access outcomes in the vault access log.
const (
	BrokerOutcomeOK            = "ok"
	BrokerOutcomeRefused       = "refused"
	BrokerOutcomeUpstreamError = "upstream_error"
)

// BrokerCredential is what a broker needs of one entry, with the value opened.
// It never leaves the gateway process and has no JSON form.
type BrokerCredential struct {
	EntryID      string
	EntryName    string
	Kind         string
	Host         string
	Username     string
	Value        string
	BaseURL      string
	HeaderName   string
	HeaderPrefix string
	AllowPush    bool
	AllowPrivate bool

	userID    string
	sessionID string
}

// BrokerGit finds the credential for a git request of the session: the git
// entry whose host equals host and whose path_prefix has the longest match at
// a path segment boundary. With no such entry the request may still go out
// without a credential, but only to the template repo's host or one of its
// repo_hosts: the result is then (nil, nil). Anything else is ErrVaultNotFound.
func (s *Service) BrokerGit(ctx context.Context, rc RunContext, host, repoPath string) (*BrokerCredential, error) {
	sess, err := s.brokerSession(ctx, rc)
	if err != nil {
		return nil, err
	}
	entries, err := s.SessionVaultEntries(ctx, sess)
	if err != nil {
		return nil, err
	}
	var best *routing.VaultEntry
	bestLen := -1
	for i := range entries {
		e := entries[i]
		if e.Kind != routing.VaultKindGit || !strings.EqualFold(e.Host, host) {
			continue
		}
		if n, ok := gitPrefixMatch(e.PathPrefix, repoPath); ok && n > bestLen {
			best, bestLen = &entries[i], n
		}
	}
	if best != nil {
		return s.brokerCredential(*best, sess)
	}
	tpl, err := s.routes.AgentTemplateByID(ctx, sess.TemplateID)
	if errors.Is(err, storeerr.ErrNotFound) {
		return nil, ErrVaultNotFound
	}
	if err != nil {
		return nil, err
	}
	if !templateAllowsRepoHost(tpl, host) {
		return nil, ErrVaultNotFound
	}
	return nil, nil
}

// BrokerHTTP finds the http entry called name among the session's entries. An
// unknown name, a name of another kind and a name the session may not use are
// all ErrVaultNotFound.
func (s *Service) BrokerHTTP(ctx context.Context, rc RunContext, name string) (*BrokerCredential, error) {
	sess, err := s.brokerSession(ctx, rc)
	if err != nil {
		return nil, err
	}
	entries, err := s.SessionVaultEntries(ctx, sess)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if e.Name == name && e.Kind == routing.VaultKindHTTP {
			return s.brokerCredential(e, sess)
		}
	}
	return nil, ErrVaultNotFound
}

// LogBrokerAccess appends one access row for a brokered request of the entry
// c: kind is a routing.VaultAccess* kind, outcome one of the BrokerOutcome*
// values, bytes what crossed the broker. The row never carries a value.
func (s *Service) LogBrokerAccess(ctx context.Context, c *BrokerCredential, kind, outcome string, bytes int64) error {
	if c == nil {
		return nil
	}
	return s.routes.AppendVaultAccess(ctx, routing.VaultAccess{
		EntryID: c.EntryID, EntryName: c.EntryName, AgentSessionID: c.sessionID, UserID: c.userID,
		Kind: kind, Outcome: outcome, Bytes: bytes, At: s.clock().UTC(),
	})
}

// brokerSession reads the session of a run context; a session that is gone or
// belongs to another template is ErrVaultNotFound.
func (s *Service) brokerSession(ctx context.Context, rc RunContext) (routing.AgentSession, error) {
	sess, err := s.routes.AgentSessionByID(ctx, rc.SessionID)
	if errors.Is(err, storeerr.ErrNotFound) {
		return routing.AgentSession{}, ErrVaultNotFound
	}
	if err != nil {
		return routing.AgentSession{}, err
	}
	if sess.TemplateID != rc.TemplateID {
		return routing.AgentSession{}, ErrVaultNotFound
	}
	return sess, nil
}

func (s *Service) brokerCredential(e routing.VaultEntry, sess routing.AgentSession) (*BrokerCredential, error) {
	value, err := s.vaultOpen(e.Value)
	if err != nil {
		return nil, err
	}
	username := e.Username
	if username == "" {
		username = "x-access-token"
	}
	headerName := e.HeaderName
	if headerName == "" {
		headerName = "Authorization"
	}
	return &BrokerCredential{
		EntryID: e.ID, EntryName: e.Name, Kind: e.Kind, Host: e.Host, Username: username, Value: value,
		BaseURL: e.BaseURL, HeaderName: headerName, HeaderPrefix: e.HeaderPrefix,
		AllowPush: e.AllowPush, AllowPrivate: e.AllowPrivateAddress,
		userID: sess.UserID, sessionID: sess.ID,
	}, nil
}

// gitPrefixMatch reports whether repoPath (owner/repo.git/...) lies under
// prefix (owner/ or owner/repo) at a segment boundary, and the length of the
// match. The ".git" suffix of a repository name does not count against a
// prefix that names the repository without it. An empty prefix matches
// everything with length zero.
func gitPrefixMatch(prefix, repoPath string) (int, bool) {
	p := strings.Trim(prefix, "/")
	if p == "" {
		return 0, true
	}
	p = strings.TrimSuffix(p, ".git")
	switch {
	case repoPath == p, strings.HasPrefix(repoPath, p+"/"), strings.HasPrefix(repoPath, p+".git/"), repoPath == p+".git":
		return len(p), true
	}
	return 0, false
}

// templateAllowsRepoHost reports whether host is the host of the template's
// repository or one of its repo_hosts (exact, case-insensitive).
func templateAllowsRepoHost(tpl routing.AgentTemplate, host string) bool {
	host = strings.ToLower(host)
	if u, err := url.Parse(tpl.RepoURL); err == nil && u.Hostname() != "" && strings.ToLower(u.Hostname()) == host {
		return true
	}
	return slices.ContainsFunc(tpl.RepoHosts, func(h string) bool { return strings.ToLower(h) == host })
}
