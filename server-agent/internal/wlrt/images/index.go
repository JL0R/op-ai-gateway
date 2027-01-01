package images

import (
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"op-ai-server-agent/internal/ociimage"
	"op-ai-server-agent/internal/ocipull"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// indexFile is the persisted index (server-agent-images.json): every image
// the store imported, by reference. Only finished imports are written; an
// import in flight or a failure is in memory only.
type indexFile struct {
	Entries []Entry `json:"entries"`
}

// loadIndex reads the index at path. A missing file is an empty index; an
// unreadable or undecodable one is empty too, and logged (never the path).
// Entries that are not well-formed are skipped and logged.
func loadIndex(path string) map[string]*Entry {
	out := map[string]*Entry{}
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return out
	}
	if err != nil {
		slog.Warn("images: the image index is unreadable; starting with an empty one", "err_class", "read")
		return out
	}
	var f indexFile
	if err := json.Unmarshal(b, &f); err != nil {
		slog.Warn("images: the image index is undecodable; starting with an empty one", "err_class", "decode")
		return out
	}
	for i := range f.Entries {
		e := f.Entries[i]
		if !validEntry(e) {
			slog.Warn("images: a malformed image index entry is skipped", "job", e.JobID)
			continue
		}
		e.State, e.Code = StatePresent, ""
		out[e.Ref] = &e
	}
	return out
}

// validEntry checks a persisted entry's shape: a storage-delivered ref whose
// name is the entry's, a job, a version, and a known Docker store with an
// image ID. An entry with neither a Docker image nor a prepared VM image is
// valid: a collection removed both and still has to remove its job's files.
func validEntry(e Entry) bool {
	name, _, ok := ociimage.ParseImageRef(e.Ref)
	if !ok || name != e.Name || e.JobID == "" || e.Version == "" {
		return false
	}
	if e.Docker != nil {
		if e.Docker.Store != storeClassic && e.Docker.Store != storeContainerd || !strings.HasPrefix(e.Docker.ImageID, ocipull.DigestPrefix) {
			return false
		}
	}
	return true
}

// writeIndex writes entries to path: a dot-prefixed temp file
// in the same directory, mode 0600, renamed into place. A failure leaves the
// previous index untouched.
func writeIndex(path string, entries map[string]*Entry) error {
	f := indexFile{Entries: make([]Entry, 0, len(entries))}
	for _, e := range entries {
		f.Entries = append(f.Entries, *e)
	}
	slices.SortFunc(f.Entries, func(a, b Entry) int { return strings.Compare(a.Ref, b.Ref) })
	data, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	_, werr := tmp.Write(data)
	if werr == nil {
		werr = tmp.Sync()
	}
	if cerr := tmp.Close(); werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = os.Chmod(name, 0o600)
	}
	if werr == nil {
		werr = os.Rename(name, path)
	}
	if werr != nil {
		_ = os.Remove(name)
	}
	return werr
}
