// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// This file is the rootfs cache: one read-only ext4 image per image digest
// under <dir>/rootfs, each built by a one-off preparation VM (op.mode=prepare)
// that applies the layers from the blob store, shared read-only over
// virtiofs, onto the image file as its only disk.

package vm

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"op-ai-server-agent/internal/ocipull"
	"op-ai-server-agent/internal/vmproto"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// The preparation VM's size; a running one counts toward admitted memory.
const prepMemoryMB, prepVCPUs = 512, 1

// PrepTimeout bounds one preparation (exported for wlrt's check against
// maxPullExtension).
const PrepTimeout = 6 * time.Minute

const (
	// maxCIDTries bounds the restarts after qemu reported its CID in use.
	maxCIDTries        = 8
	dialRetryInterval  = 100 * time.Millisecond
	socketPollInterval = 10 * time.Millisecond
	blobsTag           = "blobs"
	metaFormat         = 1
	imgSuffix          = ".img"
	metaSuffix         = ".json"
	tmpSuffix          = ".tmp"
)

var (
	hexDigestRe     = regexp.MustCompile(`^[0-9a-f]{64}$`)
	errHelperExited = errors.New("vm: virtiofsd exited before its socket appeared")
	errAborted      = errors.New("vm: wait aborted")
)

// digestHex returns the hex of a sha256:<64 hex> digest.
func digestHex(d string) (string, bool) {
	h, ok := strings.CutPrefix(d, ocipull.DigestPrefix)
	return h, ok && hexDigestRe.MatchString(h)
}

func prepFailed() error { return &Error{Reason: ReasonRootfsPrepareFailed} }

// rootfsMeta is <hex>.json, written before <hex>.img appears: what Lookup
// returns and which blobs GC keeps for the image.
type rootfsMeta struct {
	Format       int             `json:"format"`
	Digest       string          `json:"digest"`
	Config       ImageConfig     `json:"config"`
	ConfigDigest string          `json:"config_digest"`
	Layers       []ocipull.Layer `json:"layers"`
}

func (m rootfsMeta) blobs() []string {
	out := []string{m.ConfigDigest}
	for _, l := range m.Layers {
		out = append(out, l.Digest)
	}
	return out
}

func metaOf(img ocipull.Image) rootfsMeta {
	sum := sha256.Sum256(img.RawConfig)
	return rootfsMeta{
		Format: metaFormat, Digest: img.Digest, Config: img.Config,
		ConfigDigest: ocipull.DigestPrefix + hex.EncodeToString(sum[:]), Layers: img.Layers,
	}
}

// rootfsCache builds and keeps the rootfs images. Ensure is single-flight
// per digest; Sweep and GC never touch a preparation in flight.
type rootfsCache struct {
	dir    string
	maxMB  int
	puller *ocipull.Puller
	launch Launcher
	dial   VsockDialer
	cids   *cidAlloc
	runs   *runDirs
	tools  func(ctx context.Context) (Tools, string)
	clk    clock
	// warn logs a warning (slog.Warn; tests record it).
	warn func(msg string, args ...any)
	// link hard-links a blob into a preparation's share (os.Link; tests
	// fail it to reach the cross-filesystem copy).
	link func(oldname, newname string) error

	mu sync.Mutex
	// flights are the preparations in progress, by image digest.
	flights map[string]*prepFlight
	// resolving counts the resolves between the start of their pull and
	// the registration of their preparation; GC keeps every blob meanwhile.
	resolving int
	// onJoin, when set (tests), is called when a caller joins a flight.
	onJoin func()
}

// prepFlight is one preparation that concurrent callers share.
type prepFlight struct {
	done  chan struct{}
	res   Rootfs
	err   error
	blobs []string
	// leaderGone: the preparation failed because its leader's ctx ended;
	// a waiter with a live ctx retries instead of taking err.
	leaderGone bool
}

