// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"errors"
	"fmt"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/vendorauth"
	"sync"
	"time"
)

// Device-code connect: the OPTIONAL second way to attach an OpenAI (Codex) or GitHub Copilot
// subscription, alongside the code-paste flow in
// service_vendor_connect.go. Unlike code-paste it needs no browser callback the
// gateway can see, so it works for a REMOTE gateway too: begin shows the user a
// short code and a verification page, the user approves it in any browser, and
// the portal polls the vendor until the approval lands.
//
//   - BeginVendorAccountDeviceConnect starts a device login and returns the
//     user_code + verification URL for the UI to display.
//   - PollVendorAccountDeviceConnect is ONE backend poll; the FRONTEND calls it
//     repeatedly until it reports connected.
//
// The whole vendor OAuth path is reverse-engineered and experimental -- see
// internal/vendorauth. This flow serves OpenAI and GitHub Copilot (Anthropic has
// no device login).

// vendorDeviceConnectPendingTTL is how long a begun device connect waits for the
// user to approve the code at the vendor before the pending entry is dropped. The
// Codex CLI polls for about 15 minutes.
const vendorDeviceConnectPendingTTL = 15 * time.Minute

// pendingVendorDeviceConnect is one begun, not yet connected, device login. It
// holds only what a poll needs: the vendor's device_auth_id and the user_code to
// present back on each poll. There is no PKCE secret here -- the device flow's
// code_verifier is minted by the vendor and only arrives with the authorization.
//
// A GitHub Copilot entry carries the RFC 8628 device_code (deviceCode) instead, plus
// the poll schedule: interval is the current poll interval (GitHub's, raised by 5 s
// on every slow_down) and a poll before nextPollAt is answered without an upstream
// call.
type pendingVendorDeviceConnect struct {
	vendor       string
	deviceAuthID string
	userCode     string
	deviceCode   string
	// githubToken is the GitHub token a Copilot poll already received. It is held
	// as soon as GitHub hands it over, before the token exchange, so a later poll of
	// the same entry -- after a transient exchange failure or a failed persist --
	// retries exchange + persist with it and never polls the spent device code
	// again. Memory only: never logged, returned or stored.
	githubToken string
	// inFlight is set by reserve while a poll of this entry is running and cleared
	// by release on every return path: a second poll meanwhile -- even past
	// nextPollAt, e.g. while a slow exchange outlasts the interval -- is refused
	// and answers "pending" without an upstream call.
	inFlight   bool
	interval   time.Duration
	nextPollAt time.Time
	createdAt  time.Time
}

// key identifies the entry for clear/schedule: the Copilot device_code or the
// OpenAI device_auth_id.
func (p pendingVendorDeviceConnect) key() string {
	if p.deviceCode != "" {
		return p.deviceCode
	}
	return p.deviceAuthID
}

// vendorDeviceConnectState is the device flow's short-lived in-memory state. Like
// vendorConnectState the entries are deliberately NOT persisted: a restart that
// loses one costs the user a restart of the connect, nothing more. It holds no
// endpoints or http client of its own -- the device methods read the OpenAI or Copilot
// endpoints and the client from Service.vendorConnect. Held as a single non-pointer
// field (Service.vendorDeviceConnect); Service is always used via pointer, so mu
// is never copied.
type vendorDeviceConnectState struct {
	mu sync.Mutex
	// pending holds at most one entry per vendor account id; a new begin replaces
	// the account's previous one. Guarded by mu.
	pending map[string]pendingVendorDeviceConnect
}

// put stores the entry for accountID (replacing any previous one) and drops every
// entry past the TTL, so abandoned device connects cannot pile up.
func (c *vendorDeviceConnectState) put(accountID string, entry pendingVendorDeviceConnect, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for id, p := range c.pending {
		if vendorDeviceConnectExpired(p, now) {
			delete(c.pending, id)
		}
	}
	if c.pending == nil {
		c.pending = make(map[string]pendingVendorDeviceConnect)
	}
	c.pending[accountID] = entry
}

// get returns accountID's live entry; an expired one is dropped and reported
// missing.
func (c *vendorDeviceConnectState) get(accountID string, now time.Time) (pendingVendorDeviceConnect, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	p, ok := c.pending[accountID]
	if !ok {
		return pendingVendorDeviceConnect{}, false
	}
	if vendorDeviceConnectExpired(p, now) {
		delete(c.pending, accountID)
		return pendingVendorDeviceConnect{}, false
	}
	return p, true
}

// clear removes accountID's entry, but only while it is still the one identified
// by deviceAuthID: a begin that replaced it while a slow poll was in flight keeps
// its fresh entry.
func (c *vendorDeviceConnectState) clear(accountID, deviceAuthID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if p, ok := c.pending[accountID]; ok && p.key() == deviceAuthID {
		delete(c.pending, accountID)
	}
}

