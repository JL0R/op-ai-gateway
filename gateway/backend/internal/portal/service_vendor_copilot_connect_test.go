// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/vendorauth"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	copilotTestGitHubToken = "gho_x"
	copilotTestBearer      = "tid=fake-copilot-bearer"
	copilotTestAPIHost     = "https://api.business.githubcopilot.com"
)

// copilotStub is an httptest stand-in for the GitHub side of the Copilot connect
// (device code, access token, token exchange) and, through a rewriting transport,
// for the Copilot API host's /models.
type copilotStub struct {
	srv *httptest.Server

	mu             sync.Mutex
	pollStatus     int
	pollBody       string
	pollDelay      time.Duration
	exchangeStatus int
	exchangeBody   string
	deviceCalls    int
	pollCalls      int
	exchangeCalls  int
	modelsCalls    int
	modelsAuth     string
	// exchangeEntered, when set, receives (non-blocking) once per exchange call;
	// exchangeHold, when set, blocks every exchange until it is closed.
	exchangeEntered chan struct{}
	exchangeHold    chan struct{}
	// modelsBody, when set, replaces the default one-model /models answer.
	modelsBody string
}

func newCopilotStub(t *testing.T) *copilotStub {
	t.Helper()
	stub := &copilotStub{
		pollStatus:     http.StatusOK,
		pollBody:       `{"error":"authorization_pending"}`,
		exchangeStatus: http.StatusOK,
		exchangeBody: `{"token":"` + copilotTestBearer + `","expires_at":` + strconv.FormatInt(time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC).Unix(), 10) +
			`,"sku":"copilot_for_business_seat","endpoints":{"api":"` + copilotTestAPIHost + `"}}`,
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/login/device/code", func(w http.ResponseWriter, _ *http.Request) {
		stub.mu.Lock()
		stub.deviceCalls++
		stub.mu.Unlock()
		writeDeviceJSON(w, http.StatusOK, `{"device_code":"dc-123","user_code":"ABCD-1234","verification_uri":"https://github.com/login/device","interval":5,"expires_in":900}`)
	})
	mux.HandleFunc("/login/oauth/access_token", func(w http.ResponseWriter, _ *http.Request) {
		stub.mu.Lock()
		stub.pollCalls++
		status, body, delay := stub.pollStatus, stub.pollBody, stub.pollDelay
		stub.mu.Unlock()
		time.Sleep(delay)
		writeDeviceJSON(w, status, body)
	})
	mux.HandleFunc("/copilot_internal/v2/token", func(w http.ResponseWriter, _ *http.Request) {
		stub.mu.Lock()
		stub.exchangeCalls++
		status, body := stub.exchangeStatus, stub.exchangeBody
		entered, hold := stub.exchangeEntered, stub.exchangeHold
		stub.mu.Unlock()
		if entered != nil {
			select {
			case entered <- struct{}{}:
			default:
			}
		}
		if hold != nil {
			<-hold
		}
		writeDeviceJSON(w, status, body)
	})
	mux.HandleFunc("/models", func(w http.ResponseWriter, r *http.Request) {
		stub.mu.Lock()
		stub.modelsCalls++
		stub.modelsAuth = r.Header.Get("Authorization")
		body := stub.modelsBody
		stub.mu.Unlock()
		if body != "" {
			_, _ = io.WriteString(w, body)
			return
		}
		_, _ = io.WriteString(w, `{"data":[{"id":"gpt-4.1","name":"GPT 4.1","capabilities":{"type":"chat"},"supported_endpoints":["/chat/completions","/responses"]}]}`)
	})
	stub.srv = httptest.NewServer(mux)
	t.Cleanup(stub.srv.Close)
	return stub
}

func (s *copilotStub) endpoints() vendorauth.CopilotEndpoints {
	return vendorauth.CopilotEndpoints{
		ClientID:         vendorauth.CopilotClientID,
		DeviceCodeURL:    s.srv.URL + "/login/device/code",
		AccessTokenURL:   s.srv.URL + "/login/oauth/access_token",
		TokenExchangeURL: s.srv.URL + "/copilot_internal/v2/token",
		UserURL:          s.srv.URL + "/copilot_internal/user",
	}
}

func (s *copilotStub) setPoll(status int, body string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pollStatus, s.pollBody = status, body
}

func (s *copilotStub) setExchange(status int, body string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.exchangeStatus, s.exchangeBody = status, body
}

func (s *copilotStub) counts() (device, poll, exchange int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.deviceCalls, s.pollCalls, s.exchangeCalls
}