// rootfsDeps are what a rootfsCache prepares images with: the blobs come
// from puller's blob store, the preparation VMs are launched through
// launch, reached through dial and get their CID from cids; tools returns
// the host binaries and guest artifacts, or a reason they are unusable; clk
// (nil: the real clock) times the preparations.
type rootfsDeps struct {
	puller *ocipull.Puller
	launch Launcher
	dial   VsockDialer
	cids   *cidAlloc
	tools  func(ctx context.Context) (Tools, string)
	clk    clock
}

// newRootfsCache returns the cache under <dir>/rootfs. Images are maxMB MiB
// (sparse).
func newRootfsCache(dir string, maxMB int, deps rootfsDeps) *rootfsCache {
	clk := deps.clk
	if clk == nil {
		clk = realClock{}
	}
	return &rootfsCache{
		dir: dir, maxMB: maxMB, puller: deps.puller, launch: deps.launch, dial: deps.dial, cids: deps.cids, runs: &runDirs{}, tools: deps.tools, clk: clk,
		flights: map[string]*prepFlight{}, warn: slog.Warn, link: os.Link,
	}
}

func (c *rootfsCache) rootfsDir() string { return filepath.Join(c.dir, "rootfs") }

func (c *rootfsCache) imgPath(hex string) string {
	return filepath.Join(c.rootfsDir(), hex+imgSuffix)
}

func (c *rootfsCache) metaPath(hex string) string {
	return filepath.Join(c.rootfsDir(), hex+metaSuffix)
}

// PreparingMB is the memory of the preparation VMs in flight.
func (c *rootfsCache) PreparingMB() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.flights) * prepMemoryMB
}

// beginResolve holds every blob against GC until the returned (idempotent)
// function is called.
func (c *rootfsCache) beginResolve() func() {
	c.mu.Lock()
	c.resolving++
	c.mu.Unlock()
	return sync.OnceFunc(func() {
		c.mu.Lock()
		c.resolving--
		c.mu.Unlock()
	})
}

// Ensure returns the rootfs of img, preparing it first unless
// <dir>/rootfs/<hex>.img exists. Concurrent callers for one digest share one
// preparation; it runs on its leader's ctx (the caller that started it),
// bounded by PrepTimeout. When the leader's ctx ends the preparation is
// killed, and a waiter whose own ctx is still live leads a fresh one.
// Every error is an *Error (rootfs_prepare_failed, or guest_mismatch when
// the guest speaks another protocol version).
func (c *rootfsCache) Ensure(ctx context.Context, img ocipull.Image) (Rootfs, error) {
	return c.ensure(ctx, img, nil)
}

// ensure is Ensure; registered (when set) runs once the preparation is
// registered as in flight, or once none is needed.
func (c *rootfsCache) ensure(ctx context.Context, img ocipull.Image, registered func()) (Rootfs, error) {
	reg := sync.OnceFunc(func() {
		if registered != nil {
			registered()
		}
	})
	defer reg()
	hex, ok := digestHex(img.Digest)
	if !ok {
		return Rootfs{}, prepFailed()
	}
	path := c.imgPath(hex)
	for {
		c.mu.Lock()
		if f := c.flights[img.Digest]; f != nil {
			res, retry, err := c.join(ctx, f, reg)
			if retry {
				continue // lead the next attempt
			}
			return res, err
		}
		if _, err := os.Stat(path); err == nil {
			c.mu.Unlock()
			return Rootfs{Path: path, Digest: img.Digest, Config: img.Config}, nil
		}
		f := &prepFlight{done: make(chan struct{}), blobs: metaOf(img).blobs()}
		c.flights[img.Digest] = f
		c.mu.Unlock()
		reg()

		f.res, f.err = c.prepare(ctx, img, hex)
		// A failure while the leader's ctx is done is the leader leaving,
		// not the image failing (PrepTimeout cancels only prepare's own
		// ctx, so a timeout is not retried).
		f.leaderGone = f.err != nil && ctx.Err() != nil
		c.mu.Lock()
		delete(c.flights, img.Digest)
		c.mu.Unlock()
		close(f.done)
		return f.res, f.err
	}
}

