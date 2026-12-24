// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/capture"
	"op-ai-gateway/internal/mcpconf"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"op-ai-gateway/internal/storeerr"
	"slices"
	"strings"
)

const (
	maxMcpCredentialValueLen   = 4096
	maxMcpCredentialWriteTries = 5
)

// McpCredentialFieldDTO is one credential field a per_user server declares and
// whether the caller has a value stored for it. Values are write-only.
type McpCredentialFieldDTO struct {
	Name     string `json:"name"`
	Label    string `json:"label"`
	Required bool   `json:"required"`
	Set      bool   `json:"set"`
}

// McpConnectionDTO is one per_user server the caller is granted, with its
// credential fields ("My MCP connections").
type McpConnectionDTO struct {
	ServerID string                  `json:"server_id"`
	Slug     string                  `json:"slug"`
	Name     string                  `json:"name"`
	Fields   []McpCredentialFieldDTO `json:"fields"`
}

// perUserCredentialSettings is the container settings of srv when it is a
// per_user container server that declares credential fields.
func perUserCredentialSettings(srv routing.McpServer) (mcpconf.ContainerSettings, bool) {
	if srv.Kind != mcpconf.KindContainer {
		return mcpconf.ContainerSettings{}, false
	}
	cs, err := containerSettingsOf(srv)
	if err != nil || cs.Identity != mcpconf.IdentityPerUser {
		return mcpconf.ContainerSettings{}, false
	}
	return cs, true
}

