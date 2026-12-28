// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package opguest

import "net"

// hostCID is VMADDR_CID_HOST, the only peer the guest's servers serve.
const hostCID = 2

// cidAddr is a vsock address.
type cidAddr interface{ CID() uint32 }

// hostOnlyListener closes every accepted connection whose peer is not the
// host, so nothing inside the guest (should a loopback vsock transport ever
// appear) can replace the agent's control connection or open a data one.
type hostOnlyListener struct{ net.Listener }

func hostOnly(l net.Listener) net.Listener { return hostOnlyListener{l} }

func (l hostOnlyListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if a, ok := c.RemoteAddr().(cidAddr); ok && a.CID() == hostCID {
			return c, nil
		}
		_ = c.Close()
	}
}
