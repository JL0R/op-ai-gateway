// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build !linux

package vm

import (
	"context"
	"errors"
	"net"
)

// DialVsock is unsupported off Linux.
func DialVsock(context.Context, uint32, uint32) (net.Conn, error) {
	return nil, errors.New("vm: vsock is only available on linux")
}