// join waits for the preparation f another caller leads; c.mu is held on
// entry and released here, before reg runs. retry is true when the leader's
// ctx ended while this caller's is still live: it leads the next attempt.
func (c *rootfsCache) join(ctx context.Context, f *prepFlight, reg func()) (res Rootfs, retry bool, err error) {
	onJoin := c.onJoin
	c.mu.Unlock()
	reg()
	if onJoin != nil {
		onJoin()
	}
	select {
	case <-f.done:
		if f.leaderGone && ctx.Err() == nil {
			return Rootfs{}, true, nil
		}
		return f.res, false, f.err
	case <-ctx.Done():
		return Rootfs{}, false, prepFailed()
	}
}

// prepare runs one preparation VM onto <hex>.img.tmp and commits it as
// <hex>.img. On failure nothing of it is left.
func (c *rootfsCache) prepare(ctx context.Context, img ocipull.Image, hex string) (Rootfs, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	t := c.clk.AfterFunc(PrepTimeout, cancel)
	defer t.Stop()

	tools, reason := c.tools(ctx)
	if reason != "" || c.puller == nil || c.maxMB <= 0 {
		return Rootfs{}, prepFailed()
	}
	id, err := newPrepID()
	if err != nil {
		return Rootfs{}, prepFailed()
	}
	defer c.runs.hold(id)() // released once cleanup has removed the run dir
	tmp := c.imgPath(hex) + tmpSuffix
	r := &prepRun{c: c, tools: tools, id: id, rd: runDir(c.dir, id)}
	err = createSparse(tmp, c.maxMB)
	if err == nil {
		err = r.run(ctx, img, tmp)
	}
	if err == nil {
		err = c.commit(img, hex, tmp)
	}
	r.kill()
	if err != nil {
		_ = os.Remove(tmp)
	}
	r.cleanup()
	if err != nil {
		if reasonOf(err) == ReasonGuestMismatch {
			return Rootfs{}, &Error{Reason: ReasonGuestMismatch}
		}
		return Rootfs{}, prepFailed()
	}
	return Rootfs{Path: c.imgPath(hex), Digest: img.Digest, Config: img.Config}, nil
}

func newPrepID() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "prep-" + hex.EncodeToString(b[:]), nil
}

// createSparse creates (or truncates) path as a sparse file of mb MiB.
func createSparse(path string, mb int) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if err := f.Truncate(int64(mb) << 20); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// commit makes the prepared tmp image durable and read-only and publishes
// it: <hex>.json first, then the rename to <hex>.img. On failure it removes
// what it wrote.
func (c *rootfsCache) commit(img ocipull.Image, hex, tmp string) error {
	meta, final := c.metaPath(hex), c.imgPath(hex)
	err := c.publish(img, tmp, meta, final)
	if err != nil {
		for _, p := range []string{meta + tmpSuffix, meta, final} {
			_ = os.Remove(p)
		}
	}
	return err
}

func (c *rootfsCache) publish(img ocipull.Image, tmp, meta, final string) error {
	if err := syncFile(tmp); err != nil {
		return err
	}
	data, err := json.Marshal(metaOf(img))
	if err != nil {
		return err
	}
	if err := writeReadOnly(meta+tmpSuffix, data); err != nil {
		return err
	}
	if err := os.Rename(meta+tmpSuffix, meta); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0o444); err != nil {
		return err
	}
	if err := os.Rename(tmp, final); err != nil {
		return err
	}
	return syncDir(c.rootfsDir())
}

func syncFile(path string) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// writeReadOnly writes data to path, fsyncs it and makes it 0444.
func writeReadOnly(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Chmod(path, 0o444)
}

