// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areacrypt

import (
	"crypto/cipher"
	"crypto/rand"
	"strconv"
)

func seal(a cipher.AEAD, aad string, plain []byte) []byte {
	out := make([]byte, a.NonceSize(), a.NonceSize()+len(plain)+a.Overhead())
	if _, err := rand.Read(out); err != nil {
		panic("areacrypt: random source failed: " + err.Error())
	}
	return a.Seal(out, out[:a.NonceSize()], plain, []byte(aad))
}

func open(a cipher.AEAD, aad string, sealed []byte) ([]byte, error) {
	n := a.NonceSize()
	if len(sealed) < n+a.Overhead() {
		return nil, ErrOpen
	}
	plain, err := a.Open(nil, sealed[:n], sealed[n:], []byte(aad))
	if err != nil {
		return nil, ErrOpen
	}
	return plain, nil
}

func (k *Keys) chunkAAD(id string) string { return "op-area-v1/chunk/" + k.AreaID + "/" + id }
func (k *Keys) entryAAD(fileID, versionID string) string {
	return "op-area-v1/entry/" + k.AreaID + "/" + fileID + "/" + versionID
}
func (k *Keys) pathAAD(fileID string) string { return "op-area-v1/path/" + k.AreaID + "/" + fileID }
func (k *Keys) checkpointAAD(seq uint64) string {
	return "op-area-v1/checkpoint/" + k.AreaID + "/" + strconv.FormatUint(seq, 10)
}

// SealChunk seals a chunk body under its chunk id.
func (k *Keys) SealChunk(id string, plain []byte) []byte {
	return seal(k.content, k.chunkAAD(id), plain)
}

// OpenChunk opens a sealed chunk body.
func (k *Keys) OpenChunk(id string, sealed []byte) ([]byte, error) {
	return open(k.content, k.chunkAAD(id), sealed)
}

// SealEntry seals a journal entry payload for one file version.
func (k *Keys) SealEntry(fileID, versionID string, plain []byte) []byte {
	return seal(k.content, k.entryAAD(fileID, versionID), plain)
}

// OpenEntry opens a sealed journal entry payload.
func (k *Keys) OpenEntry(fileID, versionID string, sealed []byte) ([]byte, error) {
	return open(k.content, k.entryAAD(fileID, versionID), sealed)
}

// SealPath seals a file path with the name key.
func (k *Keys) SealPath(fileID, path string) []byte {
	return seal(k.name, k.pathAAD(fileID), []byte(path))
}

// OpenPath opens a sealed file path.
func (k *Keys) OpenPath(fileID string, sealed []byte) (string, error) {
	p, err := open(k.name, k.pathAAD(fileID), sealed)
	if err != nil {
		return "", err
	}
	return string(p), nil
}

// SealCheckpoint seals a checkpoint document taken at seq.
func (k *Keys) SealCheckpoint(seq uint64, plain []byte) []byte {
	return seal(k.content, k.checkpointAAD(seq), plain)
}

// OpenCheckpoint opens a sealed checkpoint document.
func (k *Keys) OpenCheckpoint(seq uint64, sealed []byte) ([]byte, error) {
	return open(k.content, k.checkpointAAD(seq), sealed)
}
