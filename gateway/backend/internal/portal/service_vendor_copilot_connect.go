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
	"time"
)

// GitHub Copilot connect: the device flow (begin/poll) and the token import both
// end in the same place -- the EXCHANGED token set (GitHub token + Copilot bearer +
// API host) sealed on the account. Neither token ever reaches a DTO or an error.

const (
	// copilotDefaultPollInterval is used when GitHub suggests none.
	copilotDefaultPollInterval = 5 * time.Second
	// copilotSlowDownStep is added to the poll interval on every slow_down (RFC 8628
	// section 3.5).
	copilotSlowDownStep = 5 * time.Second
)

// exchangeCopilotGitHubToken trades githubToken for the Copilot token set and maps a
// failure: no seat -> ErrVendorAccountConnectNoCopilotSeat, a rejected token ->
// ErrVendorAccountConnectInvalidCredentials, anything else (network, 5xx, a
// malformed answer or an unacceptable API host) -> ErrVendorAccountConnectUpstream.
// The wrapped cause is a vendorauth error that carries no token.
func (s *Service) exchangeCopilotGitHubToken(ctx context.Context, githubToken string) (vendorauth.TokenSet, error) {
	ts, err := vendorauth.ExchangeCopilotToken(ctx, s.vendorConnect.client, s.vendorConnect.copilot, s.VendorCopilotHeaders(ctx), githubToken)
	switch {
	case err == nil:
		return ts, nil
	case errors.Is(err, vendorauth.ErrCopilotNoSeat):
		return vendorauth.TokenSet{}, ErrVendorAccountConnectNoCopilotSeat
	case errors.Is(err, vendorauth.ErrAuthRejected):
		return vendorauth.TokenSet{}, fmt.Errorf("%w: %w", ErrVendorAccountConnectInvalidCredentials, err)
	default:
		return vendorauth.TokenSet{}, fmt.Errorf("%w: %w", ErrVendorAccountConnectUpstream, err)
	}
}

// beginCopilotDeviceConnect starts GitHub's device flow for acc (already gated and
// seal-probed by BeginVendorAccountDeviceConnect).
func (s *Service) beginCopilotDeviceConnect(ctx context.Context, acc routing.VendorAccount) (userCode, verificationURL string, err error) {
	dev, err := vendorauth.CopilotDeviceStart(ctx, s.vendorConnect.client, s.vendorConnect.copilot)
	if err != nil {
		return "", "", classifyVendorDeviceError(err)
	}
	interval := dev.Interval
	if interval <= 0 {
		interval = copilotDefaultPollInterval
	}
	now := s.clock()
	s.vendorDeviceConnect.put(acc.ID, pendingVendorDeviceConnect{
		vendor:     acc.Vendor,
		deviceCode: dev.DeviceCode,
		userCode:   dev.UserCode,
		interval:   interval,
		nextPollAt: now.Add(interval), // the first poll waits one interval (RFC 8628)
		createdAt:  now,
	}, now)
	return dev.UserCode, dev.VerificationURI, nil
}

// pollCopilotDeviceConnect is one Copilot poll (see PollVendorAccountDeviceConnect).
// The poll slot is reserved atomically first (vendorDeviceConnectState.reserve), so a
// poll before nextPollAt, or one while another poll of the entry is still in flight
// (even past nextPollAt, e.g. during a slow exchange), answers false without an
// upstream call; the in-flight mark is released on every return path. A pending
// answer leaves the next slot one interval ahead and slow_down first adds 5 s to
// the interval. ANY poll error is terminal for the device flow (an unknown error
// code can arrive as a 200), so it clears the entry. Once GitHub hands over the
// token the device code is spent, so the token is held on the entry (memory only)
// BEFORE the exchange: a no-seat or rejected exchange clears the entry, but after a
// transient exchange failure or a failed persist the next poll retries exchange +
// persist with the held token and never polls the device code again.
func (s *Service) pollCopilotDeviceConnect(ctx context.Context, principal auth.Token, accountID string, acc routing.VendorAccount, pending pendingVendorDeviceConnect) (bool, error) {
	if err := s.requireVendorTokensSealable(); err != nil {
		return false, err
	}
	now := s.clock()
	pending, ok := s.vendorDeviceConnect.reserve(acc.ID, pending.key(), now)
	if !ok {
		return false, nil
	}
	defer s.vendorDeviceConnect.release(acc.ID, pending.key())
	githubToken := pending.githubToken
	if githubToken == "" {
		token, state, err := vendorauth.CopilotDevicePoll(ctx, s.vendorConnect.client, s.vendorConnect.copilot, pending.deviceCode)
		if err != nil {
			s.vendorDeviceConnect.clear(acc.ID, pending.key())
			return false, classifyVendorDeviceError(err)
		}
		switch state {
		case vendorauth.CopilotPollPending:
			return false, nil
		case vendorauth.CopilotPollSlowDown:
			interval := pending.interval + copilotSlowDownStep
			s.vendorDeviceConnect.reschedule(acc.ID, pending.key(), interval, now.Add(interval))
			return false, nil
		}
		githubToken = token
		s.vendorDeviceConnect.holdGitHubToken(acc.ID, pending.key(), githubToken)
	}
	ts, err := s.exchangeCopilotGitHubToken(ctx, githubToken)
	if err != nil {
		// A transient failure keeps the entry and its held token for a retry.
		if !errors.Is(err, ErrVendorAccountConnectUpstream) {
			s.vendorDeviceConnect.clear(acc.ID, pending.key())
		}
		return false, err
	}
	acc, err = s.deviceConnectableVendorAccount(ctx, principal, accountID)
	if err != nil {
		return false, err
	}
	dto, err := s.persistVendorTokens(ctx, principal, acc, ts)
	if err != nil {
		return false, err
	}
	s.vendorDeviceConnect.clear(acc.ID, pending.key())
	s.discoverAfterConnect(ctx, principal, dto)
	return true, nil
}
