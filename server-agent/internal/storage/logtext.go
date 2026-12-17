// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package storage

import (
	"errors"
	"op-ai-server-agent/internal/fsx"
	"op-ai-server-agent/internal/pkgfmt"
)

// logSentinels are the package's errors whose own text names no path, so a
// log line may carry it (logErr).
var logSentinels = []error{
	errBlobSimulatedCrash, errInvalidBlobSum, errBlobUnreadable, errAdoptBusy,
	errManifestIDMismatch, errExtractSimulatedCrash, errDownloadStalled,
	errUnsafePackage, errNotRegular, errSourceChanged,
}

// logErr is err for a log line. Log lines may leave the host, so it never
// carries a file path: not the one a *fs.PathError or *os.LinkError names
// (package paths such as chat/<name>/<file>, staging or blob paths) and not
// one a wrapper added. A refused archive is its code (an ArchiveError's text
// names the entry), anything else fsx.PathFree: the errno text, a known
// sentinel's text or a fixed class.
func logErr(err error) string {
	var ae *pkgfmt.ArchiveError
	if errors.As(err, &ae) {
		return ae.Code
	}
	return fsx.PathFree(err, logSentinels...)
}
