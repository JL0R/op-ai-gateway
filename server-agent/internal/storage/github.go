// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package storage

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"op-ai-server-agent/internal/pkgfmt"
	"op-ai-server-agent/internal/resumable"
	"os"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Error codes of GitHub listing results and import job reports.
const (
	errGitHubInvalidRequest = "github.invalid_request"
	errGitHubHostNotAllowed = "github.host_not_allowed"
	errGitHubNotFound       = "github.not_found"
	errGitHubUnauthorized   = "github.unauthorized"
	errGitHubRateLimited    = "github.rate_limited"
	errGitHubUnavailable    = "github.unavailable"
	errGitHubBadResponse    = "github.bad_response"
	errGitHubAssetNoDigest  = "github.asset_no_digest"
	errGitHubDigestMismatch = "github.digest_mismatch"
	errGitHubSizeMismatch   = "github.size_mismatch"
	errGitHubNoSpace        = "github.no_space"
	errGitHubIOFailed       = "github.io_failed"
)

// GitHub client limits and policy.
const (
	defaultGitHubAPI = "https://api.github.com"
	ghAPIVersion     = "2022-11-28"
	ghUserAgent      = "op-ai-server-agent"
	ghMaxRedirects   = 5
	// ghListReleases is how many releases a listing asks for; ListReleases
	// accepts 1..ghMaxListReleases (GitHub's page size limit).
	ghListReleases     = 20
	ghMaxListReleases  = 100
	ghMaxAssets        = 100
	ghMaxNameLen       = 255
	ghMaxPageBytes     = 8 << 20
	ghListCallTimeout  = 30 * time.Second
	ghDialTimeout      = 30 * time.Second
	ghTLSTimeout       = 30 * time.Second
	ghHeaderTimeout    = 60 * time.Second
	ghRateLimitWaitMax = 65 * time.Minute
	ghRateLimitSlack   = time.Second
)

// ghAllowedHosts are the only hosts the client talks to: the API and the
// hosts GitHub redirects release asset downloads to. ghTokenHosts are the
// ones that get the token.
var (
	ghAllowedHosts = []string{"api.github.com", "github.com", "release-assets.githubusercontent.com", "objects.githubusercontent.com"}
	ghTokenHosts   = []string{"api.github.com", "github.com"}
)

