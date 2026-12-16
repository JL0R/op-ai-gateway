// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package pkgfmt

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"slices"
	"time"
)

// Repack writes a copy of the archive src (zip or tar.gz, per format) to dst
// without the entries whose cleaned paths are in drop, and returns the
// listing of what it wrote. src is inspected first (DefaultLimits), so a
// hostile archive is refused before anything is written; the written archive
// is inspected afresh, so the returned listing (with every entry's SHA-256)
// is the verified description of dst. Kept entries keep their bytes, modes
// and order; zip entries are copied without recompression. Dropping a
// directory drops only its own entry. Both files are read and written from
// their start with ReadAt and Write; dst must be empty and is neither synced
// nor closed.
func Repack(src, dst *os.File, format string, drop map[string]bool) (Listing, error) {
	return RepackWithDescriptor(src, dst, format, drop, nil)
}

// RepackWithDescriptor is Repack that also writes descriptor (when not nil)
// as the archive's root op-package.json, in place of any descriptor src
// holds. The written archive's inspection checks it like any descriptor
// (ParseDescriptor, then CheckAgainst the written entries), so a descriptor
// the archive does not satisfy is an error.
func RepackWithDescriptor(src, dst *os.File, format string, drop map[string]bool, descriptor []byte) (Listing, error) {
	if _, err := InspectFile(src, format, DefaultLimits); err != nil {
		return Listing{}, err
	}
	st, err := src.Stat()
	if err != nil {
		return Listing{}, fmt.Errorf("pkgfmt: stat archive: %w", stripPath(err))
	}
	if descriptor != nil {
		drop = maps.Clone(drop)
		if drop == nil {
			drop = map[string]bool{}
		}
		drop[DescriptorName] = true
	}
	if format == FormatZip {
		err = repackZip(src, st.Size(), dst, drop, descriptor)
	} else {
		err = repackTarGz(io.NewSectionReader(src, 0, st.Size()), dst, drop, descriptor)
	}
	if err != nil {
		return Listing{}, fmt.Errorf("pkgfmt: repack archive: %w", stripPath(err))
	}
	return InspectFile(dst, format, DefaultLimits)
}

// LibraryDirs are the library directories of a shared package built from
// the files at the given archive paths: the distinct directories holding
// them, sorted (the package root is always on a dependant's library path, so
// it is not listed).
func LibraryDirs(files []string) []string {
	dirs := map[string]bool{}
	for _, f := range files {
		if d := path.Dir(f); d != "." {
			dirs[d] = true
		}
	}
	return slices.Sorted(maps.Keys(dirs))
}

// SharedDescriptor is the descriptor of a shared package built from the
// files at the given archive paths: the platform, and LibraryDirs as its
// library_dirs. A list the descriptor rules refuse (too many directories,
// a name library_dirs cannot hold) is an error, as is a missing platform.
func SharedDescriptor(platform string, files []string) ([]byte, error) {
	d := Descriptor{Platform: platform, LibraryDirs: LibraryDirs(files)}
	raw, err := json.Marshal(d)
	if err != nil {
		return nil, err
	}
	if _, err := ParseDescriptor(raw); err != nil {
		return nil, err
	}
	return raw, nil
}

// descriptorModTime is the modification time of a written descriptor: fixed,
// so the same repack writes the same bytes.
var descriptorModTime = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// keepEntry reports whether the raw entry name survives a repack: its
// cleaned path is not in drop. The archive root entry is dropped (the
// inspector skips it anyway).
func keepEntry(raw string, drop map[string]bool) (bool, error) {
	name, err := cleanName(raw)
	if err != nil {
		return false, err
	}
	return name != "" && !drop[name], nil
}

func repackZip(src io.ReaderAt, size int64, dst io.Writer, drop map[string]bool, descriptor []byte) error {
	zr, err := zip.NewReader(src, size)
	if err != nil {
		return err
	}
	zw := zip.NewWriter(dst)
	for _, f := range zr.File {
		keep, err := keepEntry(f.Name, drop)
		if err != nil {
			return err
		}
		if !keep {
			continue
		}
		if err := zw.Copy(f); err != nil {
			return err
		}
	}
	if descriptor != nil {
		w, err := zw.CreateHeader(&zip.FileHeader{Name: DescriptorName, Method: zip.Deflate, Modified: descriptorModTime})
		if err != nil {
			return err
		}
		if _, err := w.Write(descriptor); err != nil {
			return err
		}
	}
	return zw.Close()
}

func repackTarGz(src io.Reader, dst io.Writer, drop map[string]bool, descriptor []byte) error {
	gz, err := gzip.NewReader(src)
	if err != nil {
		return err
	}
	defer gz.Close()
	gz.Multistream(false)
	tr := tar.NewReader(gz)
	gw := gzip.NewWriter(dst)
	tw := tar.NewWriter(gw)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil && !errors.Is(err, tar.ErrInsecurePath) {
			return err
		}
		if err := copyTarEntry(tw, tr, hdr, drop); err != nil {
			return err
		}
	}
	if err := writeTarDescriptor(tw, descriptor); err != nil {
		return err
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return gw.Close()
}

// copyTarEntry writes one entry of tr to tw unless it is dropped or pax
// global metadata (which names no entry).
func copyTarEntry(tw *tar.Writer, tr *tar.Reader, hdr *tar.Header, drop map[string]bool) error {
	if hdr.Typeflag == tar.TypeXGlobalHeader {
		return nil
	}
	keep, err := keepEntry(hdr.Name, drop)
	if err != nil || !keep {
		return err
	}
	if err := tw.WriteHeader(hdr); err != nil {
		return err
	}
	if hdr.Typeflag != tar.TypeReg {
		return nil
	}
	_, err = io.Copy(tw, tr)
	return err
}

// writeTarDescriptor appends descriptor (when not nil) as a regular file
// op-package.json.
func writeTarDescriptor(tw *tar.Writer, descriptor []byte) error {
	if descriptor == nil {
		return nil
	}
	hdr := &tar.Header{Name: DescriptorName, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(descriptor)), ModTime: descriptorModTime, Format: tar.FormatPAX}
	if err := tw.WriteHeader(hdr); err != nil {
		return err
	}
	_, err := tw.Write(descriptor)
	return err
}
