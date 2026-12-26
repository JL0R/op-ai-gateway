// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areas

import (
	"context"
	"encoding/json"
	"fmt"
	"op-ai-gateway/internal/areacrypt"
	"strings"
	"testing"
	"time"
)

func intPtr(v int) *int { return &v }

func modePtr(m uint32) *uint32 { return &m }

// modeIs reports whether the optional mode m is want.
func modeIs(m *uint32, want uint32) bool { return m != nil && *m == want }

func modeStr(m *uint32) string {
	if m == nil {
		return "none"
	}
	return fmt.Sprintf("%04o", *m)
}

// sameOwner reports whether two optional ids are equal.
func sameOwner(a, b *int) bool { return (a == nil) == (b == nil) && (a == nil || *a == *b) }

// A volume's entry carries its file mode and owner; an entry written
// without them (by an older writer, or by the file tools) decodes to mode 0
// and no owner, and its payload has no such fields.
func TestPutPayloadModeAndOwnerRoundTrip(t *testing.T) {
	env := newTestEnv(t)
	n := Node{
		Path: "/key.pem", Type: typeFile, Size: 3, MTime: time.Unix(0, 0).UTC(),
		FileID: env.keys.FileID("/key.pem"), VersionID: areacrypt.NewVersionID(),
		Mode: modePtr(0o4750), UID: intPtr(999), GID: intPtr(0),
	}
	_, plain, err := newPut(env.keys, &n, "", "volume data")
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(plain, &fields); err != nil {
		t.Fatal(err)
	}
	if string(fields["mode"]) != "2536" || string(fields["uid"]) != "999" || string(fields["gid"]) != "0" {
		t.Fatalf("mode %s uid %s gid %s, want 2536 999 0", fields["mode"], fields["uid"], fields["gid"])
	}
	got, err := decodePut(env.keys, n.FileID, n.VersionID, plain)
	if err != nil {
		t.Fatal(err)
	}
	if !modeIs(got.Mode, 0o4750) || !sameOwner(got.UID, n.UID) || !sameOwner(got.GID, n.GID) {
		t.Fatalf("decoded mode %s uid %v gid %v", modeStr(got.Mode), got.UID, got.GID)
	}

	// Without them: no fields, and the decoded node has none.
	old := n
	old.Mode, old.UID, old.GID = nil, nil, nil
	_, plain, err = newPut(env.keys, &old, "", "gateway")
	if err != nil {
		t.Fatal(err)
	}
	fields = nil
	_ = json.Unmarshal(plain, &fields)
	for _, k := range []string{"mode", "uid", "gid"} {
		if _, ok := fields[k]; ok {
			t.Fatalf("payload without a mode carries %q: %s", k, plain)
		}
	}
	if got, err := decodePut(env.keys, n.FileID, n.VersionID, plain); err != nil || got.Mode != nil || got.UID != nil || got.GID != nil {
		t.Fatalf("old payload decoded to %+v, %v", got, err)
	}

	// Bits beyond the permission, setuid, setgid and sticky bits are
	// dropped, an owner id out of range is no owner.
	var p putPayload
	_ = json.Unmarshal(plain, &p)
	p.Mode, p.UID, p.GID = modePtr(0o170600), intPtr(-1), intPtr(1<<32)
	raw, _ := json.Marshal(p)
	if got, err := decodePut(env.keys, n.FileID, n.VersionID, raw); err != nil || !modeIs(got.Mode, 0o600) || got.UID != nil || got.GID != nil {
		t.Fatalf("out-of-range mode and owner decoded to mode %s uid %v gid %v, %v", modeStr(got.Mode), got.UID, got.GID, err)
	}
}

