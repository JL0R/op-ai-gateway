// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"errors"
	"net/netip"
	"net/url"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/capture"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/safefetch"
	"op-ai-gateway/internal/storeerr"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
)

// Vault limits and defaults (spec 6.1).
const (
	maxVaultValueBytes       = 16 << 10
	defaultVaultGitUsername  = "x-access-token"
	defaultVaultHeaderName   = "Authorization"
	defaultVaultHeaderPrefix = "Bearer "
	defaultVaultLogLimit     = 100
	maxVaultLogLimit         = 500
	maxVaultShortFieldBytes  = 255
	maxVaultPrefixBytes      = 64
)

var (
	vaultNamePattern       = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,63}$`)
	vaultReleaseEnvPattern = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,63}$`)
	vaultPathPrefixPattern = regexp.MustCompile(`^[A-Za-z0-9._~-]+(/[A-Za-z0-9._~-]*)*$`)
	vaultHeaderNamePattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9-]{0,63}$`)
)

// vaultForbiddenHeaders are header names an http entry may not set: they
// belong to the transport, not to a credential.
var vaultForbiddenHeaders = []string{
	"host", "content-length", "transfer-encoding", "connection", "upgrade", "te", "trailer", "keep-alive",
	"proxy-authorization", "proxy-authenticate",
}

// vaultReservedEnv are names a released entry may not take: they would change
// how the agent process or its tools start, not carry a credential.
var vaultReservedEnv = []string{
	"PATH", "HOME", "USER", "SHELL", "PWD", "TMPDIR", "LD_PRELOAD", "LD_LIBRARY_PATH", "INITIAL_AGENT_MODE", "CODEX_CONFIG",
	"GIT_CONFIG_GLOBAL", "GIT_CONFIG_SYSTEM", "GIT_CONFIG_COUNT",
}

// Errors of the vault service. Validation ones are 400, the name clash a 409,
// ErrVaultNotFound a 404 (an unknown id and an entry the caller may not see
// are not told apart) and ErrVaultKeyRequired a 409.
var (
	ErrVaultNotFound = errors.New("vault.not_found")
	// ErrVaultKeyRequired: a disk store without the capture encryption key
	// refuses vault entries (they must be sealed).
	ErrVaultKeyRequired       = errors.New("vault.key_required")
	ErrVaultNameInvalid       = errors.New("vault.name_invalid")
	ErrVaultNameTaken         = errors.New("vault.name_taken")
	ErrVaultKindInvalid       = errors.New("vault.kind_invalid")
	ErrVaultHostInvalid       = errors.New("vault.host_invalid")
	ErrVaultBaseURLInvalid    = errors.New("vault.base_url_invalid")
	ErrVaultFieldInvalid      = errors.New("vault.field_invalid")
	ErrVaultReleaseEnvInvalid = errors.New("vault.release_env_invalid")
	ErrVaultReleaseRequired   = errors.New("vault.release_required")
	ErrVaultPrivateAdminOnly  = errors.New("vault.private_address_admin_only")
	ErrVaultValueTooLarge     = errors.New("vault.value_too_large")
	ErrVaultValueRequired     = errors.New("vault.value_required")
)

// VaultEntryInput is the create/update body of a vault entry. Value is
// write-only: nil keeps the stored value on update, and every set value raises
// the version. HeaderPrefix nil is the default on create and keeps the stored
// prefix on update; an empty string is no prefix. Name and ownership are
// read on create only.
type VaultEntryInput struct {
	Name                string  `json:"name"`
	Kind                string  `json:"kind"`
	Value               *string `json:"value"`
	Host                string  `json:"host"`
	PathPrefix          string  `json:"path_prefix"`
	Username            string  `json:"username"`
	AllowPush           bool    `json:"allow_push"`
	BaseURL             string  `json:"base_url"`
	HeaderName          string  `json:"header_name"`
	HeaderPrefix        *string `json:"header_prefix"`
	AllowPrivateAddress bool    `json:"allow_private_address"`
	ReleaseAllowed      bool    `json:"release_allowed"`
	ReleaseEnv          string  `json:"release_env"`
}

// VaultEntryDTO is one vault entry as the API shows it. The value is never
// part of it: ValueSet says only that one is stored.
type VaultEntryDTO struct {
	ID                  string    `json:"id"`
	Name                string    `json:"name"`
	Kind                string    `json:"kind"`
	OwnerUserID         *string   `json:"owner_user_id"`
	Shared              bool      `json:"shared"`
	ValueSet            bool      `json:"value_set"`
	Version             int       `json:"version"`
	Host                string    `json:"host"`
	PathPrefix          string    `json:"path_prefix"`
	Username            string    `json:"username"`
	AllowPush           bool      `json:"allow_push"`
	BaseURL             string    `json:"base_url"`
	HeaderName          string    `json:"header_name"`
	HeaderPrefix        string    `json:"header_prefix"`
	AllowPrivateAddress bool      `json:"allow_private_address"`
	ReleaseAllowed      bool      `json:"release_allowed"`
	ReleaseEnv          string    `json:"release_env"`
	AgentTemplateIDs    []string  `json:"agent_template_ids"`
	ResourceGroupIDs    []string  `json:"resource_group_ids"`
	CreatedAt           time.Time `json:"created_at"`
	UpdatedAt           time.Time `json:"updated_at"`
}

// Input is the entry as an update body, without the value (nil keeps it), so
// a PATCH handler can decode a partial body over it.
func (d VaultEntryDTO) Input() VaultEntryInput {
	prefix := d.HeaderPrefix
	return VaultEntryInput{
		Name: d.Name, Kind: d.Kind, Host: d.Host, PathPrefix: d.PathPrefix, Username: d.Username, AllowPush: d.AllowPush,
		BaseURL: d.BaseURL, HeaderName: d.HeaderName, HeaderPrefix: &prefix, AllowPrivateAddress: d.AllowPrivateAddress,
		ReleaseAllowed: d.ReleaseAllowed, ReleaseEnv: d.ReleaseEnv,
	}
}

// VaultAccessDTO is one access log row. It never carries a value.
type VaultAccessDTO struct {
	ID             string    `json:"id"`
	EntryID        string    `json:"entry_id"`
	EntryName      string    `json:"entry_name"`
	AgentSessionID string    `json:"agent_session_id"`
	UserID         string    `json:"user_id"`
	Kind           string    `json:"kind"`
	Outcome        string    `json:"outcome"`
	Bytes          int64     `json:"bytes"`
	At             time.Time `json:"at"`
}

// vaultUsableScope answers "may this user use this entry" for a batch of
// entries: an own personal entry, or a shared entry linked into a resource
// group the user is provisioned into (spec 6.1). It is the single rule behind
// the token picker, the token selection check and the session's entries.
type vaultUsableScope struct {
	userID string
	shared map[string]bool // shared entry ids reachable through a provisioned group
}

func (s *Service) newVaultUsableScope(ctx context.Context, userID string) (*vaultUsableScope, error) {
	u := &vaultUsableScope{userID: userID, shared: map[string]bool{}}
	if userID == "" {
		return u, nil
	}
	rgs, err := s.provisionedRGsForPrincipal(ctx, userTokenPrincipal(auth.Token{UserID: userID}))
	if err != nil {
		return nil, err
	}
	if len(rgs) == 0 {
		return u, nil
	}
	ids := make([]string, 0, len(rgs))
	for id := range rgs {
		ids = append(ids, id)
	}
	entryIDs, err := s.routes.VaultEntryIDsInResourceGroups(ctx, ids)
	if err != nil {
		return nil, err
	}
	for _, id := range entryIDs {
		u.shared[id] = true
	}
	return u, nil
}

func (u *vaultUsableScope) allows(e routing.VaultEntry) bool {
	if e.OwnerUserID != nil {
		return u.userID != "" && *e.OwnerUserID == u.userID
	}
	return u.shared[e.ID]
}

// usableVaultEntries lists the entries userID may use: own personal ones plus
// shared ones provisioned through a resource group. Sorted by name, never nil.
func (s *Service) usableVaultEntries(ctx context.Context, userID string) ([]routing.VaultEntry, error) {
	out := []routing.VaultEntry{}
	if userID == "" {
		return out, nil
	}
	scope, err := s.newVaultUsableScope(ctx, userID)
	if err != nil {
		return nil, err
	}
	own, err := s.routes.VaultEntriesByOwner(ctx, &userID)
	if err != nil {
		return nil, err
	}
	out = append(out, own...)
	for id := range scope.shared {
		e, err := s.routes.VaultEntryByID(ctx, id)
		if errors.Is(err, storeerr.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if scope.allows(e) {
			out = append(out, e)
		}
	}
	slices.SortFunc(out, func(a, b routing.VaultEntry) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

// resolveVaultNames is the one place a vault entry name is resolved. Names are
// unique per owner only, so a personal and a shared entry can share one; the
// personal entry wins (among equals the lower id, so the answer never depends on
// the order of the input). Only the winner of a name counts: the loser is never
// released, brokered or exposed, even when the winner is later refused for another
// reason. The result is sorted by name. Every consumer of a session's entries
// (SessionVaultEntries, ReleaseEnv, ReleaseOnDemand, the brokers) goes through it.
func resolveVaultNames(entries []routing.VaultEntry) []routing.VaultEntry {
	best := map[string]routing.VaultEntry{}
	for _, e := range entries {
		cur, seen := best[e.Name]
		if !seen || vaultEntryBeats(e, cur) {
			best[e.Name] = e
		}
	}
	out := make([]routing.VaultEntry, 0, len(best))
	for _, e := range best {
		out = append(out, e)
	}
	slices.SortFunc(out, func(a, b routing.VaultEntry) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// vaultEntryBeats: a personal entry beats a shared one, otherwise the lower id.
func vaultEntryBeats(a, b routing.VaultEntry) bool {
	if (a.OwnerUserID != nil) != (b.OwnerUserID != nil) {
		return a.OwnerUserID != nil
	}
	return a.ID < b.ID
}

// requireUnambiguousVaultNames refuses a token selection that holds two entries
// with the same name (ErrVaultNameAmbiguous). Unknown ids are skipped here; the
// usability check owns them.
func (s *Service) requireUnambiguousVaultNames(ctx context.Context, ids []string) error {
	seen := map[string]bool{}
	for _, id := range ids {
		e, err := s.routes.VaultEntryByID(ctx, id)
		if errors.Is(err, storeerr.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		if seen[e.Name] {
			return ErrVaultNameAmbiguous
		}
		seen[e.Name] = true
	}
	return nil
}

// vaultSeal seals a value; a disk store without a key refuses it.
func (s *Service) vaultSeal(plain string) (string, error) {
	sealed, err := capture.SealSecret(s.cipher, s.settingsVolatile, plain)
	if errors.Is(err, capture.ErrKeyRequired) {
		return "", ErrVaultKeyRequired
	}
	return sealed, err
}

// vaultOpen opens a sealed value.
func (s *Service) vaultOpen(sealed string) (string, error) {
	plain, err := capture.OpenSecret(s.cipher, sealed)
	if errors.Is(err, capture.ErrKeyRequired) {
		return "", ErrVaultKeyRequired
	}
	return plain, err
}

// vaultTargetPrivate reports whether a host (a git host, or the host of an
// http base URL) names a private target: a non-public IP literal or a name of
// a local namespace. A name that merely resolves privately is caught when it
// is used (safefetch refuses it unless the entry allows private addresses).
func vaultTargetPrivate(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if addr, err := netip.ParseAddr(host); err == nil {
		return safefetch.CheckAddr(addr, nil) != nil
	}
	for _, suffix := range []string{".localhost", ".local", ".internal", ".lan", ".home.arpa", ".intranet"} {
		if strings.HasSuffix(host, suffix) {
			return true
		}
	}
	return host == "localhost" || !strings.Contains(host, ".")
}

// vaultEntryFromInput validates in and applies it to e (a fresh entry or the
// stored one). It does not touch id, owner, name, value or version. Fields
// that do not belong to the kind are cleared.
func vaultEntryFromInput(e *routing.VaultEntry, in VaultEntryInput, principal auth.Token, update bool) error {
	keptPrefix, keepPrefix := e.HeaderPrefix, update && e.Kind == routing.VaultKindHTTP
	e.Kind = strings.TrimSpace(in.Kind)
	switch e.Kind {
	case routing.VaultKindGit, routing.VaultKindHTTP, routing.VaultKindSecret:
	default:
		return ErrVaultKindInvalid
	}
	e.Host, e.PathPrefix, e.Username, e.AllowPush = "", "", "", false
	e.BaseURL, e.HeaderName, e.HeaderPrefix, e.AllowPrivateAddress = "", "", "", false
	var (
		target string
		err    error
	)
	switch e.Kind {
	case routing.VaultKindGit:
		target, err = vaultGitFromInput(e, in)
	case routing.VaultKindHTTP:
		target, err = vaultHTTPFromInput(e, in, keepPrefix, keptPrefix)
	}
	if err != nil {
		return err
	}
	if e.Kind != routing.VaultKindSecret {
		e.AllowPrivateAddress = in.AllowPrivateAddress
		if (e.AllowPrivateAddress || vaultTargetPrivate(target)) && !isSystem(principal) {
			return ErrVaultPrivateAdminOnly
		}
	}
	return vaultReleaseFromInput(e, in)
}

// vaultGitFromInput validates and applies a git entry's host, path prefix,
// username and push switch, and returns the host as the entry's target.
func vaultGitFromInput(e *routing.VaultEntry, in VaultEntryInput) (string, error) {
	host := strings.ToLower(strings.TrimSpace(in.Host))
	prefix := vaultGitPathPrefix(in.PathPrefix)
	if !validVaultGitTarget(host, prefix) {
		return "", ErrVaultHostInvalid
	}
	username := strings.TrimSpace(in.Username)
	if username == "" {
		username = defaultVaultGitUsername
	}
	if len(username) > maxVaultShortFieldBytes || strings.ContainsAny(username, ":") || !validAgentText(username, maxVaultShortFieldBytes, false) {
		return "", ErrVaultFieldInvalid
	}
	e.Host, e.PathPrefix, e.Username, e.AllowPush = host, prefix, username, in.AllowPush
	return host, nil
}

// vaultGitPathPrefix is the path prefix without its slashes, except that a
// trailing slash the input carries is kept (it limits the entry to a
// directory).
func vaultGitPathPrefix(raw string) string {
	prefix := strings.Trim(strings.TrimSpace(raw), "/")
	if raw != "" && strings.HasSuffix(strings.TrimSpace(raw), "/") && prefix != "" {
		prefix += "/"
	}
	return prefix
}

// validVaultGitTarget checks a git entry's host and its (optional) path
// prefix.
func validVaultGitTarget(host, prefix string) bool {
	if len(host) > 253 || !agentRepoHostPattern.MatchString(host) {
		return false
	}
	return prefix == "" ||
		len(prefix) <= maxVaultShortFieldBytes && vaultPathPrefixPattern.MatchString(prefix) && !strings.Contains(prefix, "..")
}

// vaultHTTPFromInput validates and applies an http entry's base URL, header
// name and header prefix (an update keeps the stored prefix, keptPrefix, when
// keepPrefix is set and the input names none), and returns the URL's host as
// the entry's target.
func vaultHTTPFromInput(e *routing.VaultEntry, in VaultEntryInput, keepPrefix bool, keptPrefix string) (string, error) {
	u, err := parseVaultBaseURL(in.BaseURL)
	if err != nil {
		return "", err
	}
	name := strings.TrimSpace(in.HeaderName)
	if name == "" {
		name = defaultVaultHeaderName
	}
	if !vaultHeaderNamePattern.MatchString(name) || slices.Contains(vaultForbiddenHeaders, strings.ToLower(name)) {
		return "", ErrVaultFieldInvalid
	}
	prefix := defaultVaultHeaderPrefix
	switch {
	case in.HeaderPrefix != nil:
		prefix = *in.HeaderPrefix
	case keepPrefix:
		prefix = keptPrefix
	}
	if len(prefix) > maxVaultPrefixBytes || !validAgentText(prefix, maxVaultPrefixBytes, false) {
		return "", ErrVaultFieldInvalid
	}
	e.BaseURL, e.HeaderName, e.HeaderPrefix = u.String(), name, prefix
	return strings.ToLower(u.Hostname()), nil
}

// parseVaultBaseURL parses an http entry's base URL: https with a host, no
// user info, query or fragment, no white space, at most 2048 bytes; anything
// else is ErrVaultBaseURLInvalid.
func parseVaultBaseURL(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
		u.ForceQuery || len(raw) > 2048 || strings.ContainsFunc(raw, unicode.IsSpace) || strings.Contains(raw, "#") {
		return nil, ErrVaultBaseURLInvalid
	}
	return u, nil
}

// vaultReleaseFromInput validates the release settings: a secret entry is
// usable only by release, and an env name needs release.
func vaultReleaseFromInput(e *routing.VaultEntry, in VaultEntryInput) error {
	env := strings.TrimSpace(in.ReleaseEnv)
	if env != "" && (!vaultReleaseEnvPattern.MatchString(env) || reservedMcpEnvName(env) || slices.Contains(vaultReservedEnv, env)) {
		return ErrVaultReleaseEnvInvalid
	}
	if (e.Kind == routing.VaultKindSecret || env != "") && !in.ReleaseAllowed {
		return ErrVaultReleaseRequired
	}
	e.ReleaseAllowed, e.ReleaseEnv = in.ReleaseAllowed, env
	return nil
}

// vaultSealInput checks and seals a value from an input; ok is false when the
// input carries none.
func (s *Service) vaultSealInput(v *string) (sealed string, ok bool, err error) {
	if v == nil {
		return "", false, nil
	}
	if len(*v) > maxVaultValueBytes {
		return "", false, ErrVaultValueTooLarge
	}
	if *v == "" {
		return "", false, ErrVaultValueRequired
	}
	sealed, err = s.vaultSeal(*v)
	return sealed, err == nil, err
}

// vaultEntryDTO renders e; never the value.
func (s *Service) vaultEntryDTO(ctx context.Context, e routing.VaultEntry) (VaultEntryDTO, error) {
	agents, err := s.routes.VaultEntryAgents(ctx, e.ID)
	if err != nil {
		return VaultEntryDTO{}, err
	}
	groups := []string{}
	if e.OwnerUserID == nil {
		if groups, err = s.vaultEntryGroups(ctx, e.ID); err != nil {
			return VaultEntryDTO{}, err
		}
	}
	return VaultEntryDTO{
		ID: e.ID, Name: e.Name, Kind: e.Kind, OwnerUserID: e.OwnerUserID, Shared: e.OwnerUserID == nil, ValueSet: e.Value != "",
		Version: e.Version, Host: e.Host, PathPrefix: e.PathPrefix, Username: e.Username, AllowPush: e.AllowPush,
		BaseURL: e.BaseURL, HeaderName: e.HeaderName, HeaderPrefix: e.HeaderPrefix, AllowPrivateAddress: e.AllowPrivateAddress,
		ReleaseAllowed: e.ReleaseAllowed, ReleaseEnv: e.ReleaseEnv, AgentTemplateIDs: agents, ResourceGroupIDs: groups,
		CreatedAt: e.CreatedAt, UpdatedAt: e.UpdatedAt,
	}, nil
}

// vaultEntryGroups lists the resource groups a shared entry is linked into.
func (s *Service) vaultEntryGroups(ctx context.Context, entryID string) ([]string, error) {
	all, err := s.routes.ResourceGroups(ctx)
	if err != nil {
		return nil, err
	}
	out := []string{}
	for _, g := range all {
		ids, err := s.routes.VaultEntryIDsInResourceGroups(ctx, []string{g.ID})
		if err != nil {
			return nil, err
		}
		if slices.Contains(ids, entryID) {
			out = append(out, g.ID)
		}
	}
	return out, nil
}

// vaultGate is the access gate of the personal (shared=false) and shared
// routes: both need the agents module (the vault is part of it), shared ones
// also the system scope. It returns the owner user id a new entry would get (nil for shared).
func (s *Service) vaultGate(ctx context.Context, principal auth.Token, shared bool) (*string, error) {
	if err := s.RequireAgentsModule(ctx); err != nil {
		return nil, err
	}
	if shared {
		if !isSystem(principal) {
			return nil, ErrPrincipalForbidden
		}
		return nil, nil
	}
	if principal.UserID == "" {
		return nil, ErrVaultNotFound
	}
	owner := principal.UserID
	return &owner, nil
}

// requireVaultWriter refuses a vault write (create, update, delete, grants,
// resource group links) unless the caller may manage token settings: a portal
// session or an admin-scope bearer (principalMayManageTokenSetting), the rule
// requireAgentWidenRight applies to a token's agent access. A plain gateway:use
// bearer, such as the editor token handed to op-acp, could otherwise turn
// release on for its owner's entry, grant it to a template and read it back
// through a session it opens itself, which defeats "brokered by default"
// (ADR-177). Reads are not gated. The module check comes first, as for reads.
func (s *Service) requireVaultWriter(ctx context.Context, principal auth.Token) error {
	if err := s.RequireAgentsModule(ctx); err != nil {
		return err
	}
	if !principalMayManageTokenSetting(principal) {
		return ErrPrincipalForbidden
	}
	return nil
}

// authorizeVaultEntry loads entry id inside the scope of the route: a personal
// route sees the caller's own entries, the shared route the shared ones.
// Everything else, and an unknown id, is ErrVaultNotFound.
func (s *Service) authorizeVaultEntry(ctx context.Context, principal auth.Token, shared bool, id string) (routing.VaultEntry, error) {
	owner, err := s.vaultGate(ctx, principal, shared)
	if err != nil {
		return routing.VaultEntry{}, err
	}
	e, err := s.routes.VaultEntryByID(ctx, id)
	if errors.Is(err, storeerr.ErrNotFound) {
		return routing.VaultEntry{}, ErrVaultNotFound
	}
	if err != nil {
		return routing.VaultEntry{}, err
	}
	if (owner == nil) != (e.OwnerUserID == nil) || (owner != nil && *owner != *e.OwnerUserID) {
		return routing.VaultEntry{}, ErrVaultNotFound
	}
	return e, nil
}

// ListVaultEntries lists the caller's own entries, or the shared ones.
func (s *Service) ListVaultEntries(ctx context.Context, principal auth.Token, shared bool) ([]VaultEntryDTO, error) {
	owner, err := s.vaultGate(ctx, principal, shared)
	if err != nil {
		return nil, err
	}
	entries, err := s.routes.VaultEntriesByOwner(ctx, owner)
	if err != nil {
		return nil, err
	}
	out := make([]VaultEntryDTO, 0, len(entries))
	for _, e := range entries {
		dto, err := s.vaultEntryDTO(ctx, e)
		if err != nil {
			return nil, err
		}
		out = append(out, dto)
	}
	return out, nil
}

// GetVaultEntry returns one entry the route's scope allows.
func (s *Service) GetVaultEntry(ctx context.Context, principal auth.Token, shared bool, id string) (VaultEntryDTO, error) {
	e, err := s.authorizeVaultEntry(ctx, principal, shared, id)
	if err != nil {
		return VaultEntryDTO{}, err
	}
	return s.vaultEntryDTO(ctx, e)
}

// CreateVaultEntry creates an entry owned by the caller, or a shared one. The
// value is required and stored sealed; a disk store without the capture key
// refuses it (ErrVaultKeyRequired).
func (s *Service) CreateVaultEntry(ctx context.Context, principal auth.Token, shared bool, in VaultEntryInput) (VaultEntryDTO, error) {
	if err := s.requireVaultWriter(ctx, principal); err != nil {
		return VaultEntryDTO{}, err
	}
	owner, err := s.vaultGate(ctx, principal, shared)
	if err != nil {
		return VaultEntryDTO{}, err
	}
	name := strings.TrimSpace(in.Name)
	if !vaultNamePattern.MatchString(name) {
		return VaultEntryDTO{}, ErrVaultNameInvalid
	}
	now := s.clock().UTC()
	e := routing.VaultEntry{ID: "vlt_" + compactRandomHex(16), OwnerUserID: owner, Name: name, Version: 1, CreatedAt: now, UpdatedAt: now}
	if err := vaultEntryFromInput(&e, in, principal, false); err != nil {
		return VaultEntryDTO{}, err
	}
	sealed, ok, err := s.vaultSealInput(in.Value)
	if err != nil {
		return VaultEntryDTO{}, err
	}
	if !ok {
		return VaultEntryDTO{}, ErrVaultValueRequired
	}
	e.Value = sealed
	stored, err := s.routes.CreateVaultEntry(ctx, e)
	if errors.Is(err, storeerr.ErrConflict) {
		return VaultEntryDTO{}, ErrVaultNameTaken
	}
	if err != nil {
		return VaultEntryDTO{}, err
	}
	return s.vaultEntryDTO(ctx, stored)
}

// UpdateVaultEntry replaces the settings of an entry (see VaultEntryInput for
// what nil keeps). The name and owner stay. A set value replaces the stored one
// and raises the version.
func (s *Service) UpdateVaultEntry(ctx context.Context, principal auth.Token, shared bool, id string, in VaultEntryInput) (VaultEntryDTO, error) {
	if err := s.requireVaultWriter(ctx, principal); err != nil {
		return VaultEntryDTO{}, err
	}
	e, err := s.authorizeVaultEntry(ctx, principal, shared, id)
	if err != nil {
		return VaultEntryDTO{}, err
	}
	if err := vaultEntryFromInput(&e, in, principal, true); err != nil {
		return VaultEntryDTO{}, err
	}
	sealed, ok, err := s.vaultSealInput(in.Value)
	if err != nil {
		return VaultEntryDTO{}, err
	}
	if ok {
		e.Value = sealed
		e.Version++
	}
	e.UpdatedAt = s.clock().UTC()
	stored, err := s.routes.UpdateVaultEntry(ctx, e)
	if errors.Is(err, storeerr.ErrNotFound) {
		return VaultEntryDTO{}, ErrVaultNotFound
	}
	if err != nil {
		return VaultEntryDTO{}, err
	}
	return s.vaultEntryDTO(ctx, stored)
}

// DeleteVaultEntry removes the entry; its grants and links go with it, its
// access log stays.
func (s *Service) DeleteVaultEntry(ctx context.Context, principal auth.Token, shared bool, id string) error {
	if err := s.requireVaultWriter(ctx, principal); err != nil {
		return err
	}
	if _, err := s.authorizeVaultEntry(ctx, principal, shared, id); err != nil {
		return err
	}
	err := s.routes.DeleteVaultEntry(ctx, id)
	if errors.Is(err, storeerr.ErrNotFound) {
		return ErrVaultNotFound
	}
	return err
}

// SetVaultEntryAgents replaces the templates an entry is granted to. A caller
// grants a personal entry only to templates it may start; the shared route
// (system scope) grants to any template.
func (s *Service) SetVaultEntryAgents(ctx context.Context, principal auth.Token, shared bool, id string, templateIDs []string) (VaultEntryDTO, error) {
	if err := s.requireVaultWriter(ctx, principal); err != nil {
		return VaultEntryDTO{}, err
	}
	e, err := s.authorizeVaultEntry(ctx, principal, shared, id)
	if err != nil {
		return VaultEntryDTO{}, err
	}
	desired := trimmedUniqueIDs(templateIDs)
	for _, tid := range desired {
		if err := s.requireVaultGrantableTemplate(ctx, principal, shared, tid); err != nil {
			return VaultEntryDTO{}, err
		}
	}
	if err := s.routes.SetVaultEntryAgents(ctx, id, desired); err != nil {
		return VaultEntryDTO{}, agentNotFoundErr(err)
	}
	return s.vaultEntryDTO(ctx, e)
}

// requireVaultGrantableTemplate checks that an entry may be granted to the
// template: through the shared route any existing one (else ErrAgentNotFound),
// for a personal entry one principal may start.
func (s *Service) requireVaultGrantableTemplate(ctx context.Context, principal auth.Token, shared bool, templateID string) error {
	if !shared {
		_, err := s.AgentTemplateUsable(ctx, principal, templateID)
		return err
	}
	_, err := s.routes.AgentTemplateByID(ctx, templateID)
	return agentNotFoundErr(err)
}

// SetVaultEntryResourceGroups replaces the resource groups a shared entry is
// provisioned into. The system scope and, for every group added or removed, the
// manage right on that group are checked before the write.
func (s *Service) SetVaultEntryResourceGroups(ctx context.Context, principal auth.Token, id string, rgIDs []string) (VaultEntryDTO, error) {
	if err := s.requireVaultWriter(ctx, principal); err != nil {
		return VaultEntryDTO{}, err
	}
	e, err := s.authorizeVaultEntry(ctx, principal, true, id)
	if err != nil {
		return VaultEntryDTO{}, err
	}
	current, err := s.vaultEntryGroups(ctx, id)
	if err != nil {
		return VaultEntryDTO{}, err
	}
	desired := trimmedUniqueIDs(rgIDs)
	add, remove := idSetDelta(current, desired)
	for _, rgID := range slices.Concat(add, remove) {
		if _, err := s.authorizeResourceGroup(ctx, principal, rgID); err != nil {
			return VaultEntryDTO{}, err
		}
	}
	if err := s.routes.SetVaultEntryResourceGroups(ctx, id, desired); err != nil {
		if errors.Is(err, storeerr.ErrNotFound) {
			return VaultEntryDTO{}, ErrResourceGroupNotFound
		}
		return VaultEntryDTO{}, err
	}
	return s.vaultEntryDTO(ctx, e)
}

// VaultEntryLog lists the entry's access rows, newest first. limit <= 0 is the
// default (100); the most is 500.
func (s *Service) VaultEntryLog(ctx context.Context, principal auth.Token, shared bool, id string, limit int) ([]VaultAccessDTO, error) {
	if _, err := s.authorizeVaultEntry(ctx, principal, shared, id); err != nil {
		return nil, err
	}
	switch {
	case limit <= 0:
		limit = defaultVaultLogLimit
	case limit > maxVaultLogLimit:
		limit = maxVaultLogLimit
	}
	rows, err := s.routes.VaultAccessByEntry(ctx, id, limit)
	if err != nil {
		return nil, err
	}
	out := make([]VaultAccessDTO, 0, len(rows))
	for _, r := range rows {
		out = append(out, VaultAccessDTO{
			ID: r.ID, EntryID: r.EntryID, EntryName: r.EntryName, AgentSessionID: r.AgentSessionID, UserID: r.UserID,
			Kind: r.Kind, Outcome: r.Outcome, Bytes: r.Bytes, At: r.At,
		})
	}
	return out, nil
}
