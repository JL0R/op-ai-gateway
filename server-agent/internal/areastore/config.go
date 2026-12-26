// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areastore

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"op-ai-server-agent/internal/transfer"
	"time"
)

// Limits of the listener routes. The store enforces its own bounds on top
// (MaxChunkSize and friends).
const (
	// MaxBatchBytes bounds a batch-put body and a batch-get answer.
	MaxBatchBytes = 32 << 20
	// MaxAppendBytes bounds a journal append body.
	MaxAppendBytes = 16 << 20
	// MaxIDs bounds the ids of a missing, batch-get or delete request.
	MaxIDs = 1024
	// maxSmallBody bounds the small JSON bodies of the other routes.
	maxSmallBody = 256 << 10
	// maxCompactBody bounds a compact request (its drop list).
	maxCompactBody = 16 << 20
	// DefaultHeartbeat is the interval of the subscribe stream's heartbeat.
	DefaultHeartbeat = 15 * time.Second

	// frameHeader is the size of a batch frame's length prefix.
	frameHeader = 4
	idLen       = 64
)

// bodyIdleTimeout cuts a request body that stops flowing; it is re-armed on
// every read (a variable so tests can shorten it).
var bodyIdleTimeout = 60 * time.Second

// Access levels of a key; admin includes rw includes ro.
const (
	accessRO    = 1
	accessRW    = 2
	accessAdmin = 3
)

// Error codes of the area routes.
const (
	codeUnauthorized      = "area.unauthorized"
	codeForbidden         = "area.forbidden"
	codeInvalidRequest    = "area.invalid_request"
	codeTooLarge          = "area.too_large"
	codeQuotaExceeded     = "area.quota_exceeded"
	codeNoSpace           = "area.no_space"
	codeConflict          = "area.conflict"
	codeJournalTruncated  = "area.journal_truncated"
	codeCheckpointMissing = "area.checkpoint_not_found"
	codeChunkNotFound     = "area.chunk_not_found"
	codeNoCheckpoint      = "area.no_checkpoint"
	codeDropHead          = "area.drop_head"
	codeCorrupt           = "area.corrupt"
	codeUnavailable       = "area.unavailable"
	codeInternal          = "area.internal"
	codePurged            = "area.purged"
	codeNotFound          = "area.not_found"
	codeMethodNotAllowed  = "area.method_not_allowed"
	codeTimeout           = "area.timeout"
	codeLeased            = "area.leased"
	codeFenced            = "area.fenced"
	codeSnapshotLimit     = "area.snapshot_limit"
	codeNotExclusive      = "area.not_exclusive"
	codeMarksChanged      = "area.marks_changed"
)

var statusByCode = map[string]int{
	codeUnauthorized:      http.StatusUnauthorized,
	codeForbidden:         http.StatusForbidden,
	codeInvalidRequest:    http.StatusBadRequest,
	codeTooLarge:          http.StatusRequestEntityTooLarge,
	codeQuotaExceeded:     http.StatusInsufficientStorage,
	codeNoSpace:           http.StatusInsufficientStorage,
	codeConflict:          http.StatusConflict,
	codeJournalTruncated:  http.StatusGone,
	codeCheckpointMissing: http.StatusNotFound,
	codeChunkNotFound:     http.StatusNotFound,
	codeNoCheckpoint:      http.StatusConflict,
	codeDropHead:          http.StatusConflict,
	codeCorrupt:           http.StatusInternalServerError,
	codeUnavailable:       http.StatusServiceUnavailable,
	codeInternal:          http.StatusInternalServerError,
	codePurged:            http.StatusGone,
	codeNotFound:          http.StatusNotFound,
	codeMethodNotAllowed:  http.StatusMethodNotAllowed,
	codeTimeout:           http.StatusRequestTimeout,
	codeLeased:            http.StatusConflict,
	codeFenced:            http.StatusConflict,
	codeSnapshotLimit:     http.StatusConflict,
	codeNotExclusive:      http.StatusConflict,
	codeMarksChanged:      http.StatusConflict,
}

// keyGrant is one key of an area: the SHA-256 of its secret and its access.
type keyGrant struct {
	sum    [sha256.Size]byte
	access int
}

// areaGrant is one granted area. A grant map is immutable once published.
type areaGrant struct {
	quota int64
	keys  []keyGrant
	// exclusive areas fence every append with the lease's epoch.
	exclusive bool
}

func accessLevel(s string) int {
	switch s {
	case "admin":
		return accessAdmin
	case "rw":
		return accessRW
	case "ro":
		return accessRO
	}
	return 0
}

// buildGrants turns the document's areas into a grant map. An area with an
// invalid id, and a key with a malformed digest or an unknown access, is
// ignored.
func buildGrants(areas []transfer.AreaGrant) map[string]*areaGrant {
	out := make(map[string]*areaGrant, len(areas))
	for _, a := range areas {
		if !ValidAreaID(a.AreaID) {
			continue
		}
		g := &areaGrant{quota: max(a.QuotaBytes, 0), exclusive: a.Exclusive}
		for _, k := range a.Keys {
			level := accessLevel(k.Access)
			var kg keyGrant
			raw, err := hex.DecodeString(k.SecretSHA256)
			if level == 0 || err != nil || len(raw) != sha256.Size || k.SecretSHA256 != hex.EncodeToString(raw) {
				continue
			}
			copy(kg.sum[:], raw)
			kg.access = level
			g.keys = append(g.keys, kg)
		}
		out[a.AreaID] = g
	}
	return out
}
