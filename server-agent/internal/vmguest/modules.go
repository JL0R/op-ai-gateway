// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package vmguest

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"path"
	"strings"

	"github.com/klauspost/compress/zstd"
)

// GuestModules are the kernel modules op-guest needs. Each entry is a set of
// alternative module names; the first one found in modules.dep or
// modules.builtin satisfies it.
var GuestModules = [][]string{
	{"virtio_pci"},
	{"virtio_blk"},
	{"virtio_net"},
	{"vmw_vsock_virtio_transport"},
	{"virtiofs"},
	{"overlay"},
	{"ext4"},
	// The crypto-API crc32c that ext4/jbd2 request for metadata_csum
	// (mke2fs default); modules.dep does not list it. Kernels from 6.14 on
	// name the module crc32c_cryptoapi (crypto/crc32c-cryptoapi.ko).
	{"crc32c_generic", "crc32c", "crc32c_cryptoapi"},
}

// maxModuleSize bounds a decompressed module (the largest in a virt kernel
// is a few MiB).
const maxModuleSize = 64 << 20

// moduleName is kmod's name for a module path: the base name without
// ".ko" and a compression suffix, with '-' read as '_'.
func moduleName(p string) string {
	base := path.Base(p)
	for _, ext := range []string{".gz", ".xz", ".zst"} {
		base = strings.TrimSuffix(base, ext)
	}
	return strings.ReplaceAll(strings.TrimSuffix(base, ".ko"), "-", "_")
}

// ResolveModules returns the modules op-guest loads, as their modules.dep
// paths, in load order: every module after its dependencies, each once. A
// wanted name listed in modules.builtin is satisfied and emitted nowhere. A
// group with no name in modules.dep or modules.builtin is an error naming
// the group.
func ResolveModules(dep, builtin []byte, want [][]string) ([]string, error) {
	deps, byName, err := parseModulesDep(dep)
	if err != nil {
		return nil, err
	}
	r := &moduleResolver{deps: deps, byName: byName, builtins: parseModulesBuiltin(builtin), state: map[string]int{}}
	for _, group := range want {
		satisfied, err := r.satisfy(group)
		if err != nil {
			return nil, err
		}
		if !satisfied {
			return nil, fmt.Errorf("kernel module %s is neither in modules.dep nor in modules.builtin", strings.Join(group, " | "))
		}
	}
	return r.order, nil
}

// parseModulesBuiltin is the set of module names modules.builtin lists.
func parseModulesBuiltin(builtin []byte) map[string]bool {
	builtins := map[string]bool{}
	for _, line := range strings.Split(string(builtin), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			builtins[moduleName(line)] = true
		}
	}
	return builtins
}

// Visit states of a module path in moduleResolver.state.
const (
	moduleVisiting = 1
	moduleDone     = 2
)

// moduleResolver collects the load order of ResolveModules.
type moduleResolver struct {
	deps     map[string][]string // modules.dep: path → dependency paths
	byName   map[string]string   // module name → modules.dep path
	builtins map[string]bool     // names in modules.builtin
	state    map[string]int      // path → moduleVisiting | moduleDone
	order    []string            // paths in load order
}

// satisfy resolves the first name of group that is built in (nothing to
// load) or in modules.dep (loaded after its dependencies); false when no
// name of group is either.
func (r *moduleResolver) satisfy(group []string) (bool, error) {
	for _, name := range group {
		n := strings.ReplaceAll(name, "-", "_")
		if r.builtins[n] {
			return true, nil
		}
		if p, ok := r.byName[n]; ok {
			return true, r.visit(p)
		}
	}
	return false, nil
}

// visit appends p to the order after its dependencies, each once; a cycle
// or a dependency without a line of its own is an error.
func (r *moduleResolver) visit(p string) error {
	switch r.state[p] {
	case moduleDone:
		return nil
	case moduleVisiting:
		return fmt.Errorf("modules.dep: dependency cycle at %s", p)
	}
	ds, ok := r.deps[p]
	if !ok {
		return fmt.Errorf("modules.dep: %s is a dependency but has no line of its own", p)
	}
	r.state[p] = moduleVisiting
	for _, d := range ds {
		if err := r.visit(d); err != nil {
			return err
		}
	}
	r.state[p] = moduleDone
	r.order = append(r.order, p)
	return nil
}

// parseModulesDep parses "path: dep dep ..." lines into path → deps and
// module name → path.
func parseModulesDep(dep []byte) (map[string][]string, map[string]string, error) {
	deps := map[string][]string{}
	byName := map[string]string{}
	sc := bufio.NewScanner(bytes.NewReader(dep))
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		p, rest, ok := strings.Cut(line, ":")
		if !ok || strings.TrimSpace(p) == "" {
			return nil, nil, fmt.Errorf("modules.dep: malformed line %q", line)
		}
		p = strings.TrimSpace(p)
		deps[p] = strings.Fields(rest)
		byName[moduleName(p)] = p
	}
	if err := sc.Err(); err != nil {
		return nil, nil, fmt.Errorf("modules.dep: %w", err)
	}
	return deps, byName, nil
}

// DecompressModule returns the uncompressed module and its path with the
// compression suffix dropped ("x.ko.gz" → "x.ko"). op-guest loads plain
// .ko files, so the guest kernel needs no CONFIG_MODULE_DECOMPRESS.
func DecompressModule(p string, data []byte) (string, []byte, error) {
	var (
		r   io.Reader
		dec *zstd.Decoder
		err error
	)
	switch {
	case strings.HasSuffix(p, ".ko"):
		return p, data, nil
	case strings.HasSuffix(p, ".ko.gz"):
		r, err = gzip.NewReader(bytes.NewReader(data))
	case strings.HasSuffix(p, ".ko.zst"):
		dec, err = zstd.NewReader(bytes.NewReader(data))
		if err == nil {
			defer dec.Close()
			r = dec
		}
	default:
		return "", nil, fmt.Errorf("module %s: unsupported compression", p)
	}
	if err != nil {
		return "", nil, fmt.Errorf("module %s: %w", p, err)
	}
	ko, err := io.ReadAll(io.LimitReader(r, maxModuleSize+1))
	if err != nil {
		return "", nil, fmt.Errorf("module %s: %w", p, err)
	}
	if len(ko) > maxModuleSize {
		return "", nil, fmt.Errorf("module %s: larger than %d bytes", p, maxModuleSize)
	}
	return p[:strings.LastIndex(p, ".ko")+len(".ko")], ko, nil
}
