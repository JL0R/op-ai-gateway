// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areacrypt

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
)

func (k *Keys) mac(domain string, data []byte) string {
	m := hmac.New(sha256.New, k.id)
	m.Write([]byte(domain))
	m.Write(data)
	return hex.EncodeToString(m.Sum(nil))
}

// ChunkID is the keyed content address of a chunk.
func (k *Keys) ChunkID(plain []byte) string { return k.mac("chunk\x00", plain) }

// FileID is the keyed identifier of a clean file path.
func (k *Keys) FileID(cleanPath string) string { return k.mac("file\x00", []byte(cleanPath)) }

// NewVersionID returns a random 32-character lowercase hex version id.
func NewVersionID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic("areacrypt: random source failed: " + err.Error())
	}
	return hex.EncodeToString(b)
}
