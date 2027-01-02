// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// FileArea is one encrypted file area: its owner and scope, the storage server
// that holds the ciphertext, quota and last reported usage, and the area DEK
// sealed with the capture cipher. The DEK never appears here in clear.
type FileArea struct {
	ID                     string
	Name                   string
	OwnerKind              string
	OwnerID                string
	Scope                  string
	ScopeRef               string
	StorageServerID        string
	Mode                   string
	QuotaBytes             int64
	UsedBytes              int64
	HeadSeq                uint64
	EntriesSinceCheckpoint int64
	UsageAt                *time.Time
	DEKSealed              string
	KeyVersion             int
	CreatedAt              time.Time
	UpdatedAt              time.Time
	DeletedAt              *time.Time
	LastCompactedAt        *time.Time
	// The area's retention in seconds (migration 167); nil means the
	// default of each band.
	RetentionAllSeconds    *int64
	RetentionHourlySeconds *int64
	RetentionDailySeconds  *int64
}

// FileAreaSecret is one principal's bearer secret for an area. The secret is
// stored sealed; the storage server only ever sees SecretSHA256.
type FileAreaSecret struct {
	AreaID       string
	Principal    string
	Access       string
	SecretSealed string
	SecretSHA256 string
	CreatedAt    time.Time
}

const fileAreaColumns = `id, name, owner_kind, owner_id, scope, scope_ref, storage_server_id, mode,
	quota_bytes, used_bytes, head_seq, entries_since_checkpoint, usage_at, dek_sealed, key_version,
	created_at, updated_at, deleted_at, last_compacted_at,
	retention_all_seconds, retention_hourly_seconds, retention_daily_seconds`

// CreateFileArea inserts an area and its first secret in one transaction. A
// live area already held by the same owner/scope/ref (or a reused id) is
// ErrConflict; an unknown storage server is ErrNotFound.
func (s *SQLStore) CreateFileArea(ctx context.Context, area FileArea, secret FileAreaSecret) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("create file area: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	_, err = s.execOn(ctx, tx, `
		insert into file_areas (`+fileAreaColumns+`)
		values (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		area.ID, area.Name, area.OwnerKind, area.OwnerID, area.Scope, area.ScopeRef, area.StorageServerID, area.Mode,
		area.QuotaBytes, area.UsedBytes, int64(area.HeadSeq), area.EntriesSinceCheckpoint, area.UsageAt, area.DEKSealed, area.KeyVersion,
		area.CreatedAt, area.UpdatedAt, area.DeletedAt, area.LastCompactedAt,
		area.RetentionAllSeconds, area.RetentionHourlySeconds, area.RetentionDailySeconds,
	)
	if err != nil {
		return s.mapFileAreaWriteError(err, "create file area")
	}
	_, err = s.execOn(ctx, tx, `
		insert into file_area_secrets (area_id, principal, access, secret_sealed, secret_sha256, created_at)
		values (?, ?, ?, ?, ?, ?)`,
		area.ID, secret.Principal, secret.Access, secret.SecretSealed, secret.SecretSHA256, secret.CreatedAt,
	)
	if err != nil {
		return s.mapFileAreaWriteError(err, "create file area secret")
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("create file area: %w", err)
	}
	return nil
}

// mapFileAreaWriteError classifies an insert error; the foreign-key check comes
// first because SQLite's FK text also matches the unique-violation substring.
func (s *SQLStore) mapFileAreaWriteError(err error, what string) error {
	if s.dl.isForeignKeyViolation(err) {
		return ErrNotFound
	}
	if s.dl.isUniqueViolation(err) {
		return ErrConflict
	}
	return fmt.Errorf("%s: %w", what, err)
}

// FileAreaByID returns an area by id, soft-deleted or not.
func (s *SQLStore) FileAreaByID(ctx context.Context, id string) (FileArea, error) {
	return scanFileArea(s.queryRow(ctx, `select `+fileAreaColumns+` from file_areas where id = ?`, id))
}

// LiveFileAreaFor returns the live (not soft-deleted) area of an owner/scope/ref.
func (s *SQLStore) LiveFileAreaFor(ctx context.Context, ownerKind, ownerID, scope, scopeRef string) (FileArea, error) {
	return scanFileArea(s.queryRow(ctx, `
		select `+fileAreaColumns+` from file_areas
		where owner_kind = ? and owner_id = ? and scope = ? and scope_ref = ? and deleted_at is null`,
		ownerKind, ownerID, scope, scopeRef))
}

// FileAreasByOwner lists the live areas of an owner.
func (s *SQLStore) FileAreasByOwner(ctx context.Context, ownerKind, ownerID string) ([]FileArea, error) {
	return s.fileAreas(ctx, `select `+fileAreaColumns+` from file_areas
		where owner_kind = ? and owner_id = ? and deleted_at is null order by created_at, id`, ownerKind, ownerID)
}

