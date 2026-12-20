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
	for name, v := range values {
		if !declared[name] {
			return McpConnectionDTO{}, ErrMcpCredentialsInvalid
		}
		if v != nil && (len(*v) > maxMcpCredentialValueLen || strings.ContainsFunc(*v, isCredentialControlChar)) {
			return McpConnectionDTO{}, ErrMcpCredentialsInvalid
		}
	}
	// Read, merge and compare-and-set the version; a concurrent write of the same
	// row makes the set conflict and the merge is redone on what is stored now.
	var next map[string]string
	for attempt := 0; ; attempt++ {
		current, version, err := s.storedCredentialValues(ctx, principal.UserID, srv.ID)
		if err != nil {
			return McpConnectionDTO{}, err
		}
		next = make(map[string]string, len(current))
		for name, sealed := range current {
			if declared[name] { // a field dropped from the declaration loses its value
				next[name] = sealed
			}
		}
		changed := len(next) != len(current)
		for name, v := range values {
			switch {
			case v == nil:
			case *v == "":
				if _, had := next[name]; had {
					delete(next, name)
					changed = true
				}
			default:
				sealed, err := capture.SealSecret(s.cipher, s.settingsVolatile, *v)
				if err != nil {
					return McpConnectionDTO{}, err
				}
				next[name], changed = sealed, true
			}
		}
		if !changed {
			break
		}
		raw, err := json.Marshal(next)
		if err != nil {
			return McpConnectionDTO{}, err
		}
		_, err = s.routes.PutMcpUserCredentialsIf(ctx, routing.McpUserCredentials{
			UserID: principal.UserID, ServerID: srv.ID, Values: raw, UpdatedAt: s.clock().UTC(),
		}, version)
		if err == nil {
			break
		}
		if errors.Is(err, storeerr.ErrNotFound) {
			return McpConnectionDTO{}, ErrMcpServerNotFound
		}
		if !errors.Is(err, storeerr.ErrConflict) {
			return McpConnectionDTO{}, err
		}
		if attempt >= maxMcpCredentialWriteTries {
			return McpConnectionDTO{}, ErrMcpCredentialsConflict
		}
	}
	return mcpConnectionDTO(srv, cs, next), nil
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
	for _, f := range cs.UserCredentials {
		plain := ""
		if sealed[f.Name] != "" {
			if plain, err = capture.OpenSecret(s.cipher, sealed[f.Name]); err != nil {
				return nil, 0, "", err
			}
		}
		if plain == "" {
			if f.Required {
				return nil, 0, "", ErrMcpCredentialsMissing
			}
			continue
		}
		env[f.Env] = plain
	}
	sum := sha256.Sum256([]byte(u.Email + "\n" + u.DisplayName + "\n" + joined))
	return env, credVersion, hex.EncodeToString(sum[:]), nil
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
