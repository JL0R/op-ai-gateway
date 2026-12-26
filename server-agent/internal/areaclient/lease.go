// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areaclient

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// Lease is an exclusive area's lease: its holder (opaque to the storage
// server), its fencing epoch and its expiry on the storage server's clock.
// Lease reports Holder "" and a zero ExpiresAt when no lease is live.
type Lease struct {
	Holder    string    `json:"holder"`
	Epoch     uint64    `json:"epoch"`
	ExpiresAt time.Time `json:"expires_at"`
}

// LeasedError is ErrLeased with the live lease's holder and the time it has
// left.
type LeasedError struct {
	Holder    string
	ExpiresIn time.Duration
}

func (e *LeasedError) Error() string {
	return fmt.Sprintf("%v (%s left)", ErrLeased, e.ExpiresIn)
}

func (e *LeasedError) Unwrap() error { return ErrLeased }

// Acquire takes the area's lease for holder (at most 256 bytes) for ttl
// (1 s to 1 h, whole seconds) and returns it with its fresh epoch. Another
// holder's live lease is a *LeasedError. Acquiring again under the same
// holder issues a new epoch, which fences the holder's earlier run. It
// needs a read-write key.
func (c *Client) Acquire(ctx context.Context, holder string, ttl time.Duration) (Lease, error) {
	body, _ := json.Marshal(struct {
		Holder     string `json:"holder"`
		TTLSeconds int64  `json:"ttl_seconds"`
	}{holder, int64(ttl / time.Second)})
	resp, err := c.do(ctx, http.MethodPost, "/lease/acquire", body, ctypeJSON, http.StatusConflict)
	if err != nil {
		return Lease{}, err
	}
	if resp.StatusCode == http.StatusConflict {
		var r struct {
			Code             string `json:"code"`
			Holder           string `json:"holder"`
			ExpiresInSeconds int64  `json:"expires_in_seconds"`
		}
		if err := decodeBody(resp, maxSmallResponse, &r); err != nil {
			return Lease{}, err
		}
		if r.Code != codeLeased {
			return Lease{}, &StorageError{Status: http.StatusConflict, Code: r.Code, kind: kindFor(http.StatusConflict, r.Code)}
		}
		return Lease{}, &LeasedError{Holder: r.Holder, ExpiresIn: time.Duration(r.ExpiresInSeconds) * time.Second}
	}
	var out Lease
	if err := decodeBody(resp, maxSmallResponse, &out); err != nil {
		return Lease{}, err
	}
	out.Holder = holder
	return out, nil
}

// Renew extends the lease of epoch by its ttl and returns the new expiry. A
// lease that is no longer the current one is ErrFenced.
func (c *Client) Renew(ctx context.Context, epoch uint64) (time.Time, error) {
	body, _ := json.Marshal(struct {
		Epoch uint64 `json:"epoch"`
	}{epoch})
	resp, err := c.do(ctx, http.MethodPost, "/lease/renew", body, ctypeJSON)
	if err != nil {
		return time.Time{}, err
	}
	var out struct {
		ExpiresAt time.Time `json:"expires_at"`
	}
	return out.ExpiresAt, decodeBody(resp, maxSmallResponse, &out)
}

// Release gives up the lease of epoch. Releasing a lease that is no longer
// the current one changes nothing and succeeds.
func (c *Client) Release(ctx context.Context, epoch uint64) error {
	body, _ := json.Marshal(struct {
		Epoch uint64 `json:"epoch"`
	}{epoch})
	resp, err := c.do(ctx, http.MethodPost, "/lease/release", body, ctypeJSON)
	if err != nil {
		return err
	}
	discard(resp)
	return nil
}

// Break ends any lease and returns the new epoch, which has no holder: the
// old holder's appends are fenced from now on. It needs an admin key.
func (c *Client) Break(ctx context.Context) (uint64, error) {
	resp, err := c.do(ctx, http.MethodPost, "/lease/break", nil, "")
	if err != nil {
		return 0, err
	}
	var out struct {
		Epoch uint64 `json:"epoch"`
	}
	return out.Epoch, decodeBody(resp, maxSmallResponse, &out)
}