// The bound of a put payload covers a mode and the largest owner ids.
// A mode of 0 (chmod 000) is recorded and read back as 0, not as none.
func TestPutPayloadModeZeroRoundTrip(t *testing.T) {
	env := newTestEnv(t)
	n := Node{
		Path: "/locked", Type: typeFile, MTime: time.Unix(0, 0).UTC(),
		FileID: env.keys.FileID("/locked"), VersionID: areacrypt.NewVersionID(), Mode: modePtr(0),
	}
	_, plain, err := newPut(env.keys, &n, "", "volume data")
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	_ = json.Unmarshal(plain, &fields)
	if string(fields["mode"]) != "0" {
		t.Fatalf("mode field %q, want 0", fields["mode"])
	}
	if got, err := decodePut(env.keys, n.FileID, n.VersionID, plain); err != nil || !modeIs(got.Mode, 0) {
		t.Fatalf("decoded mode %s, %v; want 0000", modeStr(got.Mode), err)
	}
}

func TestPutPayloadBoundCoversModeAndOwner(t *testing.T) {
	env := newTestEnv(t)
	long := strings.Repeat("/"+strings.Repeat("a", maxSegment-1), maxPath/maxSegment)
	long += "/" + strings.Repeat("b", maxPath-len(long)-1)
	ids := make([]string, 3)
	sizes := make([]int64, 3)
	for i := range ids {
		ids[i], sizes[i] = strings.Repeat("f", chunkIDLen), areacrypt.MaxChunk
	}
	writer := strings.Repeat("\x01", 16) // JSON-escaped at worst: 6 bytes each
	n := Node{
		Path: long, Type: typeFile, Size: 3 * areacrypt.MaxChunk, MTime: time.Date(2026, 12, 26, 23, 59, 59, 999999999, time.UTC),
		FileID: env.keys.FileID(long), VersionID: areacrypt.NewVersionID(), Exec: true,
		Target: "", Chunks: ids, Sizes: sizes, Mode: modePtr(0o7777), UID: intPtr(1<<32 - 2), GID: intPtr(1<<32 - 2),
	}
	e, _, err := newPut(env.keys, &n, "", writer)
	if err != nil {
		t.Fatal(err)
	}
	got, bound := len(e.Payload), putPayloadBound(len(writer), len(ids))
	if got > bound {
		t.Fatalf("sealed payload %d bytes, bound %d", got, bound)
	}
}

// mkdirWith creates the directory n.Path with n's mode and owner.
func mkdirWith(t *testing.T, c *Client, n Node) {
	t.Helper()
	if _, err := c.mkdir(context.Background(), testAreaID, n.Path, "alice", n); err != nil {
		t.Fatal(err)
	}
}

func statNode(t *testing.T, c *Client, areaID, path string) Node {
	t.Helper()
	n, err := c.Stat(context.Background(), areaID, path)
	if err != nil {
		t.Fatalf("Stat %s: %v", path, err)
	}
	return n
}