// rewriteTransport sends every request, whatever its host, to the stub: the
// production host allowlist stays on, only the network path is redirected.
type rewriteTransport struct{ target *url.URL }

func (rt rewriteTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.URL.Scheme, r.URL.Host = rt.target.Scheme, rt.target.Host
	return http.DefaultTransport.RoundTrip(r)
}

func newCopilotConnectTestService(t *testing.T) (*Service, *routing.MemoryStore, *copilotStub) {
	t.Helper()
	now := time.Date(2026, 10, 7, 12, 0, 0, 0, time.UTC)
	svc, routeStore := newVendorAccountTestService(t, now)
	setVendorSetting(t, svc, vendorSubscriptionsEnabledKey, true)
	stub := newCopilotStub(t)
	svc.vendorConnect.copilot = stub.endpoints()
	target, _ := url.Parse(stub.srv.URL)
	svc.vendorDiscovery.client = &http.Client{Transport: rewriteTransport{target: target}}
	// The default fake discoverers know no Copilot; the portal calls vendorauth's
	// Copilot discovery directly through the injected client above.
	return svc, routeStore, stub
}

func TestCopilotDeviceConnectHappyPath(t *testing.T) {
	svc, routeStore, stub := newCopilotConnectTestService(t)
	acc := createSubscriptionAccount(t, svc, ownerToken(), routing.VendorGitHubCopilot, "Copilot")
	ctx := context.Background()

	userCode, verificationURL, err := svc.BeginVendorAccountDeviceConnect(ctx, ownerToken(), acc.ID)
	if err != nil || userCode != "ABCD-1234" || verificationURL != "https://github.com/login/device" {
		t.Fatalf("begin = (%q, %q, %v)", userCode, verificationURL, err)
	}
	// The first poll waits one interval (RFC 8628): too early it is not sent.
	if connected, err := svc.PollVendorAccountDeviceConnect(ctx, ownerToken(), acc.ID); err != nil || connected {
		t.Fatalf("early poll = (%v, %v), want (false, nil)", connected, err)
	}
	if _, poll, _ := stub.counts(); poll != 0 {
		t.Fatalf("upstream polls = %d, want 0 before the first interval", poll)
	}
	advanceClock(svc, 6*time.Second)
	connected, err := svc.PollVendorAccountDeviceConnect(ctx, ownerToken(), acc.ID)
	if err != nil || connected {
		t.Fatalf("pending poll = (%v, %v), want (false, nil)", connected, err)
	}
	// Past the next interval GitHub now reports the token.
	advanceClock(svc, 6*time.Second)
	stub.setPoll(http.StatusOK, `{"access_token":"`+copilotTestGitHubToken+`","token_type":"bearer"}`)
	connected, err = svc.PollVendorAccountDeviceConnect(ctx, ownerToken(), acc.ID)
	if err != nil || !connected {
		t.Fatalf("done poll = (%v, %v), want (true, nil)", connected, err)
	}

	dto, err := svc.GetVendorAccount(ctx, ownerToken(), acc.ID)
	if err != nil {
		t.Fatalf("GetVendorAccount: %v", err)
	}
	if !dto.SubscriptionConnected || dto.Status != routing.VendorAccountStatusActive {
		t.Fatalf("dto = %+v, want a connected active account", dto)
	}
	_, ts := storedTokenSet(t, routeStore, svc, acc.ID)
	if ts.GitHubToken != copilotTestGitHubToken || ts.AccessToken != copilotTestBearer || ts.APIHost != copilotTestAPIHost {
		t.Fatalf("stored set = %+v, want the exchanged GitHub token, bearer and host", ts)
	}
	rows, err := routeStore.VendorAccountModels(ctx, acc.ID)
	// The stub's /models names no completion model, so discovery adds the
	// editor's default ghost-text model behind the discovered chat model.
	if err != nil || len(rows) != 2 || rows[0].UpstreamModel != "gpt-4.1" || rows[1].UpstreamModel != vendorauth.CopilotDefaultCompletionModel {
		t.Fatalf("model rows = %+v, %v, want the discovered gpt-4.1 and the default completion model", rows, err)
	}
	if got := strings.Join(rows[0].Endpoints, ","); got != "/chat/completions,/responses" {
		t.Fatalf("row endpoints = %q", got)
	}
	if stub.modelsAuth != "Bearer "+copilotTestBearer {
		t.Fatalf("discovery auth = %q, want the exchanged bearer", stub.modelsAuth)
	}
}

