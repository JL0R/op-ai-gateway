// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areasync

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"op-ai-server-agent/internal/areaclient"
	"op-ai-server-agent/internal/areacrypt"
	"path/filepath"
	"slices"
	"time"
)

const (
	// maxPushRounds bounds the rounds of a push that keeps meeting other
	// writers' appends.
	maxPushRounds = 5
	// maxAppendEntries and appendByteBudget keep one append within the
	// listener's 1000 entries and 16 MiB.
	maxAppendEntries = 1000
	appendByteBudget = 15 << 20
	// uploadBatch is the plaintext gathered before a batch-put.
	uploadBatch = 16 << 20
)

var (
	// errStale is a push that lost every round to other writers.
	errStale = errors.New("areasync: the area kept changing during the push")
	// errChanged is a local file that changed while the push read it; it
	// waits for the next push.
	errChanged = errors.New("areasync: the file changed while it was read")
)

// Push sends the local changes to the area: only the chunks the storage
// server lacks are uploaded, then the puts and deletes are appended against
// their bases. A path the area changed too is settled first as a pull would
// (the remote version keeps the name, the local one becomes a conflict copy,
// pushed as a new file). A read-only copy pushes nothing.
func (c *Copy) Push(ctx context.Context) (PushResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.begin(); err != nil {
		return PushResult{}, err
	}
	if c.spec.ReadOnly {
		c.finish(nil, nil)
		return PushResult{}, nil
	}
	if c.leaseLost.Load() {
		pending := 0
		if _, changed, serr := c.scanChanges(); serr == nil {
			pending = len(changed)
		}
		c.finish(ErrLeaseLost, func(s *State) { s.PendingLocal = pending })
		return PushResult{}, ErrLeaseLost
	}
	c.gcEnabled = c.repoGCEnabled()
	res, pending, err := c.pushLocked(ctx)
	if errors.Is(err, areaclient.ErrUnavailable) {
		// Nothing could be reached, so the push never looked: count the
		// local changes it left waiting.
		if _, changed, serr := c.scanChanges(); serr == nil {
			pending = len(changed)
		}
	}
	if serr := c.saveIndexLocked(); err == nil {
		err = serr
	}
	res.Conflicts, res.ConflictPaths = len(c.opConflicts), slices.Clone(c.opConflicts)
	unsyncable := c.unsyncable
	c.finish(err, func(s *State) {
		s.PendingLocal = pending
		s.Unsyncable = unsyncable
		if err == nil {
			s.LastPush = c.now()
		}
	})
	return res, err
}

// pushLocked runs push rounds until the local changes are in the area. A
// round that lost an append race to another writer starts over from the
// new head. pending is the number of local changes left behind.
func (c *Copy) pushLocked(ctx context.Context) (res PushResult, pending int, err error) {
	for range maxPushRounds {
		if err := c.refreshTree(ctx); err != nil {
			return res, pending, err
		}
		c.loadIgnorer()
		loc, changed, err := c.scanSettled(ctx)
		if err != nil {
			return res, pending, err
		}
		var pushable []string
		pushable, pending = c.splitPushable(changed)
		n, skipped, raced, err := c.pushChanges(ctx, loc, pushable)
		res.Pushed += n
		pending += skipped
		if err != nil || !raced {
			return res, pending, err
		}
	}
	return res, pending, errStale
}

// scanSettled scans the local changes; when the area changed some of them
// too, it applies the area's side of those first and scans again.
func (c *Copy) scanSettled(ctx context.Context) (map[string]*localNode, []string, error) {
	loc, changed, err := c.scanChanges()
	if err != nil {
		return nil, nil, err
	}
	if both := c.bothChanged(changed); len(both) > 0 {
		if err := c.applyRemote(ctx, both); err != nil {
			return nil, nil, err
		}
		return c.scanChanges()
	}
	return loc, changed, nil
}

// splitPushable splits changed into the paths a push takes and the number
// of those the area changed too, which could not be settled (skipped) and
// stay local.
func (c *Copy) splitPushable(changed []string) (pushable []string, pending int) {
	for _, p := range changed {
		if c.isRemoteChanged(p) {
			pending++ // could not be settled (skipped): it stays local
			continue
		}
		pushable = append(pushable, p)
	}
	return pushable, pending
}

