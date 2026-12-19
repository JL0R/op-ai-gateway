// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package safefetch

import (
	"net"
	"net/netip"
)

// denyPrefixes are the address ranges a fetch never connects to. Ranges that merely
// embed an IPv4 address (IPv4-mapped, NAT64, 6to4) are handled in CheckAddr, which
// re-checks the embedded address.
var denyPrefixes = mustPrefixes(
	"0.0.0.0/8", "127.0.0.0/8", "169.254.0.0/16", "224.0.0.0/4", "240.0.0.0/4",
	"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "100.64.0.0/10",
	"192.0.0.0/24", "192.0.2.0/24", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24",
	"::/128", "::1/128", "fe80::/10", "ff00::/8", "fc00::/7",
	"2001:db8::/32", "2001:2::/48", "3fff::/20",
)

var (
	nat64WellKnown = netip.MustParsePrefix("64:ff9b::/96")
	nat64Local     = netip.MustParsePrefix("64:ff9b:1::/48")
	sixToFour      = netip.MustParsePrefix("2002::/16")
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
		if v4, ok := embeddedIPv4(a); ok {
			return CheckAddr(v4, deny)
		}
	}
	return nil
}

// embeddedIPv4 extracts the IPv4 address a NAT64 (RFC 6052) or 6to4 address carries.
func embeddedIPv4(a netip.Addr) (netip.Addr, bool) {
	b := a.As16()
	switch {
	case nat64WellKnown.Contains(a):
		return netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]}), true
	case nat64Local.Contains(a):
		// RFC 6052 /48 layout: the IPv4 address straddles the reserved "u" octet.
		return netip.AddrFrom4([4]byte{b[6], b[7], b[9], b[10]}), true
	case sixToFour.Contains(a):
		return netip.AddrFrom4([4]byte{b[2], b[3], b[4], b[5]}), true
	}
	return netip.Addr{}, false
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