// An in-place restore puts the modes and owners back, and a restore whose
// only difference is a mode is not a no-op.
func TestRestoreInPlaceKeepsModesAndOwners(t *testing.T) {
	env := newTestEnv(t)
	c := env.client(true)
	ctx := context.Background()
	mkdirWith(t, c, Node{Path: "/data", Mode: modePtr(0o700), UID: intPtr(999), GID: intPtr(999)})
	mustWrite(t, c, "/data/key", []byte("secret"), WriteOptions{Mode: modePtr(0o600), UID: intPtr(999), GID: intPtr(998), Writer: "alice"})
	s1 := env.fake.headSeq()
	key := statNode(t, c, testAreaID, "/data/key")

	// Only the mode and owner change: the same content, mtime and chunks.
	mustWrite(t, c, "/data/key", []byte("secret"), WriteOptions{
		BaseVersion: "*", MTime: key.MTime, Mode: modePtr(0o644), UID: intPtr(0), GID: intPtr(0), Writer: "bob",
	})
	if _, err := c.RestoreAt(ctx, testAreaID, s1, "/data/key", "", "carol"); err != nil {
		t.Fatalf("RestoreAt: %v", err)
	}
	if n := statNode(t, c, testAreaID, "/data/key"); !modeIs(n.Mode, 0o600) || !sameOwner(n.UID, intPtr(999)) || !sameOwner(n.GID, intPtr(998)) {
		t.Fatalf("restored key mode %s uid %v gid %v, want 0600 999:998", modeStr(n.Mode), n.UID, n.GID)
	}

	// A directory whose mode changed is restored too.
	if _, err := c.RestoreAt(ctx, testAreaID, s1, "/", "", "carol"); err != nil {
		t.Fatal(err)
	}
	st, err := c.area(ctx, testAreaID, true)
	if err != nil {
		t.Fatal(err)
	}
	d := statNode(t, c, testAreaID, "/data")
	d.Mode = modePtr(0o755)
	op, err := restorePutOp(st, d, "/data", d.VersionID, "bob")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.appendOnce(ctx, []wireEntry{op.entry}); err != nil {
		t.Fatal(err)
	}
	_ = st.refresh(ctx)
	if n := statNode(t, c, testAreaID, "/data"); !modeIs(n.Mode, 0o755) {
		t.Fatalf("directory mode %s before the restore, want 0755", modeStr(n.Mode))
	}
	res, err := c.RestoreAt(ctx, testAreaID, s1, "/", "", "carol")
	if err != nil {
		t.Fatalf("RestoreAt /: %v", err)
	}
	if res.Restored != 1 {
		t.Fatalf("restore of a directory mode %+v, want one put", res)
	}
	if n := statNode(t, c, testAreaID, "/data"); !modeIs(n.Mode, 0o700) || !sameOwner(n.UID, intPtr(999)) {
		t.Fatalf("restored directory mode %s uid %v, want 0700 999", modeStr(n.Mode), n.UID)
	}
	// Restoring the state it has now changes nothing.
	head := env.fake.headSeq()
	if res, err := c.RestoreAt(ctx, testAreaID, s1, "/", "", "carol"); err != nil || res.Restored != 0 {
		t.Fatalf("second restore %+v, %v", res, err)
	}
	if env.fake.headSeq() != head {
		t.Fatal("a no-op restore appended")
	}
}

// A restore into a new volume (CopyAt) keeps the modes and owners of its
// files and directories.
func TestCopyAtKeepsModesAndOwners(t *testing.T) {
	e := newCopyEnv(t)
	ctx := context.Background()
	mkdirWith(t, e.c, Node{Path: "/pg", Mode: modePtr(0o700), UID: intPtr(999), GID: intPtr(999)})
	mustWrite(t, e.c, "/pg/key", []byte("secret"), WriteOptions{Mode: modePtr(0o600), UID: intPtr(999), GID: intPtr(999)})
	mustWrite(t, e.c, "/plain.txt", []byte("plain"), WriteOptions{})
	seq := e.fake.headSeq()
	if _, err := e.c.CopyAt(ctx, testAreaID, seq, copyDstAreaID, "restore"); err != nil {
		t.Fatalf("CopyAt: %v", err)
	}
	if n := statNode(t, e.c, copyDstAreaID, "/pg"); !modeIs(n.Mode, 0o700) || !sameOwner(n.UID, intPtr(999)) || !sameOwner(n.GID, intPtr(999)) {
		t.Fatalf("copied directory mode %s uid %v gid %v", modeStr(n.Mode), n.UID, n.GID)
	}
	if n := statNode(t, e.c, copyDstAreaID, "/pg/key"); !modeIs(n.Mode, 0o600) || !sameOwner(n.UID, intPtr(999)) || !sameOwner(n.GID, intPtr(999)) {
		t.Fatalf("copied file mode %s uid %v gid %v", modeStr(n.Mode), n.UID, n.GID)
	}
	if n := statNode(t, e.c, copyDstAreaID, "/plain.txt"); n.Mode != nil || n.UID != nil || n.GID != nil {
		t.Fatalf("a file without a mode gained one: %+v", n)
	}
}