// scanChanges scans the working tree and returns it with the paths changed
// since their base.
func (c *Copy) scanChanges() (map[string]*localNode, []string, error) {
	sc, err := c.scan()
	if err != nil {
		return nil, nil, local(err)
	}
	c.unsyncable = sc.unsyncable
	return sc.nodes, c.localChanges(sc), nil
}

// bothChanged returns the paths of changed the area changed too.
func (c *Copy) bothChanged(changed []string) []string {
	var out []string
	for _, p := range changed {
		if c.isRemoteChanged(p) {
			out = append(out, p)
		}
	}
	return out
}

// --- the local scan ---

// scanResult is one scan of the working tree.
type scanResult struct {
	nodes map[string]*localNode
	// unreadable are directories the scan could not read: nothing below
	// them counts as deleted.
	unreadable map[string]bool
	// unsyncable counts entries left out: names the area cannot hold and
	// unreadable directories.
	unsyncable int
}

// scan walks the working tree without following links or blocking.
// Ignored paths, names the area cannot hold and the engine's own files are
// left out, and so is a new directory that holds nothing but ignored
// entries (the parent of a node_modules stays local until something synced
// is put in it). An entry that vanishes during the scan is simply gone.
func (c *Copy) scan() (*scanResult, error) {
	ign := c.ign.Load()
	sc := &scanResult{nodes: map[string]*localNode{}, unreadable: map[string]bool{}}
	ignoredIn := map[string]bool{} // directories with an ignored entry in them
	kept := map[string]bool{}      // directories with a synced entry below them
	err := walkTree(c.work, ".", func(name string, d fs.DirEntry) bool {
		p := "/" + name
		if isTempName(d.Name()) {
			return false
		}
		if _, ok := hostRel(p); !ok {
			sc.unsyncable++
			return false
		}
		if ign.match(p, d.IsDir()) {
			ignoredIn[parentOf(p)] = true
			return false
		}
		n, err := c.localRel(filepath.FromSlash(name))
		if err != nil {
			sc.unreadable[p] = true
			sc.unsyncable++
			return false
		}
		if n == nil {
			return false // gone, or a type the area cannot hold
		}
		sc.nodes[p] = n
		for _, a := range ancestors(p) {
			kept[a] = true
		}
		return n.Type == areaclient.TypeDir
	}, func(name string) {
		sc.unreadable["/"+name] = true
		sc.unsyncable++
	})
	sc.dropIgnoredOnlyDirs(c.index, ignoredIn, kept)
	return sc, err
}

// dropIgnoredOnlyDirs leaves out every new directory (not in index) that
// holds an ignored entry (ignoredIn) and nothing synced below it (kept).
func (sc *scanResult) dropIgnoredOnlyDirs(index map[string]indexEntry, ignoredIn, kept map[string]bool) {
	for p, n := range sc.nodes {
		if _, synced := index[p]; !synced && n.Type == areaclient.TypeDir && ignoredIn[p] && !kept[p] {
			delete(sc.nodes, p)
		}
	}
}

// localChanges returns the paths whose local state differs from their base,
// sorted. An ignored path is never a change, so ignoring a synced path keeps
// it in the area; nor is a path the scan could not see because a directory
// above it was unreadable.
//
// For a KeepModes copy it also settles the index entries that record no
// mode or owner yet (an older agent's, a pulled entry without them): one
// whose local mode and owner are the defaults a materialization gives takes
// them into the index (a side effect of every scan, PendingChanges
// included; harmless, the next Push saves the index), any other is a
// change, pushed once without reading its content (chunkOps).
func (c *Copy) localChanges(sc *scanResult) []string {
	ign := c.ign.Load()
	var out []string
	for p, l := range sc.nodes {
		b, ok := c.index[p]
		if !ok || c.localChanged(l, &b) {
			out = append(out, p)
			continue
		}
		switch c.adoptMeta(l, &b) {
		case metaAdopted:
			c.index[p] = b
		case metaBackfill:
			out = append(out, p)
		}
	}
	for p, b := range c.index {
		if _, ok := sc.nodes[p]; ok || ign.ignored(p, b.Type == areaclient.TypeDir) || sc.hidden(p) {
			continue
		}
		out = append(out, p)
	}
	slices.Sort(out)
	return out
}

