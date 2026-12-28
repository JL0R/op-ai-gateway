// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package vmguest

import (
	"bufio"
	"fmt"
	"io"
	"path"
	"sort"
	"strings"
)

// File type bits of a cpio mode (the same as st_mode).
const (
	modeTypeMask = 0o170000
	modeDir      = 0o040000
	modeRegular  = 0o100000
	modeCharDev  = 0o020000
)

const cpioTrailer = "TRAILER!!!"

// CPIOEntry is one initramfs member. Mode carries the file type bits
// (0o100000 regular, 0o040000 directory, 0o020000 character device) and the
// permissions; Data is a regular file's content; RDevMajor and RDevMinor are
// a device node's numbers. Name is relative ("init", "lib/modules/x.ko").
type CPIOEntry struct {
	Name                 string
	Mode                 uint32
	Data                 []byte
	RDevMajor, RDevMinor uint32
}

// WriteNewc writes entries as a newc ("070701") cpio archive, the format the
// kernel unpacks as an initramfs. The output depends on nothing but the
// entries: they are sorted by name (a directory before its contents), inode
// numbers count up from 1, and mtime, uid and gid are 0. Names must be
// clean, relative and unique; parent directories are the caller's.
func WriteNewc(w io.Writer, entries []CPIOEntry) error {
	sorted := append([]CPIOEntry(nil), entries...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Name < sorted[j].Name })
	for i, e := range sorted {
		if err := checkCPIOEntry(e); err != nil {
			return err
		}
		if i > 0 && sorted[i-1].Name == e.Name {
			return fmt.Errorf("cpio: duplicate entry %q", e.Name)
		}
	}
	bw := bufio.NewWriter(w)
	n := 0
	for i, e := range sorted {
		nlink := uint32(1)
		if e.Mode&modeTypeMask == modeDir {
			nlink = 2
		}
		if err := writeNewcEntry(bw, &n, uint32(i+1), e, nlink); err != nil {
			return err
		}
	}
	if err := writeNewcEntry(bw, &n, 0, CPIOEntry{Name: cpioTrailer}, 1); err != nil {
		return err
	}
	return bw.Flush()
}

func checkCPIOEntry(e CPIOEntry) error {
	if e.Name == "" || e.Name == "." || e.Name == ".." || e.Name == cpioTrailer || path.IsAbs(e.Name) ||
		path.Clean(e.Name) != e.Name || strings.HasPrefix(e.Name, "../") {
		return fmt.Errorf("cpio: bad entry name %q", e.Name)
	}
	switch e.Mode & modeTypeMask {
	case modeRegular:
	case modeDir, modeCharDev:
		if len(e.Data) != 0 {
			return fmt.Errorf("cpio: %q: only a regular file carries data", e.Name)
		}
	default:
		return fmt.Errorf("cpio: %q: unsupported file type %o", e.Name, e.Mode&modeTypeMask)
	}
	if uint64(len(e.Data)) > 0xffffffff {
		return fmt.Errorf("cpio: %q: too large for newc", e.Name)
	}
	return nil
}

// writeNewcEntry writes one header and name, padded to 4 bytes, then the
// data, padded to 4 bytes; n is the running archive offset.
func writeNewcEntry(w *bufio.Writer, n *int, ino uint32, e CPIOEntry, nlink uint32) error {
	name := e.Name + "\x00"
	hdr := fmt.Sprintf("070701%08x%08x%08x%08x%08x%08x%08x%08x%08x%08x%08x%08x%08x",
		ino, e.Mode, 0, 0, nlink, 0, len(e.Data), 0, 0, e.RDevMajor, e.RDevMinor, len(name), 0)
	for _, part := range [][]byte{append([]byte(hdr), name...), e.Data} {
		m, err := w.Write(part)
		*n += m
		if err != nil {
			return err
		}
		if pad := (4 - *n%4) % 4; pad > 0 {
			m, err := w.Write(make([]byte, pad))
			*n += m
			if err != nil {
				return err
			}
		}
	}
	return nil
}
