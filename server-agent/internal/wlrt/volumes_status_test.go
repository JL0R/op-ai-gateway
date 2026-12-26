// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package wlrt

import (
	"context"
	"op-ai-server-agent/internal/wlrt/docker"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A running container that becomes not permitted (its new image is not
// allowed) while its volume's final push fails is reported as stopping with
// its block reason and sync final_push_failed: the push is still pending, so
// the gateway must not read the container as lost. Once a retry pushes, it is
// not_permitted and the sync is gone.
func TestBlockedContainerWithFailingFinalPushReportsSync(t *testing.T) {
	fastAreaRetries(t)
	fd := newFakeDocker()
	dir := t.TempDir()
	h := newHarness(t, fd, func(o *Options) {
		o.AreasDir, o.AreaGrace = dir, time.Hour
		o.AllowGatewayImages, o.AllowedImages = false, []string{"ghcr.io/acme/tool"}
	})
	vl := newVolumeListener(t, fd)
	spec := volumeSpec(vl.srv, true)
	h.r.Apply(docOf(spec))
	h.waitState("vc", StateRunning)
	if err := os.WriteFile(filepath.Join(volDir(dir, "vc", testAreaB), "late.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	vl.failPush.Store(true)
	refused := spec
	refused.Image, refused.SpecHash = "ghcr.io/evil/tool"+testDigest, "h2"
	refused.Volumes = []VolumeSpec{testVolume(vl.srv, true)}
	h.r.Apply(docOf(refused))
	h.waitFor("the container to stop", func() bool { return fd.byName("op-wl-vc") == nil })
	h.waitFor("sync final_push_failed", func() bool {
		st, ok := h.status("vc")
		return ok && st.Sync == codeFinalPushFailed
	})
	for range 10 {
		st, ok := h.status("vc")
		if !ok || st.State != StateStopping || st.Reason != ReasonImageNotAllowed || st.Sync != codeFinalPushFailed {
			t.Fatalf("a blocked container with a failing final push is reported %+v, want stopping/%s/%s", st, ReasonImageNotAllowed, codeFinalPushFailed)
		}
		time.Sleep(30 * time.Millisecond)
	}
	vl.failPush.Store(false)
	h.waitFor("not_permitted once the push landed", func() bool {
		st, ok := h.status("vc")
		return ok && st.State == StateNotPermitted
	})
	if st, _ := h.status("vc"); st.Reason != ReasonImageNotAllowed || st.Sync != "" {
		t.Fatalf("after the final push: %+v, want reason %s and no sync", st, ReasonImageNotAllowed)
	}
}

// A container removed from the document (moved to another server) whose
// final push fails is reported as stopping with sync final_push_failed: the
// gateway can tell why the new server waits for the volume's lease.
func TestRemovedContainerWithFailingFinalPushReportsSync(t *testing.T) {
	fastAreaRetries(t)
	fd := newFakeDocker()
	h, dir := volumeHarness(t, fd)
	vl := newVolumeListener(t, fd)
	h.r.Apply(docOf(volumeSpec(vl.srv, true)))
	h.waitState("vc", StateRunning)
	if err := os.WriteFile(filepath.Join(volDir(dir, "vc", testAreaB), "late.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	vl.failPush.Store(true)
	h.r.Apply(docOf())
	h.waitFor("sync final_push_failed", func() bool {
		st, ok := h.status("vc")
		return ok && st.State == StateStopping && st.Sync == codeFinalPushFailed
	})
	vl.failPush.Store(false)
	h.waitFor("the report to drop the container", func() bool {
		_, ok := h.status("vc")
		return !ok
	})
}

// A removed container whose final push was never tried (the container can be
// neither stopped nor removed, so nothing may push past it) is reported as
// stopping without sync final_push_failed: no push failed. Once the container
// is gone, the push is made and the report drops the container.
func TestUnstoppableContainerReportsNoFinalPushFailure(t *testing.T) {
	fastAreaRetries(t)
	fd := newFakeDocker()
	h, _ := volumeHarness(t, fd)
	vl := newVolumeListener(t, fd)
	h.r.Apply(docOf(volumeSpec(vl.srv, true)))
	h.waitState("vc", StateRunning)
	stuck := &docker.Error{Reason: docker.ReasonDaemonError}
	fd.mu.Lock()
	fd.stopErr, fd.killErr, fd.removeErr = stuck, stuck, stuck
	fd.mu.Unlock()
	h.r.Apply(docOf())
	h.waitFor("the stop to give up on the container", func() bool {
		st, ok := h.status("vc")
		return ok && st.State == StateStopping && len(fd.callsWith("remove ")) >= 2
	})
	for range 10 {
		if st, ok := h.status("vc"); !ok || st.State != StateStopping || st.Sync != "" {
			t.Fatalf("a container whose final push was never tried is reported %+v, want stopping without sync", st)
		}
		time.Sleep(30 * time.Millisecond)
	}
	fd.mu.Lock()
	fd.stopErr, fd.killErr, fd.removeErr = nil, nil, nil
	fd.mu.Unlock()
	h.waitFor("the report to drop the container", func() bool {
		_, ok := h.status("vc")
		return !ok
	})
}

// A start refused because another server holds the volume's lease reports
// that server's id (the part of the holder before the first slash, never the
// rest). The next attempt, once the lease is free, clears it.
func TestVolumeLeasedReportsTheHoldersServer(t *testing.T) {
	shortLeasedWindow(t, 400*time.Millisecond)
	fd := newFakeDocker()
	h, _ := volumeHarness(t, fd)
	vl := newVolumeListener(t, fd)
	cl := volumeClient(t, vl.srv)
	held, err := cl.Acquire(context.Background(), "srv_other/vc", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	h.r.Apply(docOf(volumeSpec(vl.srv, true)))
	h.waitFor("volume_leased", func() bool {
		st, ok := h.status("vc")
		return ok && st.Reason == ReasonVolumeLeased
	})
	if st, _ := h.status("vc"); st.LeaseHolderServer != "srv_other" {
		t.Fatalf("lease holder server %q, want srv_other (%+v)", st.LeaseHolderServer, st)
	}
	if err := cl.Release(context.Background(), held.Epoch); err != nil {
		t.Fatal(err)
	}
	h.waitFor("running once the lease is free", func() bool {
		h.adv(backoffCap)
		st, ok := h.status("vc")
		return ok && st.State == StateRunning
	})
	if st, _ := h.status("vc"); st.LeaseHolderServer != "" {
		t.Fatalf("lease holder server %q after the start, want none", st.LeaseHolderServer)
	}
}

func TestLeaseHolderServer(t *testing.T) {
	for holder, want := range map[string]string{
		"srv_other/vc":                  "srv_other",
		"srv_other/mc/u1/0123456789abc": "srv_other",
		"srv_other":                     "",
		"/vc":                           "",
		"":                              "",
		"srv other/vc":                  "",
		"srv\x00/vc":                    "",
		string(make([]byte, 200)) + "/": "",
	} {
		if got := leaseHolderServer(holder); got != want {
			t.Errorf("leaseHolderServer(%q) = %q, want %q", holder, got, want)
		}
	}
}
