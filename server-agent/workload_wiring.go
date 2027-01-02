// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package main

import (
	"context"
	"crypto/tls"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"op-ai-server-agent/internal/agent"
	"op-ai-server-agent/internal/config"
	"op-ai-server-agent/internal/install"
	"op-ai-server-agent/internal/ociimage"
	"op-ai-server-agent/internal/ocipull"
	"op-ai-server-agent/internal/pkgfmt"
	"op-ai-server-agent/internal/proxy"
	"op-ai-server-agent/internal/transfer"
	"op-ai-server-agent/internal/vmguest"
	"op-ai-server-agent/internal/wlrt"
	"op-ai-server-agent/internal/wlrt/docker"
	"op-ai-server-agent/internal/wlrt/images"
	"op-ai-server-agent/internal/wlrt/vm"
	"op-ai-server-agent/internal/workload"
	"os"
	"sync"
	"sync/atomic"
	"time"

	runtimectl "op-ai-server-agent/internal/runtime"
)

// availableMemoryTee passes each collect cycle's host figures on to the model
// runtime manager and keeps the available-RAM reading for the workload
// runtime's admission (an atomic load on its owner, never a hardware poll).
type availableMemoryTee struct {
	next interface{ SetHostInfo(runtimectl.HostInfo) }
	mb   *atomic.Int64
}

func (t availableMemoryTee) SetHostInfo(hi runtimectl.HostInfo) {
	t.mb.Store(int64(hi.MemAvailableMB))
	if t.next != nil {
		t.next.SetHostInfo(hi)
	}
}

// workloadBackends are the workload runtime's Docker client and VM
// backend, built once: the image store imports into exactly the ones the
// runtime starts on. The Docker client exists only with
// workload_allow_docker and never on Windows, where every container is
// not_permitted/unsupported_os. It dials lazily, so a daemon that comes up
// after the agent is picked up by the runtime's own retries. The VM backend
// exists only with workload_allow_qemu on Linux; whether it can run
// instances right now is the probe's answer. Its disk source asks local
// for the storage-delivered images, bound to the image store once that is
// open (newImageStore).
type workloadBackends struct {
	docker *docker.Client
	vm     *vm.Backend
	local  *lateLocalImages
}

// newWorkloadBackends builds the workload backends of cfg on goos.
//
// prober is the agent's workload prober (nil = none): the vm backend takes
// its host tools (QEMU, virtiofsd, passt) and the vm kind's reason from the
// probe's cached result, so the portal's capability report and the
// backend's Usable answer agree. Without a prober the vm kind is
// not_allowed.
func newWorkloadBackends(cfg config.Config, goos string, prober *workload.Prober, checker *vmguest.Checker) workloadBackends {
	wb := workloadBackends{local: &lateLocalImages{}}
	if cfg.WorkloadAllowDocker && goos != "windows" {
		socket := workload.ResolveDockerSocket(cfg.WorkloadDockerSocket, os.Getenv)
		wb.docker = docker.New(socket, func(ctx context.Context, network, addr string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, addr)
		})
	}
	if cfg.WorkloadAllowQEMU && goos == "linux" {
		wb.vm = newVMBackend(cfg, prober, checker, wb.local)
	}
	return wb
}

