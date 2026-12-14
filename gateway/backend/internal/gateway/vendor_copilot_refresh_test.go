// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/vendorauth"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	copilotRefreshGitHubToken = "gho_fake_github_token"
	copilotRefreshOldBearer   = "tid=old-bearer-DO-NOT-ECHO"
	copilotRefreshNewBearer   = "tid=new-bearer-DO-NOT-ECHO"
	copilotRefreshHost        = "https://api.business.githubcopilot.com"
)

// copilotExchangeEndpoint is a stand-in for GET /copilot_internal/v2/token that
// counts its calls and answers a configured status and body.
type copilotExchangeEndpoint struct {
	srv   *httptest.Server
	calls int32
}

func newCopilotExchangeEndpoint(t *testing.T, status int, body string) *copilotExchangeEndpoint {
	t.Helper()
	e := &copilotExchangeEndpoint{}
	e.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&e.calls, 1)
		if got := r.Header.Get("Authorization"); got != "token "+copilotRefreshGitHubToken {
			t.Errorf("exchange Authorization = %q, want the GitHub token", got)
		}
		// Widen the window two unserialized refreshers would race in.
		time.Sleep(20 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(e.srv.Close)
	return e
}

func (e *copilotExchangeEndpoint) endpoints() vendorauth.CopilotEndpoints {
	ep := vendorauth.DefaultCopilotEndpoints()
	ep.TokenExchangeURL = e.srv.URL
	return ep
}

func (e *copilotExchangeEndpoint) callCount() int { return int(atomic.LoadInt32(&e.calls)) }

func copilotExchangeBody(bearer, host string, expiry time.Time) string {
	return `{"token":"` + bearer + `","expires_at":` + strconv.FormatInt(expiry.Unix(), 10) +
		`,"sku":"copilot_for_business_seat","endpoints":{"api":"` + host + `"}}`
}

func staleCopilotTokens() vendorauth.TokenSet {
	return vendorauth.TokenSet{
		GitHubToken: copilotRefreshGitHubToken, AccessToken: copilotRefreshOldBearer,
		APIHost: copilotRefreshHost, ExpiresAt: time.Now().Add(time.Minute), PlanType: "copilot_for_business_seat",
	}
}

func newCopilotRefreshServer(t *testing.T, ts vendorauth.TokenSet, ep vendorauth.CopilotEndpoints) (*Server, *routing.MemoryStore) {
	t.Helper()
	cipher := newDispatchCipher(t)
	store := routing.NewMemoryStore()
	seedSubscriptionAccount(t, store, cipher, "acc_cp", routing.VendorGitHubCopilot, ts)
	return &Server{Cipher: cipher, Routes: store, vendorCopilotEndpoints: ep}, store
}

func TestCopilotRefreshReexchanges(t *testing.T) {
	ex := newCopilotExchangeEndpoint(t, http.StatusOK, copilotExchangeBody(copilotRefreshNewBearer, copilotRefreshHost, time.Now().Add(25*time.Minute)))
	s, store := newCopilotRefreshServer(t, staleCopilotTokens(), ex.endpoints())

	const n = 6
	var wg sync.WaitGroup
	type result struct {
		bearer, host string
		ok           bool
	}
	results := make(chan result, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			b, _, host, ok := s.resolveSubscriptionBearer(context.Background(), "acc_cp")
			results <- result{b, host, ok}
		}()
	}
	wg.Wait()
	close(results)
	for r := range results {
		if !r.ok || r.bearer != copilotRefreshNewBearer || r.host != copilotRefreshHost {
			t.Fatalf("resolve = %+v, want the new bearer and host", r)
		}
	}
	if got := ex.callCount(); got != 1 {
		t.Fatalf("exchange called %d times for %d concurrent calls, want 1", got, n)
	}
	_, ts := storedTokens(t, store, s.Cipher, "acc_cp")
	if ts.AccessToken != copilotRefreshNewBearer || ts.APIHost != copilotRefreshHost || ts.GitHubToken != copilotRefreshGitHubToken {
		t.Fatal("the persisted set is not the re-exchanged one (GitHub token kept)")
	}
}

