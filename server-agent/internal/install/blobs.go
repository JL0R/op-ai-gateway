// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package install

import (
	"errors"
	"io/fs"
	"log/slog"
	"op-ai-server-agent/internal/fsx"
	"op-ai-server-agent/internal/pkgfmt"
	"os"
	"path"
	"strings"
	"sync"
	"syscall"
)

const (
	// blobsDir is the install-side content store below each install dir
	// (install_dedup_hardlinks): <dir>/.blobs/sha256/<aa>/<sha256>-x|-r.
	// A leading dot keeps it out of every package path (pkgfmt.ValidSegment).
	blobsDir = ".blobs"
	// blobShards holds the store's shard directories (<aa>).
	blobShards = blobsDir + "/sha256"
	// tempDirName is the directory below blobsDir where Adopt links a present
	// entry before renaming it over a package file. It never lies inside a
	// package, so a leftover link (a stop between the link and the rename) is
	// never an unlisted file of a package tree; the installer removes it at
	// start (removeTemps).
	tempDirName = ".tmp"
	// adoptTemp is that temporary link. One name suffices: the installer
	// calls Adopt under installMu only, which also serializes the two
	// installBlobs of an install dir both kinds share (b.mu is per instance
	// and would not).
	adoptTemp = blobsDir + "/" + tempDirName + "/link"
)

// Store entry modes: read-only, so no write through one package path changes
// the bytes of every package sharing the inode (Root.Chmod sets the read-only
// attribute on Windows).
const (
	entryModeExec  os.FileMode = 0o555
	entryModePlain os.FileMode = 0o444
)

var (
	errInvalidEntrySum = errors.New("install: invalid store entry SHA-256")
	errNotRegularFile  = errors.New("install: not a regular file")
	// errDedupSimulatedCrash is returned by Adopt when crashAfterStore fired
	// (tests only): the caller stops as if the process had died there.
	errDedupSimulatedCrash = errors.New("install: simulated crash after a store step")
)

// entryRel is the root-relative path of the store entry holding bytes with
// SHA-256 sum (lowercase hex, already validated) as an executable (-x) or a
// plain (-r) file. The mode is part of the entry, so an executable and a
// plain copy of the same bytes never share an inode.
func entryRel(sum string, exec bool) string {
	suffix := "-r"
	if exec {
		suffix = "-x"
	}
	return blobShards + "/" + sum[:2] + "/" + sum + suffix
}

// entryMode is the read-only mode of a store entry.
func entryMode(exec bool) os.FileMode {
	if exec {
		return entryModeExec
	}
	return entryModePlain
}

// privateMode is the mode of an installed file that is no store entry (the
// extractor's and AssembleStaged's modes).
func privateMode(exec bool) os.FileMode {
	if exec {
		return 0o755
	}
	return 0o644
}

// installBlobs is the install-side content store of one install root
// (install_dedup_hardlinks, ADR-157): an installed file of a package without
// an install script becomes a hard link to its store entry, so byte-identical
// files of any packages in the root (the same ggml-cuda.dll in two llama.cpp
// builds, the same GGUF under two names) exist once on disk. The entry is the
// package's own verified file linked into the store, never a file the store
// brings: a package path only ever becomes an entry whose bytes the agent
// hashed for this very install (the file it verified itself, or a present
// entry hashed against its name by the job's Prepare, or by Adopt itself).
//
// Where links do not work (the store and the file on different volumes, a
// filesystem without hard links, an inode at its link limit) or the rename
// over a file is refused because the file is in use, the file stays a plain
// file; only its dedup is lost.
//
// Every method is serialized by mu; the installer additionally calls Adopt,
// Unshare and Sweep under installMu only, so no sweep ever runs between a new
// entry and the record that counts it.
type installBlobs struct {
	root *os.Root
	mu   sync.Mutex

	// link makes newname a hard link to oldname (os.Root.Link; tests inject
	// failures).
	link func(root *os.Root, oldname, newname string) error
	// rename replaces a package file with its entry's temporary link
	// (os.Root.Rename; tests inject the failure of a file in use).
	rename func(root *os.Root, oldname, newname string) error
	// chmod sets a store entry's mode (os.Root.Chmod; tests inject a
	// failure).
	chmod func(root *os.Root, name string, mode os.FileMode) error
	// inUse classifies a failed rename as a file in use (fsx.IsFileInUse;
	// tests inject one for a Unix error).
	inUse func(error) bool
	// crashAfterStore, when it returns true for a package path, makes Adopt
	// stop right after the store step (a new entry linked into the store, or
	// a present entry linked to its temporary name), as if the process had
	// died there (tests only).
	crashAfterStore func(rel string) bool
}