// workloadRuntimeOptions are the workload runtime's options for an agent with
// the workload_allow_docker or workload_allow_qemu opt-in, on the backends
// wb and the image store st (nil = none); it routes the available-RAM
// reading to the runtime through deps.HostInfo.
func workloadRuntimeOptions(cfg config.Config, deps *agent.Deps, goos string, gatewayClient *http.Client, wb workloadBackends, st *images.Store) wlrt.Options {
	availMB := &atomic.Int64{}
	tee := availableMemoryTee{mb: availMB}
	if deps.HostInfo != nil {
		tee.next = deps.HostInfo
	}
	deps.HostInfo = tee
	o := wlrt.Options{
		AllowedImages:      cfg.WorkloadDockerAllowedImages,
		AllowGatewayImages: cfg.WorkloadDockerAllowGatewayImages,
		MaxContainers:      cfg.WorkloadDockerMaxContainers,
		MemoryReserveMB:    cfg.WorkloadDockerMemoryReserveMB,
		AvailableMemoryMB:  func() int { return int(availMB.Load()) },
		GOOS:               goos,
		// Agent instances' area working copies (workload_areas_dir; none
		// without it). The gateway relay is reached under the agent's own
		// gateway URL with its gateway client (the agent's trust store).
		AreasDir:  cfg.WorkloadAreasDir,
		AreaGrace: time.Duration(cfg.WorkloadAreaGraceSeconds) * time.Second,
		// Volumes need root or the file capabilities (wlrt.VolumeCapable);
		// without them workload_volumes is not declared either.
		NoVolumes:     !wlrt.VolumeCapable(),
		GatewayURL:    cfg.GatewayURL,
		GatewayClient: gatewayClient,
		// The local "containers only in VMs" policy; the stricter of it and
		// the document's isolation policy wins.
		RequireVM:    cfg.WorkloadRequireVM,
		VMOverheadMB: cfg.WorkloadVMOverheadMB,
	}
	// Each assigned only when present: a nil pointer in an interface field
	// would read as a backend (or a store) that is there.
	if wb.docker != nil {
		o.Docker = wb.docker
	}
	if wb.vm != nil {
		o.VM = wlrt.NewVMBackend(wb.vm)
	}
	if st != nil {
		o.Images = st
	}
	return o
}

// newVMBackend builds the VM backend for vm workload entries: images pulled
// into workload_vm_dir by the agent's own registry client (the host's proxy
// settings apply) and prepared there, storage-delivered ones from local (the
// image store); nil when it cannot be built (logged; vm entries are then
// not_permitted/vm_not_enabled).
func newVMBackend(cfg config.Config, prober *workload.Prober, checker *vmguest.Checker, local vm.LocalImages) *vm.Backend {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = http.ProxyFromEnvironment
	// A layer larger than the rootfs cap can never fit it: refused before
	// its download.
	puller := ocipull.New(ocipull.Options{
		Dir: cfg.WorkloadVMDir, Client: &http.Client{Transport: transport},
		MaxLayerBytes: int64(cfg.WorkloadVMRootfsMaxMB) << 20,
	})
	b, err := vm.New(vm.Options{
		Dir: cfg.WorkloadVMDir, Host: hostFromProber(prober, checker), Puller: puller,
		LocalImages: local,
		ScratchMB:   cfg.WorkloadVMScratchMB, RootfsMaxMB: cfg.WorkloadVMRootfsMaxMB,
		AgentVersion: agent.Version,
	})
	if err != nil {
		slog.Warn("workload: the VM backend could not be set up; vm entries do not run", "error", err.Error())
		return nil
	}
	return b
}

// hostFromProber is the vm backend's host lookup: the tools the workload
// probe resolved, the verified guest bundle's kernel and initramfs paths, and
// the vm kind's reason ("" = usable). The probe's reason includes the bundle
// check (its GuestCheck is the same checker's), but it is cached for minutes:
// a bundle that breaks after the last probe reads the checker's own reason
// (guest_missing, guest_mismatch), never a boot without a kernel. A nil
// checker yields no paths and guest_missing.
func hostFromProber(p *workload.Prober, c *vmguest.Checker) func(ctx context.Context) (vm.Tools, string) {
	if p == nil {
		return func(context.Context) (vm.Tools, string) { return vm.Tools{}, workload.ReasonNotAllowed }
	}
	return hostFrom(p.VMHost, c)
}

// bundleCheck is the guest bundle check hostFrom asks (*vmguest.Checker; a
// nil one reads guest_missing).
type bundleCheck interface {
	Check() (vmguest.Bundle, string)
}

func hostFrom(vmHost func(ctx context.Context) (workload.VMHost, string), c bundleCheck) func(ctx context.Context) (vm.Tools, string) {
	return func(ctx context.Context) (vm.Tools, string) {
		h, reason := vmHost(ctx)
		t := vm.Tools{QEMU: h.QEMU, Virtiofsd: h.Virtiofsd, Passt: h.Passt, Machine: h.Machine, Arch: h.Arch}
		b, r := c.Check()
		switch {
		case r == "":
			t.Kernel, t.Initramfs = b.Kernel, b.Initramfs
		case reason == "":
			reason = r
		}
		return t, reason
	}
}

