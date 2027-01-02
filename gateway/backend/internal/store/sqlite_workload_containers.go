// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"op-ai-gateway/internal/routing"
	"strings"
	"time"
)

const workloadContainerColumns = `id, slug, name, server_id, image, port, health_path, args, env, memory_mb, cpu_millis,
	mode, idle_timeout_seconds, startup_timeout_seconds, admin_state, registry_auth, created_by, created_at, updated_at,
	workload_type, volumes, isolation, image_auto_update`

func nullInt(v *int) any {
	if v == nil {
		return nil
	}
	return *v
}

func nullString(v string) any {
	if v == "" {
		return nil
	}
	return v
}

// encodeWorkloadVolumes renders the volumes as the stored JSON array (nil
// is the empty array).
func encodeWorkloadVolumes(vs []routing.WorkloadVolume) (string, error) {
	b, err := json.Marshal(routing.CopyWorkloadVolumes(vs))
	if err != nil {
		return "", fmt.Errorf("encode container volumes: %w", err)
	}
	return string(b), nil
}

// encodeWorkloadContainerJSON renders args and env as the stored JSON; a nil
// slice or map is stored as the empty array or object.
func encodeWorkloadContainerJSON(c routing.WorkloadContainer) (args, env string, err error) {
	a := c.Args
	if a == nil {
		a = []string{}
	}
	e := c.Env
	if e == nil {
		e = map[string]string{}
	}
	ab, err := json.Marshal(a)
	if err != nil {
		return "", "", fmt.Errorf("encode container args: %w", err)
	}
	eb, err := json.Marshal(e)
	if err != nil {
		return "", "", fmt.Errorf("encode container env: %w", err)
	}
	return string(ab), string(eb), nil
}

// CreateWorkloadContainer inserts a definition. A duplicate id or slug is
// ErrConflict, an unknown server ErrNotFound.
func (s *SQLStore) CreateWorkloadContainer(ctx context.Context, c routing.WorkloadContainer) error {
	args, env, err := encodeWorkloadContainerJSON(c)
	if err != nil {
		return err
	}
	volumes, err := encodeWorkloadVolumes(c.Volumes)
	if err != nil {
		return err
	}
	_, err = s.exec(ctx, `insert into workload_containers (`+workloadContainerColumns+`)
		values (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		c.ID, c.Slug, c.Name, c.ServerID, c.Image, nullInt(c.Port), nullString(c.HealthPath), args, env,
		c.MemoryMB, nullInt(c.CPUMillis), c.Mode, c.IdleTimeoutSeconds, c.StartupTimeoutSeconds, c.AdminState,
		nullString(c.RegistryAuth), c.CreatedBy, c.CreatedAt, c.UpdatedAt, routing.NormalizeWorkloadType(c.WorkloadType), volumes,
		routing.NormalizeWorkloadIsolation(c.Isolation), c.ImageAutoUpdate)
	if err != nil {
		// Foreign key first: SQLite words an FK failure as "constraint failed".
		if s.dl.isForeignKeyViolation(err) {
			return ErrNotFound
		}
		if s.dl.isUniqueViolation(err) {
			return ErrConflict
		}
		return fmt.Errorf("create workload container: %w", err)
	}
	return nil
}

// UpdateWorkloadContainer writes every column except id, slug, created_by and
// created_at. An unknown id is ErrNotFound.
func (s *SQLStore) UpdateWorkloadContainer(ctx context.Context, c routing.WorkloadContainer) error {
	args, env, err := encodeWorkloadContainerJSON(c)
	if err != nil {
		return err
	}
	volumes, err := encodeWorkloadVolumes(c.Volumes)
	if err != nil {
		return err
	}
	res, err := s.exec(ctx, `update workload_containers set
			name = ?, server_id = ?, image = ?, port = ?, health_path = ?, args = ?, env = ?, memory_mb = ?,
			cpu_millis = ?, mode = ?, idle_timeout_seconds = ?, startup_timeout_seconds = ?, admin_state = ?,
			registry_auth = ?, updated_at = ?, workload_type = ?, volumes = ?, isolation = ?, image_auto_update = ?
		where id = ?`,
		c.Name, c.ServerID, c.Image, nullInt(c.Port), nullString(c.HealthPath), args, env, c.MemoryMB,
		nullInt(c.CPUMillis), c.Mode, c.IdleTimeoutSeconds, c.StartupTimeoutSeconds, c.AdminState,
		nullString(c.RegistryAuth), c.UpdatedAt, routing.NormalizeWorkloadType(c.WorkloadType), volumes,
		routing.NormalizeWorkloadIsolation(c.Isolation), c.ImageAutoUpdate, c.ID)
	if err != nil {
		if s.dl.isForeignKeyViolation(err) {
			return ErrNotFound
		}
		return fmt.Errorf("update workload container: %w", err)
	}
	return requireAffected(res)
}

// DeleteWorkloadContainer removes the definition; the FK cascades remove its
// secrets and resource-group links. An unknown id is ErrNotFound.
func (s *SQLStore) DeleteWorkloadContainer(ctx context.Context, id string) error {
	res, err := s.exec(ctx, `delete from workload_containers where id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete workload container: %w", err)
	}
	return requireAffected(res)
}

