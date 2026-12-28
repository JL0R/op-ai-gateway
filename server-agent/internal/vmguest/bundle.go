// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package vmguest

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"op-ai-server-agent/internal/vmproto"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Inputs (per architecture, written by server-agent/guest/fetch.sh) and the
// bundle's SOURCES file.
const (
	apkInput    = "linux-virt.apk"
	mke2fsInput = "mke2fs"
	sourcesName = "SOURCES"
)

// apkArch maps a bundle architecture (GOARCH) to the apk's arch.
var apkArch = map[string]string{"amd64": "x86_64", "arm64": "aarch64"}

// BundleOptions configures BuildBundle. Arch is GOARCH (amd64 | arm64) and
// becomes guest.json's "arch"; Version is the agent version; InputsDir holds
// linux-virt.apk, mke2fs and SOURCES for Arch; OpGuest is the op-guest
// binary built for Arch.
type BundleOptions struct{ Arch, Version, InputsDir, OutDir, OpGuest string }

// Hashes are the sha256 (hex) of a bundle's vmlinuz, initramfs and
// guest.json.
type Hashes struct{ Kernel, Initramfs, Manifest string }

// LDFlag is the value the agent build sets
// op-ai-server-agent/internal/vmguest.expectedHashes to:
// "<vmlinuz>:<initramfs>:<guest.json>", the format Checker parses.
func (h Hashes) LDFlag() string { return h.Kernel + ":" + h.Initramfs + ":" + h.Manifest }

// bundleFilename is the bundle tarball's name for a GOARCH.
func bundleFilename(arch string) string { return "op-guest-linux-" + arch + ".tar.gz" }

// BuildBundle builds the guest bundle for o.Arch. It writes vmlinuz,
// initramfs (newc + gzip: /init = op-guest, /sbin/mke2fs, the GuestModules
// under /lib/modules decompressed to .ko, and /lib/modules/modules.order in
// load order), guest.json and SOURCES into <OutDir>/<Arch>/, and the same
// four files as <OutDir>/op-guest-linux-<Arch>.tar.gz, the download an
// operator unpacks into workload_vm_guest_dir. vmlinuz, initramfs and
// guest.json depend on the inputs alone, so their hashes do too. Every file
// is replaced atomically and is world-readable.
func BuildBundle(o BundleOptions) (Hashes, error) {
	if err := o.validate(); err != nil {
		return Hashes{}, err
	}
	opguest, err := os.ReadFile(o.OpGuest)
	if err != nil {
		return Hashes{}, fmt.Errorf("op-guest: %w", err)
	}
	mke2fs, err := os.ReadFile(filepath.Join(o.InputsDir, mke2fsInput))
	if err != nil {
		return Hashes{}, fmt.Errorf("inputs: %w", err)
	}
	sources, err := os.ReadFile(filepath.Join(o.InputsDir, sourcesName))
	if err != nil {
		return Hashes{}, fmt.Errorf("inputs: %w", err)
	}
	if err := checkSources(sources); err != nil {
		return Hashes{}, err
	}
	kernel, initramfs, err := buildBoot(filepath.Join(o.InputsDir, apkInput), apkArch[o.Arch], opguest, mke2fs)
	if err != nil {
		return Hashes{}, err
	}
	manifest, err := json.Marshal(Manifest{Version: o.Version, Proto: vmproto.Version, Arch: o.Arch})
	if err != nil {
		return Hashes{}, err
	}
	manifest = append(manifest, '\n')

	files := []bundleFile{{kernelName, kernel}, {initramfsName, initramfs}, {manifestName, manifest}, {sourcesName, sources}}
	if err := writeBundleFiles(o.OutDir, o.Arch, files); err != nil {
		return Hashes{}, err
	}
	return Hashes{Kernel: sha256Hex(kernel), Initramfs: sha256Hex(initramfs), Manifest: sha256Hex(manifest)}, nil
}

// bundleFile is one file of the bundle.
type bundleFile struct {
	name string
	data []byte
}