// newWorkloadRuntime builds the workload runtime from workloadRuntimeOptions.
func newWorkloadRuntime(cfg config.Config, deps *agent.Deps, goos string, gatewayClient *http.Client, wb workloadBackends, st *images.Store) *wlrt.Runtime {
	return wlrt.New(workloadRuntimeOptions(cfg, deps, goos, gatewayClient, wb, st))
}

// imageStoreFirstVerifyTimeout bounds the image store's first
// re-verification at startup (images.New asks the Docker daemon for its
// info and inspects every imported image). It runs before the agent serves
// anything, and every sample re-verifies anyway, so a daemon that accepts
// connections but does not answer delays the start by this much at most.
const imageStoreFirstVerifyTimeout = 5 * time.Second

// newImageStore opens the workload runtime's image store over the backends
// wb: its layouts below workload_image_dir, its index beside the runtime
// cache. remove removes a collected image's install record (a lateRemove,
// bound to the installer once it exists). nil without an image root, when
// no backend can import (no Docker client and no VM backend: the installer
// then takes no image copies), and when it cannot be opened (logged). A
// Docker daemon the first re-verification cannot reach, or that does not
// answer within imageStoreFirstVerifyTimeout, is logged once; the samples
// re-verify.
func newImageStore(ctx context.Context, cfg config.Config, wb workloadBackends, remove func(jobID string) error) *images.Store {
	if !cfg.ImagesConfigured() || (wb.docker == nil && wb.vm == nil) {
		return nil
	}
	o := images.Options{Dir: cfg.WorkloadImageDir, IndexPath: cfg.WorkloadImageIndexPath(), Remove: remove}
	if wb.docker != nil {
		o.Docker = wb.docker
	}
	if wb.vm != nil {
		o.VM = vmImages{b: wb.vm}
	}
	ctx, cancel := context.WithTimeout(ctx, imageStoreFirstVerifyTimeout)
	defer cancel()
	st, err := images.New(ctx, o)
	if err != nil {
		slog.Warn("workload: the image store could not be opened; image copies are refused", "error", err.Error())
		return nil
	}
	if wb.docker != nil && st.StoreKind() == "" {
		// No Info answer: Reverify keeps every entry as it was.
		if ctx.Err() != nil {
			slog.Info("workload: the Docker daemon did not answer the image store's first check in time; the next samples check again",
				"timeout", imageStoreFirstVerifyTimeout.String())
		} else {
			slog.Info("workload: the Docker daemon could not be reached for the image store's first check; the next samples check again")
		}
	}
	if wb.local != nil {
		wb.local.bind(st)
	}
	return st
}

// withImageCopies sets the image parts of the installer's options o when
// the image store st exists: the image root, the admission check
// (imageCheck for hostPlatform), the hand-over to st and st's view of
// which delivered images it still holds (a new copy replaces the record of
// one it does not). Without a store it sets none of them, so an image copy
// fails copy.kind_not_configured at once (no OnInstalled), never with an
// allowlist verdict first.
func withImageCopies(o install.Options, cfg config.Config, st *images.Store, hostPlatform string) install.Options {
	if st == nil {
		return o
	}
	o.ImagesDir = cfg.WorkloadImageDir
	o.ImageCheck = imageCheck(cfg, hostPlatform)
	o.OnInstalled = onInstalled(st)
	o.ImageHeld = st.HoldsJob
	return o
}

// lateLocalImages is the VM backend's view of the image store, which is
// opened after the backend (the store prepares images on it): until bind,
// no image is delivered.
type lateLocalImages struct{ st atomic.Pointer[images.Store] }

func (l *lateLocalImages) bind(st *images.Store) { l.st.Store(st) }

func (l *lateLocalImages) LocalImage(ctx context.Context, ref string) (ocipull.Image, map[string]string, bool) {
	st := l.st.Load()
	if st == nil {
		return ocipull.Image{}, nil, false
	}
	return st.LocalImage(ctx, ref)
}

