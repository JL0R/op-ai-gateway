// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"op-ai-gateway/internal/routing"
	"time"
)

const githubSourceColumns = `id, server_id, repo, mode, check_interval_seconds, keep_versions, tracked_json,
	state, error, last_checked_at, available_tag, created_at`

// utcTimePtr is t in UTC (nil stays nil, a SQL NULL).
func utcTimePtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}

func encodeGitHubTracked(tracked []routing.GitHubTrack) (string, error) {
	if len(tracked) == 0 {
		return "[]", nil
	}
	raw, err := json.Marshal(tracked)
	if err != nil {
		return "", fmt.Errorf("encode github tracked assets: %w", err)
	}
	return string(raw), nil
}

func scanGitHubSource(row interface{ Scan(...any) error }) (routing.GitHubSource, error) {
	var (
		src     routing.GitHubSource
		tracked string
		checked sql.NullTime
	)
	if err := row.Scan(&src.ID, &src.ServerID, &src.Repo, &src.Mode, &src.CheckIntervalSeconds, &src.KeepVersions, &tracked,
		&src.State, &src.Error, &checked, &src.AvailableTag, &src.CreatedAt); err != nil {
		return routing.GitHubSource{}, err
	}
	if err := json.Unmarshal([]byte(tracked), &src.Tracked); err != nil {
		return routing.GitHubSource{}, fmt.Errorf("decode github tracked assets of %s: %w", src.ID, err)
	}
	if len(src.Tracked) == 0 {
		src.Tracked = nil
	}
	if checked.Valid {
		src.LastCheckedAt = checked.Time.UTC()
	}
	src.CreatedAt = src.CreatedAt.UTC()
	return src, nil
}

// CreateGitHubSource inserts a source. A second source for the same server
// and repository is ErrGitHubSourceExists, an unknown server ErrNotFound.
func (s *SQLStore) CreateGitHubSource(ctx context.Context, src routing.GitHubSource) error {
	tracked, err := encodeGitHubTracked(src.Tracked)
	if err != nil {
		return err
	}
	if _, err := s.exec(ctx, `insert into storage_github_sources (`+githubSourceColumns+`)
		values (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		src.ID, src.ServerID, src.Repo, src.Mode, src.CheckIntervalSeconds, src.KeepVersions, tracked,
		src.State, src.Error, nullableTime(src.LastCheckedAt.UTC()), src.AvailableTag, src.CreatedAt.UTC()); err != nil {
		switch {
		case s.dl.isUniqueViolation(err):
			return routing.ErrGitHubSourceExists
		case s.dl.isForeignKeyViolation(err):
			return ErrNotFound
		}
		return fmt.Errorf("insert github source: %w", err)
	}
	return nil
}

// GitHubSources lists the server's sources ordered by repo, then id.
func (s *SQLStore) GitHubSources(ctx context.Context, serverID string) ([]routing.GitHubSource, error) {
	rows, err := s.query(ctx, `select `+githubSourceColumns+` from storage_github_sources where server_id = ?`, serverID)
	if err != nil {
		return nil, fmt.Errorf("list github sources: %w", err)
	}
	defer rows.Close()
	out := make([]routing.GitHubSource, 0)
	for rows.Next() {
		src, err := scanGitHubSource(rows)
		if err != nil {
			return nil, fmt.Errorf("scan github source: %w", err)
		}
		out = append(out, src)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	routing.SortGitHubSources(out)
	return out, nil
}

// UpdateGitHubSource writes every field but the identity and creation time.
func (s *SQLStore) UpdateGitHubSource(ctx context.Context, src routing.GitHubSource) error {
	tracked, err := encodeGitHubTracked(src.Tracked)
	if err != nil {
		return err
	}
	res, err := s.exec(ctx, `update storage_github_sources set mode = ?, check_interval_seconds = ?, keep_versions = ?,
		tracked_json = ?, state = ?, error = ?, last_checked_at = ?, available_tag = ? where id = ?`,
		src.Mode, src.CheckIntervalSeconds, src.KeepVersions, tracked, src.State, src.Error,
		nullableTime(src.LastCheckedAt.UTC()), src.AvailableTag, src.ID)
	if err != nil {
		return fmt.Errorf("update github source: %w", err)
	}
	return requireAffectedAs(res, routing.ErrGitHubSourceNotFound)
}

// DeleteGitHubSource removes a source.
func (s *SQLStore) DeleteGitHubSource(ctx context.Context, id string) error {
	res, err := s.exec(ctx, `delete from storage_github_sources where id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete github source: %w", err)
	}
	return requireAffectedAs(res, routing.ErrGitHubSourceNotFound)
}
