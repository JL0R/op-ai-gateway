package images

import (
	"context"
	"op-ai-server-agent/internal/sample"
	"op-ai-server-agent/internal/wlrt/docker"
	"slices"
	"strings"
)

// DockerImage returns the Docker image ID of ref when the store imported it
// and it was not found missing.
func (s *Store) DockerImage(ref string) (imageID string, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.entries[ref]
	if e == nil || e.Docker == nil || e.State == StateMissing {
		return "", false
	}
	return e.Docker.ImageID, true
}

// VMPrepared reports whether the VM backend prepared ref's image: an entry
// the store imported with the VM, whatever Docker's state of it.
func (s *Store) VMPrepared(ref string) bool {
	if s.opts.VM == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.entries[ref]
	return e != nil && e.VMPrepared
}

// Jobs lists, sorted, the copy jobs whose records the store's entries
// hold (Entry.JobIDs): the records the store removes when it collects.
func (s *Store) Jobs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, e := range s.entries {
		out = append(out, e.JobIDs...)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// Reverify reads the daemon's image store and inspects the image of every
// Docker entry: one whose image ID is gone (a prune), or that lives in
// another image store than the daemon's, reads missing; one found again
// reads present. An unreachable daemon changes nothing. New runs it; the
// caller runs it before each Status.
func (s *Store) Reverify(ctx context.Context) {
	if s.opts.Docker == nil {
		return
	}
	if info, err := s.opts.Docker.Info(ctx); err == nil {
		kind := storeClassic
		if info.ContainerdStore {
			kind = storeContainerd
		}
		s.setInfo(kind, info.DockerRootDir)
	}
	kind := s.StoreKind()
	type check struct{ ref, id, store string }
	var checks []check
	s.mu.Lock()
	for ref, e := range s.entries {
		if e.Docker != nil && (e.State == StatePresent || e.State == StateMissing) {
			checks = append(checks, check{ref, e.Docker.ImageID, e.Docker.Store})
		}
	}
	s.mu.Unlock()
	slices.SortFunc(checks, func(a, b check) int { return strings.Compare(a.ref, b.ref) })
	for _, c := range checks {
		state := StateMissing
		if kind == "" || c.store == kind {
			got, err := s.opts.Docker.InspectImage(ctx, c.id)
			switch {
			case err == nil && got.ID == c.id:
				state = StatePresent
			case err != nil && docker.ReasonOf(err) != docker.ReasonNotFound:
				continue // unreachable or unknown: no verdict
			}
		}
		s.mu.Lock()
		e := s.entries[c.ref]
		var changed *Entry
		if e != nil && e.Docker != nil && e.Docker.ImageID == c.id && e.State != state &&
			(e.State == StatePresent || e.State == StateMissing) {
			e.State = state
			changed = cloneEntry(e)
		}
		s.mu.Unlock()
		if changed != nil {
			s.logEntry(changed, state, "")
		}
	}
}

// Status returns one entry per distinct reference of refs, sorted: an
// import in flight reads importing or preparing, a failed import failed
// with its code, an imported image present or missing, and a reference the
// store does not hold missing.
func (s *Store) Status(refs []string) []sample.WorkloadImageEntry {
	sorted := slices.Clone(refs)
	slices.Sort(sorted)
	sorted = slices.Compact(sorted)
	out := make([]sample.WorkloadImageEntry, 0, len(sorted))
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, ref := range sorted {
		st := sample.WorkloadImageEntry{Image: ref, State: StateMissing}
		if e := s.inflight[ref]; e != nil {
			st.State = e.State
		} else if code, ok := s.failed[ref]; ok {
			st.State, st.Code = StateFailed, code
		} else if e := s.entries[ref]; e != nil {
			st.State, st.Code = e.State, e.Code
		}
		out = append(out, st)
	}
	return out
}

// DockerRootDir is the daemon's data root (DockerRootDir) the last Info
// reported, as the daemon names it; "" without Docker or before a
// successful Info.
func (s *Store) DockerRootDir() string {
	if s.opts.Docker == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.dockerRoot
}

// StoreKind is the Docker image store the last Info reported ("classic" or
// "containerd"); "" without Docker or before a successful Info.
func (s *Store) StoreKind() string {
	if s.opts.Docker == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.kind
}

// HoldsJob reports whether the store holds the image copy job jobID
// delivered (install.Options.ImageHeld), read as Status reads its
// reference: an import in flight that names the job holds it (importing,
// preparing); else the entry that names it holds it while it reads present
// and its reference's last import did not fail. An entry found missing (a
// prune), a failed import and a job no entry names do not: the installer
// then replaces the job's record when a new copy of the package arrives.
func (s *Store) HoldsJob(jobID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range s.inflight {
		if slices.Contains(e.JobIDs, jobID) {
			return true
		}
	}
	for ref, e := range s.entries {
		if slices.Contains(e.JobIDs, jobID) {
			_, failed := s.failed[ref]
			return e.State == StatePresent && !failed
		}
	}
	return false
}
