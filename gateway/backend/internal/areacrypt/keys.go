// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package areacrypt derives the per-area keys of a file area and seals what
// a storage server holds. It uses only the standard library: the ServerAgent
// module carries a byte-for-byte copy checked against testdata/vectors.json.
package areacrypt

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
)

const (
	dekSize  = 32
	gearSize = 256 * 8

	infoContent = "op-area-v1 content"
	infoID      = "op-area-v1 id"
	infoName    = "op-area-v1 name"
	infoGear    = "op-area-v1 gear"
)

// ErrOpen is the single error for any failed open. It carries no detail so a
// failure does not reveal which check rejected the input.
var ErrOpen = errors.New("areacrypt: cannot open")

// Keys holds the keys derived for one area.
type Keys struct {
	AreaID string

	content cipher.AEAD
	id      []byte
	name    cipher.AEAD
	gear    [256]uint64
}

// NewDEK returns a fresh random 32-byte data-encryption key.
func NewDEK() ([]byte, error) {
	d := make([]byte, dekSize)
	if _, err := rand.Read(d); err != nil {
		return nil, fmt.Errorf("areacrypt: random dek: %w", err)
	}
	return d, nil
}

// Derive expands dek into the content, id, name and gear keys of areaID.
func Derive(areaID string, dek []byte) (*Keys, error) {
	if len(dek) != dekSize {
		return nil, fmt.Errorf("areacrypt: dek must be %d bytes", dekSize)
	}
	derive := func(info string, n int) ([]byte, error) {
		return hkdf.Key(sha256.New, dek, []byte(areaID), info, n)
	}
	ck, err := derive(infoContent, 32)
	if err != nil {
		return nil, err
	}
	ik, err := derive(infoID, 32)
	if err != nil {
		return nil, err
	}
	nk, err := derive(infoName, 32)
	if err != nil {
		return nil, err
	}
	gk, err := derive(infoGear, gearSize)
	if err != nil {
		return nil, err
	}
	k := &Keys{AreaID: areaID, id: ik}
	if k.content, err = newGCM(ck); err != nil {
		return nil, err
	}
	if k.name, err = newGCM(nk); err != nil {
		return nil, err
	}
	for i := range k.gear {
		k.gear[i] = binary.BigEndian.Uint64(gk[i*8:])
	}
	return k, nil
}

// Gear returns the 256-entry gear table of the content-defined chunker.
func (k *Keys) Gear() *[256]uint64 { return &k.gear }

func newGCM(key []byte) (cipher.AEAD, error) {
	b, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(b)
}
