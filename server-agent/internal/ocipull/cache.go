// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// This file is the blob side of a pull: the shared (single-flight) fetches,
// the streamed and verified writes into <Dir>/blobs/sha256 and the garbage
// collection of that directory.

package ocipull

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// tmpPrefix starts the name of a blob being written.
const tmpPrefix = ".tmp-"

// flight is one fetch in progress that concurrent callers share.
type flight struct {
	done chan struct{}
	data []byte
	err  error
}

// BlobPath is the file of the blob digest: <Dir>/blobs/sha256/<hex>; "" for
// a digest that is not sha256:<64 hex>.
func (p *Puller) BlobPath(digest string) string {
	if !validDigest(digest) {
		return ""
	}
	return filepath.Join(p.blobDir(), strings.TrimPrefix(digest, DigestPrefix))
}

func (p *Puller) blobDir() string { return filepath.Join(p.dir, "blobs", "sha256") }

// Remove deletes every blob whose digest is not in keep, and the temporary
// files no download of this Puller is writing. A blob a pull in progress
// needs is kept as well; files that are no blob are left alone.
func (p *Puller) Remove(keep map[string]bool) error {
	dir := p.blobDir()
	p.mu.Lock()
	defer p.mu.Unlock()
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range entries {
		name := e.Name()
		path := filepath.Join(dir, name)
		switch d := DigestPrefix + name; {
		case e.IsDir():
			continue
		case strings.HasPrefix(name, tmpPrefix):
			if p.tmps[path] {
				continue
			}
		case validDigest(d):
			if keep[d] || p.pins[d] > 0 {
				continue
			}
		default:
			continue
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (p *Puller) pin(digests []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, d := range digests {
		p.pins[d]++
	}
}

func (p *Puller) unpin(digests []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, d := range digests {
		if p.pins[d]--; p.pins[d] <= 0 {
			delete(p.pins, d)
		}
	}
}

// share runs fetch once among the concurrent callers of key. present, when
// set, is checked under the lock first: true means there is nothing to
// fetch. A caller that joined a flight which failed tries itself (its
// context or credential may be the one that works).
func (p *Puller) share(ctx context.Context, key string, present func() bool, fetch func() ([]byte, error)) ([]byte, error) {
	for {
		p.mu.Lock()
		if f, ok := p.flights[key]; ok {
			p.mu.Unlock()
			if p.onJoin != nil {
				p.onJoin()
			}
			select {
			case <-f.done:
			case <-ctx.Done():
				return nil, fail(codeCanceled, ctx.Err())
			}
			if f.err == nil {
				return slices.Clone(f.data), nil
			}
			if ctx.Err() != nil {
				return nil, fail(codeCanceled, ctx.Err())
			}
			continue
		}
		if present != nil && present() {
			p.mu.Unlock()
			return nil, nil
		}
		f := &flight{done: make(chan struct{})}
		p.flights[key] = f
		p.mu.Unlock()

		f.data, f.err = fetch()
		p.mu.Lock()
		delete(p.flights, key)
		p.mu.Unlock()
		close(f.done)
		return f.data, f.err
	}
}

// fetchConfig fetches the config blob d into memory (at most 4 MiB),
// checked against its digest and size.
func (p *Puller) fetchConfig(ctx context.Context, s *session, d descriptor) ([]byte, error) {
	return p.share(ctx, "config:"+d.Digest, nil, func() ([]byte, error) {
		resp, err := s.get(ctx, s.url("blobs", d.Digest), nil)
		if err != nil {
			return nil, err
		}
		defer drain(resp)
		if resp.StatusCode != http.StatusOK {
			return nil, statusError("config", resp.StatusCode)
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, d.Size+1))
		if err != nil {
			return nil, transportError(ctx, err)
		}
		if int64(len(body)) != d.Size || digestBytes(body) != d.Digest {
			return nil, fail(codeDigestMismatch, fmt.Errorf("%w: config %s", ErrDigestMismatch, d.Digest))
		}
		return body, nil
	})
}

// fetchLayer makes the blob of l present at BlobPath: a file of l's size
// there counts as present (it was verified before its rename).
func (p *Puller) fetchLayer(ctx context.Context, s *session, l Layer) error {
	path := p.BlobPath(l.Digest)
	_, err := p.share(ctx, "blob:"+l.Digest, func() bool { return hasBlob(path, l.Size) }, func() ([]byte, error) {
		return nil, p.download(ctx, s, l, path)
	})
	return err
}

func hasBlob(path string, size int64) bool {
	fi, err := os.Lstat(path)
	return err == nil && fi.Mode().IsRegular() && fi.Size() == size
}

// download streams the blob of l into a temporary file of the blob
// directory, checks its size and sha256 and renames it to path. On any
// failure the temporary file is removed.
func (p *Puller) download(ctx context.Context, s *session, l Layer, path string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fail(codeStorage, err)
	}
	resp, err := s.get(ctx, s.url("blobs", l.Digest), nil)
	if err != nil {
		return err
	}
	defer drain(resp)
	if resp.StatusCode != http.StatusOK {
		return statusError("blob", resp.StatusCode)
	}
	mismatch := fail(codeDigestMismatch, fmt.Errorf("%w: blob %s", ErrDigestMismatch, l.Digest))
	if resp.ContentLength >= 0 && resp.ContentLength != l.Size {
		return mismatch
	}
	tmp, err := p.createTemp(dir)
	if err != nil {
		return fail(codeStorage, err)
	}
	defer p.dropTemp(tmp.Name())
	done := false
	defer func() {
		if !done {
			_ = tmp.Close()
			_ = os.Remove(tmp.Name())
		}
	}()
	h := sha256.New()
	w := &fileWriter{f: tmp}
	n, err := io.Copy(io.MultiWriter(w, h), io.LimitReader(resp.Body, l.Size+1))
	switch {
	case w.err != nil:
		return fail(codeStorage, w.err)
	case err != nil:
		return transportError(ctx, err)
	case n != l.Size || DigestPrefix+hex.EncodeToString(h.Sum(nil)) != l.Digest:
		return mismatch
	}
	if err := tmp.Sync(); err != nil {
		return fail(codeStorage, err)
	}
	if err := tmp.Close(); err != nil {
		return fail(codeStorage, err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		_ = os.Remove(tmp.Name())
		done = true
		return fail(codeStorage, err)
	}
	done = true
	return nil
}

// createTemp creates a temporary blob file and records it as in progress,
// both under the lock so Remove never takes it for a stale one.
func (p *Puller) createTemp(dir string) (*os.File, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	f, err := os.CreateTemp(dir, tmpPrefix+"*")
	if err == nil {
		p.tmps[f.Name()] = true
	}
	return f, err
}

func (p *Puller) dropTemp(name string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.tmps, name)
}

// fileWriter keeps the file's write error apart from the body's read error.
type fileWriter struct {
	f   *os.File
	err error
}

func (w *fileWriter) Write(b []byte) (int, error) {
	n, err := w.f.Write(b)
	if err != nil {
		w.err = err
	}
	return n, err
}