// Lease returns the area's lease.
func (c *Client) Lease(ctx context.Context) (Lease, error) {
	resp, err := c.do(ctx, http.MethodGet, "/lease", nil, "")
	if err != nil {
		return Lease{}, err
	}
	var out Lease
	return out, decodeBody(resp, maxSmallResponse, &out)
}

// Snapshot kinds and consistency states.
const (
	// SnapshotAuto marks are pruned by the area's retention; SnapshotNamed
	// marks are kept until deleted.
	SnapshotAuto  = "auto"
	SnapshotNamed = "named"
	// SnapshotClean is a stopped writer's state, SnapshotPaused one copied
	// while the writer was paused, SnapshotTorn one copied while it ran.
	SnapshotClean  = "clean"
	SnapshotPaused = "paused"
	SnapshotTorn   = "torn"
	// SnapshotRestored is the head an admin restore left (see areastore).
	SnapshotRestored = "restored"
)

// Snapshot is a snapshot mark: the journal seq of a state kept for restore,
// the storage server's time of the mark, its kind and state, and a label
// sealed by the key holders (opaque to the storage server, at most 4 KiB).
type Snapshot struct {
	Seq         uint64    `json:"seq"`
	Time        time.Time `json:"time"`
	Kind        string    `json:"kind"`
	State       string    `json:"state"`
	LabelSealed string    `json:"label_sealed"`
	// Gen is the generation the storage server issued the mark: it rises with
	// every new, re-put or promoted mark (0 from a server that predates it).
	Gen uint64 `json:"gen,omitempty"`
}

// PutSnapshot marks the state at m.Seq (at most the head, not below the
// area's newest checkpoint) under the lease epoch; m.Time is set by the
// storage server. A mark at a marked seq
// replaces it, except that a named mark stays named (an auto mark at its
// seq only updates its state). It needs a read-write key on an exclusive
// area (ErrNotExclusive otherwise) and the current epoch (ErrFenced).
func (c *Client) PutSnapshot(ctx context.Context, m Snapshot, epoch uint64) error {
	body, _ := json.Marshal(struct {
		Seq         uint64 `json:"seq"`
		Kind        string `json:"kind"`
		State       string `json:"state"`
		LabelSealed string `json:"label_sealed"`
		Epoch       uint64 `json:"epoch"`
	}{m.Seq, m.Kind, m.State, m.LabelSealed, epoch})
	resp, err := c.do(ctx, http.MethodPost, "/snapshots", body, ctypeJSON)
	if err != nil {
		return err
	}
	discard(resp)
	return nil
}

// maxSnapshotsResponse bounds the marks answer: 10,000 marks with a 4 KiB
// label each, in JSON.
const maxSnapshotsResponse = 64 << 20

// Snapshots returns the area's marks, ascending by seq, and the marks
// generation: the highest one issued to a mark (a new, re-put or promoted
// mark takes the next one).
func (c *Client) Snapshots(ctx context.Context) ([]Snapshot, uint64, error) {
	resp, err := c.do(ctx, http.MethodGet, "/snapshots", nil, "")
	if err != nil {
		return nil, 0, err
	}
	var out struct {
		Snapshots  []Snapshot `json:"snapshots"`
		Generation uint64     `json:"generation"`
	}
	err = decodeBody(resp, maxSnapshotsResponse, &out)
	return out.Snapshots, out.Generation, err
}

// DeleteSnapshot removes the mark at seq (absent is fine). With a non-nil
// ifUnchanged it removes the mark only while it still has that kind and
// time, so a mark promoted or replaced since it was read stays. It needs an
// admin key.
func (c *Client) DeleteSnapshot(ctx context.Context, seq uint64, ifUnchanged *Snapshot) error {
	path := "/snapshots/" + strconv.FormatUint(seq, 10)
	if ifUnchanged != nil {
		path += "?" + url.Values{"kind": {ifUnchanged.Kind}, "time": {ifUnchanged.Time.UTC().Format(time.RFC3339Nano)}}.Encode()
	}
	resp, err := c.do(ctx, http.MethodDelete, path, nil, "")
	if err != nil {
		return err
	}
	discard(resp)
	return nil
}