// writeBundleFiles writes files into <outDir>/<arch>/ and as the tarball
// <outDir>/op-guest-linux-<arch>.tar.gz, each atomically.
func writeBundleFiles(outDir, arch string, files []bundleFile) error {
	dir := filepath.Join(outDir, arch)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	var tarball bytes.Buffer
	zw, _ := gzip.NewWriterLevel(&tarball, gzip.BestCompression)
	tw := tar.NewWriter(zw)
	mtime := time.Now().UTC().Truncate(time.Second)
	for _, f := range files {
		if err := writeFileAtomic(filepath.Join(dir, f.name), f.data); err != nil {
			return err
		}
		h := &tar.Header{Name: f.name, Mode: 0o644, Size: int64(len(f.data)), ModTime: mtime, Typeflag: tar.TypeReg, Format: tar.FormatPAX}
		if err := tw.WriteHeader(h); err != nil {
			return err
		}
		if _, err := tw.Write(f.data); err != nil {
			return err
		}
	}
	if err := tw.Close(); err != nil {
		return err
	}
	if err := zw.Close(); err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(outDir, bundleFilename(arch)), tarball.Bytes())
}

func (o BundleOptions) validate() error {
	if _, ok := apkArch[o.Arch]; !ok {
		return fmt.Errorf("arch %q: want amd64 or arm64", o.Arch)
	}
	if o.Version == "" || strings.ContainsAny(o.Version, " \t\r\n") {
		return fmt.Errorf("version %q: want an agent version", o.Version)
	}
	if o.InputsDir == "" || o.OutDir == "" || o.OpGuest == "" {
		return fmt.Errorf("inputs, out and op-guest are required")
	}
	return nil
}

// buildBoot extracts the kernel from the apk and builds the gzipped newc
// initramfs.
func buildBoot(apkPath, arch string, opguest, mke2fs []byte) (kernel, initramfs []byte, err error) {
	meta, err := extractAPKFile(apkPath, func(name string) bool {
		return name == ".PKGINFO" || strings.HasPrefix(name, "boot/vmlinuz") ||
			matchPath("lib/modules/*/modules.dep", name) || matchPath("lib/modules/*/modules.builtin", name)
	})
	if err != nil {
		return nil, nil, err
	}
	if got := pkgInfoArch(meta[".PKGINFO"]); got != arch {
		return nil, nil, fmt.Errorf("%s: package arch %q, want %q", apkPath, got, arch)
	}
	kernelPath, modDir, err := kernelAndModDir(apkPath, meta)
	if err != nil {
		return nil, nil, err
	}
	order, err := ResolveModules(meta[modDir+"/modules.dep"], meta[modDir+"/modules.builtin"], GuestModules)
	if err != nil {
		return nil, nil, err
	}
	wanted := map[string]bool{}
	for _, p := range order {
		wanted[modDir+"/"+p] = true
	}
	mods, err := extractAPKFile(apkPath, func(name string) bool { return wanted[name] })
	if err != nil {
		return nil, nil, err
	}

	img := newInitramfs()
	img.add("init", modeRegular|0o755, opguest)
	img.add("sbin/mke2fs", modeRegular|0o755, mke2fs)
	img.addNode("dev/console", modeCharDev|0o600, 5, 1)
	if err := addModules(img, apkPath, modDir, order, mods); err != nil {
		return nil, nil, err
	}

	var cpio bytes.Buffer
	zw, _ := gzip.NewWriterLevel(&cpio, gzip.BestCompression)
	if err := WriteNewc(zw, img.entries()); err != nil {
		return nil, nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, nil, err
	}
	return meta[kernelPath], cpio.Bytes(), nil
}

// kernelAndModDir finds the one kernel and the one module dir among the
// apk files in meta.
func kernelAndModDir(apkPath string, meta map[string][]byte) (kernel, modDir string, err error) {
	var kernelNames, modDirs []string
	for name := range meta {
		switch {
		case strings.HasPrefix(name, "boot/vmlinuz"):
			kernelNames = append(kernelNames, name)
		case path.Base(name) == "modules.dep":
			modDirs = append(modDirs, path.Dir(name))
		}
	}
	if len(kernelNames) != 1 || len(modDirs) != 1 {
		return "", "", fmt.Errorf("%s: want one kernel and one module dir, found %v and %v", apkPath, kernelNames, modDirs)
	}
	return kernelNames[0], modDirs[0], nil
}