func newInstallBlobs(root *os.Root) *installBlobs {
	return &installBlobs{
		root: root,
		link: (*os.Root).Link, rename: (*os.Root).Rename, chmod: (*os.Root).Chmod, inUse: fsx.IsFileInUse,
	}
}

// entryTrust holds, for one install job, the present store entries whose
// bytes were hashed against their names for that job (Prepare) or made from
// its own verified files (adoptAsEntry), with what each looked like then. It
// lives as long as the job's adopt step: the identity, size and mtime recheck
// (trustedNow) covers only the moment between the job's hash and its link,
// never an earlier job's, so an entry that rotted since is hashed again.
type entryTrust map[string]os.FileInfo

// Adopt makes the installed file at rel, whose bytes the installer verified
// to have SHA-256 sum, a hard link to its store entry and reports whether it
// is one now (AdoptWith without a job's trust: a present entry is hashed
// here).
func (b *installBlobs) Adopt(rel, sum string, executable bool) (linked bool, err error) {
	return b.AdoptWith(rel, sum, executable, nil)
}

// AdoptWith is Adopt with the job's entryTrust (nil: none). When the entry is
// absent the file itself becomes the entry: a link from the store to it (the
// file's inode is unchanged, rel never stops naming the complete file), then
// the entry is made read-only. When the entry is present and its bytes match
// its name (trusted for this job and unchanged since, or hashed now), it is
// linked to a temporary name in the store and renamed over rel, so rel always
// names a complete file. A present entry of another size or other bytes is
// damaged and replaced by the file. Where links do not work, or the rename is
// refused because the file is in use, rel stays as it is and linked is false
// with a nil error. On any error rel still names a complete file; the caller
// reads the outcome from the disk (isEntry).
func (b *installBlobs) AdoptWith(rel, sum string, executable bool, trust entryTrust) (linked bool, err error) {
	if !pkgfmt.ValidSHA256(sum) {
		return false, errInvalidEntrySum
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	fi, err := b.root.Lstat(rel)
	if err != nil {
		return false, err
	}
	if !fi.Mode().IsRegular() {
		return false, errNotRegularFile
	}
	entry := entryRel(sum, executable)
	ei, err := b.root.Lstat(entry)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return b.adoptAsEntry(entry, rel, executable, trust)
	case err != nil:
		return false, err
	case !ei.Mode().IsRegular():
		slog.Warn("install: a store entry is not a regular file; the installed file stays a plain file", "entry", path.Base(entry))
		return false, nil
	case b.sameFile(rel, entry):
		b.ensureReadOnly(entry, executable)
		return true, nil
	case ei.Size() != fi.Size() || !b.entryMatches(entry, sum, trust):
		slog.Warn("install: a store entry does not match its SHA-256; replacing it with a verified installed file", "entry", path.Base(entry))
		if err := b.root.Remove(entry); err != nil {
			return false, err
		}
		return b.adoptAsEntry(entry, rel, executable, trust)
	}
	return b.linkOver(entry, rel)
}