// vmImageBackend is the image side of the VM backend (*vm.Backend).
type vmImageBackend interface {
	Prepare(ctx context.Context, image, auth string) error
	RemoveImage(ctx context.Context, ref string) error
}

// vmImages is the image store's VM: the VM backend, whose not_found on
// RemoveImage (an image it never prepared, or one its own collection
// removed) reads as removed, so it never keeps an entry from collection.
type vmImages struct{ b vmImageBackend }

func (v vmImages) Prepare(ctx context.Context, image, auth string) error {
	return v.b.Prepare(ctx, image, auth)
}

func (v vmImages) RemoveImage(ctx context.Context, ref string) error {
	err := v.b.RemoveImage(ctx, ref)
	if ve, ok := errors.AsType[*vm.Error](err); ok && ve.Reason == vm.ReasonNotFound {
		return nil
	}
	return err
}

// errNoInstaller is a collected image's record removal before the
// installer exists (or when it failed to start): the entry is kept.
var errNoInstaller = errors.New("images: no installer to remove the record")

// lateRemove is images.Options.Remove: the store is opened before the
// installer, and the removal is bound to install.Installer.RemoveImage once
// install.New returned. Unbound, every removal fails and the store keeps
// the entry for a later collection.
type lateRemove struct {
	fn atomic.Pointer[func(jobID string) error]
}

func (l *lateRemove) bind(f func(jobID string) error) { l.fn.Store(&f) }

func (l *lateRemove) remove(jobID string) error {
	f := l.fn.Load()
	if f == nil {
		return errNoInstaller
	}
	return (*f)(jobID)
}

// imageImporter is the image store's import (*images.Store).
type imageImporter interface {
	Import(ctx context.Context, r images.Request, phase func(string)) error
}

// onInstalled is the installer's hand-over of a committed image record to
// the image store st: an Import of the record's job, name, version and
// path with the copy's image.
func onInstalled(st imageImporter) install.OnInstalledFunc {
	return func(ctx context.Context, rec install.Record, img transfer.ImageCopy, phase func(string)) error {
		return st.Import(ctx, images.Request{JobID: rec.JobID, Name: rec.Name, Version: rec.Version, Path: rec.Path, Image: img}, phase)
	}
}

// imageCheck is the installer's admission of an image copy, before any
// byte moves, in this order: the agent's own allowlist
// (workload_docker_allowed_images, or workload_docker_allow_gateway_images)
// must admit op-images.invalid/<name> (image.not_allowed); the copy must be
// for hostPlatform, linux/amd64 or linux/arm64 (image.no_platform); and the
// Docker or QEMU opt-in must be set (copy.kind_not_configured). The gateway
// never widens the allowlist. No error quotes the image or the allowlist.
func imageCheck(cfg config.Config, hostPlatform string) install.ImageCheck {
	return func(spec transfer.CopyJob) error {
		img := spec.Image
		if img == nil {
			return &install.Error{Code: install.CodeImageNoPlatform, Err: errors.New("the copy names no image platform")}
		}
		if ok, _ := wlrt.ImagePermitted(ociimage.ImageRef(spec.Package.Name, img.IndexDigest), cfg.WorkloadDockerAllowedImages, cfg.WorkloadDockerAllowGatewayImages); !ok {
			return &install.Error{Code: install.CodeImageNotAllowed, Err: errors.New("the agent's image allowlist does not admit the image")}
		}
		if img.Platform != hostPlatform {
			return &install.Error{Code: install.CodeImageNoPlatform, Err: errors.New("the image is not for this host's platform")}
		}
		if !cfg.WorkloadAllowDocker && !cfg.WorkloadAllowQEMU {
			return &install.Error{Code: install.CodeKindNotConfigured, Err: errors.New("neither workload_allow_docker nor workload_allow_qemu is set")}
		}
		return nil
	}
}

// liveSource is the transfer document's source as liveImageReconcile reads
// it (*transfer.GatewaySource).
type liveSource interface {
	Live() bool
	Current() (transfer.Document, bool)
}

