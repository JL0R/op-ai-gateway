// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areasync

import (
	"context"
	"net"
	"net/url"
	"slices"
	"time"
)

const (
	// liveRTT is the round-trip time up to which auto runs live.
	liveRTT = 10 * time.Millisecond
	// rttSamples is how many connects one measurement takes (median).
	rttSamples = 3
	// dialTimeout bounds one measuring connect.
	dialTimeout = 2 * time.Second
)

// remeasureEvery is how often auto measures again (a variable for tests).
var remeasureEvery = 5 * time.Minute

// runAuto runs the copy live while the first direct target is within
// liveRTT and in interval mode otherwise (a slower link, or no direct
// target that connects: the relay then carries the sync). It measures again
// every five minutes and switches modes without stopping the copy: pending
// local work and the tree stay where they are, only the loop changes.
func (c *Copy) runAuto(ctx context.Context) {
	mode := c.measure(ctx)
	for ctx.Err() == nil {
		sub, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			if mode == ModeLive {
				c.runLive(sub)
			} else {
				c.runInterval(sub)
			}
		}()
		for next := mode; next == mode && ctx.Err() == nil; {
			select {
			case <-ctx.Done():
			case <-time.After(remeasureEvery):
				next = c.measure(ctx)
			}
			if next != mode {
				mode = next
				break
			}
		}
		cancel()
		<-done
	}
}

// measure takes the auto decision and records it (and the RTT) in State.
func (c *Copy) measure(ctx context.Context) string {
	mode, rtt := ModeInterval, time.Duration(0)
	if m, ok := c.medianRTT(ctx); ok {
		rtt = m
		if m <= liveRTT {
			mode = ModeLive
		}
	}
	c.smu.Lock()
	c.state.Mode = mode
	c.state.RTTMillis = int(rtt / time.Millisecond)
	c.smu.Unlock()
	return mode
}

// medianRTT is the median of rttSamples TCP connects to the first direct
// target. It needs a majority of them to connect.
func (c *Copy) medianRTT(ctx context.Context) (time.Duration, bool) {
	if len(c.spec.Targets) == 0 {
		return 0, false
	}
	addr, ok := hostPort(c.spec.Targets[0].BaseURL)
	if !ok {
		return 0, false
	}
	dial := c.spec.Dial
	if dial == nil {
		dial = dialTCP
	}
	var got []time.Duration
	for range rttSamples {
		if d, err := dial(ctx, addr); err == nil {
			got = append(got, d)
		}
	}
	if len(got)*2 <= rttSamples {
		return 0, false
	}
	slices.Sort(got)
	return got[len(got)/2], true
}

// hostPort is the dial address of a storage server URL.
func hostPort(base string) (string, bool) {
	u, err := url.Parse(base)
	if err != nil || u.Hostname() == "" {
		return "", false
	}
	port := u.Port()
	if port == "" {
		port = "80"
		if u.Scheme == "https" {
			port = "443"
		}
	}
	return net.JoinHostPort(u.Hostname(), port), true
}

// dialTCP times one TCP connect.
func dialTCP(ctx context.Context, addr string) (time.Duration, error) {
	ctx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	start := time.Now()
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", addr)
	if err != nil {
		return 0, err
	}
	d := time.Since(start)
	_ = conn.Close()
	return d, nil
}
