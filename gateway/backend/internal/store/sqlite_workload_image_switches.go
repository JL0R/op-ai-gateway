// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"op-ai-gateway/internal/routing"
	"time"
)

const workloadImageSwitchColumns = `id, container_id, server_id, image_name, from_image, to_image, mode, state,
	initiated_by, error_code, created_at, updated_at, applied_at, first_started_at`

// CreateWorkloadImageSwitch inserts a switch; a duplicate id is an error.
func (s *SQLStore) CreateWorkloadImageSwitch(ctx context.Context, sw routing.WorkloadImageSwitch) error {
	_, err := s.exec(ctx, `insert into workload_image_switches (`+workloadImageSwitchColumns+`)
		values (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		sw.ID, sw.ContainerID, sw.ServerID, sw.ImageName, sw.FromImage, sw.ToImage, sw.Mode, sw.State,
		sw.InitiatedBy, sw.ErrorCode, sw.CreatedAt, sw.UpdatedAt, sw.AppliedAt, sw.FirstStartedAt)
	if err != nil {
		return fmt.Errorf("create workload image switch: %w", err)
	}
	return nil
}

// UpdateWorkloadImageSwitch writes to_image, mode, state, error_code,
// updated_at and applied_at (never first_started_at: it is set once, by
// NoteWorkloadImageSwitchFirstStart). An unknown id is
// ErrWorkloadImageSwitchNotFound.
func (s *SQLStore) UpdateWorkloadImageSwitch(ctx context.Context, sw routing.WorkloadImageSwitch) error {
	res, err := s.exec(ctx, `update workload_image_switches set
			to_image = ?, mode = ?, state = ?, error_code = ?, updated_at = ?, applied_at = ?
		where id = ?`,
		sw.ToImage, sw.Mode, sw.State, sw.ErrorCode, sw.UpdatedAt, sw.AppliedAt, sw.ID)
	if err != nil {
		return fmt.Errorf("update workload image switch: %w", err)
	}
	return requireAffectedAs(res, routing.ErrWorkloadImageSwitchNotFound)
}

// NoteWorkloadImageSwitchFirstStart sets first_started_at to at unless it is
// set already (one conditional update, so the first writer wins) and returns
// the stored value. An unknown id is ErrWorkloadImageSwitchNotFound.
func (s *SQLStore) NoteWorkloadImageSwitchFirstStart(ctx context.Context, id string, at time.Time) (time.Time, error) {
	if _, err := s.exec(ctx, `update workload_image_switches set first_started_at = ?
		where id = ? and first_started_at is null`, at.UTC(), id); err != nil {
		return time.Time{}, fmt.Errorf("note workload image switch first start: %w", err)
	}
	sw, err := s.WorkloadImageSwitch(ctx, id)
	if err != nil {
		return time.Time{}, err
	}
	if sw.FirstStartedAt == nil {
		return time.Time{}, fmt.Errorf("note workload image switch first start: %s not set", id)
	}
	return *sw.FirstStartedAt, nil
}

// WorkloadImageSwitch returns the switch by id, or
// ErrWorkloadImageSwitchNotFound.
func (s *SQLStore) WorkloadImageSwitch(ctx context.Context, id string) (routing.WorkloadImageSwitch, error) {
	sw, err := scanWorkloadImageSwitch(s.queryRow(ctx, `select `+workloadImageSwitchColumns+` from workload_image_switches where id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return routing.WorkloadImageSwitch{}, routing.ErrWorkloadImageSwitchNotFound
	}
	return sw, err
}

// WorkloadImageSwitchesByContainer lists a definition's switches, newest first.
func (s *SQLStore) WorkloadImageSwitchesByContainer(ctx context.Context, containerID string) ([]routing.WorkloadImageSwitch, error) {
	return s.listWorkloadImageSwitches(ctx, ` where container_id = ? order by created_at desc, id desc`, containerID)
}

// OpenWorkloadImageSwitches lists the queued and waiting_idle switches, oldest first.
func (s *SQLStore) OpenWorkloadImageSwitches(ctx context.Context) ([]routing.WorkloadImageSwitch, error) {
	return s.listWorkloadImageSwitches(ctx, ` where state in (?, ?) order by created_at, id`,
		routing.WorkloadImageSwitchQueued, routing.WorkloadImageSwitchWaitingIdle)
}

func (s *SQLStore) listWorkloadImageSwitches(ctx context.Context, tail string, args ...any) ([]routing.WorkloadImageSwitch, error) {
	rows, err := s.query(ctx, `select `+workloadImageSwitchColumns+` from workload_image_switches`+tail, args...)
	if err != nil {
		return nil, fmt.Errorf("list workload image switches: %w", err)
	}
	defer rows.Close()
	out := make([]routing.WorkloadImageSwitch, 0)
	for rows.Next() {
		sw, err := scanWorkloadImageSwitch(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, sw)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list workload image switches: %w", err)
	}
	return out, nil
}

func scanWorkloadImageSwitch(row rowScanner) (routing.WorkloadImageSwitch, error) {
	var sw routing.WorkloadImageSwitch
	var applied, firstStarted sql.NullTime
	err := row.Scan(&sw.ID, &sw.ContainerID, &sw.ServerID, &sw.ImageName, &sw.FromImage, &sw.ToImage, &sw.Mode,
		&sw.State, &sw.InitiatedBy, &sw.ErrorCode, &sw.CreatedAt, &sw.UpdatedAt, &applied, &firstStarted)
	if errors.Is(err, sql.ErrNoRows) {
		return routing.WorkloadImageSwitch{}, err
	}
	if err != nil {
		return routing.WorkloadImageSwitch{}, fmt.Errorf("scan workload image switch: %w", err)
	}
	sw.CreatedAt, sw.UpdatedAt = sw.CreatedAt.UTC(), sw.UpdatedAt.UTC()
	if applied.Valid {
		t := applied.Time.UTC()
		sw.AppliedAt = &t
	}
	if firstStarted.Valid {
		t := firstStarted.Time.UTC()
		sw.FirstStartedAt = &t
	}
	return sw, nil
}

// DismissWorkloadImageProblem upserts the dismissal of key: a key dismissed
// again gets the new dismisser and time.
func (s *SQLStore) DismissWorkloadImageProblem(ctx context.Context, key, by string, at time.Time) error {
	if _, err := s.exec(ctx, `insert into workload_image_problem_dismissals (problem_key, dismissed_by, dismissed_at)
		values (?, ?, ?)
		on conflict (problem_key) do update set dismissed_by = excluded.dismissed_by, dismissed_at = excluded.dismissed_at`,
		key, by, at); err != nil {
		return fmt.Errorf("dismiss workload image problem: %w", err)
	}
	return nil
}

// WorkloadImageProblemDismissals returns every dismissed key with its time.
func (s *SQLStore) WorkloadImageProblemDismissals(ctx context.Context) (map[string]time.Time, error) {
	rows, err := s.query(ctx, `select problem_key, dismissed_at from workload_image_problem_dismissals`)
	if err != nil {
		return nil, fmt.Errorf("list workload image problem dismissals: %w", err)
	}
	defer rows.Close()
	out := map[string]time.Time{}
	for rows.Next() {
		var (
			key string
			at  time.Time
		)
		if err := rows.Scan(&key, &at); err != nil {
			return nil, fmt.Errorf("scan workload image problem dismissal: %w", err)
		}
		out[key] = at.UTC()
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list workload image problem dismissals: %w", err)
	}
	return out, nil
}
