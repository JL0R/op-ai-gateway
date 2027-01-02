// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"archive/tar"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"op-ai-gateway/internal/portal"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/tracing"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	otelcodes "go.opentelemetry.io/otel/codes"
	oteltrace "go.opentelemetry.io/otel/trace"
)

// The reference image import (spec §5.9): the agent-builder writes packed
// reference images and their build manifest next to the agent binaries
// (<AgentBinaryDir>/images/manifest.json beside images/<dir>/), and the
// gateway uploads them onto the image storage servers without user action.
// This file reads the manifest and streams the layouts; the portal decides
// what to upload (PlanReferenceImageImports).

// referenceImagesDir is the directory below the agent binary directory that
// holds the build manifest and the packed layouts.
const referenceImagesDir = "images"

// referenceManifestName is the build manifest's file name in
// referenceImagesDir.
const referenceManifestName = "manifest.json"

// maxReferenceManifestBytes bounds the build manifest the gateway reads.
const maxReferenceManifestBytes = 1 << 20

// maxReferenceLayoutBlobs bounds the blobs of a layout the gateway streams.
const maxReferenceLayoutBlobs = 4096

// tarBlockSize is a tar block: every header is one, every file's content is
// padded to whole ones, and the archive ends with two zero ones.
const tarBlockSize = 512

// maxUSTARFileBytes is the largest file a USTAR header can describe (eleven
// octal digits): a larger layout file is refused, so the entry shows as
// import.entry_invalid instead of failing every stream.
const maxUSTARFileBytes = 1<<33 - 1

var (
	errReferenceManifestSchema = errors.New("the build manifest has another schema")
	errReferenceLayoutInvalid  = errors.New("the image layout has an unexpected entry")
	errReferenceLayoutChanged  = errors.New("the image layout changed since the build manifest was read")
	errReferenceChunkRefused   = errors.New("the storage listener did not take the chunk whole")
	// errReferenceUploadSessionUnknown: the storage agent still did not
	// know the upload session when referenceUploadSessionWait ran out.
	errReferenceUploadSessionUnknown = errors.New("the storage listener never learned the upload session")
)

// The fixed codes of a failed reference image stream (the code of the
// "import: streaming failed" line and of its span's status).
const (
	referenceStreamLayoutInvalid  = "import.layout_invalid"
	referenceStreamLayoutChanged  = "import.layout_changed"
	referenceStreamChunkRefused   = "import.chunk_refused"
	referenceStreamSessionUnknown = "upload.session_unknown"
)

// referenceUploadSessionWait bounds how long a stream waits for the storage
// agent to learn its upload session: CreateStorageUpload pushes the
// transfer document asynchronously, so the listener answers 404
// upload.session_unknown until the agent applied it (the browser's upload
// engine retries the same 409 storage.upload_pending). The first probe
// waits referenceUploadSessionFirstRetry, each next one twice as long, at
// most referenceUploadSessionMaxRetry.
var (
	referenceUploadSessionWait       = 30 * time.Second
	referenceUploadSessionFirstRetry = 100 * time.Millisecond
	referenceUploadSessionMaxRetry   = 2 * time.Second
)

// referenceImagePoller keeps the build manifest the last read found and its
// mtime, so a pass reads the file only when it changed, and whether an
// import is running (one at a time).
type referenceImagePoller struct {
	mu sync.Mutex
	// loopCtx is the rollout loop's context (RunWorkloadImageRollout): a
	// manual import runs under it, so a shutdown stops its streams.
	loopCtx  context.Context
	loaded   bool
	modTime  time.Time
	manifest portal.ReferenceImageManifest
	// bad marks a manifest at modTime that could not be read: it is not
	// read again (nor logged again) until its mtime changes.
	bad     bool
	running atomic.Bool
}