// adoptAsEntry links the verified file at rel into the store as the entry and
// makes it read-only. A failed chmod removes the entry again (the file stays
// a plain file of its own mode); when that removal fails too, the chmod is
// tried once more, and the file is reported linked (it is) with the error, a
// writable entry the next sweep makes read-only.
func (b *installBlobs) adoptAsEntry(entry, rel string, exec bool, trust entryTrust) (bool, error) {
	if err := b.root.MkdirAll(path.Dir(entry), 0o700); err != nil {
		return false, err
	}
	if err := b.link(b.root, rel, entry); err != nil {
		return false, plainFallback(entry, err)
	}
	if b.crashAfterStore != nil && b.crashAfterStore(rel) {
		return true, errDedupSimulatedCrash
	}
	if err := b.chmod(b.root, entry, entryMode(exec)); err != nil {
		slog.Debug("install: making a store entry read-only failed; the installed file stays a plain file", "entry", path.Base(entry), "error", pathFreeErr(err))
		rerr := b.root.Remove(entry)
		if rerr == nil {
			return false, nil
		}
		if cerr := b.chmod(b.root, entry, entryMode(exec)); cerr != nil {
			return true, errors.Join(err, rerr, cerr)
		}
	}
	if trust != nil {
		if f, fi, err := openRegularIn(b.root, entry); err == nil {
			_ = f.Close()
			trust[entry] = fi
		}
	}
	return true, nil
}

// linkOver replaces the file at rel with a link to the present entry: link to
// adoptTemp, then rename over rel. A refused rename removes the temporary
// link and leaves rel as it was.
func (b *installBlobs) linkOver(entry, rel string) (bool, error) {
	if err := b.root.MkdirAll(path.Dir(adoptTemp), 0o700); err != nil {
		return false, err
	}
	if err := b.root.Remove(adoptTemp); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	if err := b.link(b.root, entry, adoptTemp); err != nil {
		return false, plainFallback(entry, err)
	}
	if b.crashAfterStore != nil && b.crashAfterStore(rel) {
		return false, errDedupSimulatedCrash
	}
	if err := b.rename(b.root, adoptTemp, rel); err != nil {
		if rerr := b.root.Remove(adoptTemp); rerr != nil && !errors.Is(rerr, fs.ErrNotExist) {
			slog.Debug("install: removing a temporary store link failed", "error", pathFreeErr(rerr))
		}
		if b.inUse(err) {
			slog.Debug("install: an installed file is in use; it stays a plain file", "entry", path.Base(entry), "reason", pathFreeErr(err))
			return false, nil
		}
		return false, plainFallback(entry, err)
	}
	return true, nil
}

// plainFallback returns nil (logged) for a link or rename failure where the
// file may stay a plain file (links unsupported between the paths, or the
// entry at its link limit), err otherwise. It logs the entry's name (the
// SHA-256 and mode), never a path: log lines may leave the host.
func plainFallback(entry string, err error) error {
	if fsx.IsLinkUnsupported(err) || fsx.IsLinkLimit(err) {
		slog.Debug("install: hard-linking an installed file to its store entry failed; it stays a plain file", "entry", path.Base(entry), "reason", pathFreeErr(err))
		return nil
	}
	return err
}

// Prepare hashes every present store entry of files (the files of a package
// about to be adopted) against its name, for this job only, so AdoptWith,
// which runs under the installer's lock, never hashes a large entry itself.
// Called without installMu. Every call hashes afresh: what an earlier job
// hashed is never trusted. An entry that fails, or does not match, is left
// out (AdoptWith then hashes it and replaces it if damaged).
func (b *installBlobs) Prepare(files []RecordFile) entryTrust {
	trust := entryTrust{}
	for _, f := range files {
		if !pkgfmt.ValidSHA256(f.SHA256) {
			continue
		}
		entry := entryRel(f.SHA256, f.Executable)
		if _, done := trust[entry]; done {
			continue
		}
		fi, sum, err := b.hashEntry(entry)
		if err == nil && sum == f.SHA256 {
			trust[entry] = fi
		}
	}
	return trust
}