// hidden reports whether p or a directory above it could not be read.
func (sc *scanResult) hidden(p string) bool {
	if len(sc.unreadable) == 0 {
		return false
	}
	if sc.unreadable[p] {
		return true
	}
	for _, a := range ancestors(p) {
		if sc.unreadable[a] {
			return true
		}
	}
	return false
}

// --- one push round ---

// pushOp is one path's change in a push: a put of node (with its chunks for
// a file) or, with node nil, a delete, against base.
type pushOp struct {
	path, base string
	node       *localNode
	ids        []string
	sizes      []int64
	entry      areaclient.Entry
	// area is the area's node a metadata-only put reuses the content of
	// (chunks, sizes and size; metaOnly).
	area *areaclient.Node
}

// pushChanges pushes the changed paths: the chunks the server lacks, then
// the entries in appends. raced is an append another writer got in before;
// the records appended until then stay.
func (c *Copy) pushChanges(ctx context.Context, loc map[string]*localNode, paths []string) (pushed, skipped int, raced bool, err error) {
	ops, skipped := c.planPush(loc, paths)
	ops, n, err := c.uploadChunks(ctx, ops)
	skipped += n
	if err != nil {
		return 0, skipped, false, err
	}
	ops, n = c.buildEntries(ops)
	skipped += n
	for _, batch := range splitOps(ops) {
		raced, err := c.appendOps(ctx, batch)
		if err != nil || raced {
			return pushed, skipped, raced, err
		}
		c.recordPushed(batch)
		pushed += len(batch)
	}
	return pushed, skipped, false, nil
}

// planPush turns the changed paths into ops: puts parents first (with a put
// of every parent directory the area lacks), then deletes children first. A
// put below a remote file or link waits (skipped). A directory delete is held
// back while the area keeps something below it that this push does not
// delete; the directory is made again locally so the copy converges.
func (c *Copy) planPush(loc map[string]*localNode, paths []string) (ops []*pushOp, skipped int) {
	survivor := c.survivorDirs(loc, paths)
	var puts, dels []*pushOp
	planned, blocked := map[string]bool{}, map[string]bool{}
	for _, p := range paths {
		l := loc[p]
		if l == nil {
			b := c.index[p]
			if b.Type == areaclient.TypeDir && survivor[p] {
				_ = c.restoreDir(p)
				continue
			}
			dels = append(dels, &pushOp{path: p, base: b.VersionID})
			continue
		}
		more, ok := c.planPut(p, l, loc, planned, blocked)
		if !ok {
			skipped++
			continue
		}
		puts = append(puts, more...)
	}
	slices.Reverse(dels)
	return append(puts, dels...), skipped
}

// survivorDirs returns the directories with a remote node below them that
// stays: one the push of paths (a nil loc entry is a delete) does not
// delete.
func (c *Copy) survivorDirs(loc map[string]*localNode, paths []string) map[string]bool {
	deleting := map[string]bool{}
	for _, p := range paths {
		if loc[p] == nil {
			deleting[p] = true
		}
	}
	survivor := map[string]bool{} // directories with a remote node below that stays
	for q := range c.tree.Nodes {
		if !deleting[q] {
			for _, a := range ancestors(q) {
				survivor[a] = true
			}
		}
	}
	return survivor
}

// planPut returns the put of the local l at p after the puts of its missing
// parents, and marks them planned. ok is false when the put waits (p is
// marked blocked).
func (c *Copy) planPut(p string, l *localNode, loc map[string]*localNode, planned, blocked map[string]bool) ([]*pushOp, bool) {
	parents, ok := c.missingParents(p, loc, planned, blocked)
	if !ok {
		blocked[p] = true
		return nil, false
	}
	for _, op := range parents {
		planned[op.path] = true
	}
	base := ""
	if n, ok := c.tree.Nodes[p]; ok {
		base = n.VersionID
	}
	planned[p] = true
	return append(parents, &pushOp{path: p, base: base, node: l}), true
}

