// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package wlrt

// admit is the pure admission rule (spec §8.3): c may start when the
// containers already holding or acquiring a Docker container (or a VM)
// stay under MaxContainers, and its memory limit fits live available host
// memory minus the reserve and minus the limits of containers admitted but
// not running yet (their memory is not in the live reading). A VM needs
// VMOverheadMB beyond its limit: c's own, and one for every VM held or
// pending; the image preparations in flight (each a VM of its own) count
// like a pending start. No eviction.
func (r *Runtime) admit(c *ctr) bool {
	held, pendingMB := 0, 0
	for _, o := range r.ctrs {
		if o == c {
			continue
		}
		if o.dockerID == "" && !o.busy {
			continue
		}
		held++
		if o.busy && o.dockerID == "" && (o.state == StateStarting || o.state == StatePulling) {
			// Being pulled or created: its memory is not in the live
			// reading yet. One already running in Docker is.
			pendingMB += o.spec.MemoryMB
		}
		if be := r.backendOf(o); be != nil && be.Kind() == IsolationVM {
			pendingMB += r.o.VMOverheadMB
		}
	}
	if held >= r.o.MaxContainers {
		return false
	}
	if r.o.AvailableMemoryMB == nil {
		return true
	}
	avail := r.o.AvailableMemoryMB()
	if avail <= 0 {
		// No reading (none yet, or a host where it is unavailable, macOS
		// being best-effort): only the count limit applies.
		return true
	}
	if p, ok := r.vmBackend().(preparing); ok {
		pendingMB += p.PreparingMB()
	}
	need := c.spec.MemoryMB
	if c.spec.isolation() == IsolationVM {
		need += r.o.VMOverheadMB
	}
	return need <= avail-r.o.MemoryReserveMB-pendingMB
}

// tryAdmit starts c when admitted; otherwise c waits in starting with reason
// admission_wait, at most its startup timeout.
func (r *Runtime) tryAdmit(c *ctr) {
	if r.admit(c) {
		c.admitWait = false
		r.cancel(&c.startupT)
		r.beginStart(c)
		return
	}
	if !c.admitWait {
		c.admitWait = true
		r.cancel(&c.startupT)
		c.admitDue = r.clk.Now().Add(c.startupTimeout())
		c.startupT = r.after(c.startupTimeout(), func() { c.startupT = nil; r.admissionTimedOut(c) })
	}
	r.setState(c, StateStarting, ReasonAdmissionWait)
	if r.admitT == nil {
		r.admitT = r.after(admitRecheckInterval, func() { r.admitT = nil; r.retryAdmissions() })
	}
}

// retryAdmissions re-evaluates every container waiting for admission.
func (r *Runtime) retryAdmissions() {
	for _, id := range r.sortedIDs() {
		if c := r.ctrs[id]; c != nil && c.admitWait && !c.busy {
			r.reconcile(c)
		}
	}
}

// admissionTimedOut: the wait exceeded the startup timeout → start_failed.
// A protected container retries after the backoff delay.
func (r *Runtime) admissionTimedOut(c *ctr) {
	if r.ctrs[c.id] != c || !c.admitWait {
		return
	}
	c.admitWait = false
	c.failures++
	c.failKind = StateStartFailed
	r.setState(c, StateStartFailed, ReasonAdmissionWait)
	r.failWaiters(c, ErrStartTimeout)
	if c.parent != "" {
		c.removed = true
		r.reconcile(c)
		return
	}
	if c.protected() {
		r.cancel(&c.backoffT)
		c.backoffT = r.after(backoffDelayFor(c.failures), func() { c.backoffT = nil; r.backoffFire(c) })
	}
}
