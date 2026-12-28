// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mcpconf

import (
	"bytes"
	"encoding/json"
	"net/url"
	"regexp"
	"strings"
)

// Providers of the web search server.
const (
	ProviderSearxng    = "searxng"
	ProviderBrave      = "brave"
	ProviderDuckDuckGo = "duckduckgo"
)

// Defaults and ranges of the settings.
const (
	DefaultMaxResults     = 8
	MinMaxResults         = 1
	MaxMaxResults         = 20
	DefaultFetchMaxBytes  = 5 << 20
	MinFetchMaxBytes      = 64 << 10
	MaxFetchMaxBytes      = 20 << 20
	DefaultCallsPerMinute = 30
	MinCallsPerMinute     = 1
	MaxCallsPerMinute     = 600
	MaxDomains            = 200
	maxImageModels        = 100
	maxSecretLen          = 4096
)

// WebSearchSettings are the settings of a builtin_web_search instance. The two
// secret fields hold sealed (enc:) values once stored.
type WebSearchSettings struct {
	Provider          string   `json:"provider"`
	SearxngURL        string   `json:"searxng_url"`
	SearxngAuthHeader string   `json:"searxng_auth_header,omitempty"`
	BraveAPIKey       string   `json:"brave_api_key,omitempty"`
	FilterMode        string   `json:"filter_mode"`
	Domains           []string `json:"domains"`
	MaxResults        int      `json:"max_results"`
	FetchMaxBytes     int64    `json:"fetch_max_bytes"`
	CallsPerMinute    int      `json:"calls_per_minute"`
	Approval          string   `json:"approval"`
	SaveTo            string   `json:"save_to"` // SaveToFilesRules or SaveToAreaRights
}

// Filter is the instance's domain filter. The domains are normalised by
// ParseSettings, so an entry that fails to parse is skipped here.
func (s WebSearchSettings) Filter() Filter {
	f := Filter{Mode: s.FilterMode, Domains: make([]Domain, 0, len(s.Domains))}
	for _, raw := range s.Domains {
		if d, err := NormalizeDomain(raw); err == nil {
			f.Domains = append(f.Domains, d)
		}
	}
	return f
}

// ImagesSettings are the settings of a builtin_images instance.
type ImagesSettings struct {
	Models         []string `json:"models"`
	DefaultModel   string   `json:"default_model"`
	CallsPerMinute int      `json:"calls_per_minute"`
	Approval       string   `json:"approval"`
	SaveTo         string   `json:"save_to"` // SaveToFilesRules or SaveToAreaRights
}

// FilesSettings are the settings of a builtin_files instance. Approval is the
// setting of its write tools; its read tools never ask (mcpgw.ToolApproval).
type FilesSettings struct {
	CallsPerMinute int    `json:"calls_per_minute"`
	Approval       string `json:"approval"`
}

// Transports and identity modes of a container server.
const (
	TransportHTTP  = "http"
	TransportStdio = "stdio"

	IdentityJWT     = "jwt"
	IdentityPerUser = "per_user"
	IdentityNone    = "none"
)

// Defaults and ranges of the container settings.
const (
	DefaultMcpPath      = "/mcp"
	DefaultMaxInstances = 20
	MinMaxInstances     = 1
	MaxMaxInstances     = 200
	MaxCredentialFields = 10
	maxCredentialLabel  = 120
	maxMcpPathLen       = 256
)