// missingParents returns the puts of the ancestors of p that neither the
// area nor this push has. ok is false when an ancestor is a file or link in
// the area, or was itself held back.
func (c *Copy) missingParents(p string, loc map[string]*localNode, planned, blocked map[string]bool) (ops []*pushOp, ok bool) {
	for _, a := range ancestors(p) {
		if blocked[a] {
			return nil, false
		}
		if planned[a] {
			continue
		}
		n, inTree := c.tree.Nodes[a]
		switch {
		case !inTree:
			l := loc[a]
			if l == nil || l.Type != areaclient.TypeDir {
				return nil, false
			}
			ops = append(ops, &pushOp{path: a, node: l})
		case n.Type != areaclient.TypeDir:
			return nil, false
		}
	}
	return ops, true
}

// restoreDir makes the directory p again in the working tree.
func (c *Copy) restoreDir(p string) error {
	if err := c.mkdirParents(p); err != nil {
		return err
	}
	rel, _ := hostRel(p)
	if err := c.mkdir(rel); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return nil
		}
		return err
	}
	c.own(rel)
	if n, ok := c.tree.Nodes[p]; ok && c.keepModes() && n.Mode != nil {
		// The area keeps it with its mode: so does the working tree.
		o, hasOwner := c.ownerOf(n)
		_ = setDirMeta(c.work, rel, fsMode(*n.Mode), true, o, hasOwner)
	}
	return nil
}

// --- chunks ---

// uploadChunks chunks the files among ops and uploads the chunks the
// storage server lacks. A file that changed while it was read is dropped
// from ops (skipped counts it).
func (c *Copy) uploadChunks(ctx context.Context, ops []*pushOp) (_ []*pushOp, skipped int, _ error) {
	ops, all, skipped := c.chunkOps(ops)
	if len(all) == 0 {
		return ops, skipped, nil
	}
	var missing []string
	if err := c.do(ctx, func(cl *areaclient.Client) (err error) {
		missing, err = cl.Missing(ctx, all)
		return err
	}); err != nil {
		return nil, skipped, err
	}
	need := map[string]bool{}
	for _, id := range missing {
		need[id] = true
	}
	ops, n, err := c.uploadMissing(ctx, ops, need)
	return ops, skipped + n, err
}

// testHookChunkLocal, when set, runs before chunkLocal reads a file.
var testHookChunkLocal func(p string)

// metaOnly returns the area node of op when op puts a file whose content is
// its base's (size, mtime and exec bit unchanged; only the mode or owner
// differ) and the area still holds that base.
func (c *Copy) metaOnly(op *pushOp) (areaclient.Node, bool) {
	l := op.node
	if !c.keepModes() || l == nil || l.Type != areaclient.TypeFile {
		return areaclient.Node{}, false
	}
	b, ok := c.index[op.path]
	if !ok || localChanged(l, &b) {
		return areaclient.Node{}, false
	}
	n, ok := c.tree.Nodes[op.path]
	if !ok || n.Type != areaclient.TypeFile || n.VersionID != b.VersionID {
		return areaclient.Node{}, false
	}
	return n, true
}

// chunkOps chunks the files among ops and returns the ops kept, every
// chunk id once, and how many files were dropped (skipped) because they
// could not be read.
func (c *Copy) chunkOps(ops []*pushOp) (_ []*pushOp, all []string, skipped int) {
	seen := map[string]bool{}
	kept := ops[:0]
	for _, op := range ops {
		if n, ok := c.metaOnly(op); ok {
			// Only the mode or owner changed: the area's chunks are the
			// content, nothing is read or uploaded.
			op.ids, op.sizes, op.area = slices.Clone(n.Chunks), slices.Clone(n.Sizes), &n
			kept = append(kept, op)
			continue
		}
		if op.node != nil && op.node.Type == areaclient.TypeFile {
			ids, sizes, err := c.chunkLocal(op.path, op.node, nil)
			if err != nil {
				c.reportLocal(err)
				skipped++
				continue
			}
			op.ids, op.sizes = ids, sizes
			for _, id := range ids {
				if !seen[id] {
					seen[id] = true
					all = append(all, id)
				}
			}
		}
		kept = append(kept, op)
	}
	return kept, all, skipped
}

