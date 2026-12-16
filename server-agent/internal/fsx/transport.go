// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package fsx

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"syscall"
)

// The fixed transport classes of TransportKind. A net.OpError without any
// of them is its operation ("dial", "read", ...).
const (
	TransportDNS            = "dns"
	TransportTLSCertificate = "tls certificate"
	TransportTLSHandshake   = "tls handshake"
	TransportRefused        = "refused"
	TransportReset          = "reset"
	TransportTimeout        = "timeout"
)

// TransportKind classifies a transport failure without any of its text
// (a *url.Error's text carries the URL, a *net.DNSError's the name): the
// name lookup, a TLS certificate or handshake failure, a refused or reset
// connection, a timeout, else the net.OpError operation; "" when err is no
// transport failure.
func TransportKind(err error) string {
	switch {
	case isDNS(err):
		return TransportDNS
	case isTLSCertificate(err):
		return TransportTLSCertificate
	case isTLSHandshake(err):
		return TransportTLSHandshake
	case errors.Is(err, syscall.ECONNREFUSED):
		return TransportRefused
	case errors.Is(err, syscall.ECONNRESET):
		return TransportReset
	case IsTimeout(err):
		return TransportTimeout
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return opErr.Op
	}
	return ""
}

func isDNS(err error) bool {
	var dnsErr *net.DNSError
	return errors.As(err, &dnsErr)
}

func isTLSCertificate(err error) bool {
	var certErr *tls.CertificateVerificationError
	var hostErr x509.HostnameError
	var authErr x509.UnknownAuthorityError
	var invalidErr x509.CertificateInvalidError
	return errors.As(err, &certErr) || errors.As(err, &hostErr) || errors.As(err, &authErr) || errors.As(err, &invalidErr)
}

func isTLSHandshake(err error) bool {
	var recErr tls.RecordHeaderError
	return errors.As(err, &recErr)
}

// IsTimeout reports whether err is a net.Error that timed out.
func IsTimeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// transportText is the log text of a transport failure that carries no
// errno (TransportKind; "" = none).
func transportText(err error) string {
	switch k := TransportKind(err); k {
	case "":
		return ""
	case TransportDNS:
		return "dns lookup failed"
	case TransportTLSCertificate:
		return "tls certificate verification failed"
	case TransportTLSHandshake:
		return "tls handshake failed"
	case TransportRefused:
		return "connection refused"
	case TransportReset:
		return "connection reset"
	case TransportTimeout:
		return "timeout"
	default:
		return k + " failed"
	}
}