// addModules adds the modules of order (paths below modDir, from mods)
// decompressed to .ko under lib/modules, and lib/modules/modules.order
// listing them in load order.
func addModules(img *initramfs, apkPath, modDir string, order []string, mods map[string][]byte) error {
	var loadOrder strings.Builder
	for _, p := range order {
		data, ok := mods[modDir+"/"+p]
		if !ok {
			return fmt.Errorf("%s: module %s listed in modules.dep is not in the package", apkPath, p)
		}
		ko, koData, err := DecompressModule(p, data)
		if err != nil {
			return err
		}
		img.add("lib/modules/"+ko, modeRegular|0o644, koData)
		loadOrder.WriteString(ko + "\n")
	}
	img.add("lib/modules/modules.order", modeRegular|0o644, []byte(loadOrder.String()))
	return nil
}

func extractAPKFile(p string, want func(string) bool) (map[string][]byte, error) {
	f, err := os.Open(p)
	if err != nil {
		return nil, fmt.Errorf("inputs: %w", err)
	}
	defer func() { _ = f.Close() }()
	m, err := ExtractAPK(bufio.NewReader(f), want)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", p, err)
	}
	return m, nil
}

func matchPath(pattern, name string) bool {
	ok, _ := path.Match(pattern, name)
	return ok
}

// pkgInfoArch is the "arch = ..." value of an apk's .PKGINFO.
func pkgInfoArch(pkginfo []byte) string {
	for _, line := range strings.Split(string(pkginfo), "\n") {
		if k, v, ok := strings.Cut(line, "="); ok && strings.TrimSpace(k) == "arch" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// initramfs collects cpio entries and creates every parent directory.
type initramfs struct{ byName map[string]CPIOEntry }

func newInitramfs() *initramfs { return &initramfs{byName: map[string]CPIOEntry{}} }

func (f *initramfs) add(name string, mode uint32, data []byte) {
	f.addDirs(path.Dir(name))
	f.byName[name] = CPIOEntry{Name: name, Mode: mode, Data: data}
}

func (f *initramfs) addNode(name string, mode, major, minor uint32) {
	f.addDirs(path.Dir(name))
	f.byName[name] = CPIOEntry{Name: name, Mode: mode, RDevMajor: major, RDevMinor: minor}
}

func (f *initramfs) addDirs(dir string) {
	for ; dir != "." && dir != "/"; dir = path.Dir(dir) {
		f.byName[dir] = CPIOEntry{Name: dir, Mode: modeDir | 0o755}
	}
}

func (f *initramfs) entries() []CPIOEntry {
	out := make([]CPIOEntry, 0, len(f.byName))
	for _, e := range f.byName {
		out = append(out, e)
	}
	return out
}

// sourcesLine is "<component> <version> <https url> <sha256:hex | git:hex>".
var sourcesLine = regexp.MustCompile(`^(\S+) (\S+) (https://\S+) (sha256:[0-9a-f]{64}|git:[0-9a-f]{40})$`)

// checkSources requires SOURCES to be well-formed and to name the kernel
// ("linux") and e2fsprogs sources, each with a sha256: the bundle carries
// GPL binaries, and SOURCES is how a recipient finds their source.
func checkSources(b []byte) error {
	have := map[string]bool{}
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		m := sourcesLine.FindStringSubmatch(line)
		if m == nil {
			return fmt.Errorf("SOURCES: malformed line %q", line)
		}
		if strings.HasPrefix(m[4], "sha256:") {
			have[m[1]] = true
		}
	}
	for _, c := range []string{"linux", "e2fsprogs"} {
		if !have[c] {
			return fmt.Errorf("SOURCES: no %q source with a sha256", c)
		}
	}
	return nil
}

// writeFileAtomic replaces p with data (mode 0644) through a temp file in
// the same directory, so a reader never sees a partial file.
func writeFileAtomic(p string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(p), "."+filepath.Base(p)+".*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer func() { _ = os.Remove(name) }()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(name, p)
}

func sha256Hex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}
