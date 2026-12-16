// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package routing

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"
)

// Modes of a GitHub release source: manual only lists and imports on
// request, notify also shows that a newer release of the tracked assets is
// available, auto downloads it.
const (
	GitHubModeManual = "manual"
	GitHubModeNotify = "notify"
	GitHubModeAuto   = "auto"
)

var (
	// ErrGitHubSourceNotFound is an unknown GitHub source id.
	ErrGitHubSourceNotFound = errors.New("routing: github source not found")
	// ErrGitHubSourceExists is a second source for the same repository on
	// one storage server.
	ErrGitHubSourceExists = errors.New("routing: github source already exists")
)

// GitHubSource is one GitHub repository a storage server takes release
// assets from. Repo is "owner/name" and unique per server. Tracked are the
// assets notify and auto watch. State, Error (a code), AvailableTag and
// LastCheckedAt are the scheduler's: the newest check's outcome and the
// newest release it found for the tracked assets. A zero LastCheckedAt is
// "never checked".
type GitHubSource struct {
	ID, ServerID, Repo, Mode           string
	CheckIntervalSeconds, KeepVersions int
	Tracked                            []GitHubTrack
	State, Error, AvailableTag         string
	LastCheckedAt, CreatedAt           time.Time
}

// GitHubTrack is one tracked asset of a source: the asset name with its
// build or tag part replaced by a placeholder, and the package coordinates
// its downloads get.
type GitHubTrack struct {
	Pattern  string `json:"pattern"`
	Name     string `json:"name"`
	Variant  string `json:"variant"`
	Platform string `json:"platform"`
	Shared   bool   `json:"shared"`
}

// GitHubSourceStore persists the GitHub release sources of storage servers.
// A source cascades with its server.
type GitHubSourceStore interface {
	// CreateGitHubSource inserts a source; a second source for the same
	// (server, repo) is ErrGitHubSourceExists, an unknown server
	// storeerr.ErrNotFound.
	CreateGitHubSource(ctx context.Context, src GitHubSource) error
	// GitHubSources lists a server's sources ordered by repo, then id.
	GitHubSources(ctx context.Context, serverID string) ([]GitHubSource, error)
	// UpdateGitHubSource writes every field but ID, ServerID, Repo and
	// CreatedAt; an unknown id is ErrGitHubSourceNotFound.
	UpdateGitHubSource(ctx context.Context, src GitHubSource) error
	// DeleteGitHubSource removes a source; an unknown id is
	// ErrGitHubSourceNotFound.
	DeleteGitHubSource(ctx context.Context, id string) error
}

// SortGitHubSources orders sources by repo, then id, in byte order.
func SortGitHubSources(list []GitHubSource) {
	slices.SortFunc(list, func(a, b GitHubSource) int {
		if c := strings.Compare(a.Repo, b.Repo); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
}

// CloneGitHubSource copies src with its own Tracked slice.
func CloneGitHubSource(src GitHubSource) GitHubSource {
	src.Tracked = slices.Clone(src.Tracked)
	return src
}