func TestCopilotRefreshRejectedNeedsReconnect(t *testing.T) {
	for name, status := range map[string]int{"unauthorized": http.StatusUnauthorized, "no seat": http.StatusNotFound} {
		t.Run(name, func(t *testing.T) {
			ex := newCopilotExchangeEndpoint(t, status, `{"message":"nope"}`)
			s, store := newCopilotRefreshServer(t, staleCopilotTokens(), ex.endpoints())
			if b, _, _, ok := s.resolveSubscriptionBearer(context.Background(), "acc_cp"); ok || b != "" {
				t.Fatalf("resolve = (%q, %v), want no bearer", b, ok)
			}
			if acc, _ := store.VendorAccountByID(context.Background(), "acc_cp"); acc.Status != routing.VendorAccountStatusNeedsReconnect {
				t.Fatalf("status = %q, want needs_reconnect", acc.Status)
			}
		})
	}
}

func TestCopilotRefreshTransientFailOpen(t *testing.T) {
	ex := newCopilotExchangeEndpoint(t, http.StatusServiceUnavailable, `busy`)
	s, store := newCopilotRefreshServer(t, staleCopilotTokens(), ex.endpoints())
	if b, _, _, ok := s.resolveSubscriptionBearer(context.Background(), "acc_cp"); ok || b != "" {
		t.Fatalf("resolve = (%q, %v), want no bearer", b, ok)
	}
	if acc, _ := store.VendorAccountByID(context.Background(), "acc_cp"); acc.Status != routing.VendorAccountStatusActive {
		t.Fatalf("status = %q, want active", acc.Status)
	}
}

func TestCopilotRefreshForeignHostFailsClosed(t *testing.T) {
	ex := newCopilotExchangeEndpoint(t, http.StatusOK, copilotExchangeBody(copilotRefreshNewBearer, "https://evil.test", time.Now().Add(25*time.Minute)))
	s, store := newCopilotRefreshServer(t, staleCopilotTokens(), ex.endpoints())
	if b, _, host, ok := s.resolveSubscriptionBearer(context.Background(), "acc_cp"); ok || b != "" || host != "" {
		t.Fatalf("resolve = (%q, %q, %v), want nothing served", b, host, ok)
	}
	acc, ts := storedTokens(t, store, s.Cipher, "acc_cp")
	if acc.Status != routing.VendorAccountStatusActive {
		t.Fatalf("status = %q, want active", acc.Status)
	}
	if ts.AccessToken != copilotRefreshOldBearer {
		t.Fatal("a foreign-host exchange must not be persisted")
	}
}

// A stored API host that is not a Copilot host is never served, even with a valid,
// unexpired bearer: senders do not trust what the store holds.
func TestCopilotStoredForeignHostFailsClosed(t *testing.T) {
	ts := staleCopilotTokens()
	ts.ExpiresAt = time.Now().Add(time.Hour)
	ts.APIHost = "https://evil.test"
	ex := newCopilotExchangeEndpoint(t, http.StatusOK, copilotExchangeBody(copilotRefreshNewBearer, copilotRefreshHost, time.Now().Add(25*time.Minute)))
	s, store := newCopilotRefreshServer(t, ts, ex.endpoints())
	if b, _, host, ok := s.resolveSubscriptionBearer(context.Background(), "acc_cp"); ok || b != "" || host != "" {
		t.Fatalf("resolve = (%q, %q, %v), want nothing served", b, host, ok)
	}
	if acc, _ := store.VendorAccountByID(context.Background(), "acc_cp"); acc.Status != routing.VendorAccountStatusActive {
		t.Fatalf("status = %q, want active", acc.Status)
	}
}

// copilotExchangeSwitch is an exchange stand-in whose answer can change between
// calls, so one test can show a bad answer, the backoff and a later success.
type copilotExchangeSwitch struct {
	srv   *httptest.Server
	calls int32
	good  atomic.Bool
}

func newCopilotExchangeSwitch(t *testing.T, badHost string) *copilotExchangeSwitch {
	t.Helper()
	e := &copilotExchangeSwitch{}
	e.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&e.calls, 1)
		host := badHost
		if e.good.Load() {
			host = copilotRefreshHost
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, copilotExchangeBody(copilotRefreshNewBearer, host, time.Now().Add(25*time.Minute)))
	}))
	t.Cleanup(e.srv.Close)
	return e
}