// entryMatches reports whether the present entry holds bytes of its name: one
// the job trusts that is still the file it hashed, or one hashed now. Caller
// holds mu.
func (b *installBlobs) entryMatches(entry, sum string, trust entryTrust) bool {
	if trustedNow(b.root, trust, entry) {
		return true
	}
	fi, got, err := b.hashEntry(entry)
	if err != nil || got != sum {
		return false
	}
	if trust != nil {
		trust[entry] = fi
	}
	return true
}

// trustedNow reports whether the job trusts entry and the entry still is the
// file it hashed (identity, size, mtime).
func trustedNow(root *os.Root, trust entryTrust, entry string) bool {
	was, ok := trust[entry]
	if !ok {
		return false
	}
	f, now, err := openRegularIn(root, entry)
	if err != nil {
		return false
	}
	_ = f.Close()
	return os.SameFile(was, now) && was.Size() == now.Size() && was.ModTime().Equal(now.ModTime())
}

// hashEntry hashes the regular file entry and returns what it hashed.
func (b *installBlobs) hashEntry(entry string) (os.FileInfo, string, error) {
	f, fi, err := openRegularIn(b.root, entry)
	if err != nil {
		return nil, "", err
	}
	defer f.Close()
	sum, err := hashOpenFile(f)
	return fi, sum, err
}

// ensureReadOnly makes entry read-only when it is not (a stop between linking
// a new entry and its chmod, or a Windows delete that cleared the shared
// read-only attribute to remove another link). Caller holds mu.
func (b *installBlobs) ensureReadOnly(entry string, exec bool) {
	fi, err := b.root.Lstat(entry)
	if err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm()&0o222 == 0 {
		return
	}
	if err := b.chmod(b.root, entry, entryMode(exec)); err != nil {
		slog.Debug("install: making a store entry read-only failed", "entry", path.Base(entry), "error", pathFreeErr(err))
	}
}

