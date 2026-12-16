// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"regexp"
	"slices"
	"strings"
	"time"
)

// GitHub release sources, listings and imports. The storage agent lists and
// downloads itself (an optional token never leaves the storage server); the
// gateway keeps the sources, puts list requests and imports into the
// transfer document and turns the chosen assets into binary packages.
const (
	// githubListingTTL is how long a list request and its result stay
	// cached: a pending request leaves the document when it expires, a ready
	// listing can be imported from until then.
	githubListingTTL = 10 * time.Minute
	// githubMaxPendingListingsPerServer bounds the pending list requests of
	// one storage server (the agent runs two listings at a time).
	githubMaxPendingListingsPerServer = 8
	// githubMaxCachedListings bounds the GitHub listings held in memory over
	// all servers (a ready one is at most githubMaxListResultBytes as the
	// agent sent it: a larger result is refused at ingest).
	githubMaxCachedListings = 64
	// githubMaxListResultBytes is the agent's bound on one encoded list
	// result (transfer.MaxGitHubListResultBytes, mirrored); the gateway
	// fails a result that encodes larger as github.bad_response.
	githubMaxListResultBytes = 128 << 10
	// githubMaxAnsweredListingsPerServer bounds the answered listings one
	// server keeps: its own oldest makes room first.
	githubMaxAnsweredListingsPerServer = 4
	// githubMaxListingReleases and githubMaxReleaseAssets bound a result
	// (the agent asks for 20 releases and lists at most 100 assets each).
	githubMaxListingReleases = 100
	githubMaxReleaseAssets   = 100
	// githubMaxNameLen is the agent's bound on a tag or asset name.
	githubMaxNameLen = 255
	// githubMaxSourcesPerServer and githubMaxTracked bound a server's
	// sources and a source's tracked assets.
	githubMaxSourcesPerServer = 64
	githubMaxTracked          = 64
	// githubMaxScheduledPendingPerServer is the share of a server's pending
	// list requests the scheduled checks may take; the rest stays free for
	// operators.
	githubMaxScheduledPendingPerServer = githubMaxPendingListingsPerServer / 2
	// Source defaults and bounds.
	githubDefaultCheckInterval = 21600
	githubMinCheckInterval     = 900
	githubMaxCheckInterval     = 604800
	githubDefaultKeepVersions  = 3
	githubMinKeepVersions      = 1
	githubMaxKeepVersions      = 50
)

// GitHub listing states (the same values as a Hugging Face listing's).
const (
	GitHubListingPending = HFListingPending
	GitHubListingReady   = HFListingReady
	GitHubListingFailed  = HFListingFailed
)

// Codes the gateway records on a GitHub import or listing.
const (
	// StorageErrGitHubResultMismatch fails an import whose reported file is
	// not the asset the job asked for (name, size or GitHub's SHA-256).
	StorageErrGitHubResultMismatch = "github.result_mismatch"
	// storageErrGitHubBadResponse is the listing code of a result the
	// gateway cannot use.
	storageErrGitHubBadResponse = "github.bad_response"
	// storageReasonGitHubRateLimited is the reason a GitHub import reports
	// queued with while it waits for GitHub's rate-limit reset.
	storageReasonGitHubRateLimited = "github.rate_limited"
)

var (
	// ErrStorageGitHubSourceInvalid is a source (or listing) request that
	// fails validation; the wrapped message names the field.
	ErrStorageGitHubSourceInvalid = errors.New("storage.github_source_invalid")
	// ErrStorageGitHubSourceNotFound is an unknown source of the server.
	ErrStorageGitHubSourceNotFound = errors.New("storage.github_source_not_found")
	// ErrStorageGitHubSourceExists is a second source for one repository.
	ErrStorageGitHubSourceExists = errors.New("storage.github_source_exists")
	// ErrStorageGitHubListingExpired is a listing that is unknown, belongs
	// to another server or has left the cache.
	ErrStorageGitHubListingExpired = errors.New("storage.github_listing_expired")
	// ErrStorageGitHubListingNotReady is an import from a listing that is
	// still pending or failed.
	ErrStorageGitHubListingNotReady = errors.New("storage.github_listing_not_ready")
	// ErrStorageGitHubListingLimit is a list request beyond the per-server or
	// global bound of cached listings.
	ErrStorageGitHubListingLimit = errors.New("storage.github_listing_limit")
	// ErrStorageGitHubImportInvalid is an import request that fails
	// validation; the wrapped message names the field.
	ErrStorageGitHubImportInvalid = errors.New("storage.github_import_invalid")
)

func storageGitHubSourceInvalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrStorageGitHubSourceInvalid, fmt.Sprintf(format, args...))
}

func storageGitHubImportInvalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrStorageGitHubImportInvalid, fmt.Sprintf(format, args...))
}

