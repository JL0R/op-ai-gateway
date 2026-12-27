// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build linux

package vm

import (
	"context"
	"testing"
	"time"
)

func TestVsockDialerCompiles(t *testing.T) {
	var d VsockDialer = DialVsock
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if c, err := d(ctx, 1, 1); err == nil {
		_ = c.Close()
		t.Fatal("dialing CID 1 must fail")
	}
}