var (
	credentialEnvPattern  = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,63}$`)
	credentialNamePattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)
)

// CredentialField is one credential a per_user server asks each user for: Name
// is the API key of the value, Env the environment variable the instance gets.
type CredentialField struct {
	Name     string `json:"name"`
	Label    string `json:"label"`
	Env      string `json:"env"`
	Required bool   `json:"required"`
}

// ContainerSettings are the settings of a container server. The defaults are
// applied by ParseSettings: transport http, mcp_path /mcp, identity none,
// max_instances 20, approval required.
type ContainerSettings struct {
	Transport       string            `json:"transport"`
	McpPath         string            `json:"mcp_path"`
	Identity        string            `json:"identity"`
	UserCredentials []CredentialField `json:"user_credentials"`
	MaxInstances    int               `json:"max_instances"`
	CallsPerMinute  int               `json:"calls_per_minute"`
	Approval        string            `json:"approval"`
}

// ValidateContainerEnv checks the credential envs against the definition's env
// names: none may collide with one of them.
func ValidateContainerEnv(s ContainerSettings, definitionEnv map[string]string) error {
	for _, f := range s.UserCredentials {
		if _, taken := definitionEnv[f.Env]; taken {
			return ErrCredentialsInvalid
		}
	}
	return nil
}

func normalizeContainer(s ContainerSettings) (ContainerSettings, error) {
	var err error
	switch s.Transport {
	case "":
		s.Transport = TransportHTTP
	case TransportHTTP, TransportStdio:
	default:
		return ContainerSettings{}, ErrSettingsInvalid
	}
	s.McpPath = strings.TrimSpace(s.McpPath)
	if s.McpPath == "" {
		s.McpPath = DefaultMcpPath
	}
	if !strings.HasPrefix(s.McpPath, "/") || len(s.McpPath) > maxMcpPathLen || strings.ContainsAny(s.McpPath, "?#\r\n \t") || strings.Contains(s.McpPath, "..") {
		return ContainerSettings{}, ErrSettingsInvalid
	}
	switch s.Identity {
	case "":
		s.Identity = IdentityNone
	case IdentityJWT, IdentityPerUser, IdentityNone:
	default:
		return ContainerSettings{}, ErrSettingsInvalid
	}
	if s.Identity == IdentityJWT && s.Transport == TransportStdio {
		return ContainerSettings{}, ErrIdentityTransportInvalid
	}
	if s.MaxInstances, err = rangeOrDefault(s.MaxInstances, DefaultMaxInstances, MinMaxInstances, MaxMaxInstances); err != nil {
		return ContainerSettings{}, err
	}
	if s.CallsPerMinute, err = rangeOrDefault(s.CallsPerMinute, DefaultCallsPerMinute, MinCallsPerMinute, MaxCallsPerMinute); err != nil {
		return ContainerSettings{}, err
	}
	if s.Approval, err = approvalOrDefault(s.Approval, ApprovalRequired); err != nil {
		return ContainerSettings{}, err
	}
	fields, err := normalizeCredentialFields(s.UserCredentials)
	if err != nil {
		return ContainerSettings{}, err
	}
	if s.Identity != IdentityPerUser && len(fields) > 0 {
		return ContainerSettings{}, ErrCredentialsInvalid
	}
	s.UserCredentials = fields
	return s, nil
}

func normalizeCredentialFields(in []CredentialField) ([]CredentialField, error) {
	if len(in) > MaxCredentialFields {
		return nil, ErrCredentialsInvalid
	}
	out := make([]CredentialField, 0, len(in))
	names := make(map[string]bool, len(in))
	envs := make(map[string]bool, len(in))
	for _, f := range in {
		f.Name, f.Label = strings.TrimSpace(f.Name), strings.TrimSpace(f.Label)
		if f.Label == "" {
			f.Label = f.Name
		}
		if !credentialNamePattern.MatchString(f.Name) || len(f.Label) > maxCredentialLabel ||
			!credentialEnvPattern.MatchString(f.Env) || strings.HasPrefix(f.Env, "OP_") ||
			names[f.Name] || envs[f.Env] {
			return nil, ErrCredentialsInvalid
		}
		names[f.Name], envs[f.Env] = true, true
		out = append(out, f)
	}
	return out, nil
}

// ParseSettings decodes raw for kind, applies the defaults and validates the
// ranges. It returns a WebSearchSettings, ImagesSettings, FilesSettings or ContainerSettings
// value with normalised domains, so marshalling the result gives the canonical
// stored form. Keys it does not know (such as the *_set flags of a masked
// document) are ignored. An empty raw is an empty object. Any failure is
// ErrSettingsInvalid, or ErrDomainInvalid for a bad filter entry; the error
// never carries a value.
func ParseSettings(kind string, raw json.RawMessage) (any, error) {
	if len(bytes.TrimSpace(raw)) == 0 || string(bytes.TrimSpace(raw)) == "null" {
		raw = json.RawMessage("{}")
	}
	switch kind {
	case KindWebSearch:
		var s WebSearchSettings
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil, ErrSettingsInvalid
		}
		return normalizeWebSearch(s)
	case KindImages:
		var s ImagesSettings
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil, ErrSettingsInvalid
		}
		return normalizeImages(s)
	case KindFiles:
		var s FilesSettings
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil, ErrSettingsInvalid
		}
		return normalizeFiles(s)
	case KindContainer:
		var s ContainerSettings
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil, ErrSettingsInvalid
		}
		return normalizeContainer(s)
	default:
		return nil, ErrSettingsInvalid
	}
}

// ApprovalOf is the approval setting of a stored settings document, the default
// of the kind when the document does not parse or does not set it.
func ApprovalOf(kind string, stored json.RawMessage) string {
	var probe struct {
		Approval string `json:"approval"`
	}
	if json.Unmarshal(stored, &probe) == nil && (probe.Approval == ApprovalAuto || probe.Approval == ApprovalRequired) {
		return probe.Approval
	}
	return defaultApproval(kind)
}

// SaveToOf is the save_to policy of a stored settings document of kind:
// SaveToFilesRules when the document does not parse or does not set a known
// policy, and "" for a kind whose tools save nothing (files, container).
func SaveToOf(kind string, stored json.RawMessage) string {
	if kind != KindWebSearch && kind != KindImages {
		return ""
	}
	var probe struct {
		SaveTo string `json:"save_to"`
	}
	if json.Unmarshal(stored, &probe) == nil && probe.SaveTo == SaveToAreaRights {
		return SaveToAreaRights
	}
	return SaveToFilesRules
}

func saveToOrDefault(v string) (string, error) {
	switch v {
	case "":
		return SaveToFilesRules, nil
	case SaveToFilesRules, SaveToAreaRights:
		return v, nil
	default:
		return "", ErrSettingsInvalid
	}
}

func defaultApproval(kind string) string {
	if kind == KindContainer || kind == KindFiles {
		return ApprovalRequired
	}
	return ApprovalAuto
}

func approvalOrDefault(v, def string) (string, error) {
	switch v {
	case "":
		return def, nil
	case ApprovalAuto, ApprovalRequired:
		return v, nil
	default:
		return "", ErrSettingsInvalid
	}
}

// rangeOrDefault maps zero to def and checks lo..hi.
func rangeOrDefault[T ~int | ~int64](v, def, lo, hi T) (T, error) {
	if v == 0 {
		return def, nil
	}
	if v < lo || v > hi {
		return 0, ErrSettingsInvalid
	}
	return v, nil
}

// normalizeDomainList normalises each domain and drops duplicates, keeping the
// first occurrence. More than MaxDomains entries is ErrSettingsInvalid.
func normalizeDomainList(raws []string) ([]string, error) {
	if len(raws) > MaxDomains {
		return nil, ErrSettingsInvalid
	}
	domains := make([]string, 0, len(raws))
	seen := make(map[string]bool, len(raws))
	for _, raw := range raws {
		d, err := NormalizeDomain(raw)
		if err != nil {
			return nil, err
		}
		if !seen[d.String()] {
			seen[d.String()] = true
			domains = append(domains, d.String())
		}
	}
	return domains, nil
}

func normalizeWebSearch(s WebSearchSettings) (WebSearchSettings, error) {
	s.Provider = strings.TrimSpace(s.Provider)
	switch s.Provider {
	case ProviderSearxng, ProviderBrave, ProviderDuckDuckGo:
	default:
		return WebSearchSettings{}, ErrSettingsInvalid
	}
	s.SearxngURL = strings.TrimSpace(s.SearxngURL)
	needsURL := s.Provider == ProviderSearxng || s.SearxngURL != ""
	if needsURL && !validHTTPURL(s.SearxngURL) {
		return WebSearchSettings{}, ErrSettingsInvalid
	}
	if s.FilterMode == "" {
		s.FilterMode = FilterAllowlist // fail closed: nothing is reachable until domains are listed
	}
	if s.FilterMode != FilterAllowlist && s.FilterMode != FilterBlocklist {
		return WebSearchSettings{}, ErrSettingsInvalid
	}
	domains, err := normalizeDomainList(s.Domains)
	if err != nil {
		return WebSearchSettings{}, err
	}
	s.Domains = domains
	if s.MaxResults, err = rangeOrDefault(s.MaxResults, DefaultMaxResults, MinMaxResults, MaxMaxResults); err != nil {
		return WebSearchSettings{}, err
	}
	if s.FetchMaxBytes, err = rangeOrDefault(s.FetchMaxBytes, int64(DefaultFetchMaxBytes), int64(MinFetchMaxBytes), int64(MaxFetchMaxBytes)); err != nil {
		return WebSearchSettings{}, err
	}
	if s.CallsPerMinute, err = rangeOrDefault(s.CallsPerMinute, DefaultCallsPerMinute, MinCallsPerMinute, MaxCallsPerMinute); err != nil {
		return WebSearchSettings{}, err
	}
	if s.Approval, err = approvalOrDefault(s.Approval, ApprovalAuto); err != nil {
		return WebSearchSettings{}, err
	}
	if s.SaveTo, err = saveToOrDefault(s.SaveTo); err != nil {
		return WebSearchSettings{}, err
	}
	return s, nil
}

func normalizeImages(s ImagesSettings) (ImagesSettings, error) {
	var err error
	models := make([]string, 0, len(s.Models))
	seen := make(map[string]bool, len(s.Models))
	for _, m := range s.Models {
		m = strings.TrimSpace(m)
		if m == "" || seen[m] {
			continue
		}
		seen[m] = true
		models = append(models, m)
	}
	if len(models) > maxImageModels {
		return ImagesSettings{}, ErrSettingsInvalid
	}
	s.Models = models
	s.DefaultModel = strings.TrimSpace(s.DefaultModel)
	if s.DefaultModel != "" && len(models) > 0 && !seen[s.DefaultModel] {
		return ImagesSettings{}, ErrSettingsInvalid
	}
	if s.CallsPerMinute, err = rangeOrDefault(s.CallsPerMinute, DefaultCallsPerMinute, MinCallsPerMinute, MaxCallsPerMinute); err != nil {
		return ImagesSettings{}, err
	}
	if s.Approval, err = approvalOrDefault(s.Approval, ApprovalAuto); err != nil {
		return ImagesSettings{}, err
	}
	if s.SaveTo, err = saveToOrDefault(s.SaveTo); err != nil {
		return ImagesSettings{}, err
	}
	return s, nil
}

func normalizeFiles(s FilesSettings) (FilesSettings, error) {
	var err error
	if s.CallsPerMinute, err = rangeOrDefault(s.CallsPerMinute, DefaultCallsPerMinute, MinCallsPerMinute, MaxCallsPerMinute); err != nil {
		return FilesSettings{}, err
	}
	if s.Approval, err = approvalOrDefault(s.Approval, ApprovalRequired); err != nil {
		return FilesSettings{}, err
	}
	return s, nil
}

// validHTTPURL is an absolute http(s) URL with a host and no userinfo (a
// credential belongs in the auth header setting, not in the URL).
func validHTTPURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil {
		return false
	}
	return u.Scheme == "http" || u.Scheme == "https"
}

// unconfiguredPublicBaseURL is the OP_AI_GATEWAY_PUBLIC_URL default, which the
// gateway treats as "not configured" (gateway.defaultPublicURL).
const unconfiguredPublicBaseURL = "http://localhost:8080"

// PublicBaseURL is the origin (scheme and host, no path) of the configured
// public URL: the fixed base of the JWT issuer and audiences and of the OAuth
// metadata. It is false while raw is empty, unparsable, not http(s), or the
// unconfigured default.
func PublicBaseURL(raw string) (string, bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return "", false
	}
	origin := u.Scheme + "://" + u.Host
	if origin == unconfiguredPublicBaseURL {
		return "", false
	}
	return origin, true
}