func TestCopilotDeviceConnectHonoursInterval(t *testing.T) {
	svc, _, stub := newCopilotConnectTestService(t)
	acc := createSubscriptionAccount(t, svc, ownerToken(), routing.VendorGitHubCopilot, "Copilot")
	ctx := context.Background()
	if _, _, err := svc.BeginVendorAccountDeviceConnect(ctx, ownerToken(), acc.ID); err != nil {
		t.Fatalf("begin: %v", err)
	}
	advanceClock(svc, 6*time.Second)
	for i := 0; i < 3; i++ {
		if connected, err := svc.PollVendorAccountDeviceConnect(ctx, ownerToken(), acc.ID); err != nil || connected {
			t.Fatalf("poll %d = (%v, %v)", i, connected, err)
		}
	}
	if _, poll, _ := stub.counts(); poll != 1 {
		t.Fatalf("upstream polls = %d, want 1 within the interval", poll)
	}
	now := svc.clock().Add(6 * time.Second)
	svc.clock = func() time.Time { return now }
	if _, err := svc.PollVendorAccountDeviceConnect(ctx, ownerToken(), acc.ID); err != nil {
		t.Fatalf("poll after interval: %v", err)
	}
	if _, poll, _ := stub.counts(); poll != 2 {
		t.Fatalf("upstream polls = %d, want 2 after the interval", poll)
	}
}

func TestCopilotDeviceConnectSlowDown(t *testing.T) {
	svc, _, stub := newCopilotConnectTestService(t)
	acc := createSubscriptionAccount(t, svc, ownerToken(), routing.VendorGitHubCopilot, "Copilot")
	ctx := context.Background()
	if _, _, err := svc.BeginVendorAccountDeviceConnect(ctx, ownerToken(), acc.ID); err != nil {
		t.Fatalf("begin: %v", err)
	}
	advanceClock(svc, 6*time.Second)
	start := svc.clock()
	stub.setPoll(http.StatusOK, `{"error":"slow_down"}`)
	if connected, err := svc.PollVendorAccountDeviceConnect(ctx, ownerToken(), acc.ID); err != nil || connected {
		t.Fatalf("slow_down poll = (%v, %v)", connected, err)
	}
	p := pendingDeviceConnect(t, svc, acc.ID)
	if want := start.Add(10 * time.Second); p.interval != 10*time.Second || !p.nextPollAt.Equal(want) {
		t.Fatalf("interval = %v, nextPollAt = %v, want 10s / %v", p.interval, p.nextPollAt, want)
	}
	// 6 s later is still inside interval + 5 s: no upstream call.
	now := start.Add(6 * time.Second)
	svc.clock = func() time.Time { return now }
	if _, err := svc.PollVendorAccountDeviceConnect(ctx, ownerToken(), acc.ID); err != nil {
		t.Fatalf("early poll: %v", err)
	}
	if _, poll, _ := stub.counts(); poll != 1 {
		t.Fatalf("upstream polls = %d, want 1", poll)
	}
}

func TestCopilotDeviceConnectPollErrorIsTerminal(t *testing.T) {
	svc, _, stub := newCopilotConnectTestService(t)
	acc := createSubscriptionAccount(t, svc, ownerToken(), routing.VendorGitHubCopilot, "Copilot")
	ctx := context.Background()
	if _, _, err := svc.BeginVendorAccountDeviceConnect(ctx, ownerToken(), acc.ID); err != nil {
		t.Fatalf("begin: %v", err)
	}
	advanceClock(svc, 6*time.Second)
	// An unknown error code arrives as HTTP 200.
	stub.setPoll(http.StatusOK, `{"error":"incorrect_device_code"}`)
	if _, err := svc.PollVendorAccountDeviceConnect(ctx, ownerToken(), acc.ID); !errors.Is(err, ErrVendorAccountConnectUpstream) {
		t.Fatalf("err = %v, want ErrVendorAccountConnectUpstream", err)
	}
	if svc.vendorDeviceConnect.count() != 0 {
		t.Fatal("a poll error must clear the pending entry")
	}
}

// advanceClock moves the service's injected clock forward by d.
func advanceClock(svc *Service, d time.Duration) {
	now := svc.clock().Add(d)
	svc.clock = func() time.Time { return now }
}