// prepRun is one preparation VM: its state dir, its CID and its processes.
type prepRun struct {
	c      *rootfsCache
	tools  Tools
	id, rd string

	st       InstanceState
	cid      uint32
	haveCID  bool
	vfs      Process
	vfsDone  chan struct{}
	qemu     Process
	qemuDone chan struct{}
	stderr   *tailBuffer
}

// run boots the VM and lets it prepare tmp, retrying with a new CID when
// qemu reports its CID in use.
func (r *prepRun) run(ctx context.Context, img ocipull.Image, tmp string) error {
	for attempt := 1; ; attempt++ {
		err := r.boot(ctx, img, tmp)
		if err == nil {
			err = r.converse(ctx, img)
		}
		if !errors.Is(err, errCIDInUse) || attempt >= maxCIDTries {
			return err
		}
		r.kill()
		_ = os.RemoveAll(sockDir(r.c.dir, r.cid))
		r.c.cids.Taboo(r.cid)
		r.haveCID = false
	}
}

// boot reserves a CID, records the state and starts virtiofsd on the
// preparation's own blob share (shareBlobs), then qemu in prepare mode with
// tmp as its only disk.
func (r *prepRun) boot(ctx context.Context, img ocipull.Image, tmp string) error {
	c := r.c
	cid, err := c.cids.Reserve(func() map[uint32]bool { return stateCIDs(c.dir) })
	if err != nil {
		return err
	}
	r.cid, r.haveCID = cid, true
	r.st = InstanceState{
		Kind: KindPrep, RuntimeID: r.id, CID: cid, QMPSocket: qmpSocket(c.dir, cid),
		Proto: vmproto.Version, StartedAt: c.clk.Now(),
	}
	if err := c.runs.create(r.rd, r.st); err != nil {
		return err
	}
	sd := sockDir(c.dir, cid)
	if err := os.RemoveAll(sd); err != nil {
		return err
	}
	if err := os.MkdirAll(sd, 0o700); err != nil {
		return err
	}
	share, err := r.shareBlobs(ctx, img)
	if err != nil {
		return err
	}
	sock := shareSocket(c.dir, cid, 0)
	vfs, err := c.launch.Start(ctx, LaunchCmd{Path: r.tools.Virtiofsd, Args: virtiofsdArgs(sock, share, true)})
	if err != nil {
		return err
	}
	r.vfs, r.vfsDone = vfs, watch(vfs)
	r.st.PIDs.Virtiofsd = []int{vfs.Pid()}
	if err := writeState(r.rd, r.st); err != nil {
		return err
	}
	if err := c.waitSocket(ctx, sock, r.vfsDone); err != nil {
		return err
	}
	r.stderr = &tailBuffer{}
	q, err := c.launch.Start(ctx, LaunchCmd{
		Path: r.tools.QEMU,
		Args: qemuArgs(r.tools, MachineSpec{
			MemoryMB: prepMemoryMB, VCPUs: prepVCPUs, Mode: "prepare",
			Disks:  []Disk{{Path: tmp}},
			Shares: []Share{{Tag: blobsTag, Socket: sock}},
			CID:    cid, QMPSocket: qmpSocket(c.dir, cid),
		}),
		Stderr: r.stderr,
	})
	if err != nil {
		return err
	}
	r.qemu, r.qemuDone = q, watch(q)
	r.st.PIDs.QEMU = q.Pid()
	return writeState(r.rd, r.st)
}

// shareBlobs builds <run dir>/blobs/sha256/ with hard links (copies across
// filesystems) of just img's layer blobs, the layout the guest reads, and
// returns <run dir>/blobs. The preparation VM parses untrusted layers, so it
// never sees the rest of the blob store (other images, pulled with other
// definitions' credentials). A missing blob is left out: the guest then
// fails that layer as before. The run dir's removal removes the share.
func (r *prepRun) shareBlobs(ctx context.Context, img ocipull.Image) (string, error) {
	share := filepath.Join(r.rd, "blobs")
	dst := filepath.Join(share, "sha256")
	if err := os.RemoveAll(share); err != nil {
		return "", err
	}
	if err := os.MkdirAll(dst, 0o700); err != nil {
		return "", err
	}
	for _, l := range img.Layers {
		h, ok := digestHex(l.Digest)
		if !ok {
			return "", prepFailed()
		}
		err := linkOrCopy(ctx, r.c.link, r.c.puller.BlobPath(l.Digest), filepath.Join(dst, h))
		if err != nil && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, fs.ErrExist) {
			return "", err
		}
	}
	return share, nil
}