// WorkloadContainer returns the definition by id, or ErrNotFound.
func (s *SQLStore) WorkloadContainer(ctx context.Context, id string) (routing.WorkloadContainer, error) {
	return scanWorkloadContainer(s.queryRow(ctx, `select `+workloadContainerColumns+` from workload_containers where id = ?`, id))
}

// WorkloadContainerBySlug returns the definition by slug, or ErrNotFound.
func (s *SQLStore) WorkloadContainerBySlug(ctx context.Context, slug string) (routing.WorkloadContainer, error) {
	return scanWorkloadContainer(s.queryRow(ctx, `select `+workloadContainerColumns+` from workload_containers where slug = ?`, slug))
}

// WorkloadContainers lists every definition ordered by id.
func (s *SQLStore) WorkloadContainers(ctx context.Context) ([]routing.WorkloadContainer, error) {
	return s.listWorkloadContainers(ctx, ``)
}

// WorkloadContainersByServer lists a server's definitions ordered by id.
func (s *SQLStore) WorkloadContainersByServer(ctx context.Context, serverID string) ([]routing.WorkloadContainer, error) {
	return s.listWorkloadContainers(ctx, ` where server_id = ?`, serverID)
}

func (s *SQLStore) listWorkloadContainers(ctx context.Context, where string, args ...any) ([]routing.WorkloadContainer, error) {
	rows, err := s.query(ctx, `select `+workloadContainerColumns+` from workload_containers`+where+` order by id`, args...)
	if err != nil {
		return nil, fmt.Errorf("list workload containers: %w", err)
	}
	defer rows.Close()
	out := make([]routing.WorkloadContainer, 0)
	for rows.Next() {
		c, err := scanWorkloadContainer(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list workload containers: %w", err)
	}
	return out, nil
}

func scanWorkloadContainer(row rowScanner) (routing.WorkloadContainer, error) {
	var c routing.WorkloadContainer
	var port, cpu sql.NullInt64
	var health, registry sql.NullString
	var args, env, volumes string
	err := row.Scan(&c.ID, &c.Slug, &c.Name, &c.ServerID, &c.Image, &port, &health, &args, &env, &c.MemoryMB, &cpu,
		&c.Mode, &c.IdleTimeoutSeconds, &c.StartupTimeoutSeconds, &c.AdminState, &registry, &c.CreatedBy,
		&c.CreatedAt, &c.UpdatedAt, &c.WorkloadType, &volumes, &c.Isolation, &c.ImageAutoUpdate)
	if errors.Is(err, sql.ErrNoRows) {
		return routing.WorkloadContainer{}, ErrNotFound
	}
	if err != nil {
		return routing.WorkloadContainer{}, fmt.Errorf("scan workload container: %w", err)
	}
	if port.Valid {
		v := int(port.Int64)
		c.Port = &v
	}
	if cpu.Valid {
		v := int(cpu.Int64)
		c.CPUMillis = &v
	}
	c.HealthPath, c.RegistryAuth = health.String, registry.String
	if err := json.Unmarshal([]byte(args), &c.Args); err != nil {
		return routing.WorkloadContainer{}, fmt.Errorf("decode container args: %w", err)
	}
	if err := json.Unmarshal([]byte(env), &c.Env); err != nil {
		return routing.WorkloadContainer{}, fmt.Errorf("decode container env: %w", err)
	}
	if err := json.Unmarshal([]byte(volumes), &c.Volumes); err != nil {
		return routing.WorkloadContainer{}, fmt.Errorf("decode container volumes: %w", err)
	}
	c.Volumes = routing.CopyWorkloadVolumes(c.Volumes)
	if c.Args == nil {
		c.Args = []string{}
	}
	if c.Env == nil {
		c.Env = map[string]string{}
	}
	c.CreatedAt, c.UpdatedAt = c.CreatedAt.UTC(), c.UpdatedAt.UTC()
	return c, nil
}

// WorkloadContainerSecrets lists the sealed secrets ordered by name.
func (s *SQLStore) WorkloadContainerSecrets(ctx context.Context, id string) ([]routing.WorkloadContainerSecret, error) {
	rows, err := s.query(ctx, `select name, value from workload_container_secrets where container_id = ? order by name`, id)
	if err != nil {
		return nil, fmt.Errorf("list workload container secrets: %w", err)
	}
	defer rows.Close()
	out := make([]routing.WorkloadContainerSecret, 0)
	for rows.Next() {
		var sec routing.WorkloadContainerSecret
		if err := rows.Scan(&sec.Name, &sec.Value); err != nil {
			return nil, fmt.Errorf("scan workload container secret: %w", err)
		}
		out = append(out, sec)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list workload container secrets: %w", err)
	}
	return out, nil
}

// ReplaceWorkloadContainerSecrets deletes the cleared names, then upserts the
// set, in one transaction. An unknown container is ErrNotFound.
func (s *SQLStore) ReplaceWorkloadContainerSecrets(ctx context.Context, id string, set map[string]string, clearNames []string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("replace workload container secrets tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var found string
	err = tx.QueryRowContext(ctx, s.dl.rebind(`select id from workload_containers where id = ?`), id).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("check workload container: %w", err)
	}
	for _, name := range clearNames {
		if _, err := tx.ExecContext(ctx, s.dl.rebind(`delete from workload_container_secrets where container_id = ? and name = ?`), id, name); err != nil {
			return fmt.Errorf("clear workload container secret: %w", err)
		}
	}
	for name, value := range set {
		if _, err := tx.ExecContext(ctx, s.dl.rebind(`insert into workload_container_secrets (container_id, name, value)
			values (?, ?, ?)
			on conflict (container_id, name) do update set value = excluded.value`), id, name, value); err != nil {
			return fmt.Errorf("set workload container secret: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit workload container secrets: %w", err)
	}
	return nil
}

// SetResourceGroupContainer links the container into the group, idempotent on
// the unique pair. An unknown group or container is ErrNotFound (FK).
func (s *SQLStore) SetResourceGroupContainer(ctx context.Context, rgID, containerID string) error {
	_, err := s.exec(ctx, `insert into resource_group_containers (resource_group_id, container_id, created_at)
		values (?, ?, ?) on conflict (resource_group_id, container_id) do nothing`,
		rgID, containerID, time.Now().UTC())
	if err != nil {
		if s.dl.isForeignKeyViolation(err) {
			return ErrNotFound
		}
		return fmt.Errorf("set resource group container: %w", err)
	}
	return nil
}

// RemoveResourceGroupContainer unlinks; a no-op when not linked.
func (s *SQLStore) RemoveResourceGroupContainer(ctx context.Context, rgID, containerID string) error {
	if _, err := s.exec(ctx, `delete from resource_group_containers where resource_group_id = ? and container_id = ?`, rgID, containerID); err != nil {
		return fmt.Errorf("remove resource group container: %w", err)
	}
	return nil
}

// ResourceGroupContainers lists the linked container ids ordered by link time
// then id. Always non-nil.
func (s *SQLStore) ResourceGroupContainers(ctx context.Context, rgID string) ([]string, error) {
	return s.queryStrings(ctx, `select container_id from resource_group_containers where resource_group_id = ? order by created_at, container_id`, "list resource group containers", rgID)
}

// ResourceGroupsByContainer lists the groups the container is linked into,
// ordered by id.
func (s *SQLStore) ResourceGroupsByContainer(ctx context.Context, containerID string) ([]routing.ResourceGroup, error) {
	rows, err := s.query(ctx, `
		select distinct rg.id, rg.name, rg.system_group_id, rg.status, rg.created_at, rg.updated_at
		from resource_groups rg
		join resource_group_containers c on c.resource_group_id = rg.id
		where c.container_id = ?
		order by rg.id`, containerID)
	if err != nil {
		return nil, fmt.Errorf("resource groups by container: %w", err)
	}
	defer rows.Close()
	return scanResourceGroups(rows)
}

// ContainerIDsInResourceGroups returns the distinct container ids linked into
// any of rgIDs, sorted. Always non-nil.
func (s *SQLStore) ContainerIDsInResourceGroups(ctx context.Context, rgIDs []string) ([]string, error) {
	if len(rgIDs) == 0 {
		return []string{}, nil
	}
	args := make([]any, len(rgIDs))
	for i, id := range rgIDs {
		args[i] = id
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(rgIDs)), ",")
	return s.queryStrings(ctx, `select distinct container_id from resource_group_containers where resource_group_id in (`+placeholders+`) order by container_id`, "list container ids in resource groups", args...)
}

func (s *SQLStore) queryStrings(ctx context.Context, query, what string, args ...any) ([]string, error) {
	rows, err := s.query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	defer rows.Close()
	out := make([]string, 0)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("%s: %w", what, err)
		}
		out = append(out, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	return out, nil
}

// SetServerWorkloadRouter writes only the router port and sealed token. An
// unknown server is ErrNotFound.
func (s *SQLStore) SetServerWorkloadRouter(ctx context.Context, serverID string, port int, sealedToken string) error {
	res, err := s.exec(ctx, `update ai_servers set workload_router_port = ?, workload_router_token = ? where id = ?`, port, sealedToken, serverID)
	if err != nil {
		return fmt.Errorf("set server workload router: %w", err)
	}
	return requireAffected(res)
}

// SetServerUserAgentsAllowed writes only the user_agents_allowed opt-in. An
// unknown server is ErrNotFound.
func (s *SQLStore) SetServerUserAgentsAllowed(ctx context.Context, serverID string, allowed bool) error {
	res, err := s.exec(ctx, `update ai_servers set user_agents_allowed = ? where id = ?`, allowed, serverID)
	if err != nil {
		return fmt.Errorf("set server user agents allowed: %w", err)
	}
	return requireAffected(res)
}

// SetServerWorkloadIsolation writes only the workload_isolation policy. An
// unknown server is ErrNotFound.
func (s *SQLStore) SetServerWorkloadIsolation(ctx context.Context, serverID, isolation string) error {
	res, err := s.exec(ctx, `update ai_servers set workload_isolation = ? where id = ?`,
		routing.NormalizeWorkloadIsolation(isolation), serverID)
	if err != nil {
		return fmt.Errorf("set server workload isolation: %w", err)
	}
	return requireAffected(res)
}

// SetServerStorageWorkloadImages writes only the storage_workload_images
// mark. An unknown server is ErrNotFound.
func (s *SQLStore) SetServerStorageWorkloadImages(ctx context.Context, serverID string, enabled bool) error {
	res, err := s.exec(ctx, `update ai_servers set storage_workload_images = ? where id = ?`, enabled, serverID)
	if err != nil {
		return fmt.Errorf("set server storage workload images: %w", err)
	}
	return requireAffected(res)
}
