// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areastore

import (
	"encoding/json"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// exclusive makes hArea exclusive.
func (e *env) exclusive() {
	e.t.Helper()
	d := grantDoc(0, hArea)
	d.Storage.Areas[0].Exclusive = true
	e.svc.Apply(d)
}

// restart closes the service (every store) and serves the same directory
// with a new one, as after a storage agent restart.
func (e *env) restart(exclusive bool) {
	e.t.Helper()
	e.srv.Close()
	_ = e.svc.Close()
	e.svc = New(e.dir, func() time.Time { e.mu.Lock(); defer e.mu.Unlock(); return e.now })
	e.svc.Apply(grantDoc(0, hArea))
	if exclusive {
		e.exclusive()
	}
	e.srv = httptest.NewServer(e.svc.Handler())
	e.t.Cleanup(func() { e.srv.Close(); _ = e.svc.Close() })
}

type acquireAnswer struct {
	Epoch     uint64    `json:"epoch"`
	ExpiresAt time.Time `json:"expires_at"`
}

func (e *env) acquire(holder string, ttl int64) acquireAnswer {
	e.t.Helper()
	var a acquireAnswer
	b := wantStatus(e.t, e.json("POST", "/lease/acquire", rwKey, acquireRequest{Holder: holder, TTLSeconds: ttl}), 200, "")
	if err := json.Unmarshal(b, &a); err != nil || a.Epoch == 0 {
		e.t.Fatalf("acquire answer %s", b)
	}
	return a
}

func (e *env) appendWith(epoch uint64, entries ...Entry) *httpAnswer {
	e.t.Helper()
	resp := e.json("POST", "/journal", rwKey, appendRequest{Entries: entries, Epoch: epoch})
	return &httpAnswer{status: resp.StatusCode, body: readBody(e.t, resp)}
}

type httpAnswer struct {
	status int
	body   []byte
}

func (a *httpAnswer) code() string {
	var v struct{ Code string }
	_ = json.Unmarshal(a.body, &v)
	return v.Code
}

func TestEpochSurvivesRestartAndFencesOldHolder(t *testing.T) {
	e := newEnv(t, 0)
	e.exclusive()
	e1 := e.acquire("host-a/inst-1", 30).Epoch
	if a := e.appendWith(e1, hEntry("f", "1", "")); a.status != 200 {
		t.Fatalf("append with the live epoch: %d %s", a.status, a.body)
	}
	var br struct{ Epoch uint64 }
	b := wantStatus(t, e.do("POST", "/lease/break", adminKey, nil), 200, "")
	_ = json.Unmarshal(b, &br)
	e2 := br.Epoch
	if e2 <= e1 {
		t.Fatalf("break epoch %d, want > %d", e2, e1)
	}

	e.restart(true)

	if a := e.appendWith(e1, hEntry("g", "1", "")); a.status != 409 || a.code() != codeFenced {
		t.Fatalf("late append of the old holder after a restart: %d %s", a.status, a.body)
	}
	e3 := e.acquire("host-b/inst-1", 30).Epoch
	if e3 <= e2 {
		t.Fatalf("epoch after restart %d, want > %d", e3, e2)
	}
	if a := e.appendWith(e1, hEntry("g", "1", "")); a.status != 409 || a.code() != codeFenced {
		t.Fatalf("old epoch against the new lease: %d %s", a.status, a.body)
	}
	if a := e.appendWith(e3, hEntry("g", "1", "")); a.status != 200 {
		t.Fatalf("new holder's append: %d %s", a.status, a.body)
	}
}

func TestLeaseExpiresOnStorageClock(t *testing.T) {
	e := newEnv(t, 0)
	e.exclusive()
	ep := e.acquire("holder-a", 30).Epoch
	// Another holder is refused while the lease is live, with its holder and
	// the time it has left.
	b := wantStatus(t, e.json("POST", "/lease/acquire", rwKey, acquireRequest{Holder: "holder-b", TTLSeconds: 30}), 409, codeLeased)
	var leased struct {
		Holder  string `json:"holder"`
		Expires int64  `json:"expires_in_seconds"`
	}
	_ = json.Unmarshal(b, &leased)
	if leased.Holder != "holder-a" || leased.Expires != 30 {
		t.Fatalf("leased answer %s", b)
	}
	e.advance(31 * time.Second)
	wantStatus(t, e.json("POST", "/lease/renew", rwKey, epochRequest{Epoch: ep}), 409, codeFenced)
	if a := e.appendWith(ep, hEntry("f", "1", "")); a.status != 409 || a.code() != codeFenced {
		t.Fatalf("append on an expired lease: %d %s", a.status, a.body)
	}
	next := e.acquire("holder-b", 30)
	if next.Epoch <= ep || !next.ExpiresAt.Equal(e.now.Add(30*time.Second)) {
		t.Fatalf("acquire after expiry %+v", next)
	}
}

func TestAppendWithoutEpochRefusedOnExclusive(t *testing.T) {
	e := newEnv(t, 0)
	// A shared area ignores the epoch: absent, zero or any value.
	if a := e.appendWith(0, hEntry("s", "1", "")); a.status != 200 {
		t.Fatalf("shared append without an epoch: %d %s", a.status, a.body)
	}
	if a := e.appendWith(99, hEntry("s", "2", strings.Repeat("1", 32))); a.status != 200 {
		t.Fatalf("shared append with an epoch: %d %s", a.status, a.body)
	}

	e.exclusive()
	// No lease at all.
	if a := e.appendWith(0, hEntry("f", "1", "")); a.status != 409 || a.code() != codeFenced {
		t.Fatalf("exclusive append without a lease: %d %s", a.status, a.body)
	}
	ep := e.acquire("holder", 30).Epoch
	if a := e.appendWith(0, hEntry("f", "1", "")); a.status != 409 || a.code() != codeFenced {
		t.Fatalf("exclusive append without an epoch: %d %s", a.status, a.body)
	}
	if a := e.appendWith(ep+1, hEntry("f", "1", "")); a.status != 409 || a.code() != codeFenced {
		t.Fatalf("exclusive append with a future epoch: %d %s", a.status, a.body)
	}
	if a := e.appendWith(ep, hEntry("f", "1", "")); a.status != 200 {
		t.Fatalf("exclusive append with the epoch: %d %s", a.status, a.body)
	}
	// A fenced append is not stored.
	var u AreaUsage
	_ = json.Unmarshal(wantStatus(t, e.do("GET", "/usage", roKey, nil), 200, ""), &u)
	if u.HeadSeq != 3 {
		t.Fatalf("head %d, want 3", u.HeadSeq)
	}
}

func TestLeaseRenewReleaseAndRead(t *testing.T) {
	e := newEnv(t, 0)
	e.exclusive()
	ep := e.acquire("holder-a", 30).Epoch
	e.advance(20 * time.Second)
	var rn struct {
		ExpiresAt time.Time `json:"expires_at"`
	}
	_ = json.Unmarshal(wantStatus(t, e.json("POST", "/lease/renew", rwKey, epochRequest{Epoch: ep}), 200, ""), &rn)
	if !rn.ExpiresAt.Equal(e.now.Add(30 * time.Second)) {
		t.Fatalf("renewed expiry %v", rn.ExpiresAt)
	}
	e.advance(20 * time.Second) // 40 s after the acquire, 20 s after the renew
	if a := e.appendWith(ep, hEntry("f", "1", "")); a.status != 200 {
		t.Fatalf("append on a renewed lease: %d %s", a.status, a.body)
	}
	var info LeaseInfo
	_ = json.Unmarshal(wantStatus(t, e.do("GET", "/lease", roKey, nil), 200, ""), &info)
	if info.Holder != "holder-a" || info.Epoch != ep || !info.ExpiresAt.Equal(rn.ExpiresAt) {
		t.Fatalf("lease %+v", info)
	}
	// A stale release changes nothing.
	wantStatus(t, e.json("POST", "/lease/release", rwKey, epochRequest{Epoch: ep + 5}), 204, "")
	_ = json.Unmarshal(wantStatus(t, e.do("GET", "/lease", roKey, nil), 200, ""), &info)
	if info.Holder != "holder-a" {
		t.Fatalf("a stale release dropped the lease: %+v", info)
	}
	wantStatus(t, e.json("POST", "/lease/release", rwKey, epochRequest{Epoch: ep}), 204, "")
	if a := e.appendWith(ep, hEntry("g", "1", "")); a.status != 409 || a.code() != codeFenced {
		t.Fatalf("append after the release: %d %s", a.status, a.body)
	}
	wantStatus(t, e.json("POST", "/lease/renew", rwKey, epochRequest{Epoch: ep}), 409, codeFenced)
	info = LeaseInfo{}
	_ = json.Unmarshal(wantStatus(t, e.do("GET", "/lease", roKey, nil), 200, ""), &info)
	if info.Holder != "" || info.Epoch != ep || !info.ExpiresAt.IsZero() {
		t.Fatalf("lease after the release %+v", info)
	}
	// The same holder re-acquiring gets a new epoch that fences its old run.
	e1 := e.acquire("holder-b", 30).Epoch
	e2 := e.acquire("holder-b", 30).Epoch
	if e2 <= e1 {
		t.Fatalf("re-acquire epoch %d, want > %d", e2, e1)
	}
	if a := e.appendWith(e1, hEntry("g", "1", "")); a.status != 409 {
		t.Fatalf("the holder's earlier run still writes: %d %s", a.status, a.body)
	}
}

func TestLeaseRequestBoundsAndAccess(t *testing.T) {
	e := newEnv(t, 0)
	for _, req := range []acquireRequest{
		{Holder: "", TTLSeconds: 30},
		{Holder: strings.Repeat("h", MaxLeaseHolder+1), TTLSeconds: 30},
		{Holder: "h", TTLSeconds: 0},
		{Holder: "h", TTLSeconds: 3601},
	} {
		wantStatus(t, e.json("POST", "/lease/acquire", rwKey, req), 400, codeInvalidRequest)
	}
	// The bounds themselves are fine, and a holder is opaque.
	e.acquire(strings.Repeat("\u00e9", MaxLeaseHolder/2), 1)
	e.advance(2 * time.Second)
	e.acquire("h", 3600)
	wantStatus(t, e.json("POST", "/lease/acquire", roKey, acquireRequest{Holder: "x", TTLSeconds: 30}), 403, codeForbidden)
	wantStatus(t, e.json("POST", "/lease/renew", roKey, epochRequest{Epoch: 1}), 403, codeForbidden)
	wantStatus(t, e.json("POST", "/lease/release", roKey, epochRequest{Epoch: 1}), 403, codeForbidden)
	wantStatus(t, e.do("POST", "/lease/break", rwKey, nil), 403, codeForbidden)
	wantStatus(t, e.do("GET", "/lease", "", nil), 401, codeUnauthorized)
}

// leaseFileOf reads an area's lease.json.
func leaseFileOf(t *testing.T, dir string) leaseDoc {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, hArea, leaseFile))
	if err != nil {
		t.Fatal(err)
	}
	var d leaseDoc
	if err := json.Unmarshal(raw, &d); err != nil {
		t.Fatal(err)
	}
	return d
}

