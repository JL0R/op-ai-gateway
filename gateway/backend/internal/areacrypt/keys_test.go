// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areacrypt

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"regexp"
	"testing"
)

func testDEK() []byte {
	d := make([]byte, 32)
	for i := range d {
		d[i] = byte(i)
	}
	return d
}

func mustKeys(t *testing.T, area string) *Keys {
	t.Helper()
	k, err := Derive(area, testDEK())
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func TestDeriveIsDeterministicPerArea(t *testing.T) {
	a1, a2, b := mustKeys(t, "area-a"), mustKeys(t, "area-a"), mustKeys(t, "area-b")
	p := []byte("hello")
	if a1.ChunkID(p) != a2.ChunkID(p) {
		t.Fatal("same dek and area must give the same chunk id")
	}
	if a1.ChunkID(p) == b.ChunkID(p) {
		t.Fatal("another area must give another chunk id")
	}
	if a1.FileID("a/b.txt") == b.FileID("a/b.txt") {
		t.Fatal("another area must give another file id")
	}
	if _, err := Derive("x", []byte("short")); err == nil {
		t.Fatal("short dek must be rejected")
	}
}

func TestNewDEK(t *testing.T) {
	d1, err := NewDEK()
	if err != nil || len(d1) != 32 {
		t.Fatalf("NewDEK: %v len %d", err, len(d1))
	}
	d2, _ := NewDEK()
	if bytes.Equal(d1, d2) {
		t.Fatal("two DEKs must differ")
	}
}

func TestSealRoundTripAndAADBinding(t *testing.T) {
	k := mustKeys(t, "area-a")
	plain := []byte("secret payload")

	cid := k.ChunkID(plain)
	sc := k.SealChunk(cid, plain)
	if got, err := k.OpenChunk(cid, sc); err != nil || !bytes.Equal(got, plain) {
		t.Fatalf("chunk round trip: %v", err)
	}
	if _, err := k.OpenChunk("other", sc); !errors.Is(err, ErrOpen) {
		t.Fatalf("chunk under other id: %v", err)
	}

	fid := k.FileID("a.txt")
	se := k.SealEntry(fid, "v1", plain)
	if got, err := k.OpenEntry(fid, "v1", se); err != nil || !bytes.Equal(got, plain) {
		t.Fatalf("entry round trip: %v", err)
	}
	if _, err := k.OpenEntry(fid, "v2", se); !errors.Is(err, ErrOpen) {
		t.Fatalf("entry under other version: %v", err)
	}
	if _, err := k.OpenEntry("other", "v1", se); !errors.Is(err, ErrOpen) {
		t.Fatalf("entry under other file: %v", err)
	}

	sp := k.SealPath(fid, "dir/a.txt")
	if got, err := k.OpenPath(fid, sp); err != nil || got != "dir/a.txt" {
		t.Fatalf("path round trip: %q %v", got, err)
	}
	if _, err := k.OpenPath("other", sp); !errors.Is(err, ErrOpen) {
		t.Fatalf("path under other file: %v", err)
	}

	scp := k.SealCheckpoint(7, plain)
	if got, err := k.OpenCheckpoint(7, scp); err != nil || !bytes.Equal(got, plain) {
		t.Fatalf("checkpoint round trip: %v", err)
	}
	if _, err := k.OpenCheckpoint(8, scp); !errors.Is(err, ErrOpen) {
		t.Fatalf("checkpoint under other seq: %v", err)
	}

	// Another area cannot open it either.
	if _, err := mustKeys(t, "area-b").OpenChunk(cid, sc); !errors.Is(err, ErrOpen) {
		t.Fatalf("chunk in other area: %v", err)
	}

	for name, f := range map[string]func(b []byte) error{
		"chunk":      func(b []byte) error { _, err := k.OpenChunk(cid, b); return err },
		"entry":      func(b []byte) error { _, err := k.OpenEntry(fid, "v1", b); return err },
		"path":       func(b []byte) error { _, err := k.OpenPath(fid, b); return err },
		"checkpoint": func(b []byte) error { _, err := k.OpenCheckpoint(7, b); return err },
	} {
		src := map[string][]byte{"chunk": sc, "entry": se, "path": sp, "checkpoint": scp}[name]
		bad := bytes.Clone(src)
		bad[len(bad)-1] ^= 1
		if err := f(bad); !errors.Is(err, ErrOpen) {
			t.Fatalf("%s flipped byte: %v", name, err)
		}
		if err := f(src[:5]); !errors.Is(err, ErrOpen) {
			t.Fatalf("%s truncated: %v", name, err)
		}
	}
}

func TestNewVersionIDShape(t *testing.T) {
	re := regexp.MustCompile("^[0-9a-f]{32}$")
	a, b := NewVersionID(), NewVersionID()
	if !re.MatchString(a) || !re.MatchString(b) {
		t.Fatalf("bad shape %q %q", a, b)
	}
	if a == b {
		t.Fatal("two calls must differ")
	}
}

type vectors struct {
	DEKHex     string    `json:"dek_hex"`
	AreaID     string    `json:"area_id"`
	ChunkPlain string    `json:"chunk_plaintext_hex"`
	Path       string    `json:"path"`
	ChunkID    string    `json:"chunk_id"`
	FileID     string    `json:"file_id"`
	Gear       [4]uint64 `json:"gear_0_3"`
}

// TestVectors pins the derivation so the ServerAgent copy of this package
// can run the same file. Regenerate with AREACRYPT_WRITE_VECTORS=1 only on a
// deliberate format change.
func TestVectors(t *testing.T) {
	const path = "testdata/vectors.json"
	if os.Getenv("AREACRYPT_WRITE_VECTORS") == "1" {
		k := mustKeys(t, "vector-area")
		plain := []byte("the quick brown fox")
		g := k.Gear()
		v := vectors{
			DEKHex: hex.EncodeToString(testDEK()), AreaID: "vector-area",
			ChunkPlain: hex.EncodeToString(plain), Path: "docs/notes/a.txt",
			ChunkID: k.ChunkID(plain), FileID: k.FileID("docs/notes/a.txt"),
			Gear: [4]uint64{g[0], g[1], g[2], g[3]},
		}
		b, _ := json.MarshalIndent(v, "", "  ")
		if err := os.WriteFile(path, append(b, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var v vectors
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	dek, _ := hex.DecodeString(v.DEKHex)
	plain, _ := hex.DecodeString(v.ChunkPlain)
	k, err := Derive(v.AreaID, dek)
	if err != nil {
		t.Fatal(err)
	}
	if got := k.ChunkID(plain); got != v.ChunkID {
		t.Errorf("ChunkID = %s, want %s", got, v.ChunkID)
	}
	if got := k.FileID(v.Path); got != v.FileID {
		t.Errorf("FileID = %s, want %s", got, v.FileID)
	}
	g := k.Gear()
	for i := range 4 {
		if g[i] != v.Gear[i] {
			t.Errorf("Gear[%d] = %d, want %d", i, g[i], v.Gear[i])
		}
	}
}