// linkOrCopy hard-links src at dst with link, or copies it (read-only) when
// the link fails, as across filesystems. The copy stops when ctx ends.
func linkOrCopy(ctx context.Context, link func(oldname, newname string) error, src, dst string) error {
	err := link(src, dst)
	if err == nil || errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrExist) {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o400)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, ctxReader{ctx: ctx, r: in}); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

// ctxReader reads r until ctx ends.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// converse sends hello and prepare over the control port, waits for
// prepared, closes its side and waits for the guest's power-off. A qemu
// exit before that ends the conversation.
func (r *prepRun) converse(ctx context.Context, img ocipull.Image) error {
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop, qemuDone := make(chan struct{}), r.qemuDone
	defer close(stop)
	go func() {
		select {
		case <-qemuDone:
			cancel()
		case <-stop:
		}
	}()

	conn, err := r.dialControl(cctx)
	if err != nil {
		return r.earlyExit(err)
	}
	defer func() { _ = conn.Close() }()
	disarm := armCancel(cctx, conn.SetDeadline)
	defer disarm()

	if err := vmproto.WriteMsg(conn, vmproto.Msg{Type: "hello", Hello: &vmproto.Hello{Proto: vmproto.Version, InstanceID: r.id}}); err != nil {
		return r.earlyExit(err)
	}
	m, err := readGuestMsg(conn)
	if err != nil {
		return r.earlyExit(err)
	}
	switch {
	case m.Type == "hello_ok" && vmproto.CheckHello(*m.Hello) == nil:
	case m.Type == "hello_ok", m.Type == "error" && m.Error.Code == "guest_mismatch":
		return &Error{Reason: ReasonGuestMismatch}
	default:
		return prepFailed()
	}

	cfg := vmproto.PrepareConfig{Config: img.RawConfig}
	for _, l := range img.Layers {
		cfg.Layers = append(cfg.Layers, vmproto.PrepLayer{Digest: l.Digest, MediaType: l.MediaType})
	}
	if err := vmproto.WriteMsg(conn, vmproto.Msg{Type: "prepare", Prepare: &cfg}); err != nil {
		return err
	}
	m, err = readGuestMsg(conn)
	if err != nil {
		return err
	}
	if m.Type != "prepared" {
		// The guest's error (rootfs_no_space, layer_invalid, …), or a
		// frame that does not belong here.
		if m.Type == "error" {
			r.c.warn("workload: the VM guest could not prepare an image's rootfs", "image", img.Digest, "vm", r.id, "code", guestCode(m))
		}
		return prepFailed()
	}
	// The guest half-closed and powers off once this side is closed too.
	disarm()
	_ = conn.Close()
	select {
	case <-r.qemuDone:
	case <-ctx.Done():
		return ctx.Err()
	}
	if code := r.qemu.ExitCode(); code != 0 {
		return prepFailed()
	}
	return nil
}

// readGuestMsg reads one control frame and validates it: the guest is
// untrusted.
func readGuestMsg(conn net.Conn) (vmproto.Msg, error) {
	m, err := vmproto.ReadMsg(conn)
	if err != nil {
		return vmproto.Msg{}, err
	}
	if err := m.Validate(); err != nil {
		return vmproto.Msg{}, err
	}
	return m, nil
}

