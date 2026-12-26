// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areaclient

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func intPtr(v int) *int { return &v }

func modePtr(m uint32) *uint32 { return &m }

func modeIs(m *uint32, want uint32) bool { return m != nil && *m == want }

func modeStr(m *uint32) string {
	if m == nil {
		return "none"
	}
	return fmt.Sprintf("%04o", *m)
}

func sameID(a, b *int) bool { return (a == nil) == (b == nil) && (a == nil || *a == *b) }

// A volume's put carries its file mode and owner (the gateway's field names
// mode, uid and gid); a put without them decodes to mode 0 and no owner, and
// its payload has none of the fields.
func TestPutPayloadModeAndOwnerRoundTrip(t *testing.T) {
	k := testKeys(t)
	c := New(Target{BaseURL: "http://unused"}, k, nil)
	chunk := strings.Repeat("ab", 32)
	n := Node{
		Type: TypeFile, Size: 3, Chunks: []string{chunk}, Sizes: []int64{3}, MTime: time.Unix(1, 0).UTC(),
		Mode: modePtr(0o4750), UID: intPtr(999), GID: intPtr(0),
	}
	apply := func(e Entry) Node {
		t.Helper()
		tr := NewTree(k)
		if err := tr.Apply(Record{Seq: 1, Entries: []Entry{e}}); err != nil {
			t.Fatal(err)
		}
		return tr.Nodes["/key.pem"]
	}
	fields := func(e Entry) map[string]json.RawMessage {
		t.Helper()
		plain, err := k.OpenEntry(e.FileID, e.NewVersionID, e.Payload)
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]json.RawMessage
		if err := json.Unmarshal(plain, &m); err != nil {
			t.Fatal(err)
		}
		return m
	}

	e, err := c.PutEntry("/key.pem", n, "", "volume data")
	if err != nil {
		t.Fatal(err)
	}
	if f := fields(e); string(f["mode"]) != "2536" || string(f["uid"]) != "999" || string(f["gid"]) != "0" {
		t.Fatalf("mode %s uid %s gid %s, want 2536 999 0", f["mode"], f["uid"], f["gid"])
	}
	if got := apply(e); !modeIs(got.Mode, 0o4750) || !sameID(got.UID, n.UID) || !sameID(got.GID, n.GID) {
		t.Fatalf("decoded mode %v uid %v gid %v", modeStr(got.Mode), got.UID, got.GID)
	}

	old := n
	old.Mode, old.UID, old.GID = nil, nil, nil
	if e, err = c.PutEntry("/key.pem", old, "", "agent"); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"mode", "uid", "gid"} {
		if _, ok := fields(e)[key]; ok {
			t.Fatalf("a put without a mode carries %q", key)
		}
	}
	if got := apply(e); got.Mode != nil || got.UID != nil || got.GID != nil {
		t.Fatalf("a put without a mode decoded to %+v", got)
	}

	// A payload as the gateway writes it; bits beyond 07777 are dropped and
	// an owner id out of range is no owner.
	const v1 = "00112233445566778899aabbccddeeff"
	_, raw := rawPut(t, k, "/key.pem", v1, `"type":"file","size":3,"exec":false,"mtime":"2026-12-26T10:00:00Z","target":"","chunks":["`+chunk+`"],"sizes":[3],"writer":"restore","mode":61824,"uid":-1,"gid":4294967296`)
	if got := apply(raw); !modeIs(got.Mode, 0o600) || got.UID != nil || got.GID != nil {
		t.Fatalf("out-of-range mode and owner decoded to mode %v uid %v gid %v", modeStr(got.Mode), got.UID, got.GID)
	}
	_, raw = rawPut(t, k, "/key.pem", v1, `"type":"file","size":3,"exec":false,"mtime":"2026-12-26T10:00:00Z","target":"","chunks":["`+chunk+`"],"sizes":[3],"writer":"restore","mode":448,"uid":999,"gid":998`)
	if got := apply(raw); !modeIs(got.Mode, 0o700) || !sameID(got.UID, intPtr(999)) || !sameID(got.GID, intPtr(998)) {
		t.Fatalf("gateway payload decoded to mode %v uid %v gid %v", modeStr(got.Mode), got.UID, got.GID)
	}
}

// A mode of 0 (chmod 000) is recorded and read back as 0, not as none.
func TestPutPayloadModeZeroRoundTrip(t *testing.T) {
	k := testKeys(t)
	c := New(Target{BaseURL: "http://unused"}, k, nil)
	e, err := c.PutEntry("/locked", Node{Type: TypeFile, MTime: time.Unix(1, 0).UTC(), Mode: modePtr(0)}, "", "volume data")
	if err != nil {
		t.Fatal(err)
	}
	plain, err := k.OpenEntry(e.FileID, e.NewVersionID, e.Payload)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]json.RawMessage
	_ = json.Unmarshal(plain, &m)
	if string(m["mode"]) != "0" {
		t.Fatalf("mode field %q, want 0", m["mode"])
	}
	tr := NewTree(k)
	if err := tr.Apply(Record{Seq: 1, Entries: []Entry{e}}); err != nil {
		t.Fatal(err)
	}
	if got := tr.Nodes["/locked"].Mode; !modeIs(got, 0) {
		t.Fatalf("decoded mode %s, want 0000", modeStr(got))
	}
}
