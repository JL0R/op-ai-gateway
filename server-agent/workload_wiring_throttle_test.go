// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package main

import (
	"crypto/tls"
	"errors"
	"testing"
	"time"
)

func TestThrottledGetCertReloadsOncePerWindow(t *testing.T) {
	now := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	reloads := 0
	get := throttledGetCert(
		func() error { reloads++; return errors.New("no leaf") },
		func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return nil, errors.New("no leaf") },
		time.Minute, func() time.Time { return now })
	for i := 0; i < 50; i++ {
		_, _ = get(&tls.ClientHelloInfo{})
	}
	if reloads != 1 {
		t.Fatalf("50 accepts: %d reloads, want 1", reloads)
	}
	now = now.Add(61 * time.Second)
	_, _ = get(&tls.ClientHelloInfo{})
	_, _ = get(&tls.ClientHelloInfo{})
	if reloads != 2 {
		t.Fatalf("after the window: %d reloads, want 2", reloads)
	}
}
