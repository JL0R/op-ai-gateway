// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package areas is the gateway's client of the encrypted file areas that
// storage servers hold. It encrypts and chunks file content (areacrypt),
// keeps a live tree of every area in use (the latest checkpoint plus the
// journal, followed by a subscription), and writes with compare-and-swap:
// a write that loses a race to another writer ends up as a conflict copy
// next to the file instead of overwriting it. The storage server sees only
// sealed chunks, sealed entries and keyed ids.
package areas

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"op-ai-gateway/internal/areacrypt"
	"slices"
	"sort"
	"sync"
	"time"
)

// Error is a client error with a stable code.
type Error struct{ code string }

func (e *Error) Error() string { return e.code }

// Code returns the stable error code.
func (e *Error) Code() string { return e.code }

// The client's errors. Their texts are the codes; none quotes a path.
var (
	ErrInvalidPath = &Error{"files.invalid_path"}
	ErrNotFound    = &Error{"files.not_found"}
	ErrExists      = &Error{"files.exists"}
	// ErrStale is a change whose base version is no longer the head (a
	// delete or move whose source changed meanwhile).
	ErrStale    = &Error{"files.stale"}
	ErrReadOnly = &Error{"files.read_only"}
	ErrQuota    = &Error{"files.quota_exceeded"}
	// ErrTooLarge is a file whose entry would exceed the storage
	// server's payload limit (about 13 GiB of content), refused before its
	// content is uploaded, or a request the server refused as too large.
	ErrTooLarge = &Error{"files.too_large"}
	// ErrInvalidRange is a negative offset or length.
	ErrInvalidRange = &Error{"files.invalid_range"}
	// ErrUnavailable is a storage server that cannot be reached, stalls,
	// refuses the area's key or answers outside the contract.
	ErrUnavailable = &Error{"files.storage_unavailable"}
	// ErrLeased is a write to an exclusive area without the epoch of its
	// live lease (another holder has it, or nobody does), and a lease
	// acquire while another holder's lease is live.
	ErrLeased = &Error{"files.leased"}
)

// Code returns the files.* code of err, or "" when err carries none.
func Code(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.code
	}
	return ""
}

// Target is the storage server holding an area and the area's key there.
type Target struct {
	BaseURL, ServerName, Secret string
	TLS                         bool
}

// Access is what the gateway resolved for one area: its keys and target,
// whether the caller may write, whether the area is exclusive (one lease
// holder writes it, and it alone carries snapshot marks) and whether the
// caller is the gateway itself (its loops and jobs, not a user).
type Access struct {
	AreaID    string
	Keys      *areacrypt.Keys
	Target    Target
	Writable  bool
	Exclusive bool
	System    bool
}

// Options configure a Client. Resolve and HTTP are required; zero values of
// the rest take the defaults.
type Options struct {
	// Resolve returns the access of the caller (carried by ctx) to an area.
	Resolve func(ctx context.Context, areaID string) (Access, error)
	// HTTP returns the client for a target (TLS and server name included).
	// It must not set a Timeout: a subscription is a long-lived response.
	HTTP func(t Target) *http.Client
	// Now is the clock of conflict names, mtimes and the cache; default
	// time.Now.
	Now func() time.Time
	// MaxCachedTrees bounds the cached areas (default 32).
	MaxCachedTrees int
	// TreeIdle evicts an area unused this long (default 10m).
	TreeIdle time.Duration
	// ChunkCacheBytes bounds the opened-chunk cache (default 64 MiB).
	ChunkCacheBytes int64
	// UploadParallel is the number of batch uploads in flight (default 4).
	UploadParallel int
	// AwaitBudget bounds how long AwaitArea waits for a storage server to
	// serve a just-created area (default 5s); AwaitPause is its first pause
	// between attempts, doubled after each up to a second (default 50ms).
	AwaitBudget, AwaitPause time.Duration
}

// Client reads and writes file areas. It is safe for concurrent use.
type Client struct {
	o      Options
	chunks *chunkCache

	mu     sync.Mutex
	states map[string]*areaState
	closed bool

	stop chan struct{}
	wg   sync.WaitGroup
}