// The agent's repository validation (server-agent/internal/storage/github.go),
// mirrored: the modules share no code.
var (
	githubOwnerRE = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})$`)
	githubNameRE  = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)
)

// validGitHubRepo reports whether repo is "owner/name" in GitHub's alphabet.
func validGitHubRepo(repo string) bool {
	owner, name, ok := strings.Cut(repo, "/")
	return ok && githubOwnerRE.MatchString(owner) && githubNameRE.MatchString(name) && name != "." && name != ".."
}

// normalizeGitHubRepo is the stored form of a valid repository: lower case,
// because GitHub's owner and repository names are case-insensitive, so
// ggml-org/llama.cpp and GGML-org/llama.cpp are one source, one listing
// repository and one gh_repo.
func normalizeGitHubRepo(repo string) string {
	return strings.ToLower(repo)
}

// validGitHubText reports whether s is a usable tag or asset name: 1..255
// bytes without control characters (the agent's rule).
func validGitHubText(s string) bool {
	if s == "" || len(s) > githubMaxNameLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		if c := s[i]; c < 0x20 || c == 0x7f {
			return false
		}
	}
	return true
}

// validGitHubAssetName is validGitHubText without a slash or backslash.
func validGitHubAssetName(s string) bool {
	return validGitHubText(s) && !strings.ContainsAny(s, `/\`)
}

// githubArchiveFormat is the archive format an asset name ends in ("" for
// anything else): only .zip and .tar.gz assets can be imported.
func githubArchiveFormat(name string) string {
	for _, format := range []string{routing.StorageArchiveZip, routing.StorageArchiveTarGz} {
		if ext := storageArchiveExt(format); strings.HasSuffix(name, ext) && len(name) > len(ext) {
			return format
		}
	}
	return ""
}

// githubAssetImportable reports whether an asset can become a package: a
// GitHub SHA-256 digest, a size and a .zip or .tar.gz name.
func githubAssetImportable(a AgentGitHubAssetDTO) bool {
	return a.SHA256 != "" && a.Size > 0 && githubArchiveFormat(a.Name) != ""
}

// requireStorageGitHub refuses, with ErrStorageAgentTooOld, a GitHub action
// on a storage server whose agent does not declare storage_github.
func (s *Service) requireStorageGitHub(serverID string) error {
	if !s.agentHas(serverID, AgentFeatureStorageGitHub) {
		return fmt.Errorf("%w: the storage server's agent cannot fetch GitHub releases; update the agent", ErrStorageAgentTooOld)
	}
	return nil
}

// --- sources ------------------------------------------------------------------

// GitHubSourceRequest creates or changes a source. Repo is used on create
// only (a source's repository never changes). A zero CheckIntervalSeconds
// or KeepVersions and an empty Mode take the defaults (6 h, 3, manual).
type GitHubSourceRequest struct {
	Repo                 string                `json:"repo"`
	Mode                 string                `json:"mode"`
	CheckIntervalSeconds int                   `json:"check_interval_seconds"`
	KeepVersions         int                   `json:"keep_versions"`
	Tracked              []routing.GitHubTrack `json:"tracked"`
}

// GitHubSourceDTO is a source as the portal shows it. Error is a code;
// LastCheckedAt is null before the first check.
type GitHubSourceDTO struct {
	ID                   string                `json:"id"`
	Repo                 string                `json:"repo"`
	Mode                 string                `json:"mode"`
	CheckIntervalSeconds int                   `json:"check_interval_seconds"`
	KeepVersions         int                   `json:"keep_versions"`
	Tracked              []routing.GitHubTrack `json:"tracked"`
	State                string                `json:"state"`
	Error                string                `json:"error"`
	AvailableTag         string                `json:"available_tag"`
	LastCheckedAt        *time.Time            `json:"last_checked_at"`
	CreatedAt            time.Time             `json:"created_at"`
}

func githubSourceDTO(src routing.GitHubSource) GitHubSourceDTO {
	dto := GitHubSourceDTO{
		ID: src.ID, Repo: src.Repo, Mode: src.Mode, CheckIntervalSeconds: src.CheckIntervalSeconds,
		KeepVersions: src.KeepVersions, Tracked: append([]routing.GitHubTrack{}, src.Tracked...),
		State: src.State, Error: src.Error, AvailableTag: src.AvailableTag, CreatedAt: src.CreatedAt,
	}
	if !src.LastCheckedAt.IsZero() {
		t := src.LastCheckedAt
		dto.LastCheckedAt = &t
	}
	return dto
}

// normalizeGitHubSource validates req and returns it with its defaults: the
// mode is manual, notify or auto; the interval 900 to 604800 s; the versions
// kept 1 to 50; at most 64 tracked assets, each with a distinct pattern
// that is a valid asset name and the coordinates a package may carry.
func normalizeGitHubSource(req GitHubSourceRequest) (GitHubSourceRequest, error) {
	if req.Mode == "" {
		req.Mode = routing.GitHubModeManual
	}
	if req.CheckIntervalSeconds == 0 {
		req.CheckIntervalSeconds = githubDefaultCheckInterval
	}
	if req.KeepVersions == 0 {
		req.KeepVersions = githubDefaultKeepVersions
	}
	switch {
	case !slices.Contains([]string{routing.GitHubModeManual, routing.GitHubModeNotify, routing.GitHubModeAuto}, req.Mode):
		return req, storageGitHubSourceInvalid("mode must be manual, notify or auto")
	case req.CheckIntervalSeconds < githubMinCheckInterval || req.CheckIntervalSeconds > githubMaxCheckInterval:
		return req, storageGitHubSourceInvalid("check_interval_seconds must be %d to %d", githubMinCheckInterval, githubMaxCheckInterval)
	case req.KeepVersions < githubMinKeepVersions || req.KeepVersions > githubMaxKeepVersions:
		return req, storageGitHubSourceInvalid("keep_versions must be %d to %d", githubMinKeepVersions, githubMaxKeepVersions)
	}
	return req, validateGitHubTracked(req.Tracked)
}

// validateGitHubTracked checks a source's tracked assets.
func validateGitHubTracked(tracked []routing.GitHubTrack) error {
	if len(tracked) > githubMaxTracked {
		return storageGitHubSourceInvalid("a source tracks at most %d assets", githubMaxTracked)
	}
	seen := make(map[string]struct{}, len(tracked))
	for _, tr := range tracked {
		switch {
		case !validGitHubAssetName(tr.Pattern):
			return storageGitHubSourceInvalid("a tracked pattern must be a valid asset name")
		case !routing.ValidStorageSegment(tr.Name):
			return storageGitHubSourceInvalid("a tracked name must be a safe segment")
		case !validAssetVariant(tr.Variant):
			return storageGitHubSourceInvalid("a tracked variant must be a safe segment other than _")
		case tr.Platform != "" && !routing.ValidStoragePlatform(tr.Platform):
			return storageGitHubSourceInvalid("a tracked platform must be one of linux-x86_64, linux-aarch64, darwin-arm64, windows-x86_64")
		}
		if _, dup := seen[tr.Pattern]; dup {
			return storageGitHubSourceInvalid("tracked patterns must be distinct")
		}
		seen[tr.Pattern] = struct{}{}
	}
	return nil
}

// GitHubSources lists the server's sources (manage gate).
func (s *Service) GitHubSources(ctx context.Context, principal auth.Token, serverID string) ([]GitHubSourceDTO, error) {
	srv, err := s.authorizeStorageManage(ctx, principal, serverID)
	if err != nil {
		return nil, err
	}
	list, err := s.routes.GitHubSources(ctx, srv.ID)
	if err != nil {
		return nil, err
	}
	out := make([]GitHubSourceDTO, 0, len(list))
	for _, src := range list {
		out = append(out, githubSourceDTO(src))
	}
	return out, nil
}

// CreateGitHubSource adds a source to the server (manage gate; the agent
// must declare storage_github). The repository is "owner/name" in GitHub's
// alphabet and unique per server.
func (s *Service) CreateGitHubSource(ctx context.Context, principal auth.Token, serverID string, req GitHubSourceRequest) (GitHubSourceDTO, error) {
	srv, err := s.authorizeStorageManage(ctx, principal, serverID)
	if err != nil {
		return GitHubSourceDTO{}, err
	}
	if !validGitHubRepo(req.Repo) {
		return GitHubSourceDTO{}, storageGitHubSourceInvalid("repo must be owner/name in GitHub's alphabet")
	}
	req.Repo = normalizeGitHubRepo(req.Repo)
	req, err = normalizeGitHubSource(req)
	if err != nil {
		return GitHubSourceDTO{}, err
	}
	if err := validateGitHubTrackGuesses(req.Repo, req.Tracked); err != nil {
		return GitHubSourceDTO{}, err
	}
	if err := s.requireStorageGitHub(srv.ID); err != nil {
		return GitHubSourceDTO{}, err
	}
	existing, err := s.routes.GitHubSources(ctx, srv.ID)
	if err != nil {
		return GitHubSourceDTO{}, err
	}
	if len(existing) >= githubMaxSourcesPerServer {
		return GitHubSourceDTO{}, storageGitHubSourceInvalid("a storage server has at most %d sources", githubMaxSourcesPerServer)
	}
	src := routing.GitHubSource{
		ID: "gsr_" + compactRandomHex(16), ServerID: srv.ID, Repo: req.Repo, Mode: req.Mode,
		CheckIntervalSeconds: req.CheckIntervalSeconds, KeepVersions: req.KeepVersions,
		Tracked: slices.Clone(req.Tracked), CreatedAt: s.clock().UTC(),
	}
	if err := s.routes.CreateGitHubSource(ctx, src); err != nil {
		if errors.Is(err, routing.ErrGitHubSourceExists) {
			return GitHubSourceDTO{}, ErrStorageGitHubSourceExists
		}
		return GitHubSourceDTO{}, err
	}
	return githubSourceDTO(src), nil
}

// UpdateGitHubSource changes a source's mode, interval, versions kept and
// tracked assets (manage gate); the repository and the scheduler's state
// stay, except that switching to manual clears available_tag, state and
// error (last_checked_at stays). Every tracked asset must be one whose
// guess is complete (validateGitHubTrackGuesses).
func (s *Service) UpdateGitHubSource(ctx context.Context, principal auth.Token, serverID, sourceID string, req GitHubSourceRequest) (GitHubSourceDTO, error) {
	srv, err := s.authorizeStorageManage(ctx, principal, serverID)
	if err != nil {
		return GitHubSourceDTO{}, err
	}
	req, err = normalizeGitHubSource(req)
	if err != nil {
		return GitHubSourceDTO{}, err
	}
	s.storage.ghSourceMu.Lock()
	defer s.storage.ghSourceMu.Unlock()
	src, err := s.githubSourceOf(ctx, srv.ID, sourceID)
	if err != nil {
		return GitHubSourceDTO{}, err
	}
	if err := validateGitHubTrackGuesses(src.Repo, req.Tracked); err != nil {
		return GitHubSourceDTO{}, err
	}
	src.Mode, src.CheckIntervalSeconds, src.KeepVersions = req.Mode, req.CheckIntervalSeconds, req.KeepVersions
	src.Tracked = slices.Clone(req.Tracked)
	if src.Mode == routing.GitHubModeManual {
		// A manual source is not checked: its notice and the outcome of
		// its last check would never change again.
		src.AvailableTag, src.State, src.Error = "", "", ""
	}
	if src.Mode != routing.GitHubModeAuto && src.State == githubSourceRetentionBlocked {
		// Only an auto source has a retention that could clear it.
		src.State, src.Error = "", ""
	}
	if err := s.routes.UpdateGitHubSource(ctx, src); err != nil {
		return GitHubSourceDTO{}, mapGitHubSourceErr(err)
	}
	// A changed keep_versions or mode applies at the next pass, not only
	// after the next job outcome or check interval.
	s.forgetGitHubRetention(src.ID)
	return githubSourceDTO(src), nil
}

// DeleteGitHubSource removes a source (manage gate); its packages stay, its
// scheduler marks go.
func (s *Service) DeleteGitHubSource(ctx context.Context, principal auth.Token, serverID, sourceID string) error {
	srv, err := s.authorizeStorageManage(ctx, principal, serverID)
	if err != nil {
		return err
	}
	s.storage.ghSourceMu.Lock()
	defer s.storage.ghSourceMu.Unlock()
	if _, err := s.githubSourceOf(ctx, srv.ID, sourceID); err != nil {
		return err
	}
	if err := s.routes.DeleteGitHubSource(ctx, sourceID); err != nil {
		return mapGitHubSourceErr(err)
	}
	s.forgetGitHubSourceChecks(sourceID)
	return nil
}

// githubSourceOf returns serverID's source sourceID.
func (s *Service) githubSourceOf(ctx context.Context, serverID, sourceID string) (routing.GitHubSource, error) {
	list, err := s.routes.GitHubSources(ctx, serverID)
	if err != nil {
		return routing.GitHubSource{}, err
	}
	for _, src := range list {
		if src.ID == sourceID {
			return src, nil
		}
	}
	return routing.GitHubSource{}, ErrStorageGitHubSourceNotFound
}

func mapGitHubSourceErr(err error) error {
	if errors.Is(err, routing.ErrGitHubSourceNotFound) {
		return ErrStorageGitHubSourceNotFound
	}
	return err
}

// --- listings -----------------------------------------------------------------

// githubListCodes are the codes a failed listing keeps; any other agent code
// is shown as github.bad_response.
var githubListCodes = []string{
	"github.invalid_request", "github.not_found", "github.unauthorized", "github.rate_limited",
	"github.unavailable", "github.host_not_allowed", storageErrGitHubBadResponse,
}

// GitHubListingRequest asks a storage server to list a repository's
// releases.
type GitHubListingRequest struct {
	Repo string `json:"repo"`
}

// GitHubListingDTO is a listing as the portal shows it. State is pending,
// ready or failed; Releases are set once ready, ErrorCode (and, for
// github.rate_limited, RateLimitReset when GitHub said) once failed.
type GitHubListingDTO struct {
	RequestID      string             `json:"request_id"`
	State          string             `json:"state"`
	Repo           string             `json:"repo"`
	ErrorCode      string             `json:"error_code"`
	RateLimitReset *time.Time         `json:"rate_limit_reset"`
	Truncated      bool               `json:"truncated"`
	Releases       []GitHubReleaseDTO `json:"releases"`
}

// GitHubReleaseDTO is one release of a listing.
type GitHubReleaseDTO struct {
	Tag             string           `json:"tag"`
	PublishedAt     time.Time        `json:"published_at"`
	Prerelease      bool             `json:"prerelease"`
	AssetsTruncated bool             `json:"assets_truncated"`
	Assets          []GitHubAssetDTO `json:"assets"`
}

// GitHubAssetDTO is one asset of a release. Importable is false for an
// asset without a GitHub digest or that is no .zip or .tar.gz archive.
// Guess pre-fills the picker (ParseReleaseAsset); SuggestedDependencies are
// the shared packages the asset should depend on, never null.
type GitHubAssetDTO struct {
	ID                    int64                 `json:"id"`
	Name                  string                `json:"name"`
	Size                  int64                 `json:"size"`
	SHA256                string                `json:"sha256"`
	Importable            bool                  `json:"importable"`
	Guess                 AssetGuess            `json:"guess"`
	SuggestedDependencies []GitHubDependencyDTO `json:"suggested_dependencies"`
}

// GitHubDependencyDTO is one suggested dependency: an asset of the same
// release (AssetID) or an existing shared package (SharedID).
type GitHubDependencyDTO struct {
	AssetID  int64  `json:"asset_id,omitempty"`
	SharedID string `json:"shared_id,omitempty"`
}

// ghListing is one cached list request and, once the agent answered, its
// result. Entries are replaced, never changed in place. sourceID is set on
// a scheduled check's request (service_storage_github_schedule.go): its
// result is applied to the source and never cached as answered.
type ghListing struct {
	id, serverID, repo, state string
	sourceID                  string
	releases                  []AgentGitHubReleaseDTO
	truncated                 bool
	errorCode                 string
	rateLimitReset            *time.Time
	createdAt, expiresAt      time.Time
}

// release returns the listing's release tag.
func (l ghListing) release(tag string) (AgentGitHubReleaseDTO, bool) {
	for _, r := range l.releases {
		if r.Tag == tag {
			return r, true
		}
	}
	return AgentGitHubReleaseDTO{}, false
}

// githubListingDTO renders l; catalog is the server's catalog the
// dependency suggestions are taken from (unused while pending or failed).
func githubListingDTO(l ghListing, catalog []routing.StoragePackage) GitHubListingDTO {
	dto := GitHubListingDTO{
		RequestID: l.id, State: l.state, Repo: l.repo, ErrorCode: l.errorCode, RateLimitReset: l.rateLimitReset,
		Truncated: l.truncated, Releases: make([]GitHubReleaseDTO, 0, len(l.releases)),
	}
	shared := githubSharedPackages(catalog)
	for _, r := range l.releases {
		dto.Releases = append(dto.Releases, githubReleaseDTO(l.repo, r, shared))
	}
	return dto
}

// githubSharedPackages are the ready shared binary packages of catalog, of
// any source: an uploaded or extracted runtime with an asset's coordinates
// is as good a dependency as an imported one, and importing the asset
// again would collide with it.
func githubSharedPackages(catalog []routing.StoragePackage) []routing.StoragePackage {
	var out []routing.StoragePackage
	for _, p := range catalog {
		if p.Shared && p.Kind == routing.StorageKindBinary && p.State == routing.StoragePackageReady {
			out = append(out, p)
		}
	}
	return out
}

func githubReleaseDTO(repo string, r AgentGitHubReleaseDTO, shared []routing.StoragePackage) GitHubReleaseDTO {
	dto := GitHubReleaseDTO{
		Tag: r.Tag, PublishedAt: r.PublishedAt, Prerelease: r.Prerelease, AssetsTruncated: r.AssetsTruncated,
		Assets: make([]GitHubAssetDTO, 0, len(r.Assets)),
	}
	for _, a := range r.Assets {
		dto.Assets = append(dto.Assets, GitHubAssetDTO{
			ID: a.ID, Name: a.Name, Size: a.Size, SHA256: a.SHA256, Importable: githubAssetImportable(a),
			Guess: ParseReleaseAsset(repo, r.Tag, a.Name), SuggestedDependencies: []GitHubDependencyDTO{},
		})
	}
	for i := range dto.Assets {
		dto.Assets[i].SuggestedDependencies = githubSuggestedDependencies(repo, dto.Assets[i], dto.Assets, shared)
	}
	return dto
}

// githubSuggestedDependencies suggests, for a complete non-shared guess with
// a variant, the shared assets of the same release with the same variant
// and platform (the cudart of a CUDA build); where the catalog already holds
// a shared package with such an asset's name, version, variant and platform
// (from any source), that package instead (importing the asset again would
// collide). Without a matching asset in the release, the shared packages
// imported from the repository with that variant and platform are
// suggested.
func githubSuggestedDependencies(repo string, a GitHubAssetDTO, assets []GitHubAssetDTO, shared []routing.StoragePackage) []GitHubDependencyDTO {
	out := []GitHubDependencyDTO{}
	g := a.Guess
	if g.Shared || g.Variant == "" || g.Platform == "" {
		return out
	}
	for _, b := range assets {
		if !b.Importable || !b.Guess.Shared || b.Guess.Variant != g.Variant || b.Guess.Platform != g.Platform {
			continue
		}
		if p, ok := sharedPackageOfGuess(shared, b.Guess); ok {
			out = append(out, GitHubDependencyDTO{SharedID: p.ID})
		} else {
			out = append(out, GitHubDependencyDTO{AssetID: b.ID})
		}
	}
	if len(out) > 0 {
		return out
	}
	for _, p := range shared {
		if p.Source == routing.StorageSourceGitHub && p.GHRepo == repo && p.Variant == g.Variant && p.Platform == g.Platform {
			out = append(out, GitHubDependencyDTO{SharedID: p.ID})
		}
	}
	return out
}

// sharedPackageOfGuess finds the shared package with g's coordinates.
func sharedPackageOfGuess(shared []routing.StoragePackage, g AssetGuess) (routing.StoragePackage, bool) {
	for _, p := range shared {
		if p.Name == g.Name && p.Version == g.Version && p.Variant == g.Variant && p.Platform == g.Platform {
			return p, true
		}
	}
	return routing.StoragePackage{}, false
}

// RequestGitHubListing asks the storage server to list a repository's
// releases (manage gate; the agent must declare storage_github and the
// storage role be effective with a binaries directory). The request is
// cached for githubListingTTL, put into the server's document and pushed;
// the browser polls GitHubListing for the result. A failed listing is final.
func (s *Service) RequestGitHubListing(ctx context.Context, principal auth.Token, serverID string, req GitHubListingRequest) (GitHubListingDTO, error) {
	srv, err := s.authorizeStorageManage(ctx, principal, serverID)
	if err != nil {
		return GitHubListingDTO{}, err
	}
	if !validGitHubRepo(req.Repo) {
		return GitHubListingDTO{}, storageGitHubSourceInvalid("repo must be owner/name in GitHub's alphabet")
	}
	req.Repo = normalizeGitHubRepo(req.Repo)
	if err := s.requireStorageGitHub(srv.ID); err != nil {
		return GitHubListingDTO{}, err
	}
	if st := s.storageStatus(ctx, srv); !st.Effective || !st.BinariesDir {
		return GitHubListingDTO{}, ErrStorageDirNotConfigured
	}
	now := s.clock().UTC()
	l := &ghListing{
		id: "ghl_" + compactRandomHex(16), serverID: srv.ID, repo: req.Repo, state: GitHubListingPending,
		createdAt: now, expiresAt: now.Add(githubListingTTL),
	}
	if err := s.addGitHubListing(l, now); err != nil {
		return GitHubListingDTO{}, err
	}
	s.transferDocumentChanged(srv.ID)
	return githubListingDTO(*l, nil), nil
}

// GitHubListing returns a listing of the server (manage gate) with its
// assets' guesses and suggested dependencies; an unknown or expired one is
// ErrStorageGitHubListingExpired.
func (s *Service) GitHubListing(ctx context.Context, principal auth.Token, serverID, requestID string) (GitHubListingDTO, error) {
	srv, err := s.authorizeStorageManage(ctx, principal, serverID)
	if err != nil {
		return GitHubListingDTO{}, err
	}
	l, ok := s.githubListingOf(srv.ID, requestID)
	if !ok {
		return GitHubListingDTO{}, ErrStorageGitHubListingExpired
	}
	var catalog []routing.StoragePackage
	if l.state == GitHubListingReady {
		if catalog, err = s.routes.StoragePackagesByServer(ctx, srv.ID); err != nil {
			return GitHubListingDTO{}, err
		}
	}
	return githubListingDTO(l, catalog), nil
}

// addGitHubListing caches a new pending listing within the bounds: at most
// githubMaxPendingListingsPerServer pending per server and
// githubMaxCachedListings in all (the oldest answered listings make room).
// A scheduled check's request (l.sourceID set) takes at most
// githubMaxScheduledPendingPerServer of the server's pending slots and never
// pushes an answered listing out, so operator requests are never starved.
// The expired listings it prunes first leave their documents: those of
// other servers are republished here, l's own by the caller once l is added
// (and here when it is refused, as nothing else would republish it).
func (s *Service) addGitHubListing(l *ghListing, now time.Time) error {
	changed, err := s.cacheGitHubListing(l, now)
	for id := range changed {
		if id != l.serverID || err != nil {
			s.transferDocumentChanged(id)
		}
	}
	return err
}

// cacheGitHubListing is addGitHubListing under storageRuntime.mu; it
// returns the servers that lost an expired pending request.
func (s *Service) cacheGitHubListing(l *ghListing, now time.Time) (map[string]struct{}, error) {
	s.storage.mu.Lock()
	defer s.storage.mu.Unlock()
	if s.storage.ghListings == nil {
		s.storage.ghListings = map[string]*ghListing{}
	}
	changed := s.pruneGitHubListingsLocked(now)
	pending := 0
	for _, e := range s.storage.ghListings {
		if e.serverID == l.serverID && e.state == GitHubListingPending {
			pending++
		}
	}
	limit, scheduled := githubMaxPendingListingsPerServer, l.sourceID != ""
	if scheduled {
		limit = githubMaxScheduledPendingPerServer
	}
	if pending >= limit || (scheduled && len(s.storage.ghListings) >= githubMaxCachedListings) {
		return changed, ErrStorageGitHubListingLimit
	}
	for len(s.storage.ghListings) >= githubMaxCachedListings {
		oldest := s.oldestAnsweredGitHubListingLocked("", "")
		if oldest == nil {
			return changed, ErrStorageGitHubListingLimit
		}
		delete(s.storage.ghListings, oldest.id)
	}
	s.storage.ghListings[l.id] = l
	return changed, nil
}

// oldestAnsweredGitHubListingLocked is the oldest answered listing other
// than keep, of serverID when it is not empty (nil when there is none).
// Call with storageRuntime.mu held.
func (s *Service) oldestAnsweredGitHubListingLocked(serverID, keep string) *ghListing {
	var oldest *ghListing
	for _, e := range s.storage.ghListings {
		if e.state == GitHubListingPending || e.id == keep || (serverID != "" && e.serverID != serverID) {
			continue
		}
		if oldest == nil || e.createdAt.Before(oldest.createdAt) {
			oldest = e
		}
	}
	return oldest
}

// pruneGitHubListingsLocked drops the expired listings and returns the
// servers that lost a pending request. Call with storageRuntime.mu held.
func (s *Service) pruneGitHubListingsLocked(now time.Time) map[string]struct{} {
	changed := map[string]struct{}{}
	for id, l := range s.storage.ghListings {
		if now.Before(l.expiresAt) {
			continue
		}
		delete(s.storage.ghListings, id)
		if l.state == GitHubListingPending {
			changed[l.serverID] = struct{}{}
		}
	}
	return changed
}

// pruneGitHubListings drops the expired listings and republishes the
// documents that lost a pending request (the sweeper runs it).
func (s *Service) pruneGitHubListings() {
	s.storage.mu.Lock()
	changed := s.pruneGitHubListingsLocked(s.clock().UTC())
	s.storage.mu.Unlock()
	for id := range changed {
		s.transferDocumentChanged(id)
	}
}

// pendingGitHubListRequests returns serverID's unexpired pending list
// requests ordered by id (the document's ETag must be stable).
func (s *Service) pendingGitHubListRequests(serverID string) []AgentGitHubListDTO {
	now := s.clock().UTC()
	s.storage.mu.Lock()
	var out []AgentGitHubListDTO
	for _, l := range s.storage.ghListings {
		if l.serverID == serverID && l.state == GitHubListingPending && now.Before(l.expiresAt) {
			out = append(out, AgentGitHubListDTO{ID: l.id, Repo: l.repo})
		}
	}
	s.storage.mu.Unlock()
	slices.SortFunc(out, func(a, b AgentGitHubListDTO) int { return strings.Compare(a.ID, b.ID) })
	return out
}

// githubListingOf returns a copy of serverID's unexpired listing id.
func (s *Service) githubListingOf(serverID, id string) (ghListing, bool) {
	now := s.clock().UTC()
	s.storage.mu.Lock()
	defer s.storage.mu.Unlock()
	l, ok := s.storage.ghListings[id]
	if !ok || l.serverID != serverID || !now.Before(l.expiresAt) {
		return ghListing{}, false
	}
	return *l, true
}

// recordGitHubListResults stores the agent's list results. A result counts
// only from the server whose document carried the request and only while
// the request is pending: recording takes the request out of the document,
// which is republished at once, so the agent (which repeats a finished
// listing in every report until its entry is gone) stops sending it. The
// result of a scheduled check is applied to its source afterwards
// (applyGitHubCheck), unbound from the report's cancellation.
func (s *Service) recordGitHubListResults(ctx context.Context, serverID string, results []AgentGitHubListResult) {
	changed := false
	var checks []ghListing
	for _, res := range results {
		ok, check := s.recordGitHubListResult(serverID, res)
		changed = changed || ok
		if check != nil {
			checks = append(checks, *check)
		}
	}
	if changed {
		s.transferDocumentChanged(serverID)
	}
	for _, l := range checks {
		s.applyGitHubCheck(context.WithoutCancel(ctx), l)
	}
}

// recordGitHubListResult records one result; check is the judged listing of
// a scheduled check, which leaves the cache at once instead of being kept
// as an answered listing.
func (s *Service) recordGitHubListResult(serverID string, res AgentGitHubListResult) (recorded bool, check *ghListing) {
	next := judgeGitHubListResult(res)
	now := s.clock().UTC()
	s.storage.mu.Lock()
	defer s.storage.mu.Unlock()
	l, ok := s.storage.ghListings[res.ID]
	if !ok || l.serverID != serverID || l.state != GitHubListingPending || !now.Before(l.expiresAt) {
		return false, nil
	}
	next.id, next.serverID, next.repo, next.sourceID, next.createdAt = l.id, l.serverID, l.repo, l.sourceID, l.createdAt
	if next.sourceID != "" {
		delete(s.storage.ghListings, res.ID)
		s.markGitHubApplyingLocked(next.sourceID)
		return true, &next
	}
	// The listing stays importable for a full TTL after it arrived.
	next.expiresAt = now.Add(githubListingTTL)
	s.storage.ghListings[res.ID] = &next
	for s.answeredGitHubListingsOfLocked(serverID) > githubMaxAnsweredListingsPerServer {
		victim := s.oldestAnsweredGitHubListingLocked(serverID, next.id)
		if victim == nil {
			break
		}
		delete(s.storage.ghListings, victim.id)
	}
	return true, nil
}

// answeredGitHubListingsOfLocked counts serverID's answered listings. Call
// with storageRuntime.mu held.
func (s *Service) answeredGitHubListingsOfLocked(serverID string) int {
	n := 0
	for _, e := range s.storage.ghListings {
		if e.serverID == serverID && e.state != GitHubListingPending {
			n++
		}
	}
	return n
}

// judgeGitHubListResult turns an agent's list result into a listing state
// (identity and expiry are the caller's). A failure keeps a known code (and
// the reset time of a rate limit); a success must list at most
// githubMaxListingReleases well-formed releases, else the listing fails
// with github.bad_response. A result that encodes larger than the agent's
// bound (githubMaxListResultBytes) fails the same way.
func judgeGitHubListResult(res AgentGitHubListResult) ghListing {
	if raw, err := json.Marshal(res); err != nil || len(raw) > githubMaxListResultBytes {
		slog.Warn("storage github listing: result too large", "request_id", res.ID, "bytes", len(raw))
		return ghListing{state: GitHubListingFailed, errorCode: storageErrGitHubBadResponse}
	}
	if res.ErrorCode != "" {
		l := ghListing{state: GitHubListingFailed, errorCode: res.ErrorCode}
		if !slices.Contains(githubListCodes, l.errorCode) {
			l.errorCode = storageErrGitHubBadResponse
		}
		if l.errorCode == storageReasonGitHubRateLimited && res.RateLimitReset != nil {
			t := res.RateLimitReset.UTC()
			l.rateLimitReset = &t
		}
		return l
	}
	releases, reason := judgeGitHubReleases(res.Releases)
	if reason != "" {
		slog.Warn("storage github listing: unusable result", "request_id", res.ID, "reason", reason)
		return ghListing{state: GitHubListingFailed, errorCode: storageErrGitHubBadResponse}
	}
	return ghListing{state: GitHubListingReady, releases: releases, truncated: res.Truncated}
}

// judgeGitHubReleases checks every release (a valid, distinct tag; at most
// githubMaxReleaseAssets assets with a positive id, a valid name and size
// and an optional lowercase hex SHA-256, no asset id twice) and returns them
// stripped to their listed fields, or why the first bad one is unusable.
func judgeGitHubReleases(in []AgentGitHubReleaseDTO) ([]AgentGitHubReleaseDTO, string) {
	if len(in) > githubMaxListingReleases {
		return nil, "too many releases"
	}
	tags := make(map[string]struct{}, len(in))
	out := make([]AgentGitHubReleaseDTO, 0, len(in))
	for _, r := range in {
		if !validGitHubText(r.Tag) {
			return nil, "invalid tag"
		}
		if _, dup := tags[r.Tag]; dup {
			return nil, "duplicate tag"
		}
		tags[r.Tag] = struct{}{}
		assets, reason := judgeGitHubAssets(r.Assets)
		if reason != "" {
			return nil, reason
		}
		out = append(out, AgentGitHubReleaseDTO{
			Tag: r.Tag, PublishedAt: r.PublishedAt.UTC(), Prerelease: r.Prerelease, Assets: assets, AssetsTruncated: r.AssetsTruncated,
		})
	}
	return out, ""
}

func judgeGitHubAssets(in []AgentGitHubAssetDTO) ([]AgentGitHubAssetDTO, string) {
	if len(in) > githubMaxReleaseAssets {
		return nil, "too many assets"
	}
	ids := make(map[int64]struct{}, len(in))
	out := make([]AgentGitHubAssetDTO, 0, len(in))
	for _, a := range in {
		if a.ID <= 0 || !validGitHubAssetName(a.Name) || a.Size < 0 || a.Size > maxStorageUploadFileSize ||
			(a.SHA256 != "" && !validStorageSHA256(a.SHA256)) {
			return nil, "invalid asset"
		}
		if _, dup := ids[a.ID]; dup {
			return nil, "duplicate asset"
		}
		ids[a.ID] = struct{}{}
		out = append(out, AgentGitHubAssetDTO{ID: a.ID, Name: a.Name, Size: a.Size, SHA256: a.SHA256})
	}
	return out, ""
}

// --- rate-limit waits ---------------------------------------------------------

// noteGitHubRateLimit records whether a running GitHub import's newest
// report is a rate-limit wait (queued with github.rate_limited): the agent
// has given its import slot back meanwhile, so the import does not count
// against the server's cap (tallyActiveStorageJobs) and a queued import is
// released at once.
func (s *Service) noteGitHubRateLimit(ctx context.Context, job routing.StorageJob, jr AgentTransferJobReport) {
	waiting := jr.Phase == "queued" && jr.ErrorCode == storageReasonGitHubRateLimited
	s.storage.mu.Lock()
	_, was := s.storage.ghRateLimited[job.ID]
	switch {
	case waiting && !was:
		if s.storage.ghRateLimited == nil {
			s.storage.ghRateLimited = map[string]struct{}{}
		}
		s.storage.ghRateLimited[job.ID] = struct{}{}
	case !waiting && was:
		delete(s.storage.ghRateLimited, job.ID)
	}
	s.storage.mu.Unlock()
	if waiting && !was {
		if err := s.releaseQueuedStorageJobs(ctx, job.SourceServerID); err != nil {
			slog.Warn("storage github import: releasing queued jobs during a rate-limit wait failed", "server_id", job.SourceServerID, "err", err)
		}
	}
}

// githubRateLimited reports whether the running GitHub import jobID waits
// for a rate-limit reset.
func (s *Service) githubRateLimited(jobID string) bool {
	s.storage.mu.Lock()
	defer s.storage.mu.Unlock()
	_, ok := s.storage.ghRateLimited[jobID]
	return ok
}

// forgetGitHubRateLimit drops jobID's wait (its outcome arrived).
func (s *Service) forgetGitHubRateLimit(jobID string) {
	s.storage.mu.Lock()
	defer s.storage.mu.Unlock()
	delete(s.storage.ghRateLimited, jobID)
}

// pruneGitHubRateLimits drops the waits of jobs that are no longer running.
func (s *Service) pruneGitHubRateLimits(running map[string]struct{}) {
	s.storage.mu.Lock()
	defer s.storage.mu.Unlock()
	for id := range s.storage.ghRateLimited {
		if _, ok := running[id]; !ok {
			delete(s.storage.ghRateLimited, id)
		}
	}
}

// --- imports ------------------------------------------------------------------

// GitHubImportRequest imports chosen assets of one release of a ready
// listing; each asset becomes one binary package and one job.
type GitHubImportRequest struct {
	RequestID string              `json:"request_id"`
	Tag       string              `json:"tag"`
	Assets    []GitHubAssetChoice `json:"assets"`
}

// GitHubAssetChoice is one asset of an import with its package coordinates.
// A package depends on the shared packages DependsOnSharedIDs (existing) and
// on the packages the shared assets DependsOnAssetIDs of the same request
// become; a shared package depends on nothing.
type GitHubAssetChoice struct {
	AssetID            int64    `json:"asset_id"`
	Name               string   `json:"name"`
	Version            string   `json:"version"`
	Variant            string   `json:"variant"`
	Platform           string   `json:"platform"`
	Shared             bool     `json:"shared"`
	DependsOnAssetIDs  []int64  `json:"depends_on_asset_ids"`
	DependsOnSharedIDs []string `json:"depends_on_shared_ids"`
}

// ghImportPlan is one validated asset of an import.
type ghImportPlan struct {
	choice GitHubAssetChoice
	asset  AgentGitHubAssetDTO
	format string
	rel    string
	pkgID  string
	jobID  string
}

// CreateGitHubImport imports chosen assets of a ready listing's release into
// the storage server as binary packages (manage gate; the agent must declare
// storage_github, and storage_versions for a variant or platform; the role
// must be effective with a binaries directory; the volume must hold the
// assets plus the queued and running GitHub imports plus the margin). Every
// package is created ingesting (source github, the release's repo, tag and
// publication time) behind a queued github_import job, shared assets first.
// A package that depends on an asset of the same request starts only once
// that asset's job is done; its dependencies are recorded when its job
// starts (githubImportDependenciesReady). A package of the same key follows
// the upload rules; the whole request is refused before anything is created.
func (s *Service) CreateGitHubImport(ctx context.Context, principal auth.Token, serverID string, req GitHubImportRequest) ([]StorageJobDTO, error) {
	srv, err := s.authorizeStorageManage(ctx, principal, serverID)
	if err != nil {
		return nil, err
	}
	if err := s.githubImportGate(ctx, srv); err != nil {
		return nil, err
	}
	listing, rel, err := s.githubImportRelease(srv.ID, req)
	if err != nil {
		return nil, err
	}
	jobs, err := s.importGitHubRelease(ctx, principal, srv.ID, listing.repo, rel, req.Assets, "")
	if err != nil {
		return nil, err
	}
	s.clearSatisfiedGitHubNotice(context.WithoutCancel(ctx), srv.ID, listing.repo, rel)
	return s.storageJobDTOs(ctx, jobs), nil
}

// clearSatisfiedGitHubNotice clears the available_tag of a notify source of
// repo on serverID that announced rel once rel holds no candidate for any of
// its tracks any more (every tracked asset of rel is catalogued): the
// operator imported the noticed release, so the notice does not wait for the
// next scheduled check. Under ghSourceMu, like every source write; a failure
// is logged and left to that check.
func (s *Service) clearSatisfiedGitHubNotice(ctx context.Context, serverID, repo string, rel AgentGitHubReleaseDTO) {
	s.storage.ghSourceMu.Lock()
	defer s.storage.ghSourceMu.Unlock()
	srcs, err := s.routes.GitHubSources(ctx, serverID)
	if err != nil {
		slog.Warn("storage github import: reading the sources failed", "server_id", serverID, "err", err)
		return
	}
	var pkgs []routing.StoragePackage
	for _, src := range srcs {
		if src.Mode != routing.GitHubModeNotify || src.Repo != repo || src.AvailableTag == "" || src.AvailableTag != rel.Tag {
			continue
		}
		if pkgs == nil {
			if pkgs, err = s.routes.StoragePackagesByServer(ctx, serverID); err != nil {
				slog.Warn("storage github import: reading the catalog failed", "server_id", serverID, "err", err)
				return
			}
		}
		if len(githubTrackCandidates(repo, src.Tracked, []AgentGitHubReleaseDTO{rel}, pkgs)) > 0 {
			continue
		}
		src.AvailableTag = ""
		if err := s.routes.UpdateGitHubSource(ctx, src); err != nil && !errors.Is(err, routing.ErrGitHubSourceNotFound) {
			slog.Warn("storage github import: clearing the notice failed", "source_id", src.ID, "err", err)
		}
	}
}

// githubImportGate is the server side of an import's admission: the agent
// declares storage_github and the role is effective with a binaries
// directory.
func (s *Service) githubImportGate(ctx context.Context, srv routing.AIServer) error {
	if err := s.requireStorageGitHub(srv.ID); err != nil {
		return err
	}
	if st := s.storageStatus(ctx, srv); !st.Effective || !st.BinariesDir {
		return ErrStorageDirNotConfigured
	}
	return nil
}

// importGitHubRelease plans, admits and creates the import of choices from
// release rel of repo (the path of an operator's import and of an automatic
// download alike), releases the server's queued jobs and returns the jobs
// as they are then. reason goes into every job's snapshot ("" for an
// operator's import).
func (s *Service) importGitHubRelease(ctx context.Context, principal auth.Token, serverID, repo string, rel AgentGitHubReleaseDTO, choices []GitHubAssetChoice, reason string) ([]routing.StorageJob, error) {
	plans, err := planGitHubImport(rel, choices)
	if err != nil {
		return nil, err
	}
	if err := s.checkGitHubImportAdmission(ctx, serverID, plans); err != nil {
		return nil, err
	}
	jobs, err := s.insertGitHubImports(ctx, principal, serverID, ghImportOrigin{repo: repo, rel: rel, reason: reason}, plans)
	if err != nil {
		return nil, err
	}
	if err := s.releaseQueuedStorageJobs(context.WithoutCancel(ctx), serverID); err != nil {
		slog.Warn("storage github import: releasing queued jobs failed", "server_id", serverID, "err", err)
	}
	for i, j := range jobs {
		if cur, err := s.routes.StorageJob(ctx, j.ID); err == nil {
			jobs[i] = cur
		}
	}
	return jobs, nil
}

// ghImportOrigin is where an import's assets come from and why.
type ghImportOrigin struct {
	repo   string
	rel    AgentGitHubReleaseDTO
	reason string
}

// githubImportRelease resolves the request's ready listing and release.
func (s *Service) githubImportRelease(serverID string, req GitHubImportRequest) (ghListing, AgentGitHubReleaseDTO, error) {
	listing, ok := s.githubListingOf(serverID, req.RequestID)
	if !ok {
		return ghListing{}, AgentGitHubReleaseDTO{}, ErrStorageGitHubListingExpired
	}
	if listing.state != GitHubListingReady {
		return ghListing{}, AgentGitHubReleaseDTO{}, ErrStorageGitHubListingNotReady
	}
	rel, ok := listing.release(req.Tag)
	if !ok {
		return ghListing{}, AgentGitHubReleaseDTO{}, storageGitHubImportInvalid("tag must be a release of the listing")
	}
	return listing, rel, nil
}

// planGitHubImport validates the chosen assets against the release: 1 to
// githubMaxReleaseAssets distinct importable assets of it, valid
// coordinates, distinct package keys, and dependencies on shared assets of
// the request with a compatible platform (at most maxStorageDependencies
// per package, none for a shared one). The plans come back shared first.
func planGitHubImport(rel AgentGitHubReleaseDTO, choices []GitHubAssetChoice) ([]ghImportPlan, error) {
	if len(choices) == 0 || len(choices) > githubMaxReleaseAssets {
		return nil, storageGitHubImportInvalid("an import has 1 to %d assets", githubMaxReleaseAssets)
	}
	byID := make(map[int64]AgentGitHubAssetDTO, len(rel.Assets))
	for _, a := range rel.Assets {
		byID[a.ID] = a
	}
	plans := make([]ghImportPlan, 0, len(choices))
	chosen := make(map[int64]GitHubAssetChoice, len(choices))
	keys := map[string]struct{}{}
	for _, c := range choices {
		p, err := planGitHubAsset(byID, c)
		if err != nil {
			return nil, err
		}
		if _, dup := chosen[c.AssetID]; dup {
			return nil, storageGitHubImportInvalid("every asset may be chosen once")
		}
		chosen[c.AssetID] = c
		key := c.Name + "\x00" + c.Version + "\x00" + c.Variant + "\x00" + c.Platform
		if _, dup := keys[key]; dup {
			return nil, storageGitHubImportInvalid("two assets would become the same package")
		}
		keys[key] = struct{}{}
		plans = append(plans, p)
	}
	for _, p := range plans {
		if err := checkGitHubChoiceDeps(p.choice, chosen); err != nil {
			return nil, err
		}
	}
	slices.SortStableFunc(plans, func(a, b ghImportPlan) int {
		switch {
		case a.choice.Shared == b.choice.Shared:
			return 0
		case a.choice.Shared:
			return -1
		}
		return 1
	})
	return plans, nil
}

// planGitHubAsset validates one choice against the release's assets.
func planGitHubAsset(byID map[int64]AgentGitHubAssetDTO, c GitHubAssetChoice) (ghImportPlan, error) {
	a, ok := byID[c.AssetID]
	if !ok {
		return ghImportPlan{}, storageGitHubImportInvalid("every asset must be an asset of the release")
	}
	if !githubAssetImportable(a) {
		return ghImportPlan{}, storageGitHubImportInvalid("only .zip and .tar.gz assets with a GitHub SHA-256 digest can be imported")
	}
	switch {
	case !routing.ValidStorageSegment(c.Name):
		return ghImportPlan{}, storageGitHubImportInvalid("name must be a safe segment")
	case !routing.ValidStorageSegment(c.Version):
		return ghImportPlan{}, storageGitHubImportInvalid("version must be a safe segment")
	case !validAssetVariant(c.Variant):
		return ghImportPlan{}, storageGitHubImportInvalid("variant must be a safe segment other than _")
	case c.Platform != "" && !routing.ValidStoragePlatform(c.Platform):
		return ghImportPlan{}, ErrStorageInvalidPlatform
	}
	format := githubArchiveFormat(a.Name)
	rel := storageBinaryArchiveRel(c.Version, c.Variant, c.Platform, storageArchiveExt(format))
	if !routing.ValidStorageRelPath(rel) {
		return ghImportPlan{}, storageGitHubImportInvalid("the version or variant is too long for the archive file name")
	}
	return ghImportPlan{choice: c, asset: a, format: format, rel: rel}, nil
}

// checkGitHubChoiceDeps checks a choice's dependencies on other assets of
// the request: each a distinct shared asset of it with a compatible
// platform; a shared choice depends on nothing.
func checkGitHubChoiceDeps(c GitHubAssetChoice, chosen map[int64]GitHubAssetChoice) error {
	n := len(c.DependsOnAssetIDs) + len(c.DependsOnSharedIDs)
	if c.Shared && n > 0 {
		return storageInvalidDependency("a shared package depends on nothing")
	}
	if n > maxStorageDependencies {
		return storageInvalidDependency("a package has at most %d dependencies", maxStorageDependencies)
	}
	seen := map[int64]struct{}{}
	for _, id := range c.DependsOnAssetIDs {
		dep, ok := chosen[id]
		if _, dup := seen[id]; dup || !ok || id == c.AssetID {
			return storageGitHubImportInvalid("depends_on_asset_ids must name other assets of the import, once each")
		}
		seen[id] = struct{}{}
		if !dep.Shared {
			return storageInvalidDependency("the package is not shared")
		}
		if dep.Platform != "" && c.Platform != "" && dep.Platform != c.Platform {
			return storageInvalidDependency("the shared package is for another platform")
		}
	}
	return nil
}

// checkGitHubImportAdmission applies the checks that need the store and the
// agent: storage_versions for a variant or platform, every existing shared
// dependency valid for its package, and the free space of the binaries
// directory for the assets plus the server's active GitHub imports.
func (s *Service) checkGitHubImportAdmission(ctx context.Context, serverID string, plans []ghImportPlan) error {
	var total int64
	for _, p := range plans {
		pkg := routing.StoragePackage{
			ServerID: serverID, Kind: routing.StorageKindBinary, Version: p.choice.Version,
			Variant: p.choice.Variant, Platform: p.choice.Platform,
		}
		if err := s.checkStorageVersions(serverID, pkg); err != nil {
			return err
		}
		if err := s.checkExistingSharedDeps(ctx, pkg, p.choice.DependsOnSharedIDs); err != nil {
			return err
		}
		total += p.asset.Size
	}
	pending, err := s.activeImportBytes(ctx, serverID, routing.StorageJobGitHubImport)
	if err != nil {
		return err
	}
	return s.checkStorageSpace(ctx, serverID, storageDirBinaries, total+pending)
}

// checkExistingSharedDeps checks the existing shared packages a planned
// package depends on (checkStorageDependency; an unknown one is
// routing.ErrStoragePackageNotFound).
func (s *Service) checkExistingSharedDeps(ctx context.Context, pkg routing.StoragePackage, ids []string) error {
	if len(routing.CleanStorageDepIDs(ids)) != len(ids) {
		return storageGitHubImportInvalid("depends_on_shared_ids must name each package once")
	}
	for _, id := range ids {
		dep, err := s.routes.StoragePackage(ctx, id)
		if err != nil {
			return err
		}
		if err := checkStorageDependency(pkg, dep); err != nil {
			return err
		}
	}
	return nil
}

// insertGitHubImports creates the packages and queued jobs of an import
// under catalogMu: every package key is checked first (the upload rules),
// so a refused request creates nothing.
func (s *Service) insertGitHubImports(ctx context.Context, principal auth.Token, serverID string, origin ghImportOrigin, plans []ghImportPlan) ([]routing.StorageJob, error) {
	pkgIDs := make(map[int64]string, len(plans))
	jobIDs := make(map[int64]string, len(plans))
	for i := range plans {
		plans[i].pkgID, plans[i].jobID = "spk_"+compactRandomHex(16), "sjb_"+compactRandomHex(16)
		pkgIDs[plans[i].choice.AssetID], jobIDs[plans[i].choice.AssetID] = plans[i].pkgID, plans[i].jobID
	}
	now := s.clock().UTC()
	s.storage.catalogMu.Lock()
	defer s.storage.catalogMu.Unlock()
	pkgs, err := s.routes.StoragePackagesByServer(ctx, serverID)
	if err != nil {
		return nil, err
	}
	records := make([]routing.StoragePackage, 0, len(plans))
	jobs := make([]routing.StorageJob, 0, len(plans))
	for _, p := range plans {
		pkg, job, err := githubImportRecords(principal, serverID, origin, p, pkgIDs, jobIDs, now)
		if err != nil {
			return nil, err
		}
		if _, err := s.replaceableFailedPackage(ctx, pkgs, pkg); err != nil {
			return nil, err
		}
		records, jobs = append(records, pkg), append(jobs, job)
	}
	for i := range records {
		if err := s.insertStorageIngestLocked(ctx, records[i], jobs[i]); err != nil {
			return nil, err
		}
	}
	return jobs, nil
}

// githubImportRecords builds the ingesting package and the queued
// github_import job of one planned asset: the asset's GitHub SHA-256 is the
// archive's expected hash (recordIngestOutcome checks the outcome against
// it), the dependencies and the origin's reason are recorded in the
// snapshot.
func githubImportRecords(principal auth.Token, serverID string, origin ghImportOrigin, p ghImportPlan, pkgIDs, jobIDs map[int64]string, now time.Time) (routing.StoragePackage, routing.StorageJob, error) {
	c, repo, rel := p.choice, origin.repo, origin.rel
	var published *time.Time // NULL when the release has no publication time
	if !rel.PublishedAt.IsZero() {
		t := rel.PublishedAt
		published = &t
	}
	pkg := routing.StoragePackage{
		ID: p.pkgID, ServerID: serverID, Kind: routing.StorageKindBinary, Name: c.Name, Version: c.Version,
		Variant: c.Variant, Platform: c.Platform, ArchiveFormat: p.format, Source: routing.StorageSourceGitHub,
		GHRepo: repo, GHTag: rel.Tag, GHPublishedAt: published, State: routing.StoragePackageIngesting, Shared: c.Shared,
		CreatedBy: principal.UserID, SizeBytes: p.asset.Size, CreatedAt: now, UpdatedAt: now,
		Files: []routing.StoragePackageFile{{RelPath: p.rel, Size: p.asset.Size}},
	}
	snap := StorageJobSnapshot{
		ID: pkg.ID, Kind: pkg.Kind, Name: pkg.Name, Version: pkg.Version, Variant: pkg.Variant, Platform: pkg.Platform,
		ArchiveFormat: pkg.ArchiveFormat, Shared: pkg.Shared,
		Files:  []StorageSnapshotFile{{RelPath: p.rel, Size: p.asset.Size, SHA256: p.asset.SHA256}},
		GHRepo: repo, GHTag: rel.Tag, GHAssetID: p.asset.ID, GHAssetName: p.asset.Name,
		Dependencies: slices.Clone(c.DependsOnSharedIDs), Reason: origin.reason,
	}
	for _, id := range c.DependsOnAssetIDs {
		snap.Dependencies = append(snap.Dependencies, pkgIDs[id])
		snap.DependencyJobs = append(snap.DependencyJobs, jobIDs[id])
	}
	snap.Dependencies = routing.CleanStorageDepIDs(snap.Dependencies)
	slices.Sort(snap.DependencyJobs)
	raw, err := json.Marshal(snap)
	if err != nil {
		return routing.StoragePackage{}, routing.StorageJob{}, err
	}
	job := routing.StorageJob{
		ID: p.jobID, Kind: routing.StorageJobGitHubImport, State: routing.StorageJobQueued,
		InitiatedBy: principal.UserID, SourceServerID: serverID, PackageID: pkg.ID,
		PackageSnapshot: string(raw), BytesTotal: p.asset.Size, CreatedAt: now,
	}
	return pkg, job, nil
}

// githubImportDependenciesReady reports whether a queued GitHub import may
// start as far as its dependencies go; it records nothing. The imports of
// the same request that create shared packages it depends on (snapshot
// DependencyJobs) must be done: while one is queued or running it waits
// (false, nil); when one failed, was cancelled or is gone the import fails
// with storage.invalid_dependency. An unreadable snapshot fails the import
// with job.snapshot_invalid. The dependencies themselves are recorded only
// once the import has passed the server's cap (recordGitHubImportStart), so
// a release pass that leaves it queued writes nothing. The intent lives in
// the job's snapshot, so the order survives a restart. Call with catalogMu
// held.
func (s *Service) githubImportDependenciesReady(ctx context.Context, j routing.StorageJob) (bool, error) {
	snap, ok := parseStorageSnapshot(j)
	if !ok {
		return false, s.failQueuedIngestLocked(ctx, j, StorageErrSnapshotInvalid, "the job's package snapshot is unreadable")
	}
	waiting, failed, err := s.dependencyJobsState(ctx, snap.DependencyJobs)
	if err != nil || waiting {
		return false, err
	}
	if failed {
		return false, s.failQueuedIngestLocked(ctx, j, ErrStorageInvalidDependency.Error(), "a shared package this package depends on could not be imported")
	}
	return true, nil
}

// recordGitHubImportStart checks the dependencies (snapshot Dependencies) of
// a GitHub import that is about to start, like
// SetStoragePackageDependencies, and records them on its package, so they
// are persisted before the agent gets the job. A dependency that is no
// longer valid fails the import with storage.invalid_dependency (false,
// nil). Call with catalogMu held, right before StartStorageJob.
func (s *Service) recordGitHubImportStart(ctx context.Context, j routing.StorageJob) (bool, error) {
	snap, ok := parseStorageSnapshot(j)
	if !ok {
		return false, s.failQueuedIngestLocked(ctx, j, StorageErrSnapshotInvalid, "the job's package snapshot is unreadable")
	}
	if len(snap.Dependencies) == 0 {
		return true, nil
	}
	msg, err := s.recordGitHubImportDeps(ctx, j, snap.Dependencies)
	if err != nil {
		return false, err
	}
	if msg != "" {
		return false, s.failQueuedIngestLocked(ctx, j, ErrStorageInvalidDependency.Error(), msg)
	}
	return true, nil
}

// dependencyJobsState reads the jobs ids: waiting while one is not
// terminal, failed when one is gone or ended other than done.
func (s *Service) dependencyJobsState(ctx context.Context, ids []string) (waiting, failed bool, err error) {
	for _, id := range ids {
		dep, err := s.routes.StorageJob(ctx, id)
		switch {
		case errors.Is(err, routing.ErrStorageJobNotFound):
			return false, true, nil
		case err != nil:
			return false, false, err
		case dep.State == routing.StorageJobDone:
		case routing.IsTerminalStorageJobState(dep.State):
			return false, true, nil
		default:
			waiting = true
		}
	}
	return waiting, false, nil
}

// recordGitHubImportDeps checks and records the dependencies of a starting
// import's package; msg is the reason they cannot be recorded ("" when they
// were). A store error other than a refusal is returned.
func (s *Service) recordGitHubImportDeps(ctx context.Context, j routing.StorageJob, deps []string) (string, error) {
	pkg, err := s.routes.StoragePackage(ctx, j.PackageID)
	if errors.Is(err, routing.ErrStoragePackageNotFound) {
		return "the package being imported is gone", nil
	}
	if err != nil {
		return "", err
	}
	for _, id := range deps {
		dep, err := s.routes.StoragePackage(ctx, id)
		if errors.Is(err, routing.ErrStoragePackageNotFound) {
			return "a shared package this package depends on is gone", nil
		}
		if err != nil {
			return "", err
		}
		if err := checkStorageDependency(pkg, dep); err != nil {
			return strings.TrimPrefix(err.Error(), ErrStorageInvalidDependency.Error()+": "), nil
		}
	}
	err = s.routes.SetStoragePackageDeps(ctx, pkg.ID, deps)
	switch {
	case err == nil:
		return "", nil
	case errors.Is(err, routing.ErrStoragePackageNotFound):
		return "a shared package this package depends on is gone", nil
	case errors.Is(mapStorageDepsError(err), ErrStorageInvalidDependency):
		return strings.TrimPrefix(mapStorageDepsError(err).Error(), ErrStorageInvalidDependency.Error()+": "), nil
	}
	return "", err
}

// failQueuedIngestLocked fails a queued import and its ingesting package
// with code (the package first, so a crash leaves a queued job whose next
// release fails it again; a job finished meanwhile is left alone). Call
// with catalogMu held.
func (s *Service) failQueuedIngestLocked(ctx context.Context, j routing.StorageJob, code, msg string) error {
	pkg, err := s.routes.StoragePackage(ctx, j.PackageID)
	switch {
	case errors.Is(err, routing.ErrStoragePackageNotFound):
	case err != nil:
		return err
	case pkg.State == routing.StoragePackageIngesting:
		if err := s.failIngestPackage(ctx, pkg, code); err != nil {
			return err
		}
	}
	err = s.routes.FinishStorageJob(ctx, j.ID, routing.StorageJobFailed, s.clock().UTC(), code, msg, "")
	if err != nil && !errors.Is(err, routing.ErrStorageJobFinished) {
		return err
	}
	return nil
}

// addGitHubImportSectionJob adds a running GitHub import to its server's
// section. A job whose snapshot is unreadable, or whose agent no longer
// declares storage_github, is failed instead and deriving continues.
func (s *Service) addGitHubImportSectionJob(ctx context.Context, sec *AgentStorageSectionDTO, job routing.StorageJob) error {
	snap, ok := parseStorageSnapshot(job)
	if !ok || len(snap.Files) != 1 {
		out := storageOutcome{State: routing.StorageJobFailed, ErrorCode: StorageErrSnapshotInvalid, ErrorMessage: "the job's package snapshot is unreadable"}
		return s.dispatchStorageOutcome(ctx, job, out)
	}
	// featureWithdrawn, not the strict agentHas the list requests use: a
	// running import only exists because the agent declared storage_github
	// when it was created (create, list and import all require it), so it
	// fails only once the agent's features are known and lack it, never
	// while they are still unknown (right after a gateway restart). An
	// agent without the feature would ignore the field anyway; copies and
	// extracts follow the same rule.
	if s.featureWithdrawn(job.SourceServerID, AgentFeatureStorageGitHub) {
		out := storageOutcome{State: routing.StorageJobFailed, ErrorCode: ErrStorageAgentTooOld.Error(), ErrorMessage: "the storage server's agent no longer declares GitHub releases"}
		return s.dispatchStorageOutcome(ctx, job, out)
	}
	f := snap.Files[0]
	sec.GitHubImports = append(sec.GitHubImports, AgentGitHubImportDTO{
		JobID: job.ID, PackageID: packageSpecOf(job, snap).ID, Repo: snap.GHRepo, Tag: snap.GHTag,
		AssetID: snap.GHAssetID, AssetName: snap.GHAssetName, Size: f.Size, SHA256: f.SHA256,
		Name: snap.Name, Version: snap.Version, Variant: snap.Variant, Platform: snap.Platform, Shared: snap.Shared,
	})
	return nil
}
