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
	"strconv"
	"strings"
	"time"
)

// indexFile is the persisted index (server-agent-images.json): every image
// the store imported, by reference. Only finished imports are written; an
// import in flight or a failure is in memory only.
type indexFile struct {
	Entries []Entry `json:"entries"`
}

// loadIndex reads the index at path. A missing file is an empty index. A
// file that cannot be read or decoded, or that holds a malformed entry, is
// renamed to <path>.corrupt-<unix seconds> (so the next write cannot
// overwrite what it held) and logged, never with the path; the well-formed
// entries of a decodable file are kept and written back to path at once, so
// a restart before the next change still knows them.
func loadIndex(path string, now func() time.Time) map[string]*Entry {
	out := map[string]*Entry{}
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return out
	}
	if err != nil {
		setAside(path, now, "read")
		return out
	}
	var f indexFile
	if err := json.Unmarshal(b, &f); err != nil {
		setAside(path, now, "decode")
		return out
	}
	malformed := false
	for i := range f.Entries {
		e := f.Entries[i]
		if e.Docker != nil && e.Docker.Tag == "" {
			e.Docker.Tag = dockerTag(e.Name, e.Version, strings.TrimPrefix(e.Ref, ociimage.RegistryHost+"/"+e.Name+"@"))
		}
		if !validEntry(e) {
			malformed = true
			continue
		}
		slices.Sort(e.JobIDs)
		e.JobIDs = slices.Compact(e.JobIDs)
		e.State, e.Code = StatePresent, ""
		out[e.Ref] = &e
	}
	if malformed && setAside(path, now, "entry") && len(out) > 0 {
		// Only once the original is safe aside: a write over it would lose
		// what the malformed entries held.
		if err := writeIndex(path, out); err != nil {
			slog.Warn("images: the image index could not be written")
		}
	}
	return out
}

// setAside renames the index at path to <path>.corrupt-<unix seconds>, logs
// why (the class only) and reports whether the rename succeeded.
func setAside(path string, now func() time.Time, class string) bool {
	aside := path + ".corrupt-" + strconv.FormatInt(now().Unix(), 10)
	if err := os.Rename(path, aside); err != nil {
		slog.Warn("images: the image index is unusable and could not be moved aside; starting without it", "err_class", class)
		return false
	}
	slog.Warn("images: the image index is unusable; moved it aside to <index>.corrupt-<time> and starting without it",
		"err_class", class, "suffix", filepath.Ext(aside))
	return true
}

// validEntry checks a persisted entry's shape: a storage-delivered ref whose
// name is the entry's, at least one job, a version, and a known Docker
// store with an image ID and a tag. An entry with neither a Docker image
// nor a prepared VM image is valid: a collection removed both and still has
// to remove its jobs' files.
func validEntry(e Entry) bool {
	name, _, ok := ociimage.ParseImageRef(e.Ref)
	if !ok || name != e.Name || len(e.JobIDs) == 0 || slices.Contains(e.JobIDs, "") || e.Version == "" {
		return false
	}
	if e.Docker != nil {
		if e.Docker.Store != storeClassic && e.Docker.Store != storeContainerd ||
			!strings.HasPrefix(e.Docker.ImageID, ocipull.DigestPrefix) || e.Docker.Tag == "" {
			return false
		}
	}
	return true
}

// writeIndex writes entries to path: a dot-prefixed temp file in the same
// directory, synced, mode 0600, renamed into place, then the directory
// synced. A failure leaves the previous index untouched.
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
		return werr
	}
	syncDir(dir)
	return nil
}

// syncDir makes a rename in dir durable. Best effort: a platform that cannot
// sync a directory (Windows) keeps the rename as its file system does.
func syncDir(dir string) {
	d, err := os.Open(dir)
	if err != nil {
		return
	}
	_ = d.Sync()
	_ = d.Close()
}
