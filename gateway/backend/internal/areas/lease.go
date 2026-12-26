// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areas

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// Storage codes of the exclusive lease.
const (
	codeLeased       = "area.leased"
	codeFenced       = "area.fenced"
	codeMarksChanged = "area.marks_changed"
)

// errMarksChanged is a compaction step refused because a mark below the
// planned head was put, re-put or promoted since the compaction was planned;
// the compaction plans again.
var errMarksChanged = errors.New("areas: snapshot marks changed since the compaction was planned")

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

// Mark states: a stop (and a final push) leaves a clean state, an interval
// snapshot taken with the container paused a paused (crash-consistent) one,
// and one taken while the container kept writing a torn one.
const (
	MarkClean  = "clean"
	MarkPaused = "paused"
	MarkTorn   = "torn"
	// MarkRestored is the state of the mark an admin restore puts at the
	// restored head: the area was set back, so a working copy that predates the
	// mark must not be merged on top of it.
	MarkRestored = "restored"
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
// no holder: the old holder's appends are refused from now on. Only the
// gateway itself (a system caller: its jobs and an operator's explicit admin
// action routed through them) may break a lease; any other caller is
// ErrReadOnly, whatever its write access.
func (c *Client) BreakLease(ctx context.Context, areaID string) (uint64, error) {
	epoch, _, err := c.breakLease(ctx, areaID, 0)
	return epoch, err
}

// BreakLeaseIf is BreakLease as a compare-and-break: the lease ends only while
// its epoch is still expected (the one a LeaseOf read showed). A lease that was
// given up and taken anew meanwhile has a newer epoch; breaking it would end a
// live run, so broken is false, nothing changes and epoch is the current one.
// expected 0 is an unconditional break.
func (c *Client) BreakLeaseIf(ctx context.Context, areaID string, expected uint64) (epoch uint64, broken bool, err error) {
	return c.breakLease(ctx, areaID, expected)
}

func (c *Client) breakLease(ctx context.Context, areaID string, expected uint64) (uint64, bool, error) {
	acc, err := c.resolve(ctx, areaID)
	if err != nil {
		return 0, false, err
	}
	if !acc.System || !acc.Writable {
		return 0, false, ErrReadOnly
	}
	var body []byte
	ctype := ""
	if expected != 0 {
		body, _ = json.Marshal(struct {
			Epoch uint64 `json:"epoch"`
		}{expected})
		ctype = ctypeJSON
	}
	tp := newTransport(acc, c.o.HTTP(acc.Target))
	resp, err := tp.do(ctx, http.MethodPost, "/lease/break", body, ctype)
	if err != nil {
		return 0, false, err
	}
	// A storage server before the compare answers {"epoch"} only: it broke.
	out := struct {
		Epoch  uint64 `json:"epoch"`
		Broken *bool  `json:"broken"`
	}{}
	if err := decodeBody(resp, maxSmallResponse, &out); err != nil {
		return 0, false, err
	}
	return out.Epoch, out.Broken == nil || *out.Broken, nil
}

// MarkHead puts a named mark of the given consistency state at the area's
// current head, under the lease epoch of ctx (WithLeaseEpoch), and returns the
// marked seq (0 for an empty area, which gets no mark). Only a system caller
// may.
func (c *Client) MarkHead(ctx context.Context, areaID, state string) (uint64, error) {
	acc, err := c.resolve(ctx, areaID)
	if err != nil {
		return 0, err
	}
	if !acc.System || !acc.Writable {
		return 0, ErrReadOnly
	}
	st, err := c.area(ctx, areaID, true)
	if err != nil {
		return 0, err
	}
	if err := st.refresh(ctx); err != nil {
		return 0, err
	}
	t := st.current()
	if t == nil || t.seq == 0 {
		return 0, nil
	}
	body, _ := json.Marshal(struct {
		Seq   uint64 `json:"seq"`
		Kind  string `json:"kind"`
		State string `json:"state"`
		Epoch uint64 `json:"epoch"`
	}{t.seq, MarkNamed, state, leaseEpoch(ctx)})
	resp, err := st.tp.do(ctx, http.MethodPost, "/snapshots", body, ctypeJSON)
	if err != nil {
		return 0, err
	}
	discard(resp)
	return t.seq, nil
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
	marks, _, err := tp.marks(ctx)
	return marks, err
}

// maxMarksResponse bounds the marks answer: the storage server's 10,000
// marks with a 4 KiB label each, in JSON.
const maxMarksResponse = 64 << 20

// marks lists the area's snapshot marks and the marks generation (the
// highest one issued to a mark). A storage server that predates them answers
// the route with 404 area.not_found: it holds no marks (generation nil, so
// no request carries a precondition that server would not know).
func (tp *transport) marks(ctx context.Context) ([]Mark, *uint64, error) {
	resp, err := tp.do(ctx, http.MethodGet, "/snapshots", nil, "")
	var se *storageError
	if errors.As(err, &se) && se.status == http.StatusNotFound && se.code == "area.not_found" {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	var out struct {
		Snapshots  []Mark `json:"snapshots"`
		Generation uint64 `json:"generation"`
	}
	if err := decodeBody(resp, maxMarksResponse, &out); err != nil {
		return nil, nil, err
	}
	return out.Snapshots, &out.Generation, nil
}

// deleteMark removes the auto mark m (admin; absent is fine) only while it
// is still m: a mark promoted to named or replaced since it was listed stays.
func (tp *transport) deleteMark(ctx context.Context, m Mark) error {
	q := url.Values{"kind": {m.Kind}, "time": {m.Time.UTC().Format(time.RFC3339Nano)}}
	resp, err := tp.do(ctx, http.MethodDelete, "/snapshots/"+strconv.FormatUint(m.Seq, 10)+"?"+q.Encode(), nil, "")
	if err != nil {
		return err
	}
	discard(resp)
	return nil
}
