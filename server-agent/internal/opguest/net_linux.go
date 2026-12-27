// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build linux

package opguest

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"op-ai-server-agent/internal/vmproto"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// writeResolvConf writes the guest's resolv.conf inside root, through any
// symlink the image put at /etc/resolv.conf but never out of root.
func writeResolvConf(root, dns string) error {
	p, err := scopedPath(root, "etc/resolv.conf")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	return os.WriteFile(p, ResolvConf(dns), 0o644)
}

// configureNet brings lo up and gives eth0 the static IPv4 address and the
// default route, over rtnetlink.
func configureNet(n vmproto.NetConfig) error {
	nl, err := dialNetlink()
	if err != nil {
		return err
	}
	defer nl.close()
	lo, err := net.InterfaceByName("lo")
	if err != nil {
		return err
	}
	if err := nl.linkUp(lo.Index); err != nil {
		return fmt.Errorf("lo up: %w", err)
	}
	if n.Address == "" {
		return nil
	}
	addr := net.ParseIP(n.Address).To4()
	if addr == nil || n.Prefix < 1 || n.Prefix > 32 {
		return fmt.Errorf("bad guest address %q/%d", n.Address, n.Prefix)
	}
	eth, err := net.InterfaceByName("eth0")
	if err != nil {
		return err
	}
	if err := nl.addAddr(eth.Index, addr, n.Prefix); err != nil {
		return fmt.Errorf("eth0 address: %w", err)
	}
	if err := nl.linkUp(eth.Index); err != nil {
		return fmt.Errorf("eth0 up: %w", err)
	}
	if n.Gateway == "" {
		return nil
	}
	gw := net.ParseIP(n.Gateway).To4()
	if gw == nil {
		return fmt.Errorf("bad gateway %q", n.Gateway)
	}
	if err := nl.addDefaultRoute(eth.Index, gw); err != nil {
		return fmt.Errorf("default route: %w", err)
	}
	return nil
}

type netlinkConn struct {
	fd  int
	seq uint32
}

func dialNetlink() (*netlinkConn, error) {
	fd, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_RAW|unix.SOCK_CLOEXEC, unix.NETLINK_ROUTE)
	if err != nil {
		return nil, err
	}
	if err := unix.Bind(fd, &unix.SockaddrNetlink{Family: unix.AF_NETLINK}); err != nil {
		_ = unix.Close(fd)
		return nil, err
	}
	return &netlinkConn{fd: fd}, nil
}

func (c *netlinkConn) close() { _ = unix.Close(c.fd) }

var ne = binary.NativeEndian

func (c *netlinkConn) linkUp(index int) error {
	body := make([]byte, unix.SizeofIfInfomsg)
	body[0] = unix.AF_UNSPEC
	ne.PutUint32(body[4:], uint32(index))
	ne.PutUint32(body[8:], unix.IFF_UP)  // flags
	ne.PutUint32(body[12:], unix.IFF_UP) // change mask
	return c.request(unix.RTM_NEWLINK, 0, body)
}

func (c *netlinkConn) addAddr(index int, ip net.IP, prefix int) error {
	body := make([]byte, unix.SizeofIfAddrmsg)
	body[0] = unix.AF_INET
	body[1] = byte(prefix)
	body[3] = unix.RT_SCOPE_UNIVERSE
	ne.PutUint32(body[4:], uint32(index))
	body = appendAttr(body, unix.IFA_LOCAL, ip)
	body = appendAttr(body, unix.IFA_ADDRESS, ip)
	return c.request(unix.RTM_NEWADDR, unix.NLM_F_CREATE|unix.NLM_F_REPLACE, body)
}

func (c *netlinkConn) addDefaultRoute(index int, gw net.IP) error {
	body := make([]byte, unix.SizeofRtMsg)
	body[0] = unix.AF_INET
	body[4] = unix.RT_TABLE_MAIN
	body[5] = unix.RTPROT_BOOT
	body[6] = unix.RT_SCOPE_UNIVERSE
	body[7] = unix.RTN_UNICAST
	body = appendAttr(body, unix.RTA_GATEWAY, gw)
	oif := make([]byte, 4)
	ne.PutUint32(oif, uint32(index))
	body = appendAttr(body, unix.RTA_OIF, oif)
	return c.request(unix.RTM_NEWROUTE, unix.NLM_F_CREATE|unix.NLM_F_REPLACE, body)
}

// appendAttr appends one rtattr, padded to 4 bytes.
func appendAttr(b []byte, typ uint16, data []byte) []byte {
	l := unix.SizeofRtAttr + len(data)
	hdr := make([]byte, unix.SizeofRtAttr)
	ne.PutUint16(hdr[0:], uint16(l))
	ne.PutUint16(hdr[2:], typ)
	b = append(b, hdr...)
	b = append(b, data...)
	for len(b)%4 != 0 {
		b = append(b, 0)
	}
	return b
}

// request sends one message and waits for the kernel's ack.
func (c *netlinkConn) request(typ, flags uint16, body []byte) error {
	c.seq++
	msg := make([]byte, unix.SizeofNlMsghdr, unix.SizeofNlMsghdr+len(body))
	ne.PutUint32(msg[0:], uint32(unix.SizeofNlMsghdr+len(body)))
	ne.PutUint16(msg[4:], typ)
	ne.PutUint16(msg[6:], flags|unix.NLM_F_REQUEST|unix.NLM_F_ACK)
	ne.PutUint32(msg[8:], c.seq)
	msg = append(msg, body...)
	if err := unix.Sendto(c.fd, msg, 0, &unix.SockaddrNetlink{Family: unix.AF_NETLINK}); err != nil {
		return err
	}
	buf := make([]byte, 8192)
	for {
		n, _, err := unix.Recvfrom(c.fd, buf, 0)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return err
		}
		if done, err := scanAck(buf[:n], c.seq); done {
			return err
		}
	}
}

// scanAck looks through one received buffer for the kernel's ack of
// request seq. done is true once the ack is found (err is the request's
// result then) or the buffer is malformed; false means keep reading.
func scanAck(b []byte, seq uint32) (done bool, err error) {
	for len(b) >= unix.SizeofNlMsghdr {
		l := int(ne.Uint32(b[0:]))
		if l < unix.SizeofNlMsghdr || l > len(b) {
			return true, errors.New("netlink: malformed reply")
		}
		if ne.Uint16(b[4:]) == unix.NLMSG_ERROR && ne.Uint32(b[8:]) == seq {
			return true, ackResult(b, l)
		}
		adv := (l + 3) &^ 3
		if adv >= len(b) {
			break
		}
		b = b[adv:]
	}
	return false, nil
}

// ackResult is the result an NLMSG_ERROR message of length l carries: nil
// for an ack (errno 0), else the errno.
func ackResult(b []byte, l int) error {
	if l < unix.SizeofNlMsghdr+4 {
		return errors.New("netlink: short error reply")
	}
	if errno := int32(ne.Uint32(b[unix.SizeofNlMsghdr:])); errno != 0 {
		return unix.Errno(-errno)
	}
	return nil
}