func TestCopilotDeviceConnectConcurrentPollsHitUpstreamOnce(t *testing.T) {
	svc, _, stub := newCopilotConnectTestService(t)
	acc := createSubscriptionAccount(t, svc, ownerToken(), routing.VendorGitHubCopilot, "Copilot")
	ctx := context.Background()
	if _, _, err := svc.BeginVendorAccountDeviceConnect(ctx, ownerToken(), acc.ID); err != nil {
		t.Fatalf("begin: %v", err)
	}
	advanceClock(svc, 6*time.Second)
	stub.mu.Lock()
	stub.pollDelay = 150 * time.Millisecond
	stub.mu.Unlock()

	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if connected, err := svc.PollVendorAccountDeviceConnect(ctx, ownerToken(), acc.ID); err != nil || connected {
				t.Errorf("poll = (%v, %v)", connected, err)
			}
		}()
	}
	wg.Wait()
	if _, poll, _ := stub.counts(); poll != 1 {
		t.Fatalf("upstream polls = %d, want 1 for two concurrent polls", poll)
	}
}

func TestCopilotDeviceConnectRetriesExchangeAfterTransientFailure(t *testing.T) {
	svc, routeStore, stub := newCopilotConnectTestService(t)
	acc := createSubscriptionAccount(t, svc, ownerToken(), routing.VendorGitHubCopilot, "Copilot")
	ctx := context.Background()
	if _, _, err := svc.BeginVendorAccountDeviceConnect(ctx, ownerToken(), acc.ID); err != nil {
		t.Fatalf("begin: %v", err)
	}
	advanceClock(svc, 6*time.Second)
	okExchange := stub.exchangeBody
	stub.setPoll(http.StatusOK, `{"access_token":"`+copilotTestGitHubToken+`"}`)
	stub.setExchange(http.StatusBadGateway, `oops`)

	if _, err := svc.PollVendorAccountDeviceConnect(ctx, ownerToken(), acc.ID); !errors.Is(err, ErrVendorAccountConnectUpstream) {
		t.Fatalf("first poll err = %v, want ErrVendorAccountConnectUpstream", err)
	}
	if svc.vendorDeviceConnect.count() != 1 {
		t.Fatal("a transient exchange failure must keep the pending entry")
	}
	advanceClock(svc, 6*time.Second)
	stub.setExchange(http.StatusOK, okExchange)
	connected, err := svc.PollVendorAccountDeviceConnect(ctx, ownerToken(), acc.ID)
	if err != nil || !connected {
		t.Fatalf("retry poll = (%v, %v), want (true, nil)", connected, err)
	}
	if _, poll, _ := stub.counts(); poll != 1 {
		t.Fatalf("device polls = %d, want 1 (the retry must not poll GitHub again)", poll)
	}
	if _, ts := storedTokenSet(t, routeStore, svc, acc.ID); ts.GitHubToken != copilotTestGitHubToken {
		t.Fatalf("stored set = %+v", ts)
	}
}

func TestCopilotDeviceConnectNoSeatClearsPending(t *testing.T) {
	svc, _, stub := newCopilotConnectTestService(t)
	acc := createSubscriptionAccount(t, svc, ownerToken(), routing.VendorGitHubCopilot, "Copilot")
	ctx := context.Background()
	if _, _, err := svc.BeginVendorAccountDeviceConnect(ctx, ownerToken(), acc.ID); err != nil {
		t.Fatalf("begin: %v", err)
	}
	advanceClock(svc, 6*time.Second)
	stub.setPoll(http.StatusOK, `{"access_token":"`+copilotTestGitHubToken+`"}`)
	stub.setExchange(http.StatusNotFound, `{}`)
	if _, err := svc.PollVendorAccountDeviceConnect(ctx, ownerToken(), acc.ID); !errors.Is(err, ErrVendorAccountConnectNoCopilotSeat) {
		t.Fatalf("err = %v, want ErrVendorAccountConnectNoCopilotSeat", err)
	}
	if svc.vendorDeviceConnect.count() != 0 {
		t.Fatal("a no-seat result must clear the pending entry")
	}
}

// syncClock is a mutex-guarded injected clock for tests whose polls run
// concurrently with a clock advance (replacing svc.clock there would race).
type syncClock struct {
	mu  sync.Mutex
	now time.Time
}

func installSyncClock(svc *Service) *syncClock {
	c := &syncClock{now: svc.clock()}
	svc.clock = c.Now
	return c
}