// FileAreasByOwnerTree lists the live areas of ownerID and of the owners
// below it ("<ownerID>/<anything>"): a workload container's own volume
// areas and its users'. The prefix is compared by length, never as a LIKE
// pattern (ids hold underscores).
func (s *SQLStore) FileAreasByOwnerTree(ctx context.Context, ownerKind, ownerID string) ([]FileArea, error) {
	prefix := ownerID + "/"
	return s.fileAreas(ctx, `select `+fileAreaColumns+` from file_areas
		where owner_kind = ? and (owner_id = ? or substr(owner_id, 1, ?) = ?) and deleted_at is null order by created_at, id`,
		ownerKind, ownerID, len(prefix), prefix)
}

// FileAreasByOwnerKind lists the live areas of every owner of ownerKind (the
// workload document reads all volume areas with one query).
func (s *SQLStore) FileAreasByOwnerKind(ctx context.Context, ownerKind string) ([]FileArea, error) {
	return s.fileAreas(ctx, `select `+fileAreaColumns+` from file_areas
		where owner_kind = ? and deleted_at is null order by created_at, id`, ownerKind)
}

// FileAreasOnServer lists every area on a storage server, soft-deleted ones included.
func (s *SQLStore) FileAreasOnServer(ctx context.Context, serverID string) ([]FileArea, error) {
	return s.fileAreas(ctx, `select `+fileAreaColumns+` from file_areas
		where storage_server_id = ? order by created_at, id`, serverID)
}

// AllFileAreas lists every area, soft-deleted ones included.
func (s *SQLStore) AllFileAreas(ctx context.Context) ([]FileArea, error) {
	return s.fileAreas(ctx, `select `+fileAreaColumns+` from file_areas order by created_at, id`)
}

func (s *SQLStore) fileAreas(ctx context.Context, q string, args ...any) ([]FileArea, error) {
	rows, err := s.query(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("list file areas: %w", err)
	}
	defer rows.Close()
	out := []FileArea{}
	for rows.Next() {
		area, err := scanFileArea(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, area)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list file areas: %w", err)
	}
	return out, nil
}

func scanFileArea(row rowScanner) (FileArea, error) {
	var a FileArea
	var headSeq int64
	var usageAt, deletedAt, compactedAt sql.NullTime
	var keepAll, keepHourly, keepDaily sql.NullInt64
	err := row.Scan(&a.ID, &a.Name, &a.OwnerKind, &a.OwnerID, &a.Scope, &a.ScopeRef, &a.StorageServerID, &a.Mode,
		&a.QuotaBytes, &a.UsedBytes, &headSeq, &a.EntriesSinceCheckpoint, &usageAt, &a.DEKSealed, &a.KeyVersion,
		&a.CreatedAt, &a.UpdatedAt, &deletedAt, &compactedAt, &keepAll, &keepHourly, &keepDaily)
	if err == sql.ErrNoRows {
		return FileArea{}, ErrNotFound
	}
	if err != nil {
		return FileArea{}, fmt.Errorf("scan file area: %w", err)
	}
	a.HeadSeq = uint64(headSeq)
	a.CreatedAt, a.UpdatedAt = a.CreatedAt.UTC(), a.UpdatedAt.UTC()
	a.UsageAt, a.DeletedAt, a.LastCompactedAt = nullTimeUTC(usageAt), nullTimeUTC(deletedAt), nullTimeUTC(compactedAt)
	a.RetentionAllSeconds, a.RetentionHourlySeconds, a.RetentionDailySeconds = nullInt64Ptr(keepAll), nullInt64Ptr(keepHourly), nullInt64Ptr(keepDaily)
	return a, nil
}

func nullInt64Ptr(v sql.NullInt64) *int64 {
	if !v.Valid {
		return nil
	}
	n := v.Int64
	return &n
}

func nullTimeUTC(t sql.NullTime) *time.Time {
	if !t.Valid {
		return nil
	}
	v := t.Time.UTC()
	return &v
}

func (s *SQLStore) updateFileArea(ctx context.Context, what, q string, args ...any) error {
	res, err := s.exec(ctx, q, args...)
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	return requireAffected(res)
}

// UpdateFileAreaQuota sets an area's quota (0 = unlimited).
func (s *SQLStore) UpdateFileAreaQuota(ctx context.Context, id string, quota int64) error {
	return s.updateFileArea(ctx, "update file area quota",
		`update file_areas set quota_bytes = ?, updated_at = ? where id = ?`, quota, time.Now().UTC(), id)
}

// FileAreaSettings is an admin change of an area's settings; a nil field is
// left unchanged.
type FileAreaSettings struct {
	QuotaBytes *int64
	// Retention, when set, replaces the three retention bands.
	Retention *FileAreaRetentionBands
	// Expect, when set, is the quota and bands the change was computed
	// from: once they changed (a concurrent change), nothing is stored and
	// the update is ErrConflict.
	Expect *FileAreaSettingsState
}

