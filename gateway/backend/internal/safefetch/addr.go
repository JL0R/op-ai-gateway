// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package safefetch

import (
	"net"
	"net/netip"
)

// denyPrefixes are the address ranges a fetch never connects to. Ranges that merely
// embed an IPv4 address (IPv4-mapped, SIIT IPv4-translated, NAT64, 6to4, Teredo) are
// handled in CheckAddr, which re-checks the embedded addresses.
var denyPrefixes = mustPrefixes(
	"0.0.0.0/8", "127.0.0.0/8", "169.254.0.0/16", "224.0.0.0/4", "240.0.0.0/4",
	"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "100.64.0.0/10",
	"192.0.0.0/24", "192.0.2.0/24", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24",
	"::/96", "::1/128", "fe80::/10", "ff00::/8", "fc00::/7",
	"2001:db8::/32", "2001:2::/48", "3fff::/20",
)

var (
	nat64WellKnown = netip.MustParsePrefix("64:ff9b::/96")
	nat64Local     = netip.MustParsePrefix("64:ff9b:1::/48")
	sixToFour      = netip.MustParsePrefix("2002::/16")
	siit           = netip.MustParsePrefix("::ffff:0:0:0/96")
	teredo         = netip.MustParsePrefix("2001::/32")
)

func mustPrefixes(ss ...string) []netip.Prefix {
	out := make([]netip.Prefix, len(ss))
	for i, s := range ss {
		out[i] = netip.MustParsePrefix(s)
	}
	return out
}

// CheckAddr returns ErrAddressNotPublic unless a is a public unicast address that is
// not one of deny (the gateway's own listener addresses).
func CheckAddr(a netip.Addr, deny []netip.Addr) error {
	if !a.IsValid() {
		return ErrAddressNotPublic
	}
	a = a.WithZone("").Unmap()
	for _, d := range deny {
		if d.WithZone("").Unmap() == a {
			return ErrAddressNotPublic
		}
	}
	if !a.IsGlobalUnicast() {
		return ErrAddressNotPublic
	}
	for _, p := range denyPrefixes {
		if p.Contains(a) {
			return ErrAddressNotPublic
		}
	}
	if a.Is6() {
		for _, v4 := range embeddedIPv4(a) {
			if err := CheckAddr(v4, deny); err != nil {
				return err
			}
		}
	}
	return nil
}

// privatePrefixes are the ranges Options.AllowPrivate opens.
var privatePrefixes = mustPrefixes("127.0.0.0/8", "::1/128", "10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "100.64.0.0/10", "fc00::/7")

// allowedPrivate reports whether a is in one of privatePrefixes and not one of deny.
func allowedPrivate(a netip.Addr, deny []netip.Addr) bool {
	if !a.IsValid() {
		return false
	}
	a = a.WithZone("").Unmap()
	for _, d := range deny {
		if d.WithZone("").Unmap() == a {
			return false
		}
	}
	for _, p := range privatePrefixes {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// embeddedIPv4 extracts the IPv4 addresses a SIIT (RFC 6145), NAT64 (RFC 6052), 6to4
// or Teredo (RFC 4380: the server and the obfuscated client address) address carries.
func embeddedIPv4(a netip.Addr) []netip.Addr {
	b := a.As16()
	v4 := func(i, j, k, l int) netip.Addr { return netip.AddrFrom4([4]byte{b[i], b[j], b[k], b[l]}) }
	switch {
	case siit.Contains(a), nat64WellKnown.Contains(a):
		return []netip.Addr{v4(12, 13, 14, 15)}
	case nat64Local.Contains(a):
		// RFC 6052 /48 layout: the IPv4 address straddles the reserved "u" octet.
		return []netip.Addr{v4(6, 7, 9, 10)}
	case sixToFour.Contains(a):
		return []netip.Addr{v4(2, 3, 4, 5)}
	case teredo.Contains(a):
		client := v4(12, 13, 14, 15).As4()
		for i := range client {
			client[i] = ^client[i]
		}
		return []netip.Addr{v4(4, 5, 6, 7), netip.AddrFrom4(client)}
	}
	return nil
}

// OwnAddrs returns the addresses the gateway itself listens on, for Options.DenyAddrs.
// An unspecified or empty bind host expands to every interface address. Host names
// other than IP literals are skipped.
func OwnAddrs(listenAddrs []string) []netip.Addr {
	var out []netip.Addr
	for _, la := range listenAddrs {
		host, _, err := net.SplitHostPort(la)
		if err != nil {
			host = la
		}
		if host == "" {
			out = append(out, interfaceAddrs()...)
			continue
		}
		a, err := netip.ParseAddr(host)
		if err != nil {
			continue
		}
		a = a.WithZone("").Unmap()
		if a.IsUnspecified() {
			out = append(out, interfaceAddrs()...)
			continue
		}
		out = append(out, a)
	}
	return out
}

func interfaceAddrs() []netip.Addr {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil
	}
	var out []netip.Addr
	for _, a := range addrs {
		ipn, ok := a.(*net.IPNet)
		if !ok {
			continue
		}
		if ip, ok := netip.AddrFromSlice(ipn.IP); ok {
			out = append(out, ip.WithZone("").Unmap())
		}
	}
	return out
}
