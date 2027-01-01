// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"op-ai-gateway/internal/routing"
)

const workloadImageSwitchColumns = `id, container_id, server_id, image_name, from_image, to_image, mode, state,
	initiated_by, error_code, created_at, updated_at, applied_at`

// CreateWorkloadImageSwitch inserts a switch; a duplicate id is an error.
func (s *SQLStore) CreateWorkloadImageSwitch(ctx context.Context, sw routing.WorkloadImageSwitch) error {
	_, err := s.exec(ctx, `insert into workload_image_switches (`+workloadImageSwitchColumns+`)
		values (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		sw.ID, sw.ContainerID, sw.ServerID, sw.ImageName, sw.FromImage, sw.ToImage, sw.Mode, sw.State,
		sw.InitiatedBy, sw.ErrorCode, sw.CreatedAt, sw.UpdatedAt, sw.AppliedAt)
	if err != nil {
		return fmt.Errorf("create workload image switch: %w", err)
	}
	return nil
}

// UpdateWorkloadImageSwitch writes to_image, mode, state, error_code,
// updated_at and applied_at. An unknown id is ErrWorkloadImageSwitchNotFound.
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
	var applied sql.NullTime
	err := row.Scan(&sw.ID, &sw.ContainerID, &sw.ServerID, &sw.ImageName, &sw.FromImage, &sw.ToImage, &sw.Mode,
		&sw.State, &sw.InitiatedBy, &sw.ErrorCode, &sw.CreatedAt, &sw.UpdatedAt, &applied)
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
	return sw, nil
}
