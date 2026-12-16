// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"slices"
	"strings"
)

// maxStorageCompare bounds the packages of one compare request.
const maxStorageCompare = 16

// ErrStorageCompareInvalid is a compare request the rules refuse; the wrapped
// message names the reason (fewer than two packages, a duplicate, an unknown
// package or one of another server, mixed kinds, a package that is not ready).
var ErrStorageCompareInvalid = errors.New("storage.compare_invalid")

func storageCompareInvalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrStorageCompareInvalid, fmt.Sprintf(format, args...))
}

// storageArchiveEntry is one entry of a binary package's archive manifest
// (entries_json): a directory, or a file with its size and SHA-256.
type storageArchiveEntry struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
	Dir    bool   `json:"dir"`
}

// StorageCommonFileDTO is one content (by SHA-256) every compared package
// holds. Paths maps each package id to the path of that content in it: a model
// file's rel path, or an archive entry's path.
type StorageCommonFileDTO struct {
	SHA256 string            `json:"sha256"`
	Size   int64             `json:"size"`
	Paths  map[string]string `json:"paths"`
}

// StorageCompareDTO is the result of CompareStoragePackages: the contents all
// the packages share, ordered by their first package's path.
type StorageCompareDTO struct {
	Common []StorageCommonFileDTO `json:"common"`
}

// storageContent is one hashed file of a package: a model file or, for a
// binary, a file entry of the archive.
type storageContent struct {
	path   string
	size   int64
	sha256 string
}

// storageContents lists the hashed files of a ready package: a model's files,
// a binary's non-directory archive entries (their SHA-256 is in the stored
// manifest, so the archive is never opened). Entries without a hash (a package
// ingested before the manifest carried them) and an unreadable manifest are
// skipped: such a package simply shares nothing.
func storageContents(p routing.StoragePackage) []storageContent {
	var out []storageContent
	if p.Kind != routing.StorageKindBinary {
		for _, f := range p.Files {
			if f.SHA256 != "" {
				out = append(out, storageContent{f.RelPath, f.Size, f.SHA256})
			}
		}
		return out
	}
	var entries []storageArchiveEntry
	if p.EntriesJSON == "" || json.Unmarshal([]byte(p.EntriesJSON), &entries) != nil {
		return nil
	}
	for _, e := range entries {
		if !e.Dir && e.SHA256 != "" {
			out = append(out, storageContent{e.Path, e.Size, e.SHA256})
		}
	}
	return out
}

// pathsBySHA maps each hash of the package's contents to its smallest path.
func pathsBySHA(contents []storageContent) map[string]storageContent {
	out := make(map[string]storageContent, len(contents))
	for _, c := range contents {
		if cur, ok := out[c.sha256]; !ok || c.path < cur.path {
			out[c.sha256] = c
		}
	}
	return out
}

// CompareStoragePackages lists the contents (by SHA-256) that every one of the
// packages holds: model files for models, archive entries for binaries. It is
// a read, open to whoever may see the server's catalog. At least two distinct
// ready packages of that server and one kind are needed, else
// ErrStorageCompareInvalid.
func (s *Service) CompareStoragePackages(ctx context.Context, principal auth.Token, serverID string, packageIDs []string) (StorageCompareDTO, error) {
	srv, _, err := s.authorizeStorageCatalog(ctx, principal, serverID)
	if err != nil {
		return StorageCompareDTO{}, err
	}
	if len(packageIDs) < 2 || len(packageIDs) > maxStorageCompare {
		return StorageCompareDTO{}, storageCompareInvalid("compare between 2 and %d packages", maxStorageCompare)
	}
	if len(routing.CleanStorageDepIDs(packageIDs)) != len(packageIDs) {
		return StorageCompareDTO{}, storageCompareInvalid("a package is listed twice")
	}
	pkgs := make([]routing.StoragePackage, 0, len(packageIDs))
	for _, id := range packageIDs {
		p, err := s.routes.StoragePackage(ctx, id)
		if errors.Is(err, routing.ErrStoragePackageNotFound) {
			return StorageCompareDTO{}, storageCompareInvalid("the package does not exist")
		}
		if err != nil {
			return StorageCompareDTO{}, err
		}
		if err := checkStorageComparable(srv.ID, pkgs, p); err != nil {
			return StorageCompareDTO{}, err
		}
		pkgs = append(pkgs, p)
	}
	return StorageCompareDTO{Common: commonStorageContents(pkgs)}, nil
}