// earlyExit is errCIDInUse when qemu has exited naming a CID collision,
// else err.
func (r *prepRun) earlyExit(err error) error {
	select {
	case <-r.qemuDone:
		if isCIDInUse(r.stderr.String()) {
			return errCIDInUse
		}
	default:
	}
	return err
}

// dialControl dials the guest's control port until it listens or ctx ends.
func (r *prepRun) dialControl(ctx context.Context) (net.Conn, error) {
	for {
		conn, err := r.c.dial(ctx, r.cid, vmproto.ControlPort)
		if err == nil {
			return conn, nil
		}
		if err := r.c.sleep(ctx, dialRetryInterval, nil); err != nil {
			return nil, err
		}
	}
}

// kill SIGKILLs the VM's processes that are still alive and waits for them.
func (r *prepRun) kill() {
	killWait(r.qemu, r.qemuDone)
	killWait(r.vfs, r.vfsDone)
	r.qemu, r.qemuDone, r.vfs, r.vfsDone = nil, nil, nil, nil
}

// cleanup removes the run and sock dirs, then releases the CID.
func (r *prepRun) cleanup() {
	_ = os.RemoveAll(r.rd)
	if r.haveCID {
		_ = os.RemoveAll(sockDir(r.c.dir, r.cid))
		r.c.cids.Release(r.cid)
		r.haveCID = false
	}
}

func killWait(p Process, done <-chan struct{}) {
	if p == nil {
		return
	}
	select {
	case <-done:
		return
	default:
	}
	_ = p.Signal(os.Kill)
	<-done
}

// watch returns a channel closed once p has exited.
func watch(p Process) chan struct{} {
	ch := make(chan struct{})
	go func() {
		_ = p.Wait()
		close(ch)
	}()
	return ch
}

// waitSocket waits until path exists; it fails when exited closes first.
func (c *rootfsCache) waitSocket(ctx context.Context, path string, exited <-chan struct{}) error {
	for {
		if _, err := os.Stat(path); err == nil {
			return nil
		}
		if err := c.sleep(ctx, socketPollInterval, exited); err != nil {
			if errors.Is(err, errAborted) {
				return errHelperExited
			}
			return err
		}
	}
}

// sleep waits d on the clock; it ends early with ctx's error or, when abort
// closes, with errAborted.
func (c *rootfsCache) sleep(ctx context.Context, d time.Duration, abort <-chan struct{}) error {
	fired := make(chan struct{})
	t := c.clk.AfterFunc(d, func() { close(fired) })
	select {
	case <-fired:
		return nil
	case <-ctx.Done():
		t.Stop()
		return ctx.Err()
	case <-abort:
		t.Stop()
		return errAborted
	}
}

// lookup returns the prepared rootfs of digest, if <hex>.img and its
// <hex>.json exist.
func (c *rootfsCache) lookup(digest string) (Rootfs, bool) {
	hex, ok := digestHex(digest)
	if !ok {
		return Rootfs{}, false
	}
	meta, ok := c.readMeta(hex)
	if !ok || meta.Digest != digest {
		return Rootfs{}, false
	}
	path := c.imgPath(hex)
	if _, err := os.Stat(path); err != nil {
		return Rootfs{}, false
	}
	return Rootfs{Path: path, Digest: digest, Config: meta.Config}, true
}

func (c *rootfsCache) readMeta(hex string) (rootfsMeta, bool) {
	data, err := os.ReadFile(c.metaPath(hex))
	if err != nil {
		return rootfsMeta{}, false
	}
	var m rootfsMeta
	if err := json.Unmarshal(data, &m); err != nil || m.Format != metaFormat {
		return rootfsMeta{}, false
	}
	return m, true
}

// rootfsEntries lists <dir>/rootfs; a missing dir is empty.
func (c *rootfsCache) rootfsEntries() ([]fs.DirEntry, error) {
	entries, err := os.ReadDir(c.rootfsDir())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return entries, err
}

