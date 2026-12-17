// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mirror

import (
	"op-ai-server-agent/internal/fsx"
	"op-ai-server-agent/internal/mirror/store"
	"slices"
)

// logSentinels are the mirror's and its store's errors whose own text names
// no path; a wrapping sentinel comes before the one it wraps, so the more
// specific text wins.
var logSentinels = []error{
	ErrMetaTooLarge, ErrUnverifiedMismatch,
	ErrOffline, ErrHostNotAllowed, ErrUpstream, ErrMissOffline, ErrNoUpstream, ErrIntegrityUnknown,
	store.ErrSpaceExhausted, store.ErrIntegrity, store.ErrNotFound, store.ErrKeyHeld,
}

// PathFree is err for a log line of the mirror and its adapters. Log lines
// may leave the host, so it never carries a file path: not the store path a
// *fs.PathError names and not one a wrapper added. It is fsx.PathFree with
// the caller's known path-free sentinels first, then the mirror's: the errno
// text, a known sentinel's text or a fixed class.
func PathFree(err error, known ...error) string {
	return fsx.PathFree(err, slices.Concat(known, logSentinels)...)
}
