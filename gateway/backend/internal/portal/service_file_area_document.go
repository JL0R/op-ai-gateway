// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"errors"
	"log/slog"
	"op-ai-gateway/internal/storeerr"
	"sort"
)

// AgentFeatureAreaStore is the feature an agent declares when it stores encrypted
// file areas (a storage_areas_dir configured). The areas section is only
// delivered to, and the area report only meaningful from, such an agent.
const AgentFeatureAreaStore = "area_store"

// AgentFeatureAreaExclusive is the feature a storage ServerAgent declares
// with area_store when its store takes exclusive areas: the grant's
// exclusive flag, leases with fencing epochs, snapshot marks and the lease
// break (ServerAgent 0.41.0). An area_store agent without it ignores the
// flag, so volumes and state areas are placed only where it is declared.
const AgentFeatureAreaExclusive = "area_exclusive"

// AgentAreaGrantDTO is one area of a storage server in the transfer document. It
// mirrors the agent's transfer.AreaGrant byte for byte. Exclusive is set for an
// area of mode exclusive: the storage server then fences every append with the
// epoch of the area's lease.
type AgentAreaGrantDTO struct {
	AreaID     string            `json:"area_id"`
	QuotaBytes int64             `json:"quota_bytes"`
	Keys       []AgentAreaKeyDTO `json:"keys"`
	Exclusive  bool              `json:"exclusive,omitempty"`
}

// AgentAreaKeyDTO is one access key of an area: the SHA-256 of its secret and the
// access it grants. It mirrors transfer.AreaKey.
type AgentAreaKeyDTO struct {
	SecretSHA256 string `json:"secret_sha256"`
	Access       string `json:"access"`
}

// AgentAreaReportDTO is one area's upward state, mirroring transfer.AreaReport.
type AgentAreaReportDTO struct {
	AreaID                 string `json:"area_id"`
	StoredBytes            int64  `json:"stored_bytes"`
	ChunkCount             int64  `json:"chunk_count"`
	HeadSeq                uint64 `json:"head_seq"`
	OldestSeq              uint64 `json:"oldest_seq"`
	CheckpointSeq          uint64 `json:"checkpoint_seq"`
	EntriesSinceCheckpoint int64  `json:"entries_since_checkpoint"`
	Error                  string `json:"error,omitempty"`
}

// areaGrants builds the areas section of serverID's storage section: every area on
// the server, soft-deleted ones included so a purge can still authenticate, with the
// SHA-256 and access of every secret of the area -- the gateway's own and each agent
// session's (agent_session:<id>, minted by AgentSessionAreas and removed by
// RevokeAgentSessionAreas), never a secret itself. It is empty while the files module
// is off or the agent does not declare area_store.
func (s *Service) areaGrants(ctx context.Context, serverID string) ([]AgentAreaGrantDTO, error) {
	if s.fileAreas == nil || !s.agentHas(serverID, AgentFeatureAreaStore) {
		return nil, nil
	}
	if err := s.RequireFilesModule(ctx); err != nil {
		if errors.Is(err, ErrFilesModuleDisabled) || errors.Is(err, ErrStorageModuleDisabled) {
			return nil, nil
		}
		return nil, err
	}
	areas, err := s.fileAreas.FileAreasOnServer(ctx, serverID)
	if err != nil {
		return nil, err
	}
	out := make([]AgentAreaGrantDTO, 0, len(areas))
	for _, a := range areas {
		secrets, err := s.fileAreas.FileAreaSecrets(ctx, a.ID)
		if err != nil {
			return nil, err
		}
		keys := make([]AgentAreaKeyDTO, 0, len(secrets))
		for _, sec := range secrets {
			keys = append(keys, AgentAreaKeyDTO{SecretSHA256: sec.SecretSHA256, Access: sec.Access})
		}
		sort.Slice(keys, func(i, j int) bool { return keys[i].SecretSHA256 < keys[j].SecretSHA256 })
		out = append(out, AgentAreaGrantDTO{AreaID: a.ID, QuotaBytes: a.QuotaBytes, Keys: keys, Exclusive: a.Mode == AreaModeExclusive})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].AreaID < out[j].AreaID })
	return out, nil
}

// recordAreaReports stores the usage each reported area carries. An area the
// gateway does not know, or that lives on another server, and an area that
// reported an error are skipped. An absent list is empty.
func (s *Service) recordAreaReports(ctx context.Context, serverID string, reports []AgentAreaReportDTO) error {
	if s.fileAreas == nil || len(reports) == 0 {
		return nil
	}
	now := s.clock().UTC()
	var firstErr error
	for _, r := range reports {
		area, err := s.fileAreas.FileAreaByID(ctx, r.AreaID)
		if errors.Is(err, storeerr.ErrNotFound) || (err == nil && area.StorageServerID != serverID) {
			continue
		}
		if err == nil && r.Error != "" {
			slog.Warn("file area report: area reported an error", "server_id", serverID, "area_id", r.AreaID, "code", r.Error)
			continue
		}
		if err == nil {
			err = s.fileAreas.RecordFileAreaUsage(ctx, r.AreaID, r.StoredBytes, r.HeadSeq, r.EntriesSinceCheckpoint, now)
		}
		if err != nil && !errors.Is(err, storeerr.ErrNotFound) && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}
