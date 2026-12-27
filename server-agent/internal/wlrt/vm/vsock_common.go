// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package vm

import (
	"context"
	"net"
)

// VsockDialer dials a guest vsock port.
type VsockDialer func(ctx context.Context, cid, port uint32) (net.Conn, error)

var _ = []VsockDialer{DialVsock}