// storedCredentialValues reads the user's stored (sealed) values; none stored
// is an empty map and version 0.
func (s *Service) storedCredentialValues(ctx context.Context, userID, serverID string) (map[string]string, int, error) {
	row, err := s.routes.McpUserCredentials(ctx, userID, serverID)
	if errors.Is(err, storeerr.ErrNotFound) {
		return map[string]string{}, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	values := map[string]string{}
	if len(row.Values) > 0 {
		if err := json.Unmarshal(row.Values, &values); err != nil {
			return nil, 0, err
		}
	}
	return values, row.Version, nil
}

func mcpConnectionDTO(srv routing.McpServer, cs mcpconf.ContainerSettings, values map[string]string) McpConnectionDTO {
	dto := McpConnectionDTO{ServerID: srv.ID, Slug: srv.Slug, Name: srv.Name, Fields: make([]McpCredentialFieldDTO, 0, len(cs.UserCredentials))}
	for _, f := range cs.UserCredentials {
		dto.Fields = append(dto.Fields, McpCredentialFieldDTO{Name: f.Name, Label: f.Label, Required: f.Required, Set: values[f.Name] != ""})
	}
	return dto
}

// grantedCredentialServer is the granted per_user server with credential
// fields for a user; a service principal, a server not granted to the caller
// and a server without such fields are ErrMcpServerNotFound / ErrPrincipalForbidden.
func (s *Service) grantedCredentialServer(ctx context.Context, principal auth.Token, serverID string) (routing.McpServer, mcpconf.ContainerSettings, error) {
	if principal.IsService() || principal.UserID == "" {
		return routing.McpServer{}, mcpconf.ContainerSettings{}, ErrPrincipalForbidden
	}
	granted, err := s.McpGrantedServers(ctx, principal)
	if err != nil {
		return routing.McpServer{}, mcpconf.ContainerSettings{}, err
	}
	for _, srv := range granted {
		if srv.ID != serverID {
			continue
		}
		if cs, ok := perUserCredentialSettings(srv); ok && len(cs.UserCredentials) > 0 {
			return srv, cs, nil
		}
	}
	return routing.McpServer{}, mcpconf.ContainerSettings{}, ErrMcpServerNotFound
}

// MyMcpConnections lists the per_user servers granted to the caller that
// declare credential fields, with which fields hold a value. A service
// principal has no credential store and gets an empty list. It is
// ErrMcpModuleDisabled while the module is off.
func (s *Service) MyMcpConnections(ctx context.Context, principal auth.Token) ([]McpConnectionDTO, error) {
	if err := s.RequireMcpModule(ctx); err != nil {
		return nil, err
	}
	out := []McpConnectionDTO{}
	if principal.IsService() || principal.UserID == "" {
		return out, nil
	}
	granted, err := s.McpGrantedServers(ctx, principal)
	if err != nil {
		return nil, err
	}
	for _, srv := range granted {
		cs, ok := perUserCredentialSettings(srv)
		if !ok || len(cs.UserCredentials) == 0 {
			continue
		}
		values, _, err := s.storedCredentialValues(ctx, principal.UserID, srv.ID)
		if err != nil {
			return nil, err
		}
		out = append(out, mcpConnectionDTO(srv, cs, values))
	}
	return out, nil
}

// SetMyMcpCredentials writes the caller's credential values for one granted
// per_user server: a nil value keeps the stored one, "" clears it, anything
// else is sealed and replaces it. A name the server does not declare, a value
// over 4096 bytes or with a control character other than tab is
// ErrMcpCredentialsInvalid. The stored version grows on every write (it is
// part of the instance key), also when the last value is cleared. Nothing but
// the set flags is returned.
func (s *Service) SetMyMcpCredentials(ctx context.Context, principal auth.Token, serverID string, values map[string]*string) (McpConnectionDTO, error) {
	if err := s.RequireMcpModule(ctx); err != nil {
		return McpConnectionDTO{}, err
	}
	srv, cs, err := s.grantedCredentialServer(ctx, principal, serverID)
	if err != nil {
		return McpConnectionDTO{}, err
	}
	declared := make(map[string]bool, len(cs.UserCredentials))
	for _, f := range cs.UserCredentials {
		declared[f.Name] = true
	}
	if err := validateCredentialValues(declared, values); err != nil {
		return McpConnectionDTO{}, err
	}
	next, err := s.writeMcpCredentials(ctx, principal.UserID, srv.ID, declared, values)
	if err != nil {
		return McpConnectionDTO{}, err
	}
	return mcpConnectionDTO(srv, cs, next), nil
}

// validateCredentialValues refuses a name the server does not declare and a
// value over 4096 bytes or with a control character other than tab.
func validateCredentialValues(declared map[string]bool, values map[string]*string) error {
	for name, v := range values {
		if !declared[name] {
			return ErrMcpCredentialsInvalid
		}
		if v != nil && (len(*v) > maxMcpCredentialValueLen || strings.ContainsFunc(*v, isCredentialControlChar)) {
			return ErrMcpCredentialsInvalid
		}
	}
	return nil
}

// writeMcpCredentials reads, merges and compare-and-sets the user's stored
// values; a concurrent write of the same row makes the set conflict and the
// merge is redone on what is stored now, up to maxMcpCredentialWriteTries
// retries (then ErrMcpCredentialsConflict). Nothing is written when the merge
// changes nothing. It returns the values now stored.
func (s *Service) writeMcpCredentials(ctx context.Context, userID, serverID string, declared map[string]bool, values map[string]*string) (map[string]string, error) {
	for attempt := 0; attempt <= maxMcpCredentialWriteTries; attempt++ {
		current, version, err := s.storedCredentialValues(ctx, userID, serverID)
		if err != nil {
			return nil, err
		}
		next, changed, err := s.mergeCredentialValues(current, declared, values)
		if err != nil {
			return nil, err
		}
		if !changed {
			return next, nil
		}
		stored, err := s.putMcpCredentialsIf(ctx, userID, serverID, next, version)
		if err != nil {
			return nil, err
		}
		if stored {
			return next, nil
		}
	}
	return nil, ErrMcpCredentialsConflict
}

// mergeCredentialValues is current with values applied (see
// SetMyMcpCredentials); a field dropped from the declaration loses its value.
// changed says the result differs from current.
func (s *Service) mergeCredentialValues(current map[string]string, declared map[string]bool, values map[string]*string) (next map[string]string, changed bool, err error) {
	next = make(map[string]string, len(current))
	for name, sealed := range current {
		if declared[name] {
			next[name] = sealed
		}
	}
	changed = len(next) != len(current)
	for name, v := range values {
		c, err := s.applyCredentialValue(next, name, v)
		if err != nil {
			return nil, false, err
		}
		if c {
			changed = true
		}
	}
	return next, changed, nil
}

// applyCredentialValue applies one written value to next: nil keeps the
// stored value, "" clears it, anything else is sealed and replaces it. It
// reports whether next changed.
func (s *Service) applyCredentialValue(next map[string]string, name string, v *string) (bool, error) {
	switch {
	case v == nil:
		return false, nil
	case *v == "":
		_, had := next[name]
		delete(next, name)
		return had, nil
	default:
		sealed, err := capture.SealSecret(s.cipher, s.settingsVolatile, *v)
		if err != nil {
			return false, err
		}
		next[name] = sealed
		return true, nil
	}
}

// putMcpCredentialsIf stores values if the row is still at version: stored is
// false when a concurrent write got there first. A server that is gone is
// ErrMcpServerNotFound.
func (s *Service) putMcpCredentialsIf(ctx context.Context, userID, serverID string, values map[string]string, version int) (stored bool, err error) {
	raw, err := json.Marshal(values)
	if err != nil {
		return false, err
	}
	_, err = s.routes.PutMcpUserCredentialsIf(ctx, routing.McpUserCredentials{
		UserID: userID, ServerID: serverID, Values: raw, UpdatedAt: s.clock().UTC(),
	}, version)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, storeerr.ErrNotFound):
		return false, ErrMcpServerNotFound
	case errors.Is(err, storeerr.ErrConflict):
		return false, nil
	default:
		return false, err
	}
}