// liveImageReconcile runs reconcileImageRecords once more after the first
// live transfer document (a 200, a 304 or a push: Live) reached the
// consumers. The startup reconcile reads the cached document, which still
// names a job the gateway dropped while the agent was down; the installer
// knows only the jobs of the documents it applies, so it never removes
// that job's committed record, which no image store entry holds either. It
// is a transfer consumer placed after the installer, so the installer has
// applied the same document when Apply runs. The pass runs on a goroutine
// of its own: remove is install.Installer.RemoveImage, which takes the
// installer's lock and asks the model runtime for the binaries in use, and
// Apply runs on the transfer driver's Sync. It reads the ledger records
// first, then the store's jobs, then the source's current document, so a
// record whose import finishes meanwhile, or whose job a newer document
// names, is kept.
type liveImageReconcile struct {
	src     liveSource
	records func() []install.Record
	jobs    func() []string
	remove  func(jobID string) error

	once sync.Once
	// done is closed when the pass finished (nil: not watched; tests).
	done chan struct{}
}

func (l *liveImageReconcile) Apply(transfer.Document) {
	if !l.src.Live() {
		return
	}
	l.once.Do(func() {
		go func() {
			if l.done != nil {
				defer close(l.done)
			}
			records, jobs := l.records(), l.jobs()
			doc, held := l.src.Current()
			reconcileImageRecords(records, jobs, doc, held, l.remove)
		}()
	})
}

// Report is empty: the pass reports nothing to the gateway.
func (l *liveImageReconcile) Report() transfer.Report { return transfer.Report{} }

// reconcileImageRecords removes, at startup, every native image record of
// records (the ledger's committed ones) whose copy job no image store entry
// holds (storeJobs) and that the held transfer document doc does not name:
// the record an agent stopped between the commit and the end of the
// hand-over leaves behind once the gateway dropped the job, which nothing
// else would ever hand over or remove. A job the document still names is
// kept (its copy hands the record over again). Without a held document
// (held false) nothing is removed: the agent cannot tell which jobs are
// still wanted. remove is install.Installer.RemoveImage: it takes the
// installer's lock and asks the model runtime for the binaries in use, so
// this runs on the startup goroutine, never on one those wait on.
func reconcileImageRecords(records []install.Record, storeJobs []string, doc transfer.Document, held bool, remove func(jobID string) error) {
	if !held {
		return
	}
	wanted := map[string]bool{}
	for _, j := range storeJobs {
		wanted[j] = true
	}
	if doc.Target != nil {
		for _, c := range doc.Target.Copies {
			wanted[c.JobID] = true
		}
	}
	for _, rec := range records {
		if rec.Kind != pkgfmt.KindImage || rec.Target != "" || wanted[rec.JobID] {
			continue
		}
		if err := remove(rec.JobID); err != nil {
			code := "remove"
			var c interface{ ErrorCode() string }
			if errors.As(err, &c) {
				code = c.ErrorCode()
			}
			slog.Warn("images: an image record no image is kept for could not be removed at startup", "job", rec.JobID, "code", code)
			continue
		}
		slog.Info("images: removed an image record no image is kept for", "job", rec.JobID)
	}
}

// workloadRouterLeafRecheck is how often the router's certificate lookup
// re-reads the leaf directory, so a first install or a renewal is picked up
// without a restart.
const workloadRouterLeafRecheck = time.Minute

// workloadRouterApplier applies each workload document to the runtime and then
// (re)binds the router to the document's effective port (0 = do not listen;
// a failed bind is retried by the runtime without waiting for a new document).
// The bind host is operator-controlled (workload_router_bind, else the leaf's
// mesh identity), never gateway-supplied.
//
// A router port equal to the storage listener's port is treated like no
// router: the storage listener keeps the port (the gateway cannot refuse a
// port only the agent configures), the router does not bind or retry, and the
// operator is warned at most every workloadRouterCollisionWarnEvery.
//
// It embeds the runtime so the status feed (Status, Transitions) and Close
// pass through.
type workloadRouterApplier struct {
	*wlrt.Runtime
	// images is the runtime's image store (nil = none): the sample
	// re-verifies it (ReverifyImages) and reads Docker's data root from it.
	images  *images.Store
	host    string
	getCert func(*tls.ClientHelloInfo) (*tls.Certificate, error)
	// storagePort is the storage listener's port while the storage role is
	// configured, else 0.
	storagePort int
	now         func() time.Time
	// startRouter is Runtime.StartRouter; a test may observe the calls.
	startRouter func(host string, port int, getCert func(*tls.ClientHelloInfo) (*tls.Certificate, error)) error

	mu                sync.Mutex
	collisionWarnedAt time.Time
}

