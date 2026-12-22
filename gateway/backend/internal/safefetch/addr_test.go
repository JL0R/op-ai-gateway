// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package safefetch

import (
	"errors"
	"net/netip"
	"testing"
)

func TestCheckAddrRefusesEveryNonPublicClass(t *testing.T) {
	for _, s := range []string{
		"127.0.0.1", "::1", "0.0.0.0", "::", "169.254.1.1", "fe80::1",
		"224.0.0.1", "ff02::1", "255.255.255.255", "10.1.2.3", "172.16.0.1", "192.168.1.1",
		"fc00::1", "fd12::1", "100.64.0.1", "100.127.255.254", "192.0.2.1", "198.51.100.1",
		"203.0.113.1", "2001:db8::1", "198.18.0.1", "::ffff:10.0.0.1", "::ffff:127.0.0.1",
		"64:ff9b::a00:1" /* NAT64 -> 10.0.0.1 */, "64:ff9b::7f00:1", "2001:2::1", "3fff::1",
		"64:ff9b:1:0:0:a:0:100" /* local NAT64 /48 -> 10.0.0.1 */, "2002:0a00:0001::1", /* 6to4 -> 10.0.0.1 */
		"240.0.0.1", "192.0.0.1",
		"::a00:1" /* IPv4-compatible -> 10.0.0.1 */, "::808:808",
		"::ffff:0:a00:1" /* SIIT IPv4-translated -> 10.0.0.1 */, "::ffff:0:7f00:1",
		"2001:0:4136:e378:8000:63bf:f5ff:fffe", /* Teredo, client 10.0.0.1 */
		"2001:0:a00:1:8000:63bf:a247:27dd",     /* Teredo, server 10.0.0.1 */
	} {
		if !errors.Is(CheckAddr(netip.MustParseAddr(s), nil), ErrAddressNotPublic) {
			t.Errorf("%s allowed", s)
		}
	}
	if CheckAddr(netip.Addr{}, nil) == nil {
		t.Error("invalid address allowed")
	}
	for _, s := range []string{"93.184.216.34", "2606:2800:220:1::1", "64:ff9b::5db8:d822" /* NAT64 -> public */, "::ffff:0:5db8:d822", /* SIIT -> public */
		"2001:0:4136:e378:8000:63bf:a247:27dd" /* Teredo, server and client public */} {
		if err := CheckAddr(netip.MustParseAddr(s), nil); err != nil {
			t.Errorf("public %s refused: %v", s, err)
		}
	}
	own := netip.MustParseAddr("93.184.216.35")
	if !errors.Is(CheckAddr(own, []netip.Addr{own}), ErrAddressNotPublic) {
		t.Fatal("own listener allowed")
	}
}

func TestOwnAddrs(t *testing.T) {
	got := OwnAddrs([]string{"203.0.113.9:8080", "[2001:db8::1]:80", "example.test:1"})
	if len(got) != 2 || got[0] != netip.MustParseAddr("203.0.113.9") || got[1] != netip.MustParseAddr("2001:db8::1") {
		t.Fatalf("OwnAddrs literals = %v", got)
	}
	if len(OwnAddrs([]string{":8080"})) == 0 {
		t.Log("no interface addresses on this host")
	}
}

func TestAllowPrivateOpensOnlyPrivateRanges(t *testing.T) {
	deny := []netip.Addr{netip.MustParseAddr("10.9.9.9")}
	o := Options{AllowPrivate: true, DenyAddrs: deny}
	for _, ok := range []string{"127.0.0.1", "::1", "10.1.2.3", "172.16.0.5", "192.168.1.1", "100.64.0.1", "fd00::1", "93.184.216.34"} {
		if err := o.checkAddr(netip.MustParseAddr(ok)); err != nil {
			t.Errorf("%s refused with AllowPrivate: %v", ok, err)
		}
	}
	for _, bad := range []string{"169.254.169.254", "fe80::1", "0.0.0.0", "224.0.0.1", "240.0.0.1", "192.0.2.1", "10.9.9.9", "64:ff9b::a00:1"} {
		if err := o.checkAddr(netip.MustParseAddr(bad)); err == nil {
			t.Errorf("%s allowed with AllowPrivate", bad)
		}
	}
	if err := (Options{}).checkAddr(netip.MustParseAddr("127.0.0.1")); err == nil {
		t.Error("loopback allowed without AllowPrivate")
	}
}