func (c *syncClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *syncClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// failUpdateVendorAccountStore fails UpdateVendorAccount (the persist step of a
// connect) while err is set, on an otherwise real routing.Store.
type failUpdateVendorAccountStore struct {
	routing.Store
	mu  sync.Mutex
	err error
}

func (s *failUpdateVendorAccountStore) setErr(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.err = err
}

func (s *failUpdateVendorAccountStore) UpdateVendorAccount(ctx context.Context, acc routing.VendorAccount) error {
	s.mu.Lock()
	err := s.err
	s.mu.Unlock()
	if err != nil {
		return err
	}
	return s.Store.UpdateVendorAccount(ctx, acc)
}

// copilotSpentCodeAnswer is what a poll of an already spent device code gets.
const copilotSpentCodeAnswer = `{"error":"incorrect_device_code"}`

// #479 path 1: the exchange outlasts the poll interval and a second poll arrives
// meanwhile. It must answer "pending" without polling the (spent) device code,
// and the first poll connects the account.
func TestCopilotDeviceConnectSlowExchangeConcurrentPollAnswersPending(t *testing.T) {
	svc, routeStore, stub := newCopilotConnectTestService(t)
	acc := createSubscriptionAccount(t, svc, ownerToken(), routing.VendorGitHubCopilot, "Copilot")
	ctx := context.Background()
	if _, _, err := svc.BeginVendorAccountDeviceConnect(ctx, ownerToken(), acc.ID); err != nil {
		t.Fatalf("begin: %v", err)
	}
	clock := installSyncClock(svc)
	clock.advance(6 * time.Second)
	stub.setPoll(http.StatusOK, `{"access_token":"`+copilotTestGitHubToken+`"}`)
	entered, hold := make(chan struct{}, 1), make(chan struct{})
	stub.mu.Lock()
	stub.exchangeEntered, stub.exchangeHold = entered, hold
	stub.mu.Unlock()
	released := false
	release := func() {
		if !released {
			released = true
			close(hold)
		}
	}
	t.Cleanup(release)

	type result struct {
		connected bool
		err       error
	}
	first := make(chan result, 1)
	go func() {
		connected, err := svc.PollVendorAccountDeviceConnect(ctx, ownerToken(), acc.ID)
		first <- result{connected, err}
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the first poll never reached the token exchange")
	}
	// GitHub has spent the device code; the exchange is still running past the
	// poll interval when the frontend polls again.
	stub.setPoll(http.StatusOK, copilotSpentCodeAnswer)
	clock.advance(11 * time.Second)
	if connected, err := svc.PollVendorAccountDeviceConnect(ctx, ownerToken(), acc.ID); err != nil || connected {
		t.Fatalf("concurrent poll = (%v, %v), want (false, nil): pending while the first poll runs", connected, err)
	}
	release()
	got := <-first
	if got.err != nil || !got.connected {
		t.Fatalf("first poll = (%v, %v), want (true, nil)", got.connected, got.err)
	}
	if _, poll, exchange := stub.counts(); poll != 1 || exchange != 1 {
		t.Fatalf("device polls = %d, exchanges = %d, want 1 and 1", poll, exchange)
	}
	if _, ts := storedTokenSet(t, routeStore, svc, acc.ID); ts.GitHubToken != copilotTestGitHubToken || ts.AccessToken != copilotTestBearer {
		t.Fatalf("stored set = %+v, want the exchanged set", ts)
	}
	if svc.vendorDeviceConnect.count() != 0 {
		t.Fatal("a connected poll must clear the pending entry")
	}
}

// #479 path 2: the exchange succeeds but the persist fails. The next poll retries
// exchange + persist with the held GitHub token and never polls the device code.
func TestCopilotDeviceConnectRetriesPersistWithoutPollingDeviceCode(t *testing.T) {
	svc, routeStore, stub := newCopilotConnectTestService(t)
	failing := &failUpdateVendorAccountStore{Store: svc.routes}
	svc.routes = failing
	acc := createSubscriptionAccount(t, svc, ownerToken(), routing.VendorGitHubCopilot, "Copilot")
	ctx := context.Background()
	if _, _, err := svc.BeginVendorAccountDeviceConnect(ctx, ownerToken(), acc.ID); err != nil {
		t.Fatalf("begin: %v", err)
	}
	advanceClock(svc, 6*time.Second)
	stub.setPoll(http.StatusOK, `{"access_token":"`+copilotTestGitHubToken+`"}`)
	storeErr := errors.New("store unavailable")
	failing.setErr(storeErr)
	if _, err := svc.PollVendorAccountDeviceConnect(ctx, ownerToken(), acc.ID); !errors.Is(err, storeErr) {
		t.Fatalf("first poll err = %v, want the persist failure", err)
	}
	if p := pendingDeviceConnect(t, svc, acc.ID); p.githubToken != copilotTestGitHubToken || p.inFlight {
		t.Fatalf("pending after a persist failure: token held = %v, in flight = %v; want held and released",
			p.githubToken == copilotTestGitHubToken, p.inFlight)
	}

	stub.setPoll(http.StatusOK, copilotSpentCodeAnswer)
	failing.setErr(nil)
	advanceClock(svc, 6*time.Second)
	connected, err := svc.PollVendorAccountDeviceConnect(ctx, ownerToken(), acc.ID)
	if err != nil || !connected {
		t.Fatalf("retry poll = (%v, %v), want (true, nil)", connected, err)
	}
	if _, poll, exchange := stub.counts(); poll != 1 || exchange != 2 {
		t.Fatalf("device polls = %d, exchanges = %d, want 1 (never re-polled) and 2 (exchange retried)", poll, exchange)
	}
	if _, ts := storedTokenSet(t, routeStore, svc, acc.ID); ts.GitHubToken != copilotTestGitHubToken {
		t.Fatalf("stored set = %+v", ts)
	}
}

// Every return path of a Copilot poll releases the in-flight mark, so the next
// poll after the interval goes upstream again.
func TestCopilotDeviceConnectReleasesInFlightOnEveryPath(t *testing.T) {
	svc, _, stub := newCopilotConnectTestService(t)
	acc := createSubscriptionAccount(t, svc, ownerToken(), routing.VendorGitHubCopilot, "Copilot")
	ctx := context.Background()
	if _, _, err := svc.BeginVendorAccountDeviceConnect(ctx, ownerToken(), acc.ID); err != nil {
		t.Fatalf("begin: %v", err)
	}
	assertReleased := func(step string) {
		t.Helper()
		if p := pendingDeviceConnect(t, svc, acc.ID); p.inFlight {
			t.Fatalf("%s: the in-flight mark was not released", step)
		}
	}
	// authorization_pending.
	advanceClock(svc, 6*time.Second)
	if _, err := svc.PollVendorAccountDeviceConnect(ctx, ownerToken(), acc.ID); err != nil {
		t.Fatalf("pending poll: %v", err)
	}
	assertReleased("pending")
	// slow_down.
	advanceClock(svc, 6*time.Second)
	stub.setPoll(http.StatusOK, `{"error":"slow_down"}`)
	if _, err := svc.PollVendorAccountDeviceConnect(ctx, ownerToken(), acc.ID); err != nil {
		t.Fatalf("slow_down poll: %v", err)
	}
	assertReleased("slow_down")
	// A transient exchange failure (error return).
	advanceClock(svc, 11*time.Second)
	stub.setPoll(http.StatusOK, `{"access_token":"`+copilotTestGitHubToken+`"}`)
	stub.setExchange(http.StatusBadGateway, `oops`)
	if _, err := svc.PollVendorAccountDeviceConnect(ctx, ownerToken(), acc.ID); !errors.Is(err, ErrVendorAccountConnectUpstream) {
		t.Fatalf("exchange poll err = %v, want ErrVendorAccountConnectUpstream", err)
	}
	assertReleased("exchange error")
	// The next poll after the interval proceeds (another exchange attempt).
	advanceClock(svc, 11*time.Second)
	if _, err := svc.PollVendorAccountDeviceConnect(ctx, ownerToken(), acc.ID); !errors.Is(err, ErrVendorAccountConnectUpstream) {
		t.Fatalf("retry poll err = %v, want ErrVendorAccountConnectUpstream", err)
	}
	if _, poll, exchange := stub.counts(); poll != 3 || exchange != 2 {
		t.Fatalf("device polls = %d, exchanges = %d, want 3 and 2", poll, exchange)
	}
}

func copilotImport(t *testing.T, svc *Service, id string) (VendorAccountDTO, error) {
	t.Helper()
	return svc.ConnectVendorAccountImport(context.Background(), ownerToken(), id, ConnectVendorAccountImportRequest{AccessToken: copilotTestGitHubToken})
}

func TestCopilotImportExchangesGitHubToken(t *testing.T) {
	svc, routeStore, _ := newCopilotConnectTestService(t)
	acc := createSubscriptionAccount(t, svc, ownerToken(), routing.VendorGitHubCopilot, "Copilot")

	dto, err := copilotImport(t, svc, acc.ID)
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	row, ts := storedTokenSet(t, routeStore, svc, acc.ID)
	if ts.GitHubToken != copilotTestGitHubToken || ts.AccessToken != copilotTestBearer || ts.APIHost != copilotTestAPIHost || ts.PlanType != "copilot_for_business_seat" {
		t.Fatalf("stored set = %+v", ts)
	}
	if !dto.SubscriptionConnected || row.Status != routing.VendorAccountStatusActive {
		t.Fatalf("dto = %+v, row status = %q", dto, row.Status)
	}
	raw, _ := json.Marshal(dto)
	if strings.Contains(string(raw), copilotTestGitHubToken) || strings.Contains(string(raw), copilotTestBearer) {
		t.Fatalf("dto JSON leaks a token: %s", raw)
	}
}

func TestCopilotImportNoSeat(t *testing.T) {
	svc, routeStore, stub := newCopilotConnectTestService(t)
	acc := createSubscriptionAccount(t, svc, ownerToken(), routing.VendorGitHubCopilot, "Copilot")
	stub.setExchange(http.StatusNotFound, `{"message":"Not Found"}`)

	if _, err := copilotImport(t, svc, acc.ID); !errors.Is(err, ErrVendorAccountConnectNoCopilotSeat) {
		t.Fatalf("err = %v, want ErrVendorAccountConnectNoCopilotSeat", err)
	}
	if row, _ := routeStore.VendorAccountByID(context.Background(), acc.ID); row.OAuthTokens != "" {
		t.Fatalf("tokens stored for a seatless account: %q", row.OAuthTokens)
	}
}

func TestCopilotImportRejected(t *testing.T) {
	svc, routeStore, stub := newCopilotConnectTestService(t)
	acc := createSubscriptionAccount(t, svc, ownerToken(), routing.VendorGitHubCopilot, "Copilot")
	stub.setExchange(http.StatusUnauthorized, `{"message":"Bad credentials"}`)

	err := func() error { _, err := copilotImport(t, svc, acc.ID); return err }()
	if !errors.Is(err, ErrVendorAccountConnectInvalidCredentials) {
		t.Fatalf("err = %v, want ErrVendorAccountConnectInvalidCredentials", err)
	}
	if strings.Contains(err.Error(), copilotTestGitHubToken) {
		t.Fatalf("error leaks the token: %v", err)
	}
	if row, _ := routeStore.VendorAccountByID(context.Background(), acc.ID); row.OAuthTokens != "" {
		t.Fatalf("tokens stored for a rejected token: %q", row.OAuthTokens)
	}
}

func TestCopilotImportUpstreamFailureStoresNothing(t *testing.T) {
	svc, routeStore, stub := newCopilotConnectTestService(t)
	acc := createSubscriptionAccount(t, svc, ownerToken(), routing.VendorGitHubCopilot, "Copilot")
	stub.setExchange(http.StatusBadGateway, `oops`)

	if _, err := copilotImport(t, svc, acc.ID); !errors.Is(err, ErrVendorAccountConnectUpstream) {
		t.Fatalf("err = %v, want ErrVendorAccountConnectUpstream", err)
	}
	if row, _ := routeStore.VendorAccountByID(context.Background(), acc.ID); row.OAuthTokens != "" {
		t.Fatalf("tokens stored after an upstream failure: %q", row.OAuthTokens)
	}
}

func TestCopilotCodeFlowUnsupported(t *testing.T) {
	svc, _, _ := newCopilotConnectTestService(t)
	acc := createSubscriptionAccount(t, svc, ownerToken(), routing.VendorGitHubCopilot, "Copilot")
	if _, err := svc.BeginVendorAccountConnect(context.Background(), ownerToken(), acc.ID); !errors.Is(err, ErrVendorAccountCodeFlowUnsupported) {
		t.Fatalf("err = %v, want ErrVendorAccountCodeFlowUnsupported", err)
	}
}

func TestCopilotAnthropicStillDeviceUnsupported(t *testing.T) {
	svc, _, _ := newCopilotConnectTestService(t)
	acc := createSubscriptionAccount(t, svc, ownerToken(), routing.VendorAnthropic, "Claude")
	if _, _, err := svc.BeginVendorAccountDeviceConnect(context.Background(), ownerToken(), acc.ID); !errors.Is(err, ErrVendorAccountDeviceUnsupported) {
		t.Fatalf("err = %v, want ErrVendorAccountDeviceUnsupported", err)
	}
}

func TestCopilotConnectBlockedWhenSubscriptionsOff(t *testing.T) {
	svc, _, stub := newCopilotConnectTestService(t)
	acc := createSubscriptionAccount(t, svc, ownerToken(), routing.VendorGitHubCopilot, "Copilot")
	setVendorSetting(t, svc, vendorSubscriptionsEnabledKey, false)

	if _, err := copilotImport(t, svc, acc.ID); !errors.Is(err, ErrVendorSubscriptionsDisabled) {
		t.Fatalf("import err = %v, want ErrVendorSubscriptionsDisabled", err)
	}
	if _, _, err := svc.BeginVendorAccountDeviceConnect(context.Background(), ownerToken(), acc.ID); !errors.Is(err, ErrVendorSubscriptionsDisabled) {
		t.Fatalf("begin err = %v, want ErrVendorSubscriptionsDisabled", err)
	}
	if device, _, exchange := stub.counts(); device != 0 || exchange != 0 {
		t.Fatalf("upstream calls = %d/%d, want none", device, exchange)
	}
}

func TestCopilotConnectionCheckNoSeat(t *testing.T) {
	svc, _, stub := newCopilotConnectTestService(t)
	acc := createSubscriptionAccount(t, svc, ownerToken(), routing.VendorGitHubCopilot, "Copilot")
	if _, err := copilotImport(t, svc, acc.ID); err != nil {
		t.Fatalf("import: %v", err)
	}
	// Probe through the real validator against the stub: the seat is gone.
	svc.vendorValidation.validators = VendorCredentialValidators{}.withDefaults()
	stub.setExchange(http.StatusNotFound, `{}`)
	got, err := svc.TestVendorAccountConnection(context.Background(), ownerToken(), acc.ID)
	if err != nil || got.Status != VendorConnectionNoSeat {
		t.Fatalf("check = %+v, %v, want status %q", got, err, VendorConnectionNoSeat)
	}
	if vendorConnectionStatus(vendorauth.StatusNoEntitlement) == VendorConnectionValid {
		t.Fatal("a no-seat verdict must never read as valid")
	}
}

func TestVendorCopilotEditorVersionSetting(t *testing.T) {
	svc, _, _ := newCopilotConnectTestService(t)
	ctx := context.Background()
	principal := systemToken()

	if h := svc.VendorCopilotHeaders(ctx); h != (vendorauth.CopilotHeaders{}) {
		t.Fatalf("unset headers = %+v, want zero value", h)
	}
	value := "1.107.0/0.33.0"
	dto, err := svc.UpdateSystemSettings(ctx, principal, UpdateSystemSettingsRequest{VendorCopilotEditorVersion: &value})
	if err != nil || dto.VendorCopilotEditorVersion != value {
		t.Fatalf("update = %q, %v", dto.VendorCopilotEditorVersion, err)
	}
	if h := svc.VendorCopilotHeaders(ctx); h.EditorVersion != "1.107.0" || h.PluginVersion != "0.33.0" {
		t.Fatalf("headers = %+v", h)
	}
	// Exactly 64 bytes is accepted, 65 rejected.
	at64 := "1." + strings.Repeat("0", 58) + "/1.0"
	if len(at64) != 64 {
		t.Fatalf("fixture length = %d", len(at64))
	}
	if _, err := svc.UpdateSystemSettings(ctx, principal, UpdateSystemSettingsRequest{VendorCopilotEditorVersion: &at64}); err != nil {
		t.Fatalf("64-byte value: %v", err)
	}
	at65 := at64 + "0"
	if _, err := svc.UpdateSystemSettings(ctx, principal, UpdateSystemSettingsRequest{VendorCopilotEditorVersion: &at65}); !errors.Is(err, ErrVendorCopilotEditorVersionInvalid) {
		t.Fatalf("65-byte value: err = %v, want invalid", err)
	}
	if _, err := svc.UpdateSystemSettings(ctx, principal, UpdateSystemSettingsRequest{VendorCopilotEditorVersion: &value}); err != nil {
		t.Fatalf("restore: %v", err)
	}
	for _, bad := range []string{"vscode/1", "1.107.0", "1.0/", "/1.0", "1.0/2.0/3.0", "1.0 /2.0", "1." + strings.Repeat("0", 63) + "/1.0"} {
		if _, err := svc.UpdateSystemSettings(ctx, principal, UpdateSystemSettingsRequest{VendorCopilotEditorVersion: &bad}); !errors.Is(err, ErrVendorCopilotEditorVersionInvalid) {
			t.Errorf("%q: err = %v, want ErrVendorCopilotEditorVersionInvalid", bad, err)
		}
	}
	if h := svc.VendorCopilotHeaders(ctx); h.EditorVersion != "1.107.0" {
		t.Fatalf("a rejected write changed the stored value: %+v", h)
	}
	blank := "  "
	if dto, err := svc.UpdateSystemSettings(ctx, principal, UpdateSystemSettingsRequest{VendorCopilotEditorVersion: &blank}); err != nil || dto.VendorCopilotEditorVersion != "" {
		t.Fatalf("blank = %q, %v, want reset", dto.VendorCopilotEditorVersion, err)
	}
	if h := svc.VendorCopilotHeaders(ctx); h != (vendorauth.CopilotHeaders{}) {
		t.Fatalf("headers after reset = %+v", h)
	}
}
