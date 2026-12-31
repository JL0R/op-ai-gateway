// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package storage

import (
	"errors"
	"op-ai-server-agent/internal/pkgfmt"
	"path"
	"strings"
)

// Storage roots a package can live in.
const (
	rootBinaries = "binaries"
	rootModels   = "models"
)

const (
	stagingDirName = ".staging"
	catalogDirName = ".catalog"
	// blobsDirName is the content store (blobStore). A package segment never
	// starts with a dot (pkgfmt.ValidSegment), so it cannot collide with a
	// package path.
	blobsDirName = ".blobs"
	// imagesDirName holds the image packages of the binaries root
	// (.images/<name>/<version>). A binary's name never starts with a dot,
	// so no binary package path collides with it.
	imagesDirName = ".images"
)

// ValidID reports whether id is a gateway-minted package or job id:
// ^[a-z0-9][a-z0-9_-]{0,63}$ (e.g. spk_<32 hex>, sjb_<32 hex>). It is the one
// validator for manifest file names, staging directory names and job ids;
// anything that creates staging must refuse every other id, or that directory
// could never be swept.
func ValidID(id string) bool { return validID(id) }

func validID(id string) bool {
	if id == "" || len(id) > 64 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
		case i > 0 && (c == '_' || c == '-'):
		default:
			return false
		}
	}
	return true
}

var errUnsafePackage = errors.New("storage: unsafe package coordinates")

// packageDir computes where a package lives from validated segments only; it
// never accepts a path from a document. A model is
// <models>/<category>/<name>[/<version>[/<variant>]] (a variant needs a
// version), so its directory is the part after the root and its files are the
// manifest rel_paths below it. A binary's directory is "<name>" in
// <binaries>; the archive's place below it is archiveRel. An image (no
// category, no variant) is the OCI layout directory
// <binaries>/.images/<name>/<version>. The returned rel is slash-separated
// and relative to the root.
func packageDir(kind, category, name, version, variant string) (root, rel string, err error) {
	if !pkgfmt.ValidSegment(name) || (variant != "" && !pkgfmt.ValidVariant(variant)) {
		return "", "", errUnsafePackage
	}
	switch kind {
	case pkgfmt.KindBinary:
		if !pkgfmt.ValidSegment(version) {
			return "", "", errUnsafePackage
		}
		return rootBinaries, name, nil
	case pkgfmt.KindModel:
		if !pkgfmt.ValidCategory(category) || (version != "" && !pkgfmt.ValidSegment(version)) || (version == "" && variant != "") {
			return "", "", errUnsafePackage
		}
		return rootModels, path.Join(category, name, version, variant), nil
	case pkgfmt.KindImage:
		if category != "" || variant != "" || !pkgfmt.ValidSegment(version) {
			return "", "", errUnsafePackage
		}
		return rootBinaries, path.Join(imagesDirName, name, version), nil
	}
	return "", "", errUnsafePackage
}

// archiveRel is the storage-root-relative path of a binary archive. A package
// with neither variant nor platform keeps the legacy
// binaries/<name>/<version><ext>; any other lives at
// binaries/<name>/<version>/<platform|_>/<variant|_><ext>, where "_" stands
// for an empty platform or variant.
func archiveRel(name, version, variant, platform, ext string) (string, error) {
	if ext == "" || !pkgfmt.ValidSegment(name) || !pkgfmt.ValidSegment(version) ||
		(variant != "" && !pkgfmt.ValidVariant(variant)) || (platform != "" && !pkgfmt.ValidPlatform(platform)) {
		return "", errUnsafePackage
	}
	if variant == "" && platform == "" {
		return path.Join(rootBinaries, name, version+ext), nil
	}
	return path.Join(rootBinaries, name, version, orEmptySegment(platform), orEmptySegment(variant)+ext), nil
}

func orEmptySegment(s string) string {
	if s == "" {
		return pkgfmt.EmptySegment
	}
	return s
}

// validBinaryArchiveRel reports whether rel, a binary manifest's or upload's
// single file path below <binaries>/<name>, has the shape of an archive of the
// given version and format: <version><ext>, or
// <version>/<platform|_>/<variant|_><ext> (not both "_": that is the legacy
// form). The recorded rel_path is the truth for a package; the catalog key's
// platform may differ from it (a descriptor overrides the platform after the
// upload without moving the file), so the shape is checked, not the key.
func validBinaryArchiveRel(version, format, rel string) bool {
	ext := pkgfmt.ArchiveExt(format)
	if ext == "" || !pkgfmt.ValidSegment(version) {
		return false
	}
	if rel == version+ext {
		return true
	}
	segs := strings.Split(rel, "/")
	if len(segs) != 3 || segs[0] != version || !strings.HasSuffix(segs[2], ext) {
		return false
	}
	plat, variant := segs[1], strings.TrimSuffix(segs[2], ext)
	if plat == pkgfmt.EmptySegment && variant == pkgfmt.EmptySegment {
		return false
	}
	return (plat == pkgfmt.EmptySegment || pkgfmt.ValidPlatform(plat)) &&
		(variant == pkgfmt.EmptySegment || pkgfmt.ValidVariant(variant))
}

// pathsNest reports whether one of two slash-separated paths lies strictly
// inside the other. It compares whole segments (chat/qwen and chat/qwen2 do
// not nest); equal paths are a key collision, not nesting.
func pathsNest(a, b string) bool {
	return strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}