// current is the build manifest below dir: read at the first call, whenever
// its mtime changed since the last read, and with force (a manual import);
// otherwise the one read before. ok is false while there is none (or the
// file at its mtime could not be read).
func (p *referenceImagePoller) current(ctx context.Context, dir string, force bool) (m portal.ReferenceImageManifest, ok bool, err error) {
	fi, err := os.Stat(filepath.Join(dir, referenceImagesDir, referenceManifestName))
	p.mu.Lock()
	defer p.mu.Unlock()
	if errors.Is(err, fs.ErrNotExist) {
		p.loaded, p.bad = false, false
		return portal.ReferenceImageManifest{}, false, nil
	}
	if err != nil {
		return portal.ReferenceImageManifest{}, false, err
	}
	if p.loaded && !force && fi.ModTime().Equal(p.modTime) {
		return p.manifest, !p.bad, nil
	}
	m, mtime, err := loadReferenceImageManifest(ctx, dir)
	if err != nil {
		p.loaded, p.bad, p.modTime = true, true, fi.ModTime()
		return portal.ReferenceImageManifest{}, false, err
	}
	p.loaded, p.bad, p.modTime, p.manifest = true, false, mtime, m
	portal.LogImageStep(ctx, slog.LevelInfo, "import: build manifest read", portal.ImageLogFields{
		Actor: portal.ImageActorSystem, Build: m.GitRevision + "@" + m.BuiltAt,
	})
	return m, true, nil
}

// badModTime is the mtime of the build manifest the last read could not
// read (zero when its file could not even be stat'ed): it names that
// manifest the same across restarts, so a dismissal of its problem holds
// until the file changes.
func (p *referenceImagePoller) badModTime() time.Time {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.bad {
		return time.Time{}
	}
	return p.modTime
}

// setLoopContext records the rollout loop's context.
func (p *referenceImagePoller) setLoopContext(ctx context.Context) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.loopCtx = ctx
}

// loopContext is the rollout loop's context, nil before the loop runs.
func (p *referenceImagePoller) loopContext() context.Context {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.loopCtx
}

// invalidate makes the next current read the build manifest again, whatever
// its mtime: a layout changed since it was read (its tar size is stale).
func (p *referenceImagePoller) invalidate() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.loaded = false
}

// loadReferenceImageManifest reads <dir>/images/manifest.json (schema 1)
// and returns it with its mtime. Each entry without an error whose layout
// directory is a safe name gets the size of its layout's tar (tarLayout) as
// TarSize; an entry whose layout cannot be read keeps 0, which the portal
// does not import.
func loadReferenceImageManifest(ctx context.Context, dir string) (portal.ReferenceImageManifest, time.Time, error) {
	f, err := os.Open(filepath.Join(dir, referenceImagesDir, referenceManifestName))
	if err != nil {
		return portal.ReferenceImageManifest{}, time.Time{}, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return portal.ReferenceImageManifest{}, time.Time{}, err
	}
	if !fi.Mode().IsRegular() || fi.Size() > maxReferenceManifestBytes {
		return portal.ReferenceImageManifest{}, time.Time{}, errors.New("the build manifest is not a regular file of at most 1 MiB")
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxReferenceManifestBytes+1))
	if err != nil {
		return portal.ReferenceImageManifest{}, time.Time{}, err
	}
	var m portal.ReferenceImageManifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return portal.ReferenceImageManifest{}, time.Time{}, fmt.Errorf("decode the build manifest: %w", err)
	}
	if m.Schema != 1 {
		return portal.ReferenceImageManifest{}, time.Time{}, errReferenceManifestSchema
	}
	for i := range m.Images {
		img := &m.Images[i]
		img.TarSize = 0
		if img.Error != "" || !validReferenceLayoutDir(img.Dir) {
			continue
		}
		files, err := layoutFiles(filepath.Join(dir, referenceImagesDir, img.Dir))
		if err != nil {
			portal.LogImageStep(ctx, slog.LevelWarn, "import: an image layout cannot be read", portal.ImageLogFields{
				Actor: portal.ImageActorSystem, Image: img.Name, Code: "layout_unreadable",
			})
			continue
		}
		img.TarSize = layoutTarSize(files)
	}
	return m, fi.ModTime(), nil
}

