// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mcpgw

import (
	"context"
	"errors"
	"fmt"
	"op-ai-gateway/internal/mcpconf"
	"op-ai-gateway/internal/routing"
)

// InstanceKey addresses a user's instance of a per-user container server
// (routing.McpInstanceKey): a credentials or identity change gives a new
// key, so the old instance idles out instead of serving stale values.
func InstanceKey(containerID, userID string, credVersion int, identityHash string) string {
	return routing.McpInstanceKey(containerID, userID, credVersion, identityHash)
}

// SessionInstanceKey addresses the instance of one agent session: the same
// hash with "session:<id>" in the credentials-version position, so a session
// never shares an instance with a per-user MCP server or another session.
func SessionInstanceKey(containerID, userID, sessionID string) string {
	return routing.InstanceKeyOf(containerID, userID, "session:"+sessionID, "")
}

// requestAuth is what one call adds to its requests to the router: the
// per-server JWT (identity jwt) or the environment of a per-user instance,
// which is sent only when the router asks for it, together with the areas of
// an agent instance (the encoded X-OP-Instance-Areas value, "" = none). It
// travels in the request context, so a pooled session serves every caller
// with the caller's own values.
type requestAuth struct {
	jwt   string
	env   map[string]string
	areas string
	// build, when set, makes env and areas only once the router asks for
	// them (409 instance_env_required): a redial of a live instance needs
	// neither. Its first answer is kept.
	build func(ctx context.Context) (map[string]string, string, error)
	built bool
}

// resolve makes env and areas with build when they are still missing.
func (a *requestAuth) resolve(ctx context.Context) error {
	if a.build == nil || a.built {
		return nil
	}
	env, areas, err := a.build(ctx)
	if err != nil {
		return err
	}
	a.env, a.areas, a.built = env, areas, true
	return nil
}

// hasEnv reports whether the requests can carry an environment.
func (a *requestAuth) hasEnv() bool { return a != nil && (a.env != nil || a.build != nil) }

type requestAuthKey struct{}

func withRequestAuth(ctx context.Context, a *requestAuth) context.Context {
	if a == nil {
		return ctx
	}
	return context.WithValue(ctx, requestAuthKey{}, a)
}

func requestAuthFrom(ctx context.Context) *requestAuth {
	a, _ := ctx.Value(requestAuthKey{}).(*requestAuth)
	return a
}

// instance is the instance one call addresses: its key ("" for the shared
// instance), the pool key of its client session and what its requests carry.
type instance struct {
	key     string
	poolKey string
	auth    *requestAuth
}

// instance resolves the instance p reaches on srv. A refusal (a service on a
// per-user server, a missing credential) is returned as the tool error to
// answer, without asking the router.
//
//   - per_user: one instance per user. A service has no credential store and
//     is refused; the instance key comes from the user's credentials version
//     and identity hash, and the environment (with the instance's volumes,
//     made only then) is kept for the router's ask.
//   - jwt: the shared instance with the per-server JWT. The client session is
//     pooled per principal, so a server that binds its sessions to the
//     authenticated user never sees one session change hands.
//   - none: the shared instance with one pooled session.
func (r *remote) instance(ctx context.Context, p Principal, srv routing.McpServer, cs mcpconf.ContainerSettings) (instance, *Result, error) {
	switch cs.Identity {
	case mcpconf.IdentityPerUser:
		if p.Token.IsService() || p.Token.UserID == "" {
			res := ToolError(codeRefused, "a per-user server serves users only")
			res.refused = true
			return instance{}, &res, nil
		}
		if r.o.Env == nil {
			return instance{}, nil, errors.New("mcpgw: no instance environment source for a per-user server")
		}
		env, version, identityHash, err := r.o.Env.McpInstanceEnv(ctx, p.Token, srv)
		if errors.Is(err, ErrCredentialsMissing) {
			res := ToolError(codeCredentialsMissing, credentialsMissingDetail)
			return instance{}, &res, nil
		}
		if err != nil {
			return instance{}, nil, fmt.Errorf("mcpgw: building the instance environment: %w", err)
		}
		key := InstanceKey(srv.ContainerID, p.Token.UserID, version, identityHash)
		auth := &requestAuth{env: env}
		if vols := r.o.Volumes; vols != nil {
			// The volumes (areas and keys made on first use) are asked only
			// when the router creates the instance.
			auth.build = func(ctx context.Context) (map[string]string, string, error) {
				areas, err := vols.WorkloadInstanceVolumes(ctx, srv.ContainerID, p.Token.UserID, key)
				return env, areas, err
			}
		}
		return instance{key: key, poolKey: srv.ID + "|u|" + key, auth: auth}, nil, nil
	case mcpconf.IdentityJWT:
		if r.o.Minter == nil {
			return instance{}, nil, errors.New("mcpgw: no JWT minter for an identity jwt server")
		}
		jwt, err := r.o.Minter.MintMcpJWT(ctx, p, srv)
		if err != nil {
			return instance{}, nil, fmt.Errorf("mcpgw: minting the server JWT: %w", err)
		}
		return instance{poolKey: srv.ID + "|p|" + p.Key(), auth: &requestAuth{jwt: jwt}}, nil, nil
	default:
		return instance{poolKey: srv.ID}, nil, nil
	}
}

// usableBy reports whether p may use a server with settings cs at all: a
// per-user server serves users only, so a service is shown none of its tools.
func usableBy(p Principal, cs mcpconf.ContainerSettings) bool {
	return cs.Identity != mcpconf.IdentityPerUser || (!p.Token.IsService() && p.Token.UserID != "")
}

// canList reports whether p can make srv's list: a per-user server lists from
// a user's instance (the template instance), a jwt server needs a principal to
// mint for, and a server without identity needs nobody.
func canList(p Principal, cs mcpconf.ContainerSettings) bool {
	switch cs.Identity {
	case mcpconf.IdentityPerUser:
		return !p.Token.IsService() && p.Token.UserID != ""
	case mcpconf.IdentityJWT:
		return p.Token.UserID != "" || p.Token.IsService()
	default:
		return true
	}
}