var (
	ghOwnerRE = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})$`)
	ghNameRE  = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)
)

// validGitHubRepo reports whether repo is "owner/name" in GitHub's alphabet.
func validGitHubRepo(repo string) bool {
	owner, name, ok := strings.Cut(repo, "/")
	return ok && ghOwnerRE.MatchString(owner) && ghNameRE.MatchString(name) && name != "." && name != ".."
}

// validGitHubText reports whether s is a usable tag or asset name: 1..255
// bytes without control characters (an asset name additionally has no
// slash or backslash, checked by validGitHubAssetName).
func validGitHubText(s string) bool {
	if s == "" || len(s) > ghMaxNameLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		if c := s[i]; c < 0x20 || c == 0x7f {
			return false
		}
	}
	return true
}

func validGitHubAssetName(s string) bool {
	return validGitHubText(s) && !strings.ContainsAny(s, `/\`)
}

// ghHostAllowed reports whether u is an https URL without userinfo on the
// default port of an allowlisted host.
func ghHostAllowed(u *url.URL) bool {
	if !strings.EqualFold(u.Scheme, "https") || u.User != nil {
		return false
	}
	if p := u.Port(); p != "" && p != "443" {
		return false
	}
	return slices.Contains(ghAllowedHosts, strings.ToLower(u.Hostname()))
}

func ghTokenHost(u *url.URL) bool {
	return slices.Contains(ghTokenHosts, strings.ToLower(u.Hostname()))
}

// ghRelease is one release of a listing (drafts are never listed).
type ghRelease struct {
	Tag             string
	PublishedAt     time.Time
	Prerelease      bool
	Assets          []ghAsset
	AssetsTruncated bool // the release has more than ghMaxAssets assets
}

// ghAsset is one uploaded release asset. SHA256 is GitHub's digest
// ("digest": "sha256:..."), empty when GitHub has none.
type ghAsset struct {
	ID     int64
	Name   string
	Size   int64
	SHA256 string
}

// githubClient talks to GitHub's REST API and the hosts it redirects asset
// downloads to (C10): https only, TLS 1.2 or later, never through a proxy,
// at most ghMaxRedirects redirects, and only to ghAllowedHosts. The token is
// read from the environment at every request and sent only to ghTokenHosts;
// any other host, also after a redirect, gets no Authorization header.
type githubClient struct {
	apiBase, tokenEnv string
	tr                *http.Transport
	http              *http.Client

	checkpointEvery int64
	idle            time.Duration
}

// newGitHubClient returns a client for apiBase (defaultGitHubAPI in
// production; empty means that).
func newGitHubClient(apiBase, tokenEnv string) *githubClient {
	apiBase = strings.TrimRight(apiBase, "/")
	if apiBase == "" {
		apiBase = defaultGitHubAPI
	}
	tr := &http.Transport{
		Proxy:                 nil, // never an environment proxy
		DialContext:           (&net.Dialer{Timeout: ghDialTimeout, KeepAlive: 30 * time.Second}).DialContext,
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout:   ghTLSTimeout,
		ResponseHeaderTimeout: ghHeaderTimeout,
		DisableCompression:    true, // ranges and sizes must be exact
		ForceAttemptHTTP2:     true,
		MaxIdleConnsPerHost:   4,
		IdleConnTimeout:       90 * time.Second,
	}
	c := &githubClient{apiBase: apiBase, tokenEnv: tokenEnv, tr: tr, checkpointEvery: hfCheckpointEvery, idle: hfIdleReadTimeout}
	// No overall timeout: an asset download may take hours. Listing calls
	// get a per-call context deadline, downloads an idle read deadline.
	c.http = &http.Client{Transport: tr, CheckRedirect: checkGitHubRedirect}
	return c
}

// checkGitHubRedirect caps redirects, refuses any target outside the
// allowlist (or leaving https or the default port) and drops the
// Authorization header on a host that is not a token host.
func checkGitHubRedirect(req *http.Request, via []*http.Request) error {
	if len(via) > ghMaxRedirects { // via holds the first request and every redirect followed
		return fetchFail(errGitHubBadResponse, "too many redirects")
	}
	if !ghHostAllowed(req.URL) {
		return fetchFail(errGitHubHostNotAllowed, "redirect to a host outside github refused")
	}
	// net/http already drops Authorization when a redirect leaves the
	// original domain (api.github.com to an asset host); the explicit delete
	// stays as defence in depth, so the token rule holds by this policy alone
	// whatever the client's header-copy rules are.
	if !ghTokenHost(req.URL) {
		req.Header.Del("Authorization")
	}
	return nil
}

// newRequest builds a GET for u, refusing a URL outside the allowlist, with
// the token when one is configured and set and u's host is a token host.
func (c *githubClient) newRequest(ctx context.Context, u, accept string) (*http.Request, error) {
	pu, err := url.Parse(u)
	if err != nil || !ghHostAllowed(pu) {
		return nil, fetchFail(errGitHubHostNotAllowed, "request to a host outside github refused")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, pu.String(), http.NoBody)
	if err != nil {
		return nil, fetchFail(errGitHubInvalidRequest, "request could not be built")
	}
	req.Header.Set("Accept", accept)
	req.Header.Set("X-GitHub-Api-Version", ghAPIVersion)
	req.Header.Set("User-Agent", ghUserAgent)
	if c.tokenEnv != "" && ghTokenHost(pu) {
		if tok := os.Getenv(c.tokenEnv); tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
	}
	return req, nil
}

// do sends req and classifies a transport failure. The caller closes the
// body of a returned response.
func (c *githubClient) do(req *http.Request) (*http.Response, error) {
	resp, err := c.http.Do(req)
	if err == nil {
		return resp, nil
	}
	var fe *fetchError
	if errors.As(err, &fe) {
		return nil, fe
	}
	if ctxErr := req.Context().Err(); ctxErr != nil {
		return nil, ctxErr
	}
	// Only a classification is logged: the url.Error carries the URL (a
	// signed asset URL after a redirect).
	slog.Warn("storage: github request failed", "kind", transportKind(err))
	return nil, fetchRetryable(errGitHubUnavailable, "github could not be reached")
}

// ghStatusError maps a non-success HTTP status to a fetchError. The body is
// drained (bounded) and never looked at.
func ghStatusError(resp *http.Response) *fetchError {
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, fetchDrainSize))
	code := resp.StatusCode
	if e, ok := ghRateLimit(resp, time.Now()); ok {
		return e
	}
	switch {
	case code == http.StatusNotFound || code == http.StatusGone:
		return fetchFail(errGitHubNotFound, "repository, release or asset not found")
	case code == http.StatusUnauthorized || code == http.StatusForbidden:
		return fetchFail(errGitHubUnauthorized, "access denied (invalid token or no access)")
	case code >= 500:
		e := fetchRetryable(errGitHubUnavailable, "github answered HTTP "+strconv.Itoa(code))
		e.retryAfter = retryAfter(resp.Header.Get("Retry-After"))
		return e
	default:
		return fetchFail(errGitHubBadResponse, "unexpected HTTP status "+strconv.Itoa(code))
	}
}

// ghRateLimit recognises a rate-limit answer: any 429, or a 403 with
// x-ratelimit-remaining 0 or a Retry-After (a secondary limit). The error
// carries the reset time (Retry-After, else x-ratelimit-reset; zero when
// GitHub gave neither) and waits until then; such a wait is not a failed
// attempt.
func ghRateLimit(resp *http.Response, now time.Time) (*fetchError, bool) {
	h := resp.Header
	exhausted := strings.TrimSpace(h.Get("X-RateLimit-Remaining")) == "0"
	ra := retryAfter(h.Get("Retry-After"))
	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
	case resp.StatusCode == http.StatusForbidden && (exhausted || ra > 0):
	default:
		return nil, false
	}
	e := fetchRetryable(errGitHubRateLimited, "rate limited by github")
	e.waitMax = ghRateLimitWaitMax
	if ra > 0 {
		e.resetAt = now.Add(ra).Truncate(time.Second)
	} else if n, err := strconv.ParseInt(strings.TrimSpace(h.Get("X-RateLimit-Reset")), 10, 64); err == nil && n > 0 {
		e.resetAt = time.Unix(n, 0)
	}
	if d := e.resetAt.Sub(now); !e.resetAt.IsZero() && d > 0 {
		e.retryAfter = d + ghRateLimitSlack
		e.free = true
	}
	return e, true
}

// getJSON fetches u (one API call, bounded by ghListCallTimeout and
// ghMaxPageBytes) and decodes it into v.
func (c *githubClient) getJSON(ctx context.Context, u string, v any) error {
	cctx, cancel := context.WithTimeout(ctx, ghListCallTimeout)
	defer cancel()
	interrupted := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return fetchRetryable(errGitHubUnavailable, "github listing timed out or was interrupted")
	}
	req, err := c.newRequest(cctx, u, "application/vnd.github+json")
	if err != nil {
		return err
	}
	resp, err := c.do(req)
	if err != nil {
		var fe *fetchError
		if errors.As(err, &fe) {
			return fe
		}
		return interrupted()
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ghStatusError(resp)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, ghMaxPageBytes+1))
	if err != nil {
		return interrupted()
	}
	if len(raw) > ghMaxPageBytes {
		return fetchFail(errGitHubBadResponse, "listing response too large")
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return fetchFail(errGitHubBadResponse, "listing response is not valid JSON")
	}
	return nil
}

// ghAPIRelease and ghAPIAsset are the parts of GitHub's release JSON the
// client reads.
type ghAPIRelease struct {
	TagName     string       `json:"tag_name"`
	Draft       bool         `json:"draft"`
	Prerelease  bool         `json:"prerelease"`
	PublishedAt *time.Time   `json:"published_at"`
	Assets      []ghAPIAsset `json:"assets"`
}

type ghAPIAsset struct {
	ID     int64   `json:"id"`
	Name   string  `json:"name"`
	Size   int64   `json:"size"`
	State  string  `json:"state"`
	Digest *string `json:"digest"`
}

// ListReleases lists the newest releases of repo ("owner/name"), at most
// limit (1..ghMaxListReleases), pre-releases included and drafts skipped,
// newest first by publication (ties: the larger tag first). Only uploaded
// assets are listed, at most ghMaxAssets per release.
func (c *githubClient) ListReleases(ctx context.Context, repo string, limit int) ([]ghRelease, error) {
	if !validGitHubRepo(repo) {
		return nil, fetchFail(errGitHubInvalidRequest, "invalid repository")
	}
	limit = min(max(limit, 1), ghMaxListReleases)
	var raw []ghAPIRelease
	if err := c.getJSON(ctx, c.apiBase+"/repos/"+repo+"/releases?per_page="+strconv.Itoa(limit), &raw); err != nil {
		return nil, err
	}
	out := make([]ghRelease, 0, len(raw))
	for _, r := range raw {
		if r.Draft || r.PublishedAt == nil {
			continue
		}
		rel, ok := ghReleaseOf(r)
		if !ok {
			return nil, fetchFail(errGitHubBadResponse, "listing holds an invalid release")
		}
		out = append(out, rel)
	}
	sort.SliceStable(out, func(i, k int) bool {
		if !out[i].PublishedAt.Equal(out[k].PublishedAt) {
			return out[i].PublishedAt.After(out[k].PublishedAt)
		}
		return out[i].Tag > out[k].Tag
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// ghReleaseOf converts a published release; false when its tag or an asset
// is malformed.
func ghReleaseOf(r ghAPIRelease) (ghRelease, bool) {
	if !validGitHubText(r.TagName) {
		return ghRelease{}, false
	}
	rel := ghRelease{Tag: r.TagName, PublishedAt: r.PublishedAt.UTC(), Prerelease: r.Prerelease, Assets: []ghAsset{}}
	for _, a := range r.Assets {
		if a.State != "uploaded" {
			continue
		}
		if a.ID <= 0 || a.Size < 0 || !validGitHubAssetName(a.Name) {
			return ghRelease{}, false
		}
		if len(rel.Assets) == ghMaxAssets {
			rel.AssetsTruncated = true
			break
		}
		rel.Assets = append(rel.Assets, ghAsset{ID: a.ID, Name: a.Name, Size: a.Size, SHA256: ghDigest(a.Digest)})
	}
	return rel, true
}

// ghDigest returns the SHA-256 of a "sha256:<hex>" digest, "" for any other
// or none.
func ghDigest(d *string) string {
	if d == nil {
		return ""
	}
	sum, ok := strings.CutPrefix(*d, "sha256:")
	if !ok || !pkgfmt.ValidSHA256(sum) {
		return ""
	}
	return sum
}

// githubDownloadCodes are the error codes of a GitHub asset download.
var githubDownloadCodes = downloadCodes{
	unavailable:  errGitHubUnavailable,
	sizeMismatch: errGitHubSizeMismatch,
	noSpace:      errGitHubNoSpace,
	ioFailed:     errGitHubIOFailed,
}

// download appends the rest of release asset assetID of repo (size bytes)
// to dst, resuming at dst.Offset() with a Range request; the API answers
// with a redirect to the asset host, which gets no token. See
// rangeDownload.fetch for the rest of the contract.
func (c *githubClient) download(ctx context.Context, repo string, assetID, size int64, dst *resumable.File, progress func(int64)) error {
	if dst.Offset() > size {
		if err := resetDownload(dst, progress, githubDownloadCodes); err != nil {
			return err
		}
	}
	if dst.Offset() == size {
		return nil
	}
	d := rangeDownload{
		codes: githubDownloadCodes,
		newRequest: func(ctx context.Context, u string) (*http.Request, error) {
			return c.newRequest(ctx, u, "application/octet-stream")
		},
		do:              c.do,
		status:          ghStatusError,
		checkpointEvery: c.checkpointEvery,
		idle:            c.idle,
	}
	u := c.apiBase + "/repos/" + repo + "/releases/assets/" + strconv.FormatInt(assetID, 10)
	return d.fetch(ctx, u, size, dst, progress)
}