// reserve is the poll slot gate: under the mutex it returns accountID's live entry
// (still the one identified by key) and, when its nextPollAt has passed and no
// other poll of it is in flight, books the next slot one interval ahead, marks the
// entry in flight and reports true. Two concurrent polls therefore cannot both go
// upstream -- not even when the first one outlasts the interval: the loser gets
// false and answers "not yet" itself. A caller that got true MUST call release on
// every return path.
func (c *vendorDeviceConnectState) reserve(accountID, key string, now time.Time) (pendingVendorDeviceConnect, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	p, ok := c.pending[accountID]
	if !ok || p.key() != key || p.inFlight || now.Before(p.nextPollAt) {
		return pendingVendorDeviceConnect{}, false
	}
	p.nextPollAt = now.Add(p.interval)
	p.inFlight = true
	c.pending[accountID] = p
	return p, true
}

// release clears the in-flight mark reserve set, but only while accountID's entry
// is still the one identified by key: a begin that replaced it meanwhile keeps its
// fresh (never in-flight) entry, and a cleared entry needs no release.
func (c *vendorDeviceConnectState) release(accountID, key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if p, ok := c.pending[accountID]; ok && p.key() == key {
		p.inFlight = false
		c.pending[accountID] = p
	}
}

// holdGitHubToken keeps a received GitHub token on the entry, so a later poll
// retries exchange + persist with it instead of polling the spent device code.
func (c *vendorDeviceConnectState) holdGitHubToken(accountID, key, githubToken string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if p, ok := c.pending[accountID]; ok && p.key() == key {
		p.githubToken = githubToken
		c.pending[accountID] = p
	}
}

// reschedule sets the poll interval and next allowed poll time of accountID's
// entry, but only while it is still the one identified by key.
func (c *vendorDeviceConnectState) reschedule(accountID, key string, interval time.Duration, nextPollAt time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if p, ok := c.pending[accountID]; ok && p.key() == key {
		p.interval, p.nextPollAt = interval, nextPollAt
		c.pending[accountID] = p
	}
}

// count reports the number of live-or-stale pending entries (test visibility).
func (c *vendorDeviceConnectState) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.pending)
}

func vendorDeviceConnectExpired(p pendingVendorDeviceConnect, now time.Time) bool {
	return now.Sub(p.createdAt) > vendorDeviceConnectPendingTTL
}

// deviceConnectableVendorAccount is connectableVendorAccount (master flag +
// credential gate + subscription-only) plus the device flow's OpenAI/Copilot-only
// gate: a subscription account of any other vendor is ErrVendorAccountDeviceUnsupported.
// The checks run flag -> credential gate -> subscription -> vendor, so a disabled
// module is a 409, a stranger a 404, a CM of a `shared` account a 403, and a wrong
// auth type or vendor a 400.
func (s *Service) deviceConnectableVendorAccount(ctx context.Context, principal auth.Token, id string) (routing.VendorAccount, error) {
	acc, err := s.connectableVendorAccount(ctx, principal, id)
	if err != nil {
		return routing.VendorAccount{}, err
	}
	if acc.Vendor != routing.VendorOpenAI && !routing.IsCopilotVendor(acc.Vendor) {
		return routing.VendorAccount{}, ErrVendorAccountDeviceUnsupported
	}
	return acc, nil
}

// classifyVendorDeviceError maps a vendorauth failure to the connect sentinels a
// device begin/poll reports: a vendor refusal is ErrVendorAccountConnectRejected
// (never a 401 -- the portal reads a 401 from this API as an expired session),
// anything else (network, 5xx, 429, malformed reply) ErrVendorAccountConnectUpstream.
// The wrapped cause is a vendorauth error that carries no request or response body.
func classifyVendorDeviceError(err error) error {
	if errors.Is(err, vendorauth.ErrAuthRejected) {
		return fmt.Errorf("%w: %w", ErrVendorAccountConnectRejected, err)
	}
	return fmt.Errorf("%w: %w", ErrVendorAccountConnectUpstream, err)
}

// terminalDeviceError classifies a failed poll or exchange and clears the pending
// entry ONLY on a genuine rejection; a transient upstream error (network, 5xx,
// 429) keeps the entry. A device poll loop runs unattended for ~15 minutes, so one
// transient blip -- including just after the user approved the code -- must not
// abort the authorization and force a full begin + re-approval. This mirrors the
// code-paste CompleteVendorAccountConnect, which also keeps pending on an upstream
// failure. An abandoned entry still expires by its TTL.
func (s *Service) terminalDeviceError(accountID, deviceAuthID string, err error) error {
	mapped := classifyVendorDeviceError(err)
	if errors.Is(mapped, ErrVendorAccountConnectRejected) {
		s.vendorDeviceConnect.clear(accountID, deviceAuthID)
	}
	return mapped
}

