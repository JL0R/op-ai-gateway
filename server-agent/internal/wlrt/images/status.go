package images

import (
	"context"
	"op-ai-server-agent/internal/ociimage"
	"op-ai-server-agent/internal/ocipull"
	"op-ai-server-agent/internal/sample"
	"op-ai-server-agent/internal/wlrt/docker"
	"os"
	"path/filepath"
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
// reads present. An entry the VM prepared also needs its staged layout: one
// whose layout files are gone reads missing (the VM's rootfs is prepared
// from them at each start), and reads present again once they are back. An
// unreachable daemon changes nothing. New runs it; the caller runs it before
// each Status.
func (s *Store) Reverify(ctx context.Context) {
	kind := ""
	if s.opts.Docker != nil {
		if info, err := s.opts.Docker.Info(ctx); err == nil {
			kind = storeClassic
			if info.ContainerdStore {
				kind = storeContainerd
			}
			s.setInfo(kind, info.DockerRootDir)
		}
		kind = s.StoreKind()
	}
	for _, c := range s.reverifyChecks() {
		state, ok := s.verifiedState(ctx, c, kind)
		if ok {
			s.noteVerified(c, state)
		}
	}
}

// reverifyCheck is what Reverify reads of one entry: the Docker image it
// holds (id in store) and whether the VM prepared it.
type reverifyCheck struct {
	ref, id, store string
	docker, vm     bool
	name, version  string
	manifest       string
}

// reverifyChecks lists the checks of the entries that are present or
// missing and have a Docker or a prepared VM image, sorted by reference.
func (s *Store) reverifyChecks() []reverifyCheck {
	var checks []reverifyCheck
	s.mu.Lock()
	for ref, e := range s.entries {
		dockerEntry := s.opts.Docker != nil && e.Docker != nil
		vmEntry := s.opts.VM != nil && e.VMPrepared
		if (dockerEntry || vmEntry) && (e.State == StatePresent || e.State == StateMissing) {
			c := reverifyCheck{ref: ref, docker: dockerEntry, vm: vmEntry, name: e.Name, version: e.Version, manifest: e.ManifestDigest}
			if e.Docker != nil {
				c.id, c.store = e.Docker.ImageID, e.Docker.Store
			}
			checks = append(checks, c)
		}
	}
	s.mu.Unlock()
	slices.SortFunc(checks, func(a, b reverifyCheck) int { return strings.Compare(a.ref, b.ref) })
	return checks
}

// verifiedState is the state the check c finds for its entry: present, or
// missing when its Docker image is gone (or lives in another store than
// kind, the daemon's) or the layout the VM prepares from is gone. ok is
// false when the daemon is unreachable or the answer unknown: no verdict.
func (s *Store) verifiedState(ctx context.Context, c reverifyCheck, kind string) (state string, ok bool) {
	state = StatePresent
	if c.docker {
		state = StateMissing
		if kind == "" || c.store == kind {
			got, err := s.opts.Docker.InspectImage(ctx, c.id)
			switch {
			case err == nil && got.ID == c.id:
				state = StatePresent
			case err != nil && docker.ReasonOf(err) != docker.ReasonNotFound:
				return "", false
			}
		}
	}
	if c.vm && state == StatePresent && !s.layoutPresent(c.name, c.version, c.manifest) {
		state = StateMissing
	}
	return state, true
}

// noteVerified sets the state of the entry of c to state when it still holds
// the checked image and is present or missing, and logs the change.
func (s *Store) noteVerified(c reverifyCheck, state string) {
	s.mu.Lock()
	e := s.entries[c.ref]
	var changed *Entry
	if e != nil && (e.Docker == nil || e.Docker.ImageID == c.id) && e.State != state &&
		(e.State == StatePresent || e.State == StateMissing) {
		e.State = state
		changed = cloneEntry(e)
	}
	s.mu.Unlock()
	if changed != nil {
		s.logEntry(changed, state, "")
	}
}

// layoutPresent reports whether the staged layout of name and version still
// holds the files the VM prepares its rootfs from: index.json, the platform
// manifest blob (manifestDigest) and the config and layer blobs it names,
// all regular files. It reads only the small manifest, never a layer; the
// hashes are checked when the VM opens the image (LocalImage).
func (s *Store) layoutPresent(name, version, manifestDigest string) bool {
	root, err := os.OpenRoot(s.opts.Dir)
	if err != nil {
		return false
	}
	defer root.Close()
	dir := filepath.Join(name, version)
	regular := func(rel string) bool {
		fi, err := root.Lstat(rel)
		return err == nil && fi.Mode().IsRegular()
	}
	blob := func(digest string) string {
		return filepath.Join(dir, "blobs", "sha256", strings.TrimPrefix(digest, ocipull.DigestPrefix))
	}
	if !regular(filepath.Join(dir, "index.json")) || !regular(blob(manifestDigest)) {
		return false
	}
	raw, err := root.ReadFile(blob(manifestDigest))
	if err != nil {
		return false
	}
	cfg, layers, err := ociimage.ParseManifestBlobs(raw, ociimage.DefaultLimits)
	if err != nil || !regular(blob(cfg.Digest)) {
		return false
	}
	for _, l := range layers {
		if !regular(blob(l.Digest)) {
			return false
		}
	}
	return true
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