// isEntry reports whether the installed file at rel is the store entry of
// sum and mode (the same inode).
func (b *installBlobs) isEntry(rel, sum string, exec bool) bool {
	if !pkgfmt.ValidSHA256(sum) {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.sameFile(rel, entryRel(sum, exec))
}

// Unshare undoes Adopt for an install that is rolled back into staging, which
// must never receive an inode the store or another package links (a resumed
// model pull reopens staged files for writing). A file that is no entry is
// left alone. An entry only this file links is removed, and the file gets its
// private mode back; a file sharing its entry with other packages is removed.
// A rollback after the adopt step only follows a failed SetLinked or Commit,
// which fails the job, and a failed job's staging is removed whole (work,
// removeStaging): a later copy pulls and extracts afresh.
func (b *installBlobs) Unshare(rel, sum string, exec bool) error {
	if !pkgfmt.ValidSHA256(sum) {
		return errInvalidEntrySum
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	entry := entryRel(sum, exec)
	if !b.sameFile(rel, entry) {
		return nil
	}
	n, err := linkCountIn(b.root, entry)
	if err != nil {
		return err
	}
	if n != 2 {
		return b.root.Remove(rel)
	}
	if err := b.root.Remove(entry); err != nil {
		return err
	}
	return b.root.Chmod(rel, privateMode(exec))
}

// Sweep removes every store entry that no package path links any more (link
// count 1) and the shard directories it empties, and makes every kept entry
// read-only again. Entries are only ever linked by package paths and the
// temporary adopt link, so an entry of link count 1 holds bytes nothing uses.
func (b *installBlobs) Sweep() (removed int, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	shards, err := readDirNamesIn(b.root, blobShards)
	if err != nil {
		return 0, err
	}
	for _, shard := range shards {
		n, serr := b.sweepShard(shard)
		removed += n
		if serr != nil && err == nil {
			err = serr
		}
		_ = b.root.Remove(blobShards + "/" + shard) // only when empty
	}
	return removed, err
}

// sweepShard sweeps the entries of one shard directory. Caller holds mu.
func (b *installBlobs) sweepShard(shard string) (removed int, err error) {
	dir := blobShards + "/" + shard
	names, err := readDirNamesIn(b.root, dir)
	if err != nil {
		return 0, err
	}
	for _, name := range names {
		sum, exec, ok := parseEntryName(name)
		if !ok || sum[:2] != shard {
			continue
		}
		entry := dir + "/" + name
		n, cerr := linkCountIn(b.root, entry)
		if cerr != nil {
			continue
		}
		if n > 1 {
			b.ensureReadOnly(entry, exec)
			continue
		}
		if rerr := b.root.Remove(entry); rerr != nil {
			if err == nil {
				err = rerr
			}
			continue
		}
		removed++
	}
	return removed, err
}

// parseEntryName splits a store entry name <sha256>-x or <sha256>-r.
func parseEntryName(name string) (sum string, exec, ok bool) {
	sum, mode, found := strings.Cut(name, "-")
	if !found || !pkgfmt.ValidSHA256(sum) || (mode != "x" && mode != "r") {
		return "", false, false
	}
	return sum, mode == "x", true
}

// removeTemps removes the temporary adopt link a stop left behind; an extra
// link to an entry would otherwise count as a foreign link of every package
// sharing it. Called at installer start, before any job runs.
func (b *installBlobs) removeTemps() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.root.RemoveAll(blobsDir + "/" + tempDirName); err != nil {
		slog.Debug("install: removing leftover temporary store links failed", "error", pathFreeErr(err))
	}
}

// sameFile reports whether two paths below the root are the same regular
// file, comparing opened handles (they carry the file identity on every
// platform). Caller holds mu.
func (b *installBlobs) sameFile(a, c string) bool {
	fa, ai, err := openRegularIn(b.root, a)
	if err != nil {
		return false
	}
	defer fa.Close()
	fc, ci, err := openRegularIn(b.root, c)
	if err != nil {
		return false
	}
	defer fc.Close()
	return os.SameFile(ai, ci)
}

// openRegularIn opens the regular file rel below root (no symlink, checked
// with Lstat) and returns it with its handle's FileInfo.
func openRegularIn(root *os.Root, rel string) (*os.File, os.FileInfo, error) {
	li, err := root.Lstat(rel)
	if err != nil {
		return nil, nil, err
	}
	if !li.Mode().IsRegular() {
		return nil, nil, errNotRegularFile
	}
	f, err := root.Open(rel)
	if err != nil {
		return nil, nil, err
	}
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() || !os.SameFile(li, fi) {
		_ = f.Close()
		if err == nil {
			err = errNotRegularFile
		}
		return nil, nil, err
	}
	return f, fi, nil
}

// linkCountIn returns the link count of the regular file rel below root.
func linkCountIn(root *os.Root, rel string) (uint64, error) {
	f, _, err := openRegularIn(root, rel)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	return fsx.LinkCount(f)
}

// pathFreeErr is err for a log line without the path a *fs.PathError or
// *os.LinkError carries (log lines may leave the host): the system error
// number's text where there is one, a fixed word otherwise.
func pathFreeErr(err error) string {
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return errno.Error()
	}
	if errors.Is(err, errDedupSimulatedCrash) || errors.Is(err, errNotRegularFile) || errors.Is(err, errInvalidEntrySum) {
		return err.Error()
	}
	return "unclassified error"
}