// FileAreaSettingsState is an area's quota and retention bands.
type FileAreaSettingsState struct {
	QuotaBytes int64
	Retention  FileAreaRetentionBands
}

// FileAreaSettingsOf returns the settings state of a.
func FileAreaSettingsOf(a FileArea) FileAreaSettingsState {
	return FileAreaSettingsState{QuotaBytes: a.QuotaBytes, Retention: FileAreaRetentionBands{
		AllSeconds: a.RetentionAllSeconds, HourlySeconds: a.RetentionHourlySeconds, DailySeconds: a.RetentionDailySeconds,
	}}
}

// noBand stands in for a NULL (default) retention band in a comparison:
// bands are never negative.
const noBand int64 = -1

func bandOrNone(v *int64) int64 {
	if v == nil {
		return noBand
	}
	return *v
}

// FileAreaRetentionBands are an area's retention bands in seconds; a nil
// band is its default.
type FileAreaRetentionBands struct {
	AllSeconds, HourlySeconds, DailySeconds *int64
}

// UpdateFileAreaSettings applies an admin change of an area's quota and/or
// retention in one statement: either all of it is stored or none.
func (s *SQLStore) UpdateFileAreaSettings(ctx context.Context, id string, c FileAreaSettings) error {
	q, args := "update file_areas set ", []any{}
	if c.QuotaBytes != nil {
		q += "quota_bytes = ?, "
		args = append(args, *c.QuotaBytes)
	}
	if r := c.Retention; r != nil {
		q += "retention_all_seconds = ?, retention_hourly_seconds = ?, retention_daily_seconds = ?, "
		args = append(args, r.AllSeconds, r.HourlySeconds, r.DailySeconds)
	}
	q += "updated_at = ? where id = ?"
	args = append(args, time.Now().UTC(), id)
	if e := c.Expect; e != nil {
		q += ` and quota_bytes = ? and coalesce(retention_all_seconds, ?) = ?
			and coalesce(retention_hourly_seconds, ?) = ? and coalesce(retention_daily_seconds, ?) = ?`
		args = append(args, e.QuotaBytes,
			noBand, bandOrNone(e.Retention.AllSeconds), noBand, bandOrNone(e.Retention.HourlySeconds),
			noBand, bandOrNone(e.Retention.DailySeconds))
	}
	err := s.updateFileArea(ctx, "update file area settings", q, args...)
	if errors.Is(err, ErrNotFound) && c.Expect != nil {
		// No row matched: the area is gone, or its settings changed.
		if _, ferr := s.FileAreaByID(ctx, id); ferr == nil {
			return ErrConflict
		}
	}
	return err
}

// RecordFileAreaUsage stores the usage a storage server last reported.
func (s *SQLStore) RecordFileAreaUsage(ctx context.Context, id string, used int64, headSeq uint64, sinceCheckpoint int64, at time.Time) error {
	return s.updateFileArea(ctx, "record file area usage", `
		update file_areas set used_bytes = ?, head_seq = ?, entries_since_checkpoint = ?, usage_at = ? where id = ?`,
		used, int64(headSeq), sinceCheckpoint, at, id)
}

// MarkFileAreaCompacted records the time of the area's last compaction.
func (s *SQLStore) MarkFileAreaCompacted(ctx context.Context, id string, at time.Time) error {
	return s.updateFileArea(ctx, "mark file area compacted",
		`update file_areas set last_compacted_at = ? where id = ?`, at, id)
}

// SoftDeleteFileArea hides an area from its owner's live set. Repeating it
// keeps the first deletion time.
func (s *SQLStore) SoftDeleteFileArea(ctx context.Context, id string, at time.Time) error {
	return s.updateFileArea(ctx, "soft delete file area",
		`update file_areas set deleted_at = coalesce(deleted_at, ?), updated_at = ? where id = ?`, at, at, id)
}