// workloadRouterCollisionWarnEvery rate-limits the router/storage port
// collision warning while documents keep carrying the colliding port.
const workloadRouterCollisionWarnEvery = 10 * time.Minute

func (a *workloadRouterApplier) Apply(doc wlrt.Document) {
	a.Runtime.Apply(doc)
	// A failed bind is logged and retried with backoff by the runtime itself.
	start := a.startRouter
	if start == nil {
		start = a.StartRouter
	}
	if err := start(a.host, a.routerPort(doc.RouterPort), a.getCert); err != nil {
		slog.Debug("workload router bind failed; the runtime retries it", "error", err.Error())
	}
}

// routerPort is the port the router binds for a document's port: 0 when it is
// the storage listener's port (warned, rate-limited), else the port itself.
func (a *workloadRouterApplier) routerPort(port int) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	if port <= 0 || port != a.storagePort {
		a.collisionWarnedAt = time.Time{}
		return port
	}
	now := time.Now()
	if a.now != nil {
		now = a.now()
	}
	if a.collisionWarnedAt.IsZero() || now.Sub(a.collisionWarnedAt) >= workloadRouterCollisionWarnEvery {
		a.collisionWarnedAt = now
		slog.Warn("workload router port is the storage listener's port; the router does not listen, change the server's workload router port in the portal",
			"router_port", port, "storage_listen_port", a.storagePort)
	}
	return 0
}

// ReverifyImages re-reads the image store against the Docker daemon (the
// sample runs it before the image status).
func (a *workloadRouterApplier) ReverifyImages(ctx context.Context) {
	if a.images != nil {
		a.images.Reverify(ctx)
	}
}

// DockerRootDir is Docker's data root as the daemon's last Info reported
// it ("" without an image store), for the disk telemetry.
func (a *workloadRouterApplier) DockerRootDir() string {
	if a.images == nil {
		return ""
	}
	return a.images.DockerRootDir()
}

// newWorkloadRouterApplier wraps rt, whose image store is st (nil = none),
// with the router wiring of cfg.
func newWorkloadRouterApplier(cfg config.Config, rt *wlrt.Runtime, st *images.Store) *workloadRouterApplier {
	host := cfg.WorkloadRouterBind
	if host == "" {
		host = proxy.DeriveBindHost(cfg.CertDir)
	}
	a := &workloadRouterApplier{Runtime: rt, images: st, host: host, now: time.Now}
	if cfg.StorageConfigured() {
		a.storagePort = cfg.StorageListenPort
	}
	if cfg.CertDir != "" {
		leaf := proxy.NewLeafHolder(cfg.CertDir)
		a.getCert = throttledGetCert(leaf.Reload, leaf.GetCertificate, workloadRouterLeafRecheck, time.Now)
	}
	return a
}

// throttledGetCert re-reads the leaf at most once per every (also while none
// is loaded yet: the router asks per accepted connection, before its peer
// filter), then serves the current one.
func throttledGetCert(reload func() error, get func(*tls.ClientHelloInfo) (*tls.Certificate, error), every time.Duration, now func() time.Time) func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	var mu sync.Mutex
	var last time.Time
	return func(h *tls.ClientHelloInfo) (*tls.Certificate, error) {
		mu.Lock()
		if t := now(); last.IsZero() || t.Sub(last) >= every {
			last = t
			_ = reload() // keeps the previous leaf on error
		}
		mu.Unlock()
		return get(h)
	}
}
