// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package pkgfmt

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
)

// DescriptorName is the package descriptor's file name at the archive root.
const DescriptorName = "op-package.json"

const (
	maxDescriptorBytes = 64 << 10
	maxEntrypoints     = 16
	maxLibraryDirs     = 16
)

// CodeDescriptorInvalid refuses a malformed or inconsistent op-package.json.
const CodeDescriptorInvalid = "archive.descriptor_invalid"

// Descriptor is the content of op-package.json.
type Descriptor struct {
	Platform      string   `json:"platform"`
	InstallScript string   `json:"install_script,omitempty"`
	Entrypoints   []string `json:"entrypoints,omitempty"`
	Network       bool     `json:"network,omitempty"`
	// LibraryDirs are directories below the package root (each a
	// ValidRelPath, at most maxLibraryDirs, distinct) that hold shared
	// libraries. Only a shared package's list is read: a dependant starts
	// with the shared package's root and these directories on its library
	// search path (PATH, LD_LIBRARY_PATH or DYLD_LIBRARY_PATH).
	LibraryDirs []string `json:"library_dirs,omitempty"`
}

func descriptorErr(detail string) error {
	return archiveErr(CodeDescriptorInvalid, DescriptorName, detail)
}

// ParseDescriptor decodes and checks the shape of a descriptor: size, known
// fields only, platform, path syntax and entry point count. Rules that need
// the archive's entries live in CheckAgainst.
func ParseDescriptor(b []byte) (Descriptor, error) {
	if len(b) > maxDescriptorBytes {
		return Descriptor{}, descriptorErr("descriptor too large")
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var d Descriptor
	if err := dec.Decode(&d); err != nil {
		return Descriptor{}, descriptorErr("not a valid descriptor object")
	}
	if _, err := dec.Token(); err != io.EOF {
		return Descriptor{}, descriptorErr("trailing data after the descriptor")
	}
	switch {
	case d.Platform == "":
		return Descriptor{}, descriptorErr("platform is required")
	case !ValidPlatform(d.Platform):
		return Descriptor{}, descriptorErr("unknown platform")
	}
	if err := checkScriptAndEntrypoints(d); err != nil {
		return Descriptor{}, err
	}
	if err := checkLibraryDirs(d.LibraryDirs); err != nil {
		return Descriptor{}, err
	}
	return d, nil
}

// checkScriptAndEntrypoints checks the shape of install_script and
// entrypoints: a script (never on windows) and every entry point must be a
// valid descriptor path, at most maxEntrypoints entry points, and a script
// needs at least one.
func checkScriptAndEntrypoints(d Descriptor) error {
	if d.InstallScript != "" {
		if d.Platform == PlatformWindowsX8664 {
			return descriptorErr("install_script is not supported on windows")
		}
		if !validDescriptorPath(d.InstallScript) {
			return descriptorErr("install_script is not a valid relative path")
		}
	}
	if len(d.Entrypoints) > maxEntrypoints {
		return descriptorErr("too many entrypoints")
	}
	if len(d.Entrypoints) == 0 && d.InstallScript != "" {
		return descriptorErr("an install_script needs at least one entrypoint")
	}
	for _, e := range d.Entrypoints {
		if !validDescriptorPath(e) {
			return descriptorErr("entrypoint is not a valid relative path")
		}
	}
	return nil
}

// checkLibraryDirs checks the shape of library_dirs: at most
// maxLibraryDirs distinct ValidRelPath entries (no dot segment, no
// separator character of any library path list).
func checkLibraryDirs(dirs []string) error {
	if len(dirs) > maxLibraryDirs {
		return descriptorErr("too many library_dirs")
	}
	seen := make(map[string]struct{}, len(dirs))
	for _, d := range dirs {
		if !ValidRelPath(d) {
			return descriptorErr("library_dirs entry is not a valid relative path")
		}
		if _, dup := seen[d]; dup {
			return descriptorErr("library_dirs lists a directory twice")
		}
		seen[d] = struct{}{}
	}
	return nil
}

// ValidDescriptorPath reports whether p is acceptable as a descriptor's
// install_script or entry point: a clean archive entry name without a
// backslash (the WSL helper re-checks its --script and --entrypoint values
// with it).
func ValidDescriptorPath(p string) bool { return validDescriptorPath(p) }

// validDescriptorPath applies the archive name rules plus: relative, already
// clean (no empty or dot segment, no trailing slash), no backslash.
func validDescriptorPath(p string) bool {
	if p == "" || strings.ContainsRune(p, '\\') {
		return false
	}
	c, err := cleanName(p)
	return err == nil && c == p
}

// CheckAgainst checks the descriptor against the archive's entries: the
// install script must be a regular file; without a script every entry point
// must be an executable file (for windows, a .exe file counts as executable)
// and every library dir a directory of the archive (an explicit directory
// entry or the parent of an entry). A script may create its library dirs.
func (d Descriptor) CheckAgainst(entries []Entry) error {
	byPath := make(map[string]Entry, len(entries))
	for _, e := range entries {
		byPath[e.Path] = e
	}
	if d.InstallScript != "" {
		if e, ok := byPath[d.InstallScript]; !ok || e.Dir {
			return descriptorErr("install_script is not a file of the archive")
		}
		return nil
	}
	for _, p := range d.Entrypoints {
		if e, ok := byPath[p]; !ok || e.Dir || !(e.Executable || (d.Platform == PlatformWindowsX8664 && HasExeSuffix(e.Path))) {
			return descriptorErr("entrypoint is not an executable file of the archive")
		}
	}
	for _, dir := range d.LibraryDirs {
		if !archiveHasDir(entries, byPath, dir) {
			return descriptorErr("library_dirs entry is not a directory of the archive")
		}
	}
	return nil
}

// archiveHasDir reports whether dir is a directory of the archive: an
// explicit directory entry, or a prefix of an entry's path.
func archiveHasDir(entries []Entry, byPath map[string]Entry, dir string) bool {
	if e, ok := byPath[dir]; ok {
		return e.Dir
	}
	prefix := dir + "/"
	for _, e := range entries {
		if strings.HasPrefix(e.Path, prefix) {
			return true
		}
	}
	return false
}

// HostPlatform maps GOOS/GOARCH to a descriptor platform, "" when unknown.
func HostPlatform(goos, goarch string) string {
	switch goos + "/" + goarch {
	case "linux/amd64":
		return PlatformLinuxX8664
	case "linux/arm64":
		return PlatformLinuxAarch64
	case "darwin/arm64":
		return PlatformDarwinArm64
	case "windows/amd64":
		return PlatformWindowsX8664
	}
	return ""
}

// capBuffer keeps at most max bytes and silently drops the rest.
type capBuffer struct {
	b   []byte
	max int
}

func (c *capBuffer) Write(p []byte) (int, error) {
	if room := c.max - len(c.b); room > 0 {
		c.b = append(c.b, p[:min(room, len(p))]...)
	}
	return len(p), nil
}