// readDirNamesIn lists dir below root; an absent dir lists nothing.
func readDirNamesIn(root *os.Root, dir string) ([]string, error) {
	d, err := root.Open(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer d.Close()
	return d.Readdirnames(-1)
}

// dedupApplies reports whether a job's installed files are adopted into the
// store: the opt-in is on, the job installs natively (a WSL target is never
// linked) and its kind has an install root. A package with an install script
// never gets here (installScripted): its final tree is the script's.
func (in *Installer) dedupApplies(st *jobState) bool {
	return in.opts.DedupHardlinks && st.wsl == nil && in.blobs[st.kind] != nil
}

// withLinked returns a copy of files with every file marked Linked: what an
// adopted install records at Begin.
func withLinked(files []RecordFile) []RecordFile {
	out := make([]RecordFile, len(files))
	for i, f := range files {
		f.Linked = true
		out[i] = f
	}
	return out
}

// dedupLocked adopts every file of the job at its final path into the store
// (between the rename and Commit, under installMu; trust is the job's
// Prepare) and clears the Linked flag
// of each file the disk shows is no entry (SetLinked). A failed SetLinked
// unshares and rolls the install back (install.record_failed). The simulated
// crash of a test returns at once, leaving everything as a dying process
// would.
func (in *Installer) dedupLocked(st *jobState, m *finalMove, files []RecordFile, trust entryTrust) error {
	b := in.blobs[st.kind]
	linked := make([]string, 0, len(files))
	for _, f := range files {
		rel := path.Join(st.finalRel, f.RelPath)
		_, err := b.AdoptWith(rel, f.SHA256, f.Executable, trust)
		if errors.Is(err, errDedupSimulatedCrash) {
			return err
		}
		if err != nil {
			// The job id, never a path: log lines may leave the host.
			slog.Debug("install: adopting an installed file into the store failed; it stays a plain file", "job", st.id, "error", pathFreeErr(err))
		}
		if b.isEntry(rel, f.SHA256, f.Executable) {
			linked = append(linked, f.RelPath)
		}
	}
	if len(linked) == len(files) || in.opts.Ledger == nil {
		return nil
	}
	if err := in.opts.Ledger.SetLinked(st.id, linked); err != nil {
		in.unshare(st, files)
		m.rollback()
		return &Error{Code: CodeRecordFailed, Err: errors.New("the installation could not be recorded")}
	}
	return nil
}

// unshare undoes the adoption of the job's files before a rollback moves the
// tree back into staging (installBlobs.Unshare). Failures are logged; a file
// that could not be unshared stays where it is, and so does the tree when the
// rename back then fails (rollback keeps the pending record for the next
// OpenLedger).
func (in *Installer) unshare(st *jobState, files []RecordFile) {
	if !in.dedupApplies(st) {
		return
	}
	b := in.blobs[st.kind]
	for _, f := range files {
		if !f.Linked {
			continue
		}
		if err := b.Unshare(path.Join(st.finalRel, f.RelPath), f.SHA256, f.Executable); err != nil {
			slog.Debug("install: unsharing an installed file before a rollback failed", "job", st.id, "error", pathFreeErr(err))
		}
	}
}

// startBlobs prepares each install root's store at installer start, before
// any job runs: leftover temporary links are removed and unlinked entries
// swept (a package deleted or a staging tree removed since the last run).
// It runs whatever the opt-in: packages linked while it was on are still
// deleted through the store.
func (in *Installer) startBlobs() {
	for _, b := range in.blobs {
		b.removeTemps()
		sweepLogged(b)
	}
}

// sweepAfterDelete sweeps the store of rec's install root once rec's files
// are gone, when any of them was a link to an entry.
func (in *Installer) sweepAfterDelete(rec Record) {
	b := in.blobs[rec.Kind]
	if b == nil || rec.Target != "" || !hasLinked(rec.Files) {
		return
	}
	sweepLogged(b)
}

// sweepLogged runs b.Sweep and logs its outcome.
func sweepLogged(b *installBlobs) {
	n, err := b.Sweep()
	if err != nil {
		slog.Debug("install: sweeping the install store failed", "error", pathFreeErr(err))
	}
	if n > 0 {
		slog.Debug("install: removed store entries no package links", "count", n)
	}
}

// hasLinked reports whether any file is recorded Linked.
func hasLinked(files []RecordFile) bool {
	for _, f := range files {
		if f.Linked {
			return true
		}
	}
	return false
}