// uploadMissing reads the files among ops again and uploads the chunks of
// need, which the storage server lacks. A file that changed or cannot be
// read is dropped (skipped counts it); a storage failure fails the upload.
func (c *Copy) uploadMissing(ctx context.Context, ops []*pushOp, need map[string]bool) (_ []*pushOp, skipped int, _ error) {
	up := uploader{c: c, ctx: ctx}
	kept := ops[:0]
	for _, op := range ops {
		if op.node != nil && op.node.Type == areaclient.TypeFile && hasAny(op.ids, need) {
			err := c.uploadFile(op, need, &up)
			if isStorage(err) && !errors.Is(err, errChanged) {
				return nil, skipped, err
			}
			if err != nil {
				c.reportLocal(err)
				skipped++
				continue
			}
		}
		kept = append(kept, op)
	}
	return kept, skipped, up.flush()
}

// uploadFile reads the file of op again and adds every chunk of need to up
// (once: it leaves need). A file whose chunks differ from op's is
// errChanged.
func (c *Copy) uploadFile(op *pushOp, need map[string]bool, up *uploader) error {
	ids, _, err := c.chunkLocal(op.path, op.node, func(id string, plain []byte) error {
		if !need[id] {
			return nil
		}
		delete(need, id)
		return up.add(id, plain)
	})
	if err == nil && !slices.Equal(ids, op.ids) {
		err = errChanged
	}
	return err
}

func hasAny(ids []string, set map[string]bool) bool {
	for _, id := range ids {
		if set[id] {
			return true
		}
	}
	return false
}

// reportLocal reports a local failure of a push; a file that changed while
// it was read is not a failure, it is pushed next time.
func (c *Copy) reportLocal(err error) {
	if !errors.Is(err, errChanged) {
		c.report(codeFor(local(err)))
	}
}

// uploader gathers missing chunks into batch-puts.
type uploader struct {
	c     *Copy
	ctx   context.Context
	batch []areaclient.Chunk
	size  int
}

func (u *uploader) add(id string, plain []byte) error {
	u.batch = append(u.batch, areaclient.Chunk{ID: id, Plain: slices.Clone(plain)})
	u.size += len(plain)
	if u.size >= uploadBatch {
		return u.flush()
	}
	return nil
}

func (u *uploader) flush() error {
	if len(u.batch) == 0 {
		return nil
	}
	err := u.c.do(u.ctx, func(cl *areaclient.Client) error { return cl.PutBatch(u.ctx, u.batch) })
	u.batch, u.size = nil, 0
	return err
}

// chunkLocal cuts the local file p (expected to be l) into chunks and
// returns their ids and sizes; fn, when set, sees every chunk. A file that
// is no longer l before or after the read is errChanged. Local failures
// come back wrapped as local errors; fn's error is returned as is.
func (c *Copy) chunkLocal(p string, l *localNode, fn func(id string, plain []byte) error) (ids []string, sizes []int64, err error) {
	if testHookChunkLocal != nil {
		testHookChunkLocal(p)
	}
	rel, _ := hostRel(p)
	f, err := openRegular(c.work, rel)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	if !sameFile(f.Stat, l) {
		return nil, nil, errChanged
	}
	ch := areacrypt.NewChunker(f, c.spec.Keys.Gear())
	buf := make([]byte, 0, areacrypt.MaxChunk)
	for {
		chunk, err := ch.Next(buf)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, nil, local(err)
		}
		id := c.spec.Keys.ChunkID(chunk)
		ids, sizes = append(ids, id), append(sizes, int64(len(chunk)))
		if fn != nil {
			if err := fn(id, chunk); err != nil {
				return nil, nil, err
			}
		}
	}
	if !sameFile(f.Stat, l) {
		return nil, nil, errChanged
	}
	return ids, sizes, nil
}

// sameFile reports whether the open file still is the regular file l.
func sameFile(stat func() (fs.FileInfo, error), l *localNode) bool {
	fi, err := stat()
	return err == nil && fi.Mode().IsRegular() && fi.Size() == l.Size && fi.ModTime().UnixNano() == l.MTimeNS
}

