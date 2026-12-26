// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Command areasynctest drives one areasync working copy against a storage
// listener (or a gateway relay in front of one). It exists for the gateway's
// end-to-end sync test, which builds it and runs it as a second process next
// to the area store and the gateway's area client.
//
// The binary opens the copy in -dir, pulls, optionally takes the area's lease
// and prints one "ready" line on stdout, then runs the copy in -mode until it
// is signalled (SIGINT or SIGTERM): it closes the copy (the final push) and
// prints a "closed" line. With -once it pushes once after the pull, prints the
// outcome and exits instead. Every line is "<word> key=value ...".
package main

import (
	"context"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"op-ai-server-agent/internal/areaclient"
	"op-ai-server-agent/internal/areacrypt"
	"op-ai-server-agent/internal/areasync"
	"os"
	"os/signal"
	"syscall"
	"time"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "areasynctest:", err)
		os.Exit(1)
	}
}

func run() error {
	dir := flag.String("dir", "", "the working copy's directory (the tree is <dir>/work)")
	area := flag.String("area", "", "area id (far_ + 32 hex)")
	target := flag.String("target", "", "base URL of the storage listener, or of the relay root with -relay")
	secret := flag.String("secret", "", "the area key (bearer)")
	dekHex := flag.String("dek", "", "the area's data key, hex")
	mode := flag.String("mode", areasync.ModeLive, "sync mode: live, interval, start_end or auto")
	interval := flag.Int("interval", 0, "interval mode period in seconds (0 = the engine's default)")
	relay := flag.Bool("relay", false, "-target is a gateway relay root, not a storage listener")
	writer := flag.String("writer", "agent e2etest", "writer name recorded in entries and conflict copies")
	holder := flag.String("lease-holder", "", "take the area's lease as this holder (an exclusive area)")
	ttl := flag.Duration("lease-ttl", areasync.LeaseTTL, "lease TTL")
	stale := flag.Uint64("stale-epoch", 0, "append under this fixed epoch instead of a lease (fencing test)")
	once := flag.Bool("once", false, "pull, push once, print the outcome and exit")
	pushPoll := flag.Duration("push-poll", 0, "push pending local changes at this period (a stand-in for a change watcher on platforms without one)")
	keepModes := flag.Bool("keep-modes", false, "keep file and directory modes in the area, as a workload volume's copy does")
	flag.Parse()

	dek, err := hex.DecodeString(*dekHex)
	if err != nil {
		return fmt.Errorf("-dek: %w", err)
	}
	keys, err := areacrypt.Derive(*area, dek)
	if err != nil {
		return err
	}
	t := areaclient.Target{BaseURL: *target, Secret: *secret}
	spec := areasync.Spec{AreaID: *area, Keys: keys, Mode: *mode, IntervalSeconds: *interval, Writer: *writer, KeepModes: *keepModes}
	if *relay {
		spec.Relay = []areaclient.Target{t}
	} else {
		spec.Targets = []areaclient.Target{t}
	}
	var keeper *areasync.LeaseKeeper
	switch {
	case *holder != "":
		keeper = areasync.NewLeaseKeeper(*holder, *ttl, 0)
		spec.Epoch = keeper.Epoch
	case *stale != 0:
		spec.Epoch = func() uint64 { return *stale }
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	c, err := areasync.Open(*dir, spec, nil)
	if err != nil {
		return err
	}
	if err := c.Pull(ctx); err != nil {
		_ = c.Abort()
		return fmt.Errorf("pull: %w", err)
	}
	if keeper != nil {
		// A lost lease stops the pushes; the copy pulls on.
		keeper.OnLost = c.LeaseLost
		if err := keeper.Start(ctx, c); err != nil {
			_ = c.Abort()
			return fmt.Errorf("lease: %w", err)
		}
	}
	if *once {
		return pushOnce(ctx, c)
	}
	var epoch uint64
	if spec.Epoch != nil {
		epoch = spec.Epoch()
	}
	fmt.Printf("ready epoch=%d\n", epoch)
	runDone := make(chan struct{})
	go func() { defer close(runDone); c.Run(ctx) }()
	if *pushPoll > 0 {
		go pollPush(ctx, c, *pushPoll)
	}
	<-ctx.Done()
	<-runDone
	// The signal context is done; the final push gets its own.
	cctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	err = c.Close(cctx)
	if keeper != nil {
		_ = keeper.Release(cctx)
	}
	st := c.State()
	fmt.Printf("closed conflicts=%d err=%q state=%q\n", st.Conflicts, errText(err), st.Error)
	return nil
}

// pushOnce is the -once outcome: what one push did and whether the storage
// listener fenced it.
func pushOnce(ctx context.Context, c *areasync.Copy) error {
	res, err := c.Push(ctx)
	st := c.State()
	fmt.Printf("pushed n=%d conflicts=%d fenced=%t err=%q state=%q\n",
		res.Pushed, res.Conflicts, errors.Is(err, areaclient.ErrFenced), errText(err), st.Error)
	_ = c.Abort()
	return nil
}

// pollPush pushes whatever changed locally every d.
func pollPush(ctx context.Context, c *areasync.Copy, d time.Duration) {
	t := time.NewTicker(d)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if n, err := c.PendingChanges(); err == nil && n > 0 {
				_, _ = c.Push(ctx)
			}
		}
	}
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
