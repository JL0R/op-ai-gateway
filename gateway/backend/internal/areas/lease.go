// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areas

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"
)

// Storage codes of the exclusive lease.
const (
	codeLeased = "area.leased"
	codeFenced = "area.fenced"
)

// Lease is an exclusive area's lease: its holder (opaque), its fencing epoch
// and its expiry on the storage server's clock. Holder is "" and ExpiresAt
// zero when no lease is live.
type Lease struct {
	Holder    string    `json:"holder"`
	Epoch     uint64    `json:"epoch"`
	ExpiresAt time.Time `json:"expires_at"`
}

// Mark is a snapshot mark of an area: the journal seq of a state kept
// for restore, the storage server's time of the mark, its kind (auto marks
// follow the area's retention, named ones are kept), its consistency state
// (clean, paused or torn) and its label, sealed by the key holders.
type Mark struct {
	Seq         uint64    `json:"seq"`
	Time        time.Time `json:"time"`
	Kind        string    `json:"kind"`
	State       string    `json:"state"`
	LabelSealed string    `json:"label_sealed"`
}

// Mark kinds.
const (
	MarkAuto  = "auto"
	MarkNamed = "named"
)

type leaseEpochKey struct{}

// WithLeaseEpoch returns ctx whose appends carry epoch, the epoch of a lease
// the gateway acquired on an exclusive area (AcquireLease). Without it an
// append to an exclusive area is refused with ErrLeased.
func WithLeaseEpoch(ctx context.Context, epoch uint64) context.Context {
	return context.WithValue(ctx, leaseEpochKey{}, epoch)
}

func leaseEpoch(ctx context.Context) uint64 {
	e, _ := ctx.Value(leaseEpochKey{}).(uint64)
	return e
}

// leaseTransport resolves areaID for the caller in ctx and returns the
// transport to its storage server; write requires a writable access.
func (c *Client) leaseTransport(ctx context.Context, areaID string, write bool) (*transport, error) {
	acc, err := c.resolve(ctx, areaID)
	if err != nil {
		return nil, err
	}
	if write && !acc.Writable {
		return nil, ErrReadOnly
	}
	return newTransport(acc, c.o.HTTP(acc.Target)), nil
}

// AcquireLease takes the lease of an exclusive area for holder (at most 256
// bytes) for ttl (1 s to 1 h, whole seconds) and returns it with its fresh
// epoch. Another holder's live lease is ErrLeased.
func (c *Client) AcquireLease(ctx context.Context, areaID, holder string, ttl time.Duration) (Lease, error) {
	tp, err := c.leaseTransport(ctx, areaID, true)
	if err != nil {
		return Lease{}, err
	}
	body, _ := json.Marshal(struct {
		Holder     string `json:"holder"`
		TTLSeconds int64  `json:"ttl_seconds"`
	}{holder, int64(ttl / time.Second)})
	resp, err := tp.do(ctx, http.MethodPost, "/lease/acquire", body, ctypeJSON)
	if err != nil {
		return Lease{}, err
	}
	var out Lease
	if err := decodeBody(resp, maxSmallResponse, &out); err != nil {
		return Lease{}, err
	}
	out.Holder = holder
	return out, nil
}

// RenewLease extends the lease of epoch by its ttl and returns the new
// expiry. A lease that is no longer the current one is ErrLeased.
func (c *Client) RenewLease(ctx context.Context, areaID string, epoch uint64) (time.Time, error) {
	tp, err := c.leaseTransport(ctx, areaID, true)
	if err != nil {
		return time.Time{}, err
	}
	body, _ := json.Marshal(struct {
		Epoch uint64 `json:"epoch"`
	}{epoch})
	resp, err := tp.do(ctx, http.MethodPost, "/lease/renew", body, ctypeJSON)
	if err != nil {
		return time.Time{}, err
	}
	var out struct {
		ExpiresAt time.Time `json:"expires_at"`
	}
	return out.ExpiresAt, decodeBody(resp, maxSmallResponse, &out)
}

// ReleaseLease gives up the lease of epoch; a lease that is no longer the
// current one is left alone and the call succeeds.
func (c *Client) ReleaseLease(ctx context.Context, areaID string, epoch uint64) error {
	tp, err := c.leaseTransport(ctx, areaID, true)
	if err != nil {
		return err
	}
	body, _ := json.Marshal(struct {
		Epoch uint64 `json:"epoch"`
	}{epoch})
	resp, err := tp.do(ctx, http.MethodPost, "/lease/release", body, ctypeJSON)
	if err != nil {
		return err
	}
	discard(resp)
	return nil
}

// BreakLease ends any lease of the area and returns the new epoch, which has
// no holder: the old holder's appends are refused from now on. It needs the
// area's admin key (the gateway's own).
func (c *Client) BreakLease(ctx context.Context, areaID string) (uint64, error) {
	tp, err := c.leaseTransport(ctx, areaID, true)
	if err != nil {
		return 0, err
	}
	resp, err := tp.do(ctx, http.MethodPost, "/lease/break", nil, "")
	if err != nil {
		return 0, err
	}
	var out struct {
		Epoch uint64 `json:"epoch"`
	}
	return out.Epoch, decodeBody(resp, maxSmallResponse, &out)
}

// LeaseOf returns the area's lease.
func (c *Client) LeaseOf(ctx context.Context, areaID string) (Lease, error) {
	tp, err := c.leaseTransport(ctx, areaID, false)
	if err != nil {
		return Lease{}, err
	}
	resp, err := tp.do(ctx, http.MethodGet, "/lease", nil, "")
	if err != nil {
		return Lease{}, err
	}
	var out Lease
	return out, decodeBody(resp, maxSmallResponse, &out)
}

// Marks returns the area's snapshot marks, ascending by seq.
func (c *Client) Marks(ctx context.Context, areaID string) ([]Mark, error) {
	tp, err := c.leaseTransport(ctx, areaID, false)
	if err != nil {
		return nil, err
	}
	return tp.marks(ctx)
}

// maxMarksResponse bounds the marks answer: the storage server's 10,000
// marks with a 4 KiB label each, in JSON.
const maxMarksResponse = 64 << 20

// marks lists the area's snapshot marks. A storage server that predates
// them answers the route with 404 area.not_found: it holds no marks.
func (tp *transport) marks(ctx context.Context) ([]Mark, error) {
	resp, err := tp.do(ctx, http.MethodGet, "/snapshots", nil, "")
	var se *storageError
	if errors.As(err, &se) && se.status == http.StatusNotFound && se.code == "area.not_found" {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out struct {
		Snapshots []Mark `json:"snapshots"`
	}
	return out.Snapshots, decodeBody(resp, maxMarksResponse, &out)
}

// deleteMark removes the mark at seq (admin; absent is fine).
func (tp *transport) deleteMark(ctx context.Context, seq uint64) error {
	resp, err := tp.do(ctx, http.MethodDelete, "/snapshots/"+strconv.FormatUint(seq, 10), nil, "")
	if err != nil {
		return err
	}
	discard(resp)
	return nil
}