// --- entries and appends ---

// buildEntries builds the journal entry of every op. An op the area refuses
// to hold (a payload over the limit) is dropped and counted.
func (c *Copy) buildEntries(ops []*pushOp) (_ []*pushOp, skipped int) {
	b := c.clients[0] // every client builds the same entries
	kept := ops[:0]
	for _, op := range ops {
		var err error
		if op.node == nil {
			op.entry, err = b.DeleteEntry(op.path, op.base, c.spec.Writer)
		} else {
			op.entry, err = b.PutEntry(op.path, c.wireNode(op), op.base, c.spec.Writer)
		}
		if err != nil {
			c.report(codeFor(err))
			skipped++
			continue
		}
		kept = append(kept, op)
	}
	return kept, skipped
}

// wireNode is the area node of a put op.
func (c *Copy) wireNode(op *pushOp) areaclient.Node {
	l := op.node
	n := areaclient.Node{Type: l.Type, Target: l.Target, MTime: c.now().UTC()}
	if l.Type == areaclient.TypeFile {
		n.Size, n.Exec, n.Chunks, n.Sizes = l.Size, l.Exec, op.ids, op.sizes
		n.MTime = time.Unix(0, l.MTimeNS).UTC()
		if b, ok := c.index[op.path]; ok && !execTracked {
			n.Exec = b.Exec // the host has no exec bit to read
		}
	}
	if c.keepModes() && l.Type != areaclient.TypeSymlink {
		m := l.Mode
		n.Mode = &m
		if c.pushesOwner(op.path, l) {
			uid, gid := l.Owner.UID, l.Owner.GID
			n.UID, n.GID = &uid, &gid
		}
	}
	if a := op.area; a != nil {
		n.Size = a.Size // a metadata-only put: the area's content, whole
	}
	return n
}

// splitOps cuts ops into appends within the listener's limits.
func splitOps(ops []*pushOp) [][]*pushOp {
	var out [][]*pushOp
	var cur []*pushOp
	size := 0
	for _, op := range ops {
		n := len(op.entry.Payload)*4/3 + 256
		if len(cur) > 0 && (len(cur) >= maxAppendEntries || size+n > appendByteBudget) {
			out = append(out, cur)
			cur, size = nil, 0
		}
		cur = append(cur, op)
		size += n
	}
	if len(cur) > 0 {
		out = append(out, cur)
	}
	return out
}

// appendOps appends the entries of batch as one record. raced is a
// compare-and-swap refusal. A refusal that names one of the batch's own new
// versions is the same append landing twice (its answer was lost and the
// next target retried it): success.
func (c *Copy) appendOps(ctx context.Context, batch []*pushOp) (raced bool, err error) {
	entries := make([]areaclient.Entry, len(batch))
	ours := map[string]bool{}
	for i, op := range batch {
		entries[i] = op.entry
		ours[op.entry.FileID+"/"+op.entry.NewVersionID] = true
	}
	var conflicts []areaclient.Conflict
	err = c.do(ctx, func(cl *areaclient.Client) (err error) {
		_, conflicts, err = cl.Append(ctx, entries, c.epoch())
		return err
	})
	if !errors.Is(err, areaclient.ErrConflict) {
		return false, err
	}
	for _, cf := range conflicts {
		if ours[cf.FileID+"/"+cf.HeadVersionID] {
			return false, nil
		}
	}
	return true, nil
}

// recordPushed makes the appended ops the new bases.
func (c *Copy) recordPushed(batch []*pushOp) {
	for _, op := range batch {
		if op.node == nil {
			delete(c.index, op.path)
			continue
		}
		l := op.node
		b := indexEntry{
			Type: l.Type, FileID: op.entry.FileID, VersionID: op.entry.NewVersionID,
			Size: l.Size, MTimeNS: l.MTimeNS, Exec: l.Exec, Target: l.Target, Chunks: op.ids,
		}
		owner := c.pushesOwner(op.path, l) // before b replaces the base
		c.setMeta(&b, nil, l)
		if !owner {
			b.UID, b.GID = nil, nil
		}
		c.index[op.path] = b
	}
}