// New returns a client; Close stops its subscriptions.
func New(o Options) *Client {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.HTTP == nil {
		o.HTTP = func(Target) *http.Client { return http.DefaultClient }
	}
	if o.MaxCachedTrees <= 0 {
		o.MaxCachedTrees = 32
	}
	if o.TreeIdle <= 0 {
		o.TreeIdle = 10 * time.Minute
	}
	if o.ChunkCacheBytes <= 0 {
		o.ChunkCacheBytes = 64 << 20
	}
	if o.UploadParallel <= 0 {
		o.UploadParallel = 4
	}
	if o.AwaitBudget <= 0 {
		o.AwaitBudget = 5 * time.Second
	}
	if o.AwaitPause <= 0 {
		o.AwaitPause = 50 * time.Millisecond
	}
	c := &Client{o: o, chunks: newChunkCache(o.ChunkCacheBytes), states: map[string]*areaState{}, stop: make(chan struct{})}
	c.wg.Add(1)
	go c.janitor()
	return c
}

// Close stops every subscription and waits for them.
func (c *Client) Close() {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	close(c.stop)
	for _, st := range c.states {
		c.dropLocked(st)
	}
	c.mu.Unlock()
	c.wg.Wait()
}

func (c *Client) now() time.Time { return c.o.Now().UTC() }

// Node is one entry of an area.
type Node struct {
	Path              string
	Type              string // file, dir or symlink
	Size              int64
	Exec              bool
	MTime             time.Time
	Target            string // a symlink's target
	VersionID, FileID string
	Chunks            []string
	// Sizes is the plaintext size of each chunk, in order; nil for an
	// entry written without them (a reader then sizes chunks with HEAD).
	Sizes []int64
	// Mode is a workload volume entry's file mode: the permission bits
	// with setuid (04000), setgid (02000) and sticky (01000); nil for an
	// entry that carries none (every entry but a volume's, and those of
	// older writers), which a working copy materializes with its defaults.
	Mode *uint32
	// UID and GID are a volume entry's numeric owner; nil when it has none.
	UID, GID *int
}

func exportNode(n Node) Node {
	n.Chunks = slices.Clone(n.Chunks)
	n.Sizes = slices.Clone(n.Sizes)
	n.Mode, n.UID, n.GID = entryMode(n.Mode), ownerID(n.UID), ownerID(n.GID)
	return n
}

// --- reading ---

// Stat returns the node at path.
func (c *Client) Stat(ctx context.Context, areaID, path string) (Node, error) {
	path, err := CleanPath(path)
	if err != nil {
		return Node{}, err
	}
	st, err := c.area(ctx, areaID, false)
	if err != nil {
		return Node{}, err
	}
	var n Node
	err = st.viewCurrent(ctx, func(t *tree) error {
		var ok bool
		if n, ok = t.lookup(path); !ok {
			return ErrNotFound
		}
		return nil
	})
	return exportNode(n), err
}