func TestLeaseIsDurableBeforeTheAnswer(t *testing.T) {
	s, dir, c := newStore(t)
	ep, _, err := s.Acquire("holder", 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if d := leaseFileOf(t, dir); d.Epoch != ep || d.HighWater != ep || d.Holder != "holder" {
		t.Fatalf("lease.json after acquire %+v", d)
	}
	b, err := s.Break()
	if err != nil {
		t.Fatal(err)
	}
	if d := leaseFileOf(t, dir); d.Epoch != b || d.HighWater != b || d.Holder != "" {
		t.Fatalf("lease.json after break %+v", d)
	}
	_ = s.Close()
	s = openStore(t, dir, c)
	info, err := s.Lease()
	if err != nil || info.Epoch != b || info.Holder != "" {
		t.Fatalf("lease after reopen %+v %v", info, err)
	}
}

// A crash between the fsync of a lease temp file and its rename leaves the
// old lease.json and the temp file. The epoch in the temp file may have been
// about to be issued, so reopening raises the high-water mark past it, makes
// that durable, and keeps the old lease (whose holder never lost it).
func TestEpochHighWaterSurvivesCrashBeforeRename(t *testing.T) {
	s, dir, c := newStore(t)
	clk := c
	ep, _, err := s.Acquire("holder", 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	areaDir := filepath.Join(dir, hArea)
	crashed, _ := json.Marshal(leaseDoc{Epoch: ep + 6, HighWater: ep + 6})
	if err := os.WriteFile(filepath.Join(areaDir, "."+leaseFile+tmpMarker+"0a0b0c0d0e0f"), crashed, 0o600); err != nil {
		t.Fatal(err)
	}
	// A torn temp file (never fsynced, never answered) is ignored.
	if err := os.WriteFile(filepath.Join(areaDir, "."+leaseFile+tmpMarker+"ffffffffffff"), []byte(`{"epoch":99`), 0o600); err != nil {
		t.Fatal(err)
	}

	s = openStore(t, dir, clk)
	if d := leaseFileOf(t, dir); d.HighWater != ep+6 || d.Epoch != ep || d.Holder != "holder" {
		t.Fatalf("lease.json after reopen %+v", d)
	}
	if left, _ := filepath.Glob(filepath.Join(areaDir, "."+leaseFile+"*")); len(left) != 0 {
		t.Fatalf("temp files left: %v", left)
	}
	// The old lease is still the current one.
	if _, _, err := s.AppendFenced([]Entry{put("f", "", "1")}, ep); err != nil {
		t.Fatalf("append of the live holder: %v", err)
	}
	_ = s.Close()
	// The raised mark is durable: a second reopen without the temp file
	// still issues past it.
	s = openStore(t, dir, clk)
	next, err := s.Break()
	if err != nil || next != ep+7 {
		t.Fatalf("epoch after the crash %d %v, want %d", next, err, ep+7)
	}
}

func TestCorruptLeaseFileRefusesOpen(t *testing.T) {
	s, dir, c := newStore(t)
	_ = s.Close()
	if err := os.WriteFile(filepath.Join(dir, hArea, leaseFile), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(dir, hArea, c.now); err == nil || !strings.Contains(err.Error(), "lease.json") {
		t.Fatalf("open with a corrupt lease.json: %v", err)
	}
}

// TestBreakIfComparesTheEpoch: a break that names the epoch it observed
// breaks only that lease; a lease that moved on (a new run of the same holder
// included) is left alone and the answer says so. No epoch is today's break.
func TestBreakIfComparesTheEpoch(t *testing.T) {
	e := newEnv(t, 0)
	e.exclusive()
	first := e.acquire("srv/ctr", 3600).Epoch
	wantStatus(t, e.json("POST", "/lease/release", rwKey, epochRequest{Epoch: first}), 204, "")
	second := e.acquire("srv/ctr", 3600).Epoch // the same holder string, a new run
	if second <= first {
		t.Fatalf("epochs %d then %d", first, second)
	}
	var got struct {
		Epoch  uint64 `json:"epoch"`
		Broken bool   `json:"broken"`
	}
	body := wantStatus(t, e.json("POST", "/lease/break", adminKey, map[string]uint64{"epoch": first}), 200, "")
	if err := json.Unmarshal(body, &got); err != nil || got.Broken || got.Epoch != second {
		t.Fatalf("stale break %s (%v): want broken=false at epoch %d", body, err, second)
	}
	if l := e.lease(); l.Holder != "srv/ctr" || l.Epoch != second {
		t.Fatalf("lease after a stale break: %+v", l)
	}
	body = wantStatus(t, e.json("POST", "/lease/break", adminKey, map[string]uint64{"epoch": second}), 200, "")
	if err := json.Unmarshal(body, &got); err != nil || !got.Broken || got.Epoch <= second {
		t.Fatalf("matching break %s (%v)", body, err)
	}
	if l := e.lease(); l.Holder != "" {
		t.Fatalf("lease after the break: %+v", l)
	}
	body = wantStatus(t, e.do("POST", "/lease/break", adminKey, nil), 200, "")
	if err := json.Unmarshal(body, &got); err != nil || !got.Broken {
		t.Fatalf("unconditional break %s (%v)", body, err)
	}
	// An empty body of unknown length (chunked, Content-Length -1) is no
	// body either: the break is unconditional.
	e.acquire("srv/ctr", 3600)
	body = wantStatus(t, e.do("POST", "/lease/break", adminKey, io.MultiReader()), 200, "")
	if err := json.Unmarshal(body, &got); err != nil || !got.Broken {
		t.Fatalf("break with an empty chunked body %s (%v)", body, err)
	}
}

func (e *env) lease() LeaseInfo {
	e.t.Helper()
	var info LeaseInfo
	if err := json.Unmarshal(wantStatus(e.t, e.do("GET", "/lease", roKey, nil), 200, ""), &info); err != nil {
		e.t.Fatal(err)
	}
	return info
}