// McpInstanceEnv is the environment a per_user instance of srv is created with
// for user: OP_USER_ID, OP_USER_EMAIL, OP_USER_NAME and OP_USER_GROUPS
// (comma-separated group names, sorted) plus the user's opened credentials under
// their declared env names. credVersion is the stored credentials version (0
// when none is stored) and identityHash the hash of email, name and groups; both
// feed the instance key. A required field without a value is
// ErrMcpCredentialsMissing. The result holds secrets: it must never reach a log
// or a response.
func (s *Service) McpInstanceEnv(ctx context.Context, user auth.Token, srv routing.McpServer) (env map[string]string, credVersion int, identityHash string, err error) {
	if user.IsService() || user.UserID == "" {
		return nil, 0, "", ErrPrincipalForbidden
	}
	cs, ok := perUserCredentialSettings(srv)
	if !ok {
		return nil, 0, "", ErrMcpKindInvalid
	}
	if s.users == nil {
		return nil, 0, "", ErrPrincipalForbidden
	}
	u, err := s.users.UserByID(ctx, user.UserID)
	if err != nil {
		return nil, 0, "", err
	}
	groups, err := s.userGroupNames(ctx, user.UserID)
	if err != nil {
		return nil, 0, "", err
	}
	sealed, credVersion, err := s.storedCredentialValues(ctx, user.UserID, srv.ID)
	if err != nil {
		return nil, 0, "", err
	}
	joined := strings.Join(groups, ",")
	env = map[string]string{
		"OP_USER_ID": u.ID, "OP_USER_EMAIL": u.Email, "OP_USER_NAME": u.DisplayName, "OP_USER_GROUPS": joined,
	}
	if err := s.openCredentialEnv(env, cs, sealed); err != nil {
		return nil, 0, "", err
	}
	return env, credVersion, mcpIdentityHash(u, groups), nil
}

// mcpIdentityHash is the identity part of a per-user instance key: the
// SHA-256 of the user's email, display name and sorted group names, so an
// identity change gives the user a new instance (and new volumes).
func mcpIdentityHash(u store.User, groups []string) string {
	sum := sha256.Sum256([]byte(u.Email + "\n" + u.DisplayName + "\n" + strings.Join(groups, ",")))
	return hex.EncodeToString(sum[:])
}

// openCredentialEnv adds the opened credential values to env under their
// declared env names. A required field without a value is
// ErrMcpCredentialsMissing.
func (s *Service) openCredentialEnv(env map[string]string, cs mcpconf.ContainerSettings, sealed map[string]string) error {
	for _, f := range cs.UserCredentials {
		plain, err := s.openCredential(sealed[f.Name])
		if err != nil {
			return err
		}
		if plain != "" {
			env[f.Env] = plain
			continue
		}
		if f.Required {
			return ErrMcpCredentialsMissing
		}
	}
	return nil
}

// openCredential opens one sealed value; an empty one stays empty.
func (s *Service) openCredential(sealed string) (string, error) {
	if sealed == "" {
		return "", nil
	}
	return capture.OpenSecret(s.cipher, sealed)
}

// userGroupNames is the sorted, de-duplicated names of the user and admin
// groups the user is a member of (the groups provisioning considers).
func (s *Service) userGroupNames(ctx context.Context, userID string) ([]string, error) {
	names := []string{}
	if s.groups == nil {
		return names, nil
	}
	for _, tier := range []string{store.GroupTierUser, store.GroupTierAdmin} {
		list, err := s.groups.UserGroupsForUser(ctx, userID, tier, store.GroupStateMember)
		if err != nil {
			return nil, err
		}
		for _, g := range list {
			names = append(names, g.Name)
		}
	}
	slices.Sort(names)
	return slices.Compact(names), nil
}

// isCredentialControlChar reports a character a credential value may not
// hold: every control character except tab (line breaks included). The
// agent's router refuses them in an instance environment value, so such a
// value would be accepted here and then fail every call.
func isCredentialControlChar(c rune) bool {
	return c < 0x20 && c != '\t' || c == 0x7f
}