func TestCopilotExchangeBackoff(t *testing.T) {
	e := newCopilotExchangeSwitch(t, "https://evil.example.com")
	ep := vendorauth.DefaultCopilotEndpoints()
	ep.TokenExchangeURL = e.srv.URL
	ts := staleCopilotTokens()
	ts.ExpiresAt = time.Now().Add(-time.Minute) // expired: the stored bearer is not usable
	s, store := newCopilotRefreshServer(t, ts, ep)
	clock := time.Now()
	s.now = func() time.Time { return clock }
	resolve := func() bool {
		b, _, _, ok := s.resolveSubscriptionBearer(context.Background(), "acc_cp")
		if ok || b != "" {
			t.Fatalf("resolve = (%q, %v), want fail closed", b, ok)
		}
		return ok
	}
	calls := func() int { return int(atomic.LoadInt32(&e.calls)) }

	for i := 0; i < 10; i++ {
		resolve()
		clock = clock.Add(time.Second)
	}
	if got := calls(); got != 1 {
		t.Fatalf("exchange called %d times for a burst inside the window, want 1", got)
	}
	if acc, _ := store.VendorAccountByID(context.Background(), "acc_cp"); acc.Status != routing.VendorAccountStatusActive {
		t.Fatalf("status = %q, want active", acc.Status)
	}

	clock = clock.Add(copilotExchangeBackoff)
	resolve()
	if got := calls(); got != 2 {
		t.Fatalf("exchange called %d times after the window, want 2", got)
	}
	resolve() // the post-window failure opened a new window
	if got := calls(); got != 2 {
		t.Fatalf("exchange called %d times inside the new window, want 2", got)
	}

	// A success clears the entry: the next failure is not suppressed by the old one.
	clock = clock.Add(copilotExchangeBackoff)
	e.good.Store(true)
	if b, _, _, ok := s.resolveSubscriptionBearer(context.Background(), "acc_cp"); !ok || b != copilotRefreshNewBearer {
		t.Fatalf("resolve after recovery = (%q, %v), want the new bearer", b, ok)
	}
	if got := calls(); got != 3 {
		t.Fatalf("exchange called %d times, want 3", got)
	}
	s.copilotExchangeFailedMu.Lock()
	n := len(s.copilotExchangeFailed)
	s.copilotExchangeFailedMu.Unlock()
	if n != 0 {
		t.Fatalf("backoff entries after success = %d, want 0", n)
	}
}

func TestCopilotExchangeBackoffKeepsUsableBearer(t *testing.T) {
	e := newCopilotExchangeSwitch(t, "https://evil.example.com")
	ep := vendorauth.DefaultCopilotEndpoints()
	ep.TokenExchangeURL = e.srv.URL
	ts := staleCopilotTokens() // fresh: outside the refresh buffer, so it is served during a backoff
	ts.ExpiresAt = time.Now().Add(time.Hour)
	s, _ := newCopilotRefreshServer(t, ts, ep)
	s.now = time.Now
	s.noteCopilotExchangeFailure("acc_cp", copilotExchangeBackoff)
	if b, _, _, ok := s.resolveSubscriptionBearer(context.Background(), "acc_cp"); !ok || b != copilotRefreshOldBearer {
		t.Fatalf("resolve = (%q, %v), want the still-valid stored bearer", b, ok)
	}
	if got := atomic.LoadInt32(&e.calls); got != 0 {
		t.Fatalf("exchange called %d times, want 0", got)
	}
}

func TestCopilotExchangeBackoffNotStartedByCancel(t *testing.T) {
	release := make(chan struct{})
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&calls, 1) == 1 {
			select {
			case <-release:
			case <-r.Context().Done():
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, copilotExchangeBody(copilotRefreshNewBearer, copilotRefreshHost, time.Now().Add(25*time.Minute)))
	}))
	t.Cleanup(func() { close(release); srv.Close() })
	ep := vendorauth.DefaultCopilotEndpoints()
	ep.TokenExchangeURL = srv.URL
	ts := staleCopilotTokens()
	ts.ExpiresAt = time.Now().Add(time.Minute) // inside the refresh buffer
	s, _ := newCopilotRefreshServer(t, ts, ep)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan bool)
	go func() {
		_, _, _, ok := s.resolveSubscriptionBearer(ctx, "acc_cp")
		done <- ok
	}()
	for atomic.LoadInt32(&calls) == 0 {
		time.Sleep(time.Millisecond)
	}
	cancel()
	if <-done {
		t.Fatal("a cancelled exchange served a bearer")
	}
	if b, _, _, ok := s.resolveSubscriptionBearer(context.Background(), "acc_cp"); !ok || b != copilotRefreshNewBearer {
		t.Fatalf("next resolve = (%q, %v), want an immediate fresh exchange", b, ok)
	}
	if got := atomic.LoadInt32(&calls); got != 2 {
		t.Fatalf("exchange called %d times, want 2", got)
	}
}