// BeginVendorAccountDeviceConnect starts the device login (Codex for OpenAI, GitHub for Copilot) for a
// subscription account and returns the user_code plus the verification page URL
// for the UI to display. It runs the pre-flight seal probe first, so a store that
// could not seal the eventual token set (a keyless disk store) fails here with
// ErrVendorAccountConnectKeyRequired, before the vendor round trip and before the
// user approves anything. A fresh begin replaces any previous pending entry for
// the account. A vendor refusal is ErrVendorAccountConnectRejected, any other
// vendor failure ErrVendorAccountConnectUpstream. Credential gate (owner, or a CM
// of a `full` account); OpenAI and GitHub Copilot only; ErrVendorAccountsDisabled while the master flag
// is off and ErrVendorSubscriptionsDisabled while vendor_subscriptions_enabled is
// off.
func (s *Service) BeginVendorAccountDeviceConnect(ctx context.Context, principal auth.Token, accountID string) (userCode, verificationURL string, err error) {
	acc, err := s.deviceConnectableVendorAccount(ctx, principal, accountID)
	if err != nil {
		return "", "", err
	}
	if err := s.requireVendorTokensSealable(); err != nil {
		return "", "", err
	}
	if routing.IsCopilotVendor(acc.Vendor) {
		return s.beginCopilotDeviceConnect(ctx, acc)
	}
	// The poll interval the vendor suggests is deliberately not surfaced: the
	// frontend owns the poll cadence (it calls the poll endpoint, not this package).
	deviceAuthID, code, verificationURL, _, err := vendorauth.OpenAIDeviceStart(ctx, s.vendorConnect.client, s.vendorConnect.openai)
	if err != nil {
		return "", "", classifyVendorDeviceError(err)
	}
	now := s.clock()
	s.vendorDeviceConnect.put(acc.ID, pendingVendorDeviceConnect{
		vendor:       acc.Vendor,
		deviceAuthID: deviceAuthID,
		userCode:     code,
		createdAt:    now,
	}, now)
	return code, verificationURL, nil
}

// PollVendorAccountDeviceConnect performs ONE backend poll of a begun device
// login. It returns connected=false with a nil error while the user has not
// finished approving the code (the frontend keeps polling). When the vendor
// authorizes, it exchanges the code for tokens, seals them, marks the account an
// active subscription, clears the pending entry and returns connected=true. A
// vendor REFUSAL (ErrVendorAccountConnectRejected) clears the pending entry -- the
// user must begin again -- but a TRANSIENT upstream failure
// (ErrVendorAccountConnectUpstream: network, 5xx, 429) KEEPS it, so the frontend's
// next poll simply retries rather than aborting a ~15-minute authorization on one
// blip. With no device connect in progress (never begun or past the TTL) it is
// ErrVendorAccountDeviceConnectState. The poll that connects the account also runs
// a best-effort model discovery (see ConnectVendorAccountImport) before it
// answers; it never fails the connect. The response never carries a token.
// Credential gate (owner, or a CM of a `full` account), checked again after the
// vendor round trips; OpenAI and GitHub Copilot only; ErrVendorAccountsDisabled while the master flag
// is off and ErrVendorSubscriptionsDisabled while vendor_subscriptions_enabled is
// off.
func (s *Service) PollVendorAccountDeviceConnect(ctx context.Context, principal auth.Token, accountID string) (connected bool, err error) {
	acc, err := s.deviceConnectableVendorAccount(ctx, principal, accountID)
	if err != nil {
		return false, err
	}
	pending, ok := s.vendorDeviceConnect.get(acc.ID, s.clock())
	if !ok || pending.vendor != acc.Vendor {
		return false, ErrVendorAccountDeviceConnectState
	}
	if routing.IsCopilotVendor(acc.Vendor) {
		return s.pollCopilotDeviceConnect(ctx, principal, accountID, acc, pending)
	}
	// The authorization code a successful poll returns is single-use, so make sure
	// the result can be sealed before the poll might spend it. A keyless store fails
	// here and KEEPS the pending entry, so fixing the key lets a later poll succeed.
	if err := s.requireVendorTokensSealable(); err != nil {
		return false, err
	}
	code, verifier, stillPending, err := vendorauth.OpenAIDevicePoll(ctx, s.vendorConnect.client, s.vendorConnect.openai, pending.deviceAuthID, pending.userCode)
	if err != nil {
		return false, s.terminalDeviceError(acc.ID, pending.deviceAuthID, err)
	}
	if stillPending {
		return false, nil
	}
	ts, err := vendorauth.ExchangeOpenAIDeviceCode(ctx, s.vendorConnect.client, s.vendorConnect.openai, code, verifier)
	if err != nil {
		return false, s.terminalDeviceError(acc.ID, pending.deviceAuthID, err)
	}
	// The poll and exchange are network round trips; re-load the account so a
	// rename or status change made meanwhile is not overwritten by the stale copy.
	acc, err = s.deviceConnectableVendorAccount(ctx, principal, accountID)
	if err != nil {
		return false, err
	}
	dto, err := s.persistVendorTokens(ctx, principal, acc, ts)
	if err != nil {
		return false, err
	}
	s.vendorDeviceConnect.clear(acc.ID, pending.deviceAuthID)
	// The poll only reports connected, so the refreshed view is not needed here;
	// the frontend re-reads the account.
	s.discoverAfterConnect(ctx, principal, dto)
	return true, nil
}
