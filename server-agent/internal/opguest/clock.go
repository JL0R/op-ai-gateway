// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package opguest

import "time"

// timer and clock let a test drive every guest timer (the stop grace and the
// log drain bound); the same seam as wlrt's (runtime.go).
type timer interface{ Stop() bool }

type clock interface {
	Now() time.Time
	AfterFunc(d time.Duration, f func()) timer
}

type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }

func (realClock) AfterFunc(d time.Duration, f func()) timer { return time.AfterFunc(d, f) }