// validReferenceLayoutDir reports whether d names a directory directly in
// the images directory: a safe segment, not . or .., without a separator.
func validReferenceLayoutDir(d string) bool {
	return routing.ValidStorageSegment(d) && d != "." && d != ".." && !strings.ContainsAny(d, `/\`)
}

// layoutFile is one file of a layout: its path in the layout (and the tar)
// and its size.
type layoutFile struct {
	name string
	size int64
}

// layoutFiles lists the files of the OCI layout in dir in tar order:
// oci-layout, index.json, then blobs/sha256/<hex> sorted. Each must be a
// regular file (no symlink) of at most maxUSTARFileBytes, every entry of
// blobs/sha256 a blob named by a sha256 hex; other entries of dir are not
// part of the layout.
func layoutFiles(dir string) ([]layoutFile, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	var out []layoutFile
	for _, name := range []string{"oci-layout", "index.json"} {
		f, err := regularLayoutFile(root, name)
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	names, err := layoutBlobNames(root)
	if err != nil {
		return nil, err
	}
	for _, h := range names {
		f, err := regularLayoutFile(root, path.Join(layoutBlobDir, h))
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, nil
}

// layoutBlobDir is the directory of an OCI layout that holds its sha256
// blobs.
const layoutBlobDir = "blobs/sha256"

// regularLayoutFile stats name in root: it must be a regular file (no
// symlink) of at most maxUSTARFileBytes.
func regularLayoutFile(root *os.Root, name string) (layoutFile, error) {
	fi, err := root.Lstat(filepath.FromSlash(name))
	if err != nil {
		return layoutFile{}, err
	}
	if !fi.Mode().IsRegular() || fi.Size() > maxUSTARFileBytes {
		return layoutFile{}, errReferenceLayoutInvalid
	}
	return layoutFile{name: name, size: fi.Size()}, nil
}

// layoutBlobNames lists the sorted blob names in root's blobs/sha256: both
// blobs and blobs/sha256 must be directories, every entry a regular file
// named by a sha256 hex, at most maxReferenceLayoutBlobs of them.
func layoutBlobNames(root *os.Root) ([]string, error) {
	for _, d := range []string{"blobs", layoutBlobDir} {
		fi, err := root.Lstat(filepath.FromSlash(d))
		if err != nil {
			return nil, err
		}
		if !fi.IsDir() {
			return nil, errReferenceLayoutInvalid
		}
	}
	blobDir, err := root.Open(filepath.FromSlash(layoutBlobDir))
	if err != nil {
		return nil, err
	}
	entries, err := blobDir.ReadDir(maxReferenceLayoutBlobs + 1)
	_ = blobDir.Close()
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	if len(entries) > maxReferenceLayoutBlobs {
		return nil, errReferenceLayoutInvalid
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if !validBlobHex(e.Name()) || !e.Type().IsRegular() {
			return nil, errReferenceLayoutInvalid
		}
		names = append(names, e.Name())
	}
	slices.Sort(names)
	return names, nil
}

// validBlobHex reports whether h is 64 lowercase hex digits.
func validBlobHex(h string) bool {
	if len(h) != 64 {
		return false
	}
	for i := 0; i < len(h); i++ {
		if c := h[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// layoutTarSize is the size of the tar tarLayout writes of files: a header
// block per file, its content padded to whole blocks, and the two end
// blocks.
func layoutTarSize(files []layoutFile) int64 {
	size := int64(2 * tarBlockSize)
	for _, f := range files {
		size += tarBlockSize + (f.size+tarBlockSize-1)/tarBlockSize*tarBlockSize
	}
	return size
}

// tarLayout streams a deterministic tar of the OCI layout in dir (the
// archive an image upload carries): oci-layout, index.json and
// blobs/sha256/* sorted (layoutFiles), each a USTAR regular file of mode
// 0644 owned by 0:0 with mtime 0, no directory entries. The size is known
// before the first byte; a file that changes size while it is streamed
// fails the stream. The caller closes the reader.
func tarLayout(dir string) (io.ReadCloser, int64, error) {
	files, err := layoutFiles(dir)
	if err != nil {
		return nil, 0, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, 0, err
	}
	pr, pw := io.Pipe()
	go func() {
		defer root.Close()
		pw.CloseWithError(writeLayoutTar(pw, root, files))
	}()
	return pr, layoutTarSize(files), nil
}

// writeLayoutTar writes the tar of files below root to w.
func writeLayoutTar(w io.Writer, root *os.Root, files []layoutFile) error {
	tw := tar.NewWriter(w)
	for _, f := range files {
		hdr := &tar.Header{
			Typeflag: tar.TypeReg, Name: f.name, Size: f.size, Mode: 0o644,
			ModTime: time.Unix(0, 0), Format: tar.FormatUSTAR,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		src, err := root.Open(filepath.FromSlash(f.name))
		if err != nil {
			return err
		}
		_, err = io.CopyN(tw, src, f.size)
		_ = src.Close()
		if err != nil {
			return err
		}
	}
	return tw.Close()
}

// startReferenceImageImport runs importReferenceImages in the background
// unless an import is running; a manual request made meanwhile is handed
// over by the next pass. force reads the build manifest again whatever its
// mtime (a manual request). The import outlives the pass that starts it, so
// it runs under a span of its own (gateway.WorkloadImageImport), a new root
// linked to the span of ctx (the pass's, when a pass starts it), which the
// portal's plan and outcome spans nest under.
func (s *Server) startReferenceImageImport(ctx context.Context, now time.Time, force bool) {
	if s.Portal == nil || s.agentBinaryDir == "" || !s.refImages.running.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer s.refImages.running.Store(false)
		ctx, span := tracing.Start(ctx, "gateway.WorkloadImageImport",
			oteltrace.WithNewRoot(), oteltrace.WithLinks(oteltrace.LinkFromContext(ctx)))
		defer span.End()
		s.importReferenceImages(ctx, now, force)
	}()
}

// startManualReferenceImageImport streams the uploads a manual import just
// planned, under the rollout loop's context; before the loop runs, its
// first pass streams them.
func (s *Server) startManualReferenceImageImport(now time.Time) {
	if ctx := s.refImages.loopContext(); ctx != nil {
		s.startReferenceImageImport(ctx, now, true)
	}
}

// referenceImportPass is the rollout loop's import pass: it starts the
// import in the background (a stream may take minutes) and never fails.
func (s *Server) referenceImportPass(ctx context.Context, now time.Time) error {
	s.startReferenceImageImport(ctx, now, false)
	return nil
}

// importReferenceImages reads the build manifest (at the first call, when
// its mtime changed, or with force), lets the portal plan the uploads at now
// and streams each one, reporting how it ended (NoteReferenceImageImport). A
// manifest that cannot be read or decoded is reported to the portal
// (NoteReferenceManifestInvalid), which shows it. Without a manifest to plan
// from (unreadable, or removed) the portal still settles the uploads of
// earlier plans and hands over those a manual import planned
// (SettleReferenceImageImports), which are streamed.
func (s *Server) importReferenceImages(ctx context.Context, now time.Time, force bool) {
	if s.Portal == nil || s.agentBinaryDir == "" {
		return
	}
	m, ok, err := s.refImages.current(ctx, s.agentBinaryDir, force)
	if err != nil {
		s.Portal.NoteReferenceManifestInvalid(s.refImages.badModTime())
		portal.LogImageStep(ctx, slog.LevelWarn, "import: the build manifest cannot be read", portal.ImageLogFields{Actor: portal.ImageActorSystem, Code: portal.ErrReferenceManifestInvalid.Error()})
	}
	var imports []portal.ReferenceImageImport
	if ok {
		imports, err = s.Portal.PlanReferenceImageImports(ctx, m, now)
	} else {
		imports, err = s.Portal.SettleReferenceImageImports(ctx, now)
	}
	if err != nil {
		portal.LogImageStep(ctx, slog.LevelWarn, "import: planning failed", portal.ImageLogFields{Actor: portal.ImageActorSystem, Code: "planning_failed"})
		return
	}
	for _, imp := range imports {
		err := ctx.Err()
		if err == nil {
			err = s.streamReferenceImageTraced(ctx, imp)
		}
		if errors.Is(err, errReferenceLayoutChanged) {
			s.refImages.invalidate()
		}
		// A stream cut by a shutdown is still settled (its upload cancelled).
		s.Portal.NoteReferenceImageImport(context.WithoutCancel(ctx), imp.JobID, err, time.Now().UTC())
	}
}

// streamReferenceImageTraced is streamReferenceImage under a span of its own
// (gateway.WorkloadImageImport.stream). A failed stream records its error on
// that span, with the fixed code (referenceStreamCode) as the status, and
// logs "import: streaming failed" with the code: the line never carries the
// error's text.
func (s *Server) streamReferenceImageTraced(ctx context.Context, imp portal.ReferenceImageImport) error {
	ctx, span := tracing.Start(ctx, "gateway.WorkloadImageImport.stream")
	defer span.End()
	err := s.streamReferenceImage(ctx, imp)
	if err == nil {
		return nil
	}
	code := referenceStreamCode(err)
	span.RecordError(err)
	span.SetStatus(otelcodes.Error, code)
	portal.LogImageStep(ctx, slog.LevelWarn, "import: streaming failed", portal.ImageLogFields{
		Actor: portal.ImageActorSystem, Image: imp.Name, Server: imp.ServerID, Job: imp.JobID, Code: code,
	})
	return err
}

// referenceStreamCode is the fixed code of a failed stream: the storage
// listener's own code (a fixed upload.* code), the relay's code for a
// listener that cannot be reached or answers without a code, the import's
// code for a layout or chunk refusal, else canceled, deadline_exceeded or
// failed.
func referenceStreamCode(err error) string {
	var le *storageListenerError
	switch {
	case errors.Is(err, errReferenceUploadSessionUnknown):
		return referenceStreamSessionUnknown
	case errors.Is(err, errReferenceLayoutInvalid):
		return referenceStreamLayoutInvalid
	case errors.Is(err, errReferenceLayoutChanged):
		return referenceStreamLayoutChanged
	case errors.Is(err, errReferenceChunkRefused):
		return referenceStreamChunkRefused
	case errors.Is(err, errStorageAgentUnreachable):
		return codeStorageAgentUnreachable
	case errors.As(err, &le) && (le.Code == referenceStreamSessionUnknown || storageListenerMessages[le.Code] != ""):
		return le.Code
	case errors.As(err, &le):
		return codeStorageAgentBadResponse
	default:
		return portal.ImageErrCode(err)
	}
}

// awaitReferenceUploadSession waits until the storage listener knows the
// upload session of imp (its status answers), probing with a doubling
// backoff for at most referenceUploadSessionWait. Any answer other than
// 404 upload.session_unknown ends the wait: a real refusal is the stream's
// error. The stream never sends a chunk into a session the agent has not
// applied yet, so no chunk is ever lost half-sent.
func (s *Server) awaitReferenceUploadSession(ctx context.Context, client *storageListenerClient, imp portal.ReferenceImageImport) error {
	deadline := time.Now().Add(referenceUploadSessionWait)
	delay := referenceUploadSessionFirstRetry
	for {
		t, err := s.Portal.ReferenceImportUploadTarget(ctx, imp.ServerID, imp.JobID)
		if err != nil {
			return err
		}
		_, err = client.Status(ctx, t, imp.JobID)
		var le *storageListenerError
		if !errors.As(err, &le) || le.Status != http.StatusNotFound || le.Code != referenceStreamSessionUnknown {
			return err
		}
		if time.Now().Add(delay).After(deadline) {
			return errReferenceUploadSessionUnknown
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		delay = min(2*delay, referenceUploadSessionMaxRetry)
	}
}

// streamReferenceImage streams the tar of imp's layout into its upload,
// once the storage agent knows the upload session
// (awaitReferenceUploadSession), in chunks of StorageUploadChunkBytes, each to the listener the portal
// resolves for it (ReferenceImportUploadTarget) and each feeding the
// upload's idle timeout.
func (s *Server) streamReferenceImage(ctx context.Context, imp portal.ReferenceImageImport) error {
	if !validReferenceLayoutDir(imp.Dir) {
		return errReferenceLayoutInvalid
	}
	rc, size, err := tarLayout(filepath.Join(s.agentBinaryDir, referenceImagesDir, imp.Dir))
	if err != nil {
		return err
	}
	defer rc.Close()
	if size != imp.TarSize {
		return errReferenceLayoutChanged
	}
	client := s.storageListenerClient()
	if err := s.awaitReferenceUploadSession(ctx, client, imp); err != nil {
		return err
	}
	for offset := int64(0); offset < size; {
		n := min(int64(portal.StorageUploadChunkBytes), size-offset)
		t, err := s.Portal.ReferenceImportUploadTarget(ctx, imp.ServerID, imp.JobID)
		if err != nil {
			return err
		}
		res, err := client.PutChunk(ctx, t, imp.JobID, 0, offset, io.LimitReader(rc, n), n)
		if err != nil {
			return err
		}
		if res.ReceivedBytes != offset+n {
			return errReferenceChunkRefused
		}
		offset += n
		s.Portal.NoteUploadChunk(imp.JobID, time.Now().UTC())
	}
	return nil
}
