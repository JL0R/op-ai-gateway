// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package files

// The limits of the file tools. They bound what one call reads, writes or
// scans, so a model cannot pull a whole area through one tool result.
const (
	// maxReadBytes caps the content one read returns.
	maxReadBytes = 256 << 10
	// maxWriteBytes caps the content of a write, and the file an edit works on.
	maxWriteBytes = 1 << 20
	// binarySniffBytes is how much of a file's start is checked for a NUL.
	binarySniffBytes = 8 << 10
	// maxBinaryReadBytes caps a binary file a read returns as a resource; a
	// larger one is answered with its download path. It is the chat blob cap
	// (portal.DefaultMaxChatBlobBytes), the most a chat keeps of a tool file.
	maxBinaryReadBytes = 20 << 20
	// maxSourceWriteBytes caps the file a write takes from a source, again
	// the chat blob cap.
	maxSourceWriteBytes = 20 << 20

	defaultReadLines = 2000

	defaultListDepth = 1
	maxListDepth     = 5
	// maxListEntries caps the nodes one list returns.
	maxListEntries = 1000

	defaultSearchResults = 100
	maxSearchResults     = 200
	// maxSearchFileBytes is the largest file a content search opens.
	maxSearchFileBytes = 1 << 20
	// maxSearchScanBytes is how much content one search reads in total.
	maxSearchScanBytes = 32 << 20
	// maxSnippetBytes cuts a matching line in a search result.
	maxSnippetBytes = 300
)