// Seq reports the journal seq of the area's cached tree, which moves with
// every change: this client's at once, another writer's once the
// subscription delivers it. It is a peek that sends no request and neither
// loads, refreshes nor keeps the tree (its last use stays the last real
// read or write), so a watcher polling it costs the storage server nothing.
// ok is false while no current tree is cached: never loaded, evicted,
// dropped, or stale because the subscription went silent; a watcher that
// sees that reads through the usual path, which loads or refreshes it.
func (c *Client) Seq(areaID string) (seq uint64, ok bool) {
	c.mu.Lock()
	st := c.states[areaID]
	c.mu.Unlock()
	if st == nil {
		return 0, false
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.tree == nil || st.now().Sub(st.heard) > staleAfter {
		return 0, false
	}
	return st.tree.seq, true
}

// List returns the nodes below the directory dir, at most depth levels
// down (1: the direct children; 0 or less: all), sorted by path. A dir that
// is missing or not a directory is ErrNotFound.
func (c *Client) List(ctx context.Context, areaID, dir string, depth int) ([]Node, error) {
	dir, err := CleanPath(dir)
	if err != nil {
		return nil, err
	}
	st, err := c.area(ctx, areaID, false)
	if err != nil {
		return nil, err
	}
	var out []Node
	err = st.viewCurrent(ctx, func(t *tree) error {
		if n, ok := t.lookup(dir); !ok || n.Type != typeDir {
			return ErrNotFound
		}
		out = t.below(dir, depth)
		return nil
	})
	for i := range out {
		out[i] = exportNode(out[i])
	}
	return out, err
}

// fileNode returns the file at path (a dir or symlink is ErrNotFound).
func (c *Client) fileNode(ctx context.Context, areaID, path string) (*areaState, Node, error) {
	path, err := CleanPath(path)
	if err != nil {
		return nil, Node{}, err
	}
	st, err := c.area(ctx, areaID, false)
	if err != nil {
		return nil, Node{}, err
	}
	var n Node
	err = st.viewCurrent(ctx, func(t *tree) error {
		var ok bool
		if n, ok = t.lookup(path); !ok || n.Type != typeFile {
			return ErrNotFound
		}
		return nil
	})
	return st, exportNode(n), err
}

// Open returns a reader of the file at path as it is now. The reader
// fetches the content chunk by chunk with ctx.
func (c *Client) Open(ctx context.Context, areaID, path string) (io.ReadCloser, Node, error) {
	st, n, err := c.fileNode(ctx, areaID, path)
	if err != nil {
		return nil, Node{}, err
	}
	return &fileReader{ctx: ctx, c: c, st: st, ids: n.Chunks, size: n.Size}, n, nil
}

// ReadRange returns at most n bytes of the file at path from offset off.
func (c *Client) ReadRange(ctx context.Context, areaID, path string, off, n int64) ([]byte, Node, error) {
	if off < 0 || n < 0 {
		return nil, Node{}, ErrInvalidRange
	}
	st, node, err := c.fileNode(ctx, areaID, path)
	if err != nil {
		return nil, Node{}, err
	}
	if off >= node.Size || n == 0 {
		return []byte{}, node, nil
	}
	end := node.Size
	if n < end-off {
		end = off + n
	}
	lo, hi, first, err := c.chunksInRange(ctx, st, &node, off, end)
	if err != nil {
		return nil, Node{}, err
	}
	data, err := c.fetch(ctx, st, node.Chunks[lo:hi])
	if err != nil {
		return nil, Node{}, err
	}
	if len(node.Sizes) == len(node.Chunks) {
		for i, d := range data {
			if int64(len(d)) != node.Sizes[lo+i] {
				return nil, Node{}, fmt.Errorf("%w: a chunk does not match its recorded size", ErrUnavailable)
			}
		}
	}
	out := sliceRange(data, first, off, end)
	if int64(len(out)) != end-off {
		return nil, Node{}, fmt.Errorf("%w: file content does not match its size", ErrUnavailable)
	}
	return out, node, nil
}

// chunksInRange returns the chunks n.Chunks[lo:hi] that overlap the bytes
// [off, end) of the file n, and the file offset of the first of them. The
// chunk sizes come from the entry when it records them, else from the
// chunk cache or a HEAD per leading chunk.
func (c *Client) chunksInRange(ctx context.Context, st *areaState, n *Node, off, end int64) (lo, hi int, first int64, err error) {
	recorded := len(n.Sizes) == len(n.Chunks)
	lo = -1
	var pos int64
	for i, id := range n.Chunks {
		if pos >= end {
			break
		}
		var size int64
		if recorded {
			size = n.Sizes[i]
		} else if size, err = c.chunkSize(ctx, st, id); err != nil {
			return 0, 0, 0, err
		}
		if pos+size > off {
			if lo < 0 {
				lo, first = i, pos
			}
			hi = i + 1
		}
		pos += size
	}
	if lo < 0 {
		return 0, 0, 0, nil
	}
	return lo, hi, first, nil
}

// sliceRange cuts the bytes [off, end) of a file out of data, its
// consecutive chunks starting at file offset first.
func sliceRange(data [][]byte, first, off, end int64) []byte {
	out := make([]byte, 0, end-off)
	pos := first
	for _, d := range data {
		lo, hi := max(off-pos, 0), min(end-pos, int64(len(d)))
		if lo < hi {
			out = append(out, d[lo:hi]...)
		}
		pos += int64(len(d))
	}
	return out
}

func cacheKey(st *areaState, id string) string { return st.id + "/" + id }

// chunkSize returns a chunk's plaintext size from the cache or the server.
func (c *Client) chunkSize(ctx context.Context, st *areaState, id string) (int64, error) {
	if d, ok := c.chunks.get(cacheKey(st, id)); ok {
		return int64(len(d)), nil
	}
	return st.tp.chunkSize(ctx, id)
}

// fetchPage bounds the ids of one batch-get so the answer (at most 4 MiB
// per chunk) stays near 16 MiB, well under the listener's 32 MiB.
const fetchPage = 4

// fetch returns the opened chunks ids, in order, through the chunk cache.
// Each chunk is checked against its keyed content address.
func (c *Client) fetch(ctx context.Context, st *areaState, ids []string) ([][]byte, error) {
	out, need := c.cachedChunks(st, ids)
	got, err := c.fetchChunks(ctx, st, need)
	if err != nil {
		return nil, err
	}
	for i, id := range ids {
		if out[i] == nil {
			out[i] = got[id]
		}
	}
	return out, nil
}

// cachedChunks returns the chunks of ids found in the chunk cache, at their
// positions, and the distinct ids that are not.
func (c *Client) cachedChunks(st *areaState, ids []string) (out [][]byte, need []string) {
	out = make([][]byte, len(ids))
	seen := map[string]bool{}
	for i, id := range ids {
		if d, ok := c.chunks.get(cacheKey(st, id)); ok {
			out[i] = d
		} else if !seen[id] {
			seen[id] = true
			need = append(need, id)
		}
	}
	return out, need
}

// fetchChunks batch-gets the chunks need from the storage server, fetchPage
// at a time, opens and verifies each, and adds it to the chunk cache.
func (c *Client) fetchChunks(ctx context.Context, st *areaState, need []string) (map[string][]byte, error) {
	got := map[string][]byte{}
	for len(need) > 0 {
		page := need[:min(fetchPage, len(need))]
		need = need[len(page):]
		sealed, err := st.tp.batchGet(ctx, page)
		if errors.Is(err, errChunkMissing) {
			return nil, fmt.Errorf("%w: file content is missing on the storage server", ErrUnavailable)
		}
		if err != nil {
			return nil, err
		}
		for i, id := range page {
			plain, err := st.keys.OpenChunk(id, sealed[i])
			if err != nil || st.keys.ChunkID(plain) != id {
				return nil, fmt.Errorf("%w: a chunk failed verification", ErrUnavailable)
			}
			got[id] = plain
			c.chunks.add(cacheKey(st, id), plain)
		}
	}
	return got, nil
}

// fileReader streams a file's chunks, fetchPage at a time.
type fileReader struct {
	ctx     context.Context
	c       *Client
	st      *areaState
	ids     []string
	size    int64
	read    int64
	pending [][]byte
	closed  bool
}

func (r *fileReader) Read(p []byte) (int, error) {
	if r.closed {
		return 0, errors.New("areas: read after close")
	}
	for len(r.pending) == 0 || len(r.pending[0]) == 0 {
		if len(r.pending) > 0 {
			r.pending = r.pending[1:]
			continue
		}
		if len(r.ids) == 0 {
			if r.read != r.size {
				return 0, fmt.Errorf("%w: file content does not match its size", ErrUnavailable)
			}
			return 0, io.EOF
		}
		page := r.ids[:min(fetchPage, len(r.ids))]
		data, err := r.c.fetch(r.ctx, r.st, page)
		if err != nil {
			return 0, err
		}
		r.ids = r.ids[len(page):]
		r.pending = data
	}
	n := copy(p, r.pending[0])
	r.pending[0] = r.pending[0][n:]
	r.read += int64(n)
	return n, nil
}

func (r *fileReader) Close() error {
	r.closed = true
	r.pending = nil
	return nil
}

// --- writing ---

// WriteOptions qualify a Write.
type WriteOptions struct {
	// BaseVersion is the version the write replaces: "" means the path
	// must not exist, "*" overwrites whatever is there, anything else must
	// still be the head.
	BaseVersion string
	Exec        bool
	MTime       time.Time // zero: now
	Writer      string    // recorded in the entry and named in a conflict copy
	// Mode, UID and GID are the file mode and owner of a volume entry
	// (Node.Mode); CopyAt keeps them, every other writer leaves them unset.
	Mode     *uint32
	UID, GID *int
}

// WriteResult is the written node. ConflictPath is set (and equals
// Node.Path) when the write lost a race and was stored as a conflict copy.
type WriteResult struct {
	Node         Node
	ConflictPath string
}

// Write stores the content of r at path. A write whose base is no longer
// the head is not lost: it is stored as a conflict copy next to path (see
// WriteResult). Missing parent directories are created.
func (c *Client) Write(ctx context.Context, areaID, path string, r io.Reader, o WriteOptions) (WriteResult, error) {
	path, err := cleanTarget(path)
	if err != nil {
		return WriteResult{}, err
	}
	st, err := c.area(ctx, areaID, true)
	if err != nil {
		return WriteResult{}, err
	}
	base, err := c.writeBase(ctx, st, path, o.BaseVersion)
	if err != nil {
		return WriteResult{}, err
	}
	up := &upload{c: c, st: st, writerLen: len(o.Writer), seen: map[string]bool{}}
	if err := up.run(ctx, r); err != nil {
		return WriteResult{}, err
	}
	mtime := o.MTime
	if mtime.IsZero() {
		mtime = c.now()
	}
	n := Node{
		Path: path, Type: typeFile, Size: up.size, Exec: o.Exec, MTime: mtime.UTC(), Chunks: up.ids, Sizes: up.sizes,
		Mode: o.Mode, UID: o.UID, GID: o.GID,
	}
	return c.commitFile(ctx, st, up, n, o.BaseVersion, base, o.Writer)
}

// writeBase resolves the CAS base of a write from the tree: "" refuses an
// existing path, "*" takes its head, anything else is used as given. A
// directory, or a non-directory where a parent should be, is ErrExists.
func (c *Client) writeBase(ctx context.Context, st *areaState, path, mode string) (string, error) {
	var base string
	err := st.view(ctx, func(t *tree) error {
		n, exists := t.lookup(path)
		switch {
		case exists && n.Type == typeDir:
			return ErrExists
		case mode == "":
			if exists {
				return ErrExists
			}
		case mode == "*":
			base = n.VersionID
		default:
			base = mode
		}
		_, err := t.missingParents(path)
		return err
	})
	return base, err
}

// commitFile appends the put of n (and of its missing parents) against
// base, following the BaseVersion rules on a conflict.
func (c *Client) commitFile(ctx context.Context, st *areaState, up *upload, n Node, mode, base, writer string) (WriteResult, error) {
	var retries commitRetries
	for {
		entries, err := c.commitEntries(ctx, st, &n, base, writer)
		if err != nil {
			return WriteResult{}, err
		}
		if err := up.fresh(ctx); err != nil {
			return WriteResult{}, err
		}
		conflicts, err := st.appendOnce(ctx, entries)
		switch {
		case err == nil:
			_ = st.refresh(ctx) // best effort; the subscription catches up too
			return WriteResult{Node: n}, nil
		case !errors.Is(err, errConflict):
			return WriteResult{}, err
		}
		again, err := c.retryCommit(ctx, st, &retries, conflicts, n, mode, &base)
		if err != nil {
			return WriteResult{}, err
		}
		if !again {
			return c.writeConflictCopy(ctx, st, up, n, writer)
		}
	}
}

// commitEntries builds the entries of one commit attempt of n against base:
// the puts of its missing parents, then its own put under a new version.
func (c *Client) commitEntries(ctx context.Context, st *areaState, n *Node, base, writer string) ([]wireEntry, error) {
	var parents []string
	if err := st.view(ctx, func(t *tree) (err error) {
		parents, err = t.missingParents(n.Path)
		return err
	}); err != nil {
		return nil, err
	}
	return c.fileEntries(st, n, parents, base, writer)
}

// fileEntries gives n its file id and a new version id and returns the
// puts creating the directories parents, followed by n's put against base.
func (c *Client) fileEntries(st *areaState, n *Node, parents []string, base, writer string) ([]wireEntry, error) {
	n.FileID, n.VersionID = st.keys.FileID(n.Path), areacrypt.NewVersionID()
	entries, err := dirPuts(st, parents, c.now(), writer)
	if err != nil {
		return nil, err
	}
	put, _, err := newPut(st.keys, n, base, writer)
	if err != nil {
		return nil, err
	}
	return append(entries, put), nil
}

// commitRetries records the retries commitFile has made after a conflict.
type commitRetries struct {
	parent, reload bool
}

// retryCommit decides, after the append of n met conflicts, whether
// commitFile tries again (again) or stores a conflict copy. When only a
// parent directory raced (created by another writer), it reloads and retries
// once, then gives up with ErrStale. A "*" write reloads once and retries
// against the new head, updating *base.
func (c *Client) retryCommit(ctx context.Context, st *areaState, r *commitRetries, conflicts []wireConflict, n Node, mode string, base *string) (again bool, err error) {
	if !hasConflict(conflicts, n.FileID) {
		if r.parent {
			return false, ErrStale
		}
		r.parent = true
		return true, st.refresh(ctx)
	}
	if mode != "*" || r.reload {
		return false, nil
	}
	r.reload = true
	if err := st.refresh(ctx); err != nil {
		return false, err
	}
	if *base, err = c.writeBase(ctx, st, n.Path, "*"); err != nil {
		return false, err
	}
	return true, nil
}

// dirPuts builds the put entries creating the directories paths.
func dirPuts(st *areaState, paths []string, now time.Time, writer string) ([]wireEntry, error) {
	out := make([]wireEntry, 0, len(paths)+1)
	for _, p := range paths {
		d := Node{Path: p, Type: typeDir, MTime: now, FileID: st.keys.FileID(p), VersionID: areacrypt.NewVersionID()}
		e, _, err := newPut(st.keys, &d, "", writer)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, nil
}

func hasConflict(conflicts []wireConflict, fileID string) bool {
	for _, cf := range conflicts {
		if cf.FileID == fileID {
			return true
		}
	}
	return false
}

// Mkdir creates the directory path and any missing parents.
func (c *Client) Mkdir(ctx context.Context, areaID, path, writer string) (Node, error) {
	return c.mkdir(ctx, areaID, path, writer, Node{})
}

// mkdir creates the directory path, with the mode and owner of attrs, and
// any missing parents (without either).
func (c *Client) mkdir(ctx context.Context, areaID, path, writer string, attrs Node) (Node, error) {
	path, err := cleanTarget(path)
	if err != nil {
		return Node{}, err
	}
	st, err := c.area(ctx, areaID, true)
	if err != nil {
		return Node{}, err
	}
	for attempt := 0; attempt < 2; attempt++ {
		n, retry, err := c.mkdirAttempt(ctx, st, path, writer, attrs)
		if !retry {
			return n, err
		}
		if err := st.refresh(ctx); err != nil {
			return Node{}, err
		}
	}
	return Node{}, ErrStale
}

// mkdirAttempt makes mkdir's one append against the current tree. retry is
// true when another writer's append got in first: the caller refreshes the
// tree and tries again.
func (c *Client) mkdirAttempt(ctx context.Context, st *areaState, path, writer string, attrs Node) (n Node, retry bool, err error) {
	var parents []string
	if err := st.view(ctx, func(t *tree) (err error) {
		if _, ok := t.lookup(path); ok {
			return ErrExists
		}
		parents, err = t.missingParents(path)
		return err
	}); err != nil {
		return Node{}, false, err
	}
	now := c.now()
	entries, err := dirPuts(st, parents, now, writer)
	if err != nil {
		return Node{}, false, err
	}
	d := Node{
		Path: path, Type: typeDir, MTime: now, FileID: st.keys.FileID(path), VersionID: areacrypt.NewVersionID(),
		Mode: attrs.Mode, UID: attrs.UID, GID: attrs.GID,
	}
	own, _, err := newPut(st.keys, &d, "", writer)
	if err != nil {
		return Node{}, false, err
	}
	conflicts, err := st.appendOnce(ctx, append(entries, own))
	switch {
	case err == nil:
		_ = st.refresh(ctx)
		return exportNode(d), false, nil
	case !errors.Is(err, errConflict):
		return Node{}, false, err
	case hasConflict(conflicts, own.FileID):
		return Node{}, false, ErrExists
	}
	return Node{}, true, nil
}

// Move renames from to to: one append of a delete of from and a put of to
// with the same content. A directory moves with everything below it, in
// appends of at most 1000 entries (puts first, then deletes, so an
// interrupted move duplicates and never loses). An existing to is
// ErrExists.
func (c *Client) Move(ctx context.Context, areaID, from, to, writer string) (Node, error) {
	from, err := cleanTarget(from)
	if err != nil {
		return Node{}, err
	}
	if to, err = cleanTarget(to); err != nil {
		return Node{}, err
	}
	st, err := c.area(ctx, areaID, true)
	if err != nil {
		return Node{}, err
	}
	if within(to, from) {
		return Node{}, ErrInvalidPath
	}
	var nodes []Node
	var parents []string
	if err := st.view(ctx, func(t *tree) (err error) {
		nodes, parents, err = moveSources(t, from, to)
		return err
	}); err != nil {
		return Node{}, err
	}
	entries, err := dirPuts(st, parents, c.now(), writer)
	if err != nil {
		return Node{}, err
	}
	moves, moved, err := moveEntries(st, nodes, from, to, writer)
	if err != nil {
		return Node{}, err
	}
	if err := st.appendAll(ctx, append(entries, moves...)); err != nil {
		return Node{}, err
	}
	return exportNode(moved), nil
}

// moveSources returns the nodes a move of from to to takes (from, then
// everything below it, sorted by path) and the missing parents of to. A
// missing from is ErrNotFound, an existing to ErrExists.
func moveSources(t *tree, from, to string) (nodes []Node, parents []string, err error) {
	src, ok := t.lookup(from)
	if !ok {
		return nil, nil, ErrNotFound
	}
	if _, ok := t.lookup(to); ok {
		return nil, nil, ErrExists
	}
	if parents, err = t.missingParents(to); err != nil {
		return nil, nil, err
	}
	nodes = []Node{src}
	if src.Type == typeDir {
		nodes = append(nodes, t.below(from, 0)...)
	}
	return nodes, parents, nil
}

// moveEntries builds the entries moving nodes from from to to: a put of
// every destination (parents first), then a delete of every source
// (children before their dirs). moved is the destination of nodes[0].
// Every destination is built (and checked by newPut, so a path that would
// grow past 4096 bytes is ErrInvalidPath) before the first append.
func moveEntries(st *areaState, nodes []Node, from, to, writer string) (entries []wireEntry, moved Node, err error) {
	for i, n := range nodes { // sorted by path: parents first
		m := n
		m.Path = to + n.Path[len(from):]
		m.FileID, m.VersionID = st.keys.FileID(m.Path), areacrypt.NewVersionID()
		e, _, err := newPut(st.keys, &m, "", writer)
		if err != nil {
			return nil, Node{}, err
		}
		entries = append(entries, e)
		if i == 0 {
			moved = m
		}
	}
	for i := len(nodes) - 1; i >= 0; i-- { // children before their dirs
		e, err := newDelete(st.keys, nodes[i].Path, nodes[i].VersionID, writer)
		if err != nil {
			return nil, Node{}, err
		}
		entries = append(entries, e)
	}
	return entries, moved, nil
}

// Delete removes path; a directory goes with everything below it, in
// appends of at most 1000 entries (children first). baseVersion "" (or
// "*") deletes the current head; any other value must still be the head,
// else ErrStale.
func (c *Client) Delete(ctx context.Context, areaID, path, baseVersion, writer string) error {
	path, err := cleanTarget(path)
	if err != nil {
		return err
	}
	st, err := c.area(ctx, areaID, true)
	if err != nil {
		return err
	}
	var nodes []Node
	if err := st.view(ctx, func(t *tree) (err error) {
		nodes, err = deleteTargets(t, path, baseVersion)
		return err
	}); err != nil {
		return err
	}
	sort.Slice(nodes, func(i, j int) bool { return nodes[i].Path > nodes[j].Path })
	entries := make([]wireEntry, 0, len(nodes))
	for _, n := range nodes {
		e, err := newDelete(st.keys, n.Path, n.VersionID, writer)
		if err != nil {
			return err
		}
		entries = append(entries, e)
	}
	return st.appendAll(ctx, entries)
}

// deleteTargets returns the nodes a delete of path removes: path and, for a
// directory, everything below it. A missing path is ErrNotFound; a
// baseVersion other than "" or "*" that is not the head is ErrStale.
func deleteTargets(t *tree, path, baseVersion string) ([]Node, error) {
	n, ok := t.lookup(path)
	if !ok {
		return nil, ErrNotFound
	}
	if baseVersion != "" && baseVersion != "*" && baseVersion != n.VersionID {
		return nil, ErrStale
	}
	nodes := []Node{n}
	if n.Type == typeDir {
		nodes = append(nodes, t.below(path, 0)...)
	}
	return nodes, nil
}

// --- appends ---

// appendRetries bounds the retries of an append that failed in transit.
const appendRetries = 3

// appendOnce appends entries as one record. An append that failed in
// transit is retried; a retry may then meet its own earlier append (stored
// even though the answer was lost), which shows as a conflict whose head is
// one of our own new versions and counts as success.
func (st *areaState) appendOnce(ctx context.Context, entries []wireEntry) ([]wireConflict, error) {
	for attempt := 1; ; attempt++ {
		_, conflicts, err := st.tp.appendEntries(ctx, entries)
		if errors.Is(err, errConflict) && landed(entries, conflicts) {
			return nil, nil
		}
		if err == nil || !transient(err) || attempt >= appendRetries {
			return conflicts, err
		}
		if !sleepCtx(ctx, time.Duration(attempt)*250*time.Millisecond) {
			return nil, ctx.Err()
		}
	}
}

// transient reports a failure worth retrying: the server was unreachable
// or answered 5xx, not a refusal such as a wrong key.
func transient(err error) bool {
	var se *storageError
	if errors.As(err, &se) {
		return se.status >= 500
	}
	return errors.Is(err, ErrUnavailable)
}

func landed(entries []wireEntry, conflicts []wireConflict) bool {
	for _, cf := range conflicts {
		for i := range entries {
			if entries[i].FileID == cf.FileID && entries[i].NewVersionID == cf.HeadVersionID {
				return true
			}
		}
	}
	return false
}

// appendAll appends entries in records within the listener's entry and
// byte limits. A conflict on a delete is ErrStale, on a put ErrExists;
// the records appended before it stay.
func (st *areaState) appendAll(ctx context.Context, entries []wireEntry) error {
	defer func() { _ = st.refresh(ctx) }()
	for _, batch := range splitEntries(entries) {
		conflicts, err := st.appendOnce(ctx, batch)
		if errors.Is(err, errConflict) {
			return conflictError(batch, conflicts)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func conflictError(entries []wireEntry, conflicts []wireConflict) error {
	for _, cf := range conflicts {
		for i := range entries {
			if entries[i].FileID == cf.FileID && entries[i].Kind == kindDelete {
				return ErrStale
			}
		}
	}
	return ErrExists
}

// appendByteBudget keeps a record's JSON (base64 payloads plus the
// metadata) under the listener's 16 MiB append limit.
const appendByteBudget = maxAppendBytes - 1<<20

// splitEntries cuts entries into records of at most maxAppendEntries and
// about appendByteBudget bytes.
func splitEntries(entries []wireEntry) [][]wireEntry {
	var out [][]wireEntry
	var cur []wireEntry
	size := 0
	for _, e := range entries {
		n := len(e.Payload)*4/3 + 256
		if len(cur) > 0 && (len(cur) >= maxAppendEntries || size+n > appendByteBudget) {
			out = append(out, cur)
			cur, size = nil, 0
		}
		cur = append(cur, e)
		size += n
	}
	if len(cur) > 0 {
		out = append(out, cur)
	}
	return out
}

// checkpoint loads a fresh tree of areaID at the journal head and returns
// its seq and sealed checkpoint document (compaction writes it to the
// storage server).
func (c *Client) checkpoint(ctx context.Context, areaID string) (uint64, []byte, error) {
	st, err := c.area(ctx, areaID, false)
	if err != nil {
		return 0, nil, err
	}
	t, err := st.load(ctx)
	if err != nil {
		return 0, nil, err
	}
	sealed, err := sealCheckpoint(st.keys, t)
	return t.seq, sealed, err
}