// checkStorageComparable refuses p when it is of another server, not ready, or
// of another kind than the packages taken so far.
func checkStorageComparable(serverID string, taken []routing.StoragePackage, p routing.StoragePackage) error {
	switch {
	case p.ServerID != serverID:
		return storageCompareInvalid("the package belongs to another storage server")
	case p.State != routing.StoragePackageReady:
		return storageCompareInvalid("the package is not ready")
	case len(taken) > 0 && taken[0].Kind != p.Kind:
		return storageCompareInvalid("the packages are of different kinds")
	}
	return nil
}

// commonStorageContents intersects the packages' contents by hash.
func commonStorageContents(pkgs []routing.StoragePackage) []StorageCommonFileDTO {
	per := make([]map[string]storageContent, len(pkgs))
	for i, p := range pkgs {
		per[i] = pathsBySHA(storageContents(p))
	}
	out := []StorageCommonFileDTO{}
	for sha, first := range per[0] {
		paths := map[string]string{pkgs[0].ID: first.path}
		for i := 1; i < len(pkgs); i++ {
			c, ok := per[i][sha]
			if !ok {
				paths = nil
				break
			}
			paths[pkgs[i].ID] = c.path
		}
		if paths != nil {
			out = append(out, StorageCommonFileDTO{SHA256: sha, Size: first.size, Paths: paths})
		}
	}
	slices.SortFunc(out, func(a, b StorageCommonFileDTO) int {
		if c := strings.Compare(a.Paths[pkgs[0].ID], b.Paths[pkgs[0].ID]); c != 0 {
			return c
		}
		return strings.Compare(a.SHA256, b.SHA256)
	})
	return out
}

// StorageSharedSuggestionDTO says a shared package already holds some of a
// package's contents: Files are the SHA-256 of those contents, sorted.
type StorageSharedSuggestionDTO struct {
	SharedID string   `json:"shared_id"`
	Files    []string `json:"files"`
}

// storageSharedSuggestions computes the suggestions of every package of one
// server from the catalog read already in memory: one index of the ready
// shared packages' content hashes, then a lookup per package, so the cost is
// linear in the catalog's files and no query is made per package. A package
// gets a suggestion for each shared package of its kind that holds at least one
// of its contents, is no dependency yet and could be one (same platform when
// both state one). A shared package gets none (it depends on nothing).
func storageSharedSuggestions(pkgs []routing.StoragePackage) map[string][]StorageSharedSuggestionDTO {
	index := map[string][]int{} // content hash -> indexes of the shared packages holding it
	for i, p := range pkgs {
		if !p.Shared || p.State != routing.StoragePackageReady {
			continue
		}
		for sha := range pathsBySHA(storageContents(p)) {
			index[sha] = append(index[sha], i)
		}
	}
	out := map[string][]StorageSharedSuggestionDTO{}
	if len(index) == 0 {
		return out
	}
	for _, p := range pkgs {
		if p.Shared || p.State != routing.StoragePackageReady {
			continue
		}
		if s := suggestionsFor(p, pkgs, index); len(s) > 0 {
			out[p.ID] = s
		}
	}
	return out
}

// suggestionsFor is the suggestions of one package against the shared index.
func suggestionsFor(p routing.StoragePackage, pkgs []routing.StoragePackage, index map[string][]int) []StorageSharedSuggestionDTO {
	held := map[int][]string{}
	for sha := range pathsBySHA(storageContents(p)) {
		for _, i := range index[sha] {
			if suggestsShared(p, pkgs[i]) {
				held[i] = append(held[i], sha)
			}
		}
	}
	out := make([]StorageSharedSuggestionDTO, 0, len(held))
	for i, shas := range held {
		slices.Sort(shas)
		out = append(out, StorageSharedSuggestionDTO{SharedID: pkgs[i].ID, Files: shas})
	}
	slices.SortFunc(out, func(a, b StorageSharedSuggestionDTO) int { return strings.Compare(a.SharedID, b.SharedID) })
	return out
}

// suggestsShared reports whether shared could become a dependency of p.
func suggestsShared(p, shared routing.StoragePackage) bool {
	return shared.ID != p.ID && shared.Kind == p.Kind && shared.ServerID == p.ServerID && !slices.Contains(p.Deps, shared.ID) &&
		(shared.Platform == "" || p.Platform == "" || shared.Platform == p.Platform)
}