// SoftDeleteFileAreaOwnedBy soft-deletes area id only while it is live and
// still owned by ownerKind/ownerID, in one conditional update. It reports
// whether it deleted a row: false, nil when the area is gone, already deleted
// or was handed over to another owner meanwhile (ReassignLiveFileAreaOwner),
// so a caller deciding on an earlier read never deletes another owner's area.
func (s *SQLStore) SoftDeleteFileAreaOwnedBy(ctx context.Context, id, ownerKind, ownerID string, at time.Time) (bool, error) {
	res, err := s.exec(ctx, `
		update file_areas set deleted_at = ?, updated_at = ?
		where id = ? and owner_kind = ? and owner_id = ? and deleted_at is null`,
		at, at, id, ownerKind, ownerID)
	if err != nil {
		return false, fmt.Errorf("soft delete owned file area: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("soft delete owned file area: %w", err)
	}
	return n > 0, nil
}

// ReassignLiveFileAreaOwner hands the live area of ownerKind/fromOwnerID/scope/
// scopeRef over to toOwnerID in one conditional update. It reports whether a
// row moved (false, nil when none matched, so repeating it is harmless); a
// toOwnerID that already owns a live area of that kind and scope is
// ErrConflict.
func (s *SQLStore) ReassignLiveFileAreaOwner(ctx context.Context, ownerKind, fromOwnerID, toOwnerID, scope, scopeRef string) (bool, error) {
	res, err := s.exec(ctx, `
		update file_areas set owner_id = ?
		where owner_kind = ? and owner_id = ? and scope = ? and scope_ref = ? and deleted_at is null`,
		toOwnerID, ownerKind, fromOwnerID, scope, scopeRef)
	if err != nil {
		return false, s.mapFileAreaWriteError(err, "reassign file area owner")
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("reassign file area owner: %w", err)
	}
	return n > 0, nil
}

// DeleteFileArea removes an area row for good; its secrets cascade.
func (s *SQLStore) DeleteFileArea(ctx context.Context, id string) error {
	return s.updateFileArea(ctx, "delete file area", `delete from file_areas where id = ?`, id)
}

// FileAreaSecrets lists an area's secrets by principal. An area without
// secrets reads as an empty (non-nil) slice.
func (s *SQLStore) FileAreaSecrets(ctx context.Context, areaID string) ([]FileAreaSecret, error) {
	rows, err := s.query(ctx, `
		select area_id, principal, access, secret_sealed, secret_sha256, created_at
		from file_area_secrets where area_id = ? order by principal`, areaID)
	if err != nil {
		return nil, fmt.Errorf("list file area secrets: %w", err)
	}
	defer rows.Close()
	out := []FileAreaSecret{}
	for rows.Next() {
		var v FileAreaSecret
		if err := rows.Scan(&v.AreaID, &v.Principal, &v.Access, &v.SecretSealed, &v.SecretSHA256, &v.CreatedAt); err != nil {
			return nil, fmt.Errorf("scan file area secret: %w", err)
		}
		v.CreatedAt = v.CreatedAt.UTC()
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list file area secrets: %w", err)
	}
	return out, nil
}

// PutFileAreaSecret stores sec as its principal's secret of sec.AreaID,
// replacing the principal's previous one (access, sealed secret, hash and
// time). An unknown area is ErrNotFound.
func (s *SQLStore) PutFileAreaSecret(ctx context.Context, sec FileAreaSecret) error {
	_, err := s.exec(ctx, `
		insert into file_area_secrets (area_id, principal, access, secret_sealed, secret_sha256, created_at)
		values (?, ?, ?, ?, ?, ?)
		on conflict (area_id, principal) do update set access = excluded.access,
			secret_sealed = excluded.secret_sealed, secret_sha256 = excluded.secret_sha256, created_at = excluded.created_at`,
		sec.AreaID, sec.Principal, sec.Access, sec.SecretSealed, sec.SecretSHA256, sec.CreatedAt,
	)
	if err != nil {
		return s.mapFileAreaWriteError(err, "put file area secret")
	}
	return nil
}

// FileAreaSecretPrincipals returns the distinct principals that hold a secret
// and start with prefix, sorted (empty, not nil, when none do).
func (s *SQLStore) FileAreaSecretPrincipals(ctx context.Context, prefix string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, s.dl.rebind(`select distinct principal from file_area_secrets
		where substr(principal, 1, ?) = ? order by principal`), len(prefix), prefix)
	if err != nil {
		return nil, fmt.Errorf("file area secret principals: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := []string{}
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, fmt.Errorf("file area secret principals: %w", err)
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("file area secret principals: %w", err)
	}
	return out, nil
}

// DeleteFileAreaSecretsByPrincipal removes every secret of principal and
// returns the ids of the areas that held one, sorted (empty, not nil, when
// none did).
func (s *SQLStore) DeleteFileAreaSecretsByPrincipal(ctx context.Context, principal string) ([]string, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("delete file area secrets: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx, s.dl.rebind(`select area_id from file_area_secrets where principal = ? order by area_id`), principal)
	if err != nil {
		return nil, fmt.Errorf("delete file area secrets: %w", err)
	}
	ids := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("delete file area secrets: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, fmt.Errorf("delete file area secrets: %w", err)
	}
	_ = rows.Close()
	if len(ids) == 0 {
		return ids, nil
	}
	if _, err := s.execOn(ctx, tx, `delete from file_area_secrets where principal = ?`, principal); err != nil {
		return nil, fmt.Errorf("delete file area secrets: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("delete file area secrets: %w", err)
	}
	return ids, nil
}
