// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package safefetchtest is the test-only seam of safefetch: it lets tests that talk to
// an httptest server on loopback use a safefetch client. Archtest forbids every
// production package to import it.
package safefetchtest

import (
	"crypto/x509"
	"op-ai-gateway/internal/safefetch"
)

// LoopbackOptions returns o with the address rule relaxed to also permit loopback
// addresses and RootCAs set to rootCAs. Every other address class stays refused.
func LoopbackOptions(o safefetch.Options, rootCAs *x509.CertPool) safefetch.Options {
	return safefetch.RelaxToLoopback(o, rootCAs)
}