// splitRootfsName splits "<64 hex>.<suffix>" into the digest and the suffix
// with its dot; ok is false for any other name.
func splitRootfsName(name string) (digest, suffix string, ok bool) {
	h, rest, found := strings.Cut(name, ".")
	if !found || !hexDigestRe.MatchString(h) {
		return "", "", false
	}
	return ocipull.DigestPrefix + h, "." + rest, true
}

// Sweep removes what a dead process left in <dir>/rootfs: tmp files, an
// image without its <hex>.json and a <hex>.json without its image. A
// preparation in flight is left alone.
func (c *rootfsCache) Sweep() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	entries, err := c.rootfsEntries()
	if err != nil {
		return err
	}
	names := map[string]bool{}
	for _, e := range entries {
		names[e.Name()] = true
	}
	var errs []error
	for _, e := range entries {
		d, suffix, ok := splitRootfsName(e.Name())
		if !ok || e.IsDir() || c.flights[d] != nil {
			continue
		}
		h, _ := digestHex(d)
		var stale bool
		switch suffix {
		case imgSuffix + tmpSuffix, metaSuffix + tmpSuffix:
			stale = true
		case imgSuffix:
			stale = !names[h+metaSuffix]
		case metaSuffix:
			stale = !names[h+imgSuffix]
		}
		if stale {
			if err := os.Remove(filepath.Join(c.rootfsDir(), e.Name())); err != nil && !errors.Is(err, fs.ErrNotExist) {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

// GC removes every image whose digest is in neither keep nor inUse, then
// the blobs no remaining image and no preparation in flight needs (through
// Puller.Remove). While a resolve sits between its pull and its
// preparation, every blob is kept.
func (c *rootfsCache) GC(keep, inUse map[string]bool) error {
	return c.gc(func(d string) bool { return keep[d] || inUse[d] })
}

// Remove removes the image of digest unless it is in inUse, then the blobs
// no remaining image and no preparation in flight needs, as GC does. Every
// other image is kept: the check and the removal are one step under the
// cache's lock, so an image published meanwhile is never collected.
func (c *rootfsCache) Remove(digest string, inUse map[string]bool) error {
	return c.gc(func(d string) bool { return d != digest || inUse[d] })
}

// gc removes every image that keep rejects and that is not in flight, then
// the blobs no remaining image and no preparation in flight needs.
func (c *rootfsCache) gc(keep func(digest string) bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	entries, err := c.rootfsEntries()
	if err != nil {
		return err
	}
	keepBlobs := c.flightBlobs()
	var errs []error
	for _, e := range entries {
		d, suffix, ok := splitRootfsName(e.Name())
		if !ok || suffix != imgSuffix || e.IsDir() {
			continue
		}
		h, _ := digestHex(d)
		if keep(d) || c.flights[d] != nil {
			c.keepImageBlobs(h, keepBlobs)
			continue
		}
		errs = append(errs, c.removeImage(h)...)
	}
	if c.puller != nil && c.resolving == 0 {
		if err := c.puller.Remove(keepBlobs); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// flightBlobs is the set of blobs the preparations in flight need (c.mu
// held).
func (c *rootfsCache) flightBlobs() map[string]bool {
	blobs := map[string]bool{}
	for _, f := range c.flights {
		for _, b := range f.blobs {
			blobs[b] = true
		}
	}
	return blobs
}

// keepImageBlobs adds the blobs of the image <hex> (from its <hex>.json) to
// keep; an image whose meta cannot be read adds none.
func (c *rootfsCache) keepImageBlobs(hex string, keep map[string]bool) {
	m, ok := c.readMeta(hex)
	if !ok {
		return
	}
	for _, b := range m.blobs() {
		keep[b] = true
	}
}

// removeImage removes <hex>.img and <hex>.json; an absent one is no error.
func (c *rootfsCache) removeImage(hex string) []error {
	var errs []error
	for _, p := range []string{c.imgPath(hex), c.metaPath(hex)} {
		if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errs
}
