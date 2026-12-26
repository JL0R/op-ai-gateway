// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areasync

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
)

const (
	indexName    = "index.json"
	workDir      = "work"
	tmpDir       = "tmp"
	indexVersion = 1
	// maxIndex bounds the index document read at Open.
	maxIndex = 1 << 30
)

// indexEntry is the base of one path: the remote version both sides agreed
// on when it was last synced and what the local file looked like then. A
// local file whose size, mtime, exec bit or link target differs from its
// entry has changed locally; a remote head other than VersionID has changed
// remotely. A KeepModes copy records the mode and owner of files and
// directories too (Mode, UID, GID; nil in an entry written without them,
// which adopts the local ones at the next scan) and compares them.
type indexEntry struct {
	Type      string   `json:"type"`
	FileID    string   `json:"file_id"`
	VersionID string   `json:"version_id"`
	Size      int64    `json:"size"`
	MTimeNS   int64    `json:"mtime_ns"`
	Exec      bool     `json:"exec,omitempty"`
	Target    string   `json:"target,omitempty"`
	Chunks    []string `json:"chunks,omitempty"`
	Mode      *uint32  `json:"mode,omitempty"`
	UID       *int     `json:"uid,omitempty"`
	GID       *int     `json:"gid,omitempty"`
}

// indexDoc is index.json.
type indexDoc struct {
	Version int                   `json:"version"`
	AreaID  string                `json:"area_id"`
	Entries map[string]indexEntry `json:"entries"`
}

// errIndexArea is an index.json of another area in the copy's directory.
var errIndexArea = errors.New("areasync: the working copy belongs to another area")

// loadIndex reads index.json from base; a missing one is an empty index.
func loadIndex(base *os.Root, areaID string) (map[string]indexEntry, error) {
	f, err := base.Open(indexName)
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]indexEntry{}, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var doc indexDoc
	if err := json.NewDecoder(io.LimitReader(f, maxIndex)).Decode(&doc); err != nil {
		return nil, fmt.Errorf("areasync: index.json does not decode: %w", err)
	}
	if doc.Version != indexVersion {
		return nil, fmt.Errorf("areasync: index.json has version %d", doc.Version)
	}
	if doc.AreaID != areaID {
		return nil, errIndexArea
	}
	if doc.Entries == nil {
		doc.Entries = map[string]indexEntry{}
	}
	return doc.Entries, nil
}

// saveIndex writes index.json through tmp/ and a rename, so a crash mid-write
// leaves the previous index in place.
func saveIndex(base *os.Root, areaID string, entries map[string]indexEntry) error {
	body, err := json.Marshal(indexDoc{Version: indexVersion, AreaID: areaID, Entries: entries})
	if err != nil {
		return err
	}
	name := tmpDir + "/index-" + randomHex() + ".json"
	f, err := base.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(body)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = base.Rename(name, indexName)
	}
	if err != nil {
		_ = base.Remove(name)
		return err
	}
	// The rename is durable once the directory is (not possible on Windows).
	if d, err := base.OpenFile(".", os.O_RDONLY, 0); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

// randomHex returns 16 random hex characters for a temporary name.
func randomHex() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b) // crypto/rand.Read never fails
	return hex.EncodeToString(b)
}
