// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package wlrt

import (
	"op-ai-server-agent/internal/wlrt/docker"
	"testing"
	"time"
)

// vmVolumeHarness is vmHarness with an areas directory and a volume
// listener whose pushes are recorded in the vm fake's call log.
func vmVolumeHarness(t *testing.T, fd *fakeDocker, mut func(*Options)) (*harness, *fakeVMAPI, *volumeListener) {
	t.Helper()
	dir := t.TempDir()
	h, api := vmHarness(t, fd, func(o *Options) {
		o.AreasDir, o.AreaGrace = dir, time.Hour
		if mut != nil {
			mut(o)
		}
	})
	return h, api, newVolumeListener(t, api.fd)
}

// vmVolumeSpec is the volume test entry "vc" with isolation vm.
func vmVolumeSpec(vl *volumeListener) ContainerSpec {
	s := volumeSpec(vl.srv, false)
	s.Isolation = IsolationVM
	return s
}

// waitReason waits until entry id is in state with reason.
func (h *harness) waitReason(id, state, reason string) {
	h.t.Helper()
	h.waitFor(id+" "+state+"/"+reason, func() bool {
		st, ok := h.status(id)
		return ok && st.State == state && st.Reason == reason
	})
}

// (a) A vm entry without volumes does not wait for a Docker adoption that
// is still running.
func TestVMEntryStartsDuringSlowDockerAdoption(t *testing.T) {
	fd := newFakeDocker()
	gate := make(chan struct{})
	fd.listGate = gate
	h, api := vmHarness(t, fd, nil)
	api.fd.images[testImage] = true
	h.r.Apply(docOf(vmSpec("v", modeOnDemand)))
	res := recvEnsure(t, h.ensureAsync("v"))
	if res.err != nil {
		t.Fatalf("vm Ensure during the Docker adoption: %v", res.err)
	}
	res.release()
	if got := fd.callsWith("list op.workload=1"); len(got) != 0 {
		t.Fatalf("the Docker adoption finished before the gate opened: %v", got)
	}
	close(gate)
}

// (b) A vm entry with volumes starts only once the Docker adoption -- which
// may still be stopping a stale container of the same definition on the
// same volume -- has succeeded.
func TestVMVolumeEntryWaitsForDockerAdoption(t *testing.T) {
	fd := newFakeDocker()
	gate := make(chan struct{})
	fd.listGate = gate
	h, api, vl := vmVolumeHarness(t, fd, nil)
	api.fd.images[testImage] = true
	h.r.Apply(docOf(vmVolumeSpec(vl)))
	h.settled()
	if got := api.fd.callsWith("create "); len(got) != 0 {
		t.Fatalf("the VM was created while the Docker adoption ran: %v", got)
	}
	// Not even its volume is staged (pulling) while the adoption runs.
	if st, _ := h.status("vc"); st.State != StateStopped {
		t.Fatalf("vm entry with volumes %+v during the Docker adoption, want stopped", st)
	}
	close(gate)
	h.waitState("vc", StateRunning)
}

// (c) A Docker adoption that failed against a live daemon is not settled:
// the vm entry with volumes stays blocked (docker_not_usable) until a later
// attempt succeeds; a vm entry without volumes runs meanwhile.
func TestVMVolumeEntryBlockedByFailedDockerAdoption(t *testing.T) {
	fd := newFakeDocker()
	fd.listErr = &docker.Error{Reason: docker.ReasonDaemonError}
	h, api, vl := vmVolumeHarness(t, fd, nil)
	api.fd.images[testImage] = true
	h.r.Apply(docOf(vmVolumeSpec(vl), vmSpec("plain", modePinned)))
	h.waitReason("vc", StateStopped, ReasonDockerNotUsable)
	h.waitState("plain", StateRunning)
	res := recvEnsure(t, h.ensureAsync("vc"))
	if res.err != (ErrUnavailable{Reason: ReasonDockerNotUsable}) {
		t.Fatalf("Ensure of the blocked entry = %v, want docker_not_usable", res.err)
	}
	if got := api.fd.callsWith("create op-wl-vc"); len(got) != 0 {
		t.Fatalf("the VM with volumes was created: %v", got)
	}
	fd.mu.Lock()
	fd.listErr = nil
	fd.mu.Unlock()
	h.adv(adoptRetryInterval)
	h.waitState("vc", StateRunning)
}

// (d) Without Docker there is nothing to wait for: a vm entry with volumes
// starts once the vm sweep is done.
func TestVMVolumeEntryStartsWithoutDocker(t *testing.T) {
	h, api, vl := vmVolumeHarness(t, newFakeDocker(), func(o *Options) { o.Docker = nil })
	api.fd.images[testImage] = true
	h.r.Apply(docOf(vmVolumeSpec(vl)))
	h.waitState("vc", StateRunning)
}

// The rule is symmetric: a container entry with volumes waits for the vm
// sweep, and a failed sweep is not settled until a retry succeeds.
func TestContainerVolumeEntryWaitsForVMSweep(t *testing.T) {
	fd := newFakeDocker()
	gate := make(chan struct{})
	h, api, vl := vmVolumeHarness(t, fd, nil)
	api.mu.Lock()
	api.sweepGate = gate
	api.sweepErr = &docker.Error{Reason: docker.ReasonDaemonError} // any failure
	api.mu.Unlock()
	h.r.Apply(docOf(volumeSpec(vl.srv, false), wspec("plain", modePinned)))
	h.waitState("plain", StateRunning) // no volumes: no wait on the vm sweep
	h.settled()
	if got := fd.callsWith("create op-wl-vc"); len(got) != 0 {
		t.Fatalf("the container with volumes was created during the vm sweep: %v", got)
	}
	close(gate)
	h.waitFor("the failed vm sweep", func() bool { return len(api.fd.callsWith("sweep")) == 1 })
	h.settled()
	if got := fd.callsWith("create op-wl-vc"); len(got) != 0 {
		t.Fatalf("the container with volumes was created after a failed vm sweep: %v", got)
	}
	api.mu.Lock()
	api.sweepErr = nil
	api.mu.Unlock()
	h.adv(adoptRetryInterval)
	h.waitState("vc", StateRunning)
}

// A Docker adoption that hangs past adoptAttemptTimeout counts as failed,
// never as done: entries on Docker and vm entries with volumes are
// docker_not_usable until it ends with success.
func TestDockerAdoptionTimeoutCountsAsFailed(t *testing.T) {
	fd := newFakeDocker()
	gate := make(chan struct{})
	fd.listGate = gate
	fd.images[testImage] = true
	h, api, vl := vmVolumeHarness(t, fd, nil)
	api.fd.images[testImage] = true
	h.r.Apply(docOf(vmVolumeSpec(vl), wspec("box", modePinned)))
	h.settled()
	h.adv(adoptAttemptTimeout)
	h.waitReason("vc", StateStopped, ReasonDockerNotUsable)
	h.waitReason("box", StateStopped, ReasonDockerNotUsable)
	if got := api.fd.callsWith("create op-wl-vc"); len(got) != 0 {
		t.Fatalf("the VM with volumes was created after the timeout: %v", got)
	}
	close(gate)
	h.waitState("vc", StateRunning)
	h.waitState("box", StateRunning)
}
