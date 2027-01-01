package images

import (
	"context"
	"errors"
	"op-ai-server-agent/internal/wlrt/docker"
	"slices"
)

// Collect removes every image the store imported whose reference is not in
// keep and that no import is working on: its Docker image (dropDocker; an
// image in use keeps the entry for the next run), its prepared VM image
// (image_in_use keeps it), then the record of each job that delivered it
// (Options.Remove), and then the entry. Each finished step is persisted, so
// a kept entry resumes where it stopped. Images the store did not import,
// and other repositories' tags, are never touched. It calls Options.Remove
// synchronously (see there).
func (s *Store) Collect(ctx context.Context, keep []string) {
	kept := make(map[string]bool, len(keep))
	for _, k := range keep {
		kept[k] = true
	}
	s.mu.Lock()
	for ref := range s.failed {
		if !kept[ref] && s.busy[ref] == nil {
			delete(s.failed, ref)
		}
	}
	var refs []string
	for ref := range s.entries {
		if !kept[ref] {
			refs = append(refs, ref)
		}
	}
	s.mu.Unlock()
	slices.Sort(refs)
	for _, ref := range refs {
		if ctx.Err() != nil {
			return
		}
		if !s.tryClaim(ref) {
			continue
		}
		s.collect(ctx, ref)
		s.release(ref)
	}
}

// collect runs Collect's steps for ref (claimed).
func (s *Store) collect(ctx context.Context, ref string) {
	s.mu.Lock()
	e := cloneEntry(s.entries[ref])
	s.mu.Unlock()
	if e == nil {
		return
	}
	if e.Docker != nil && s.opts.Docker != nil {
		if err := s.dropDocker(ctx, ref, *e.Docker); err != nil {
			s.logEntry(e, "kept", "docker:"+docker.ReasonOf(err))
			return
		}
		s.update(ref, func(e *Entry) { e.Docker = nil })
	}
	if e.VMPrepared && s.opts.VM != nil {
		if err := s.opts.VM.RemoveImage(ctx, ref); err != nil {
			s.logEntry(e, "kept", "vm")
			return
		}
		s.update(ref, func(e *Entry) { e.VMPrepared = false })
	}
	if s.opts.Remove != nil {
		removedAll := true
		for _, job := range e.JobIDs {
			if err := s.opts.Remove(job); err != nil {
				var c interface{ ErrorCode() string }
				code := "remove"
				if errors.As(err, &c) {
					code = c.ErrorCode()
				}
				s.logEntry(&Entry{Name: e.Name, Version: e.Version, JobIDs: []string{job}}, "kept", code)
				removedAll = false
				continue
			}
			s.update(ref, func(e *Entry) {
				e.JobIDs = slices.DeleteFunc(e.JobIDs, func(j string) bool { return j == job })
			})
		}
		if !removedAll {
			return
		}
	}
	s.mu.Lock()
	delete(s.entries, ref)
	delete(s.failed, ref)
	s.persistLocked()
	s.mu.Unlock()
	s.logEntry(e, "collected", "")
}

// update changes ref's entry and persists the index.
func (s *Store) update(ref string, change func(*Entry)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e := s.entries[ref]; e != nil {
		change(e)
		s.persistLocked()
	}
}

// dropDocker gives up the store's hold on the Docker image d, never with
// force and never touching another repository's tag:
//
//   - another entry (not exclude) that holds the same image under the same
//     tag: nothing to do;
//   - the tag still names the image: remove the tag; Docker deletes the
//     image once no other tag holds it (a container's use refuses it);
//   - the tag is gone: remove the image by its ID, unless another entry
//     holds that ID or other tags still name the image (someone else's
//     image now).
//
// An absent image or tag counts as removed.
func (s *Store) dropDocker(ctx context.Context, exclude string, d DockerEntry) error {
	if s.owned(exclude, d.ImageID, d.Tag) {
		return nil
	}
	if d.Tag != "" {
		got, err := s.opts.Docker.InspectImage(ctx, d.Tag)
		switch {
		case err == nil && got.ID == d.ImageID:
			return absentIsRemoved(s.opts.Docker.RemoveImage(ctx, d.Tag))
		case err != nil && docker.ReasonOf(err) != docker.ReasonNotFound:
			return err
		}
	}
	if s.owned(exclude, d.ImageID, "") {
		return nil
	}
	got, err := s.opts.Docker.InspectImage(ctx, d.ImageID)
	switch {
	case docker.ReasonOf(err) == docker.ReasonNotFound:
		return nil
	case err != nil:
		return err
	case len(got.RepoTags) > 0:
		return nil
	}
	return absentIsRemoved(s.opts.Docker.RemoveImage(ctx, d.ImageID))
}

func absentIsRemoved(err error) error {
	if docker.ReasonOf(err) == docker.ReasonNotFound {
		return nil
	}
	return err
}

// owned reports whether an entry other than exclude holds the Docker image
// id, with tag when tag is not empty.
func (s *Store) owned(exclude, id, tag string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for ref, e := range s.entries {
		if ref != exclude && e.Docker != nil && e.Docker.ImageID == id && (tag == "" || e.Docker.Tag == tag) {
			return true
		}
	}
	return false
}
