// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package storage

import (
	"context"
	"errors"
	"op-ai-server-agent/internal/pkgfmt"
	"op-ai-server-agent/internal/resumable"
	"op-ai-server-agent/internal/transfer"
	"strings"
)

// githubImportCodes are the error codes of a GitHub import.
var githubImportCodes = importCodes{
	download:     githubDownloadCodes,
	hashMismatch: errGitHubDigestMismatch,
	hashMsg:      "asset content does not match its github sha-256 digest",
}

// ghSource downloads one release asset of a repository.
type ghSource struct {
	c       *githubClient
	repo    string
	assetID int64
}

func (g ghSource) download(ctx context.Context, f transfer.HFFileSpec, dst *resumable.File, progress func(int64)) error {
	return g.c.download(ctx, g.repo, g.assetID, f.Size, dst, progress)
}

// newGitHubImportJob validates spec and restores or creates its staging
// (setupImport). The asset becomes a binary package with one file, its
// archive at the package's layout path; GitHub's digest is the file's
// expected SHA-256, so the download resumes and is verified like an LFS
// file, and the archive is inspected like an upload's before install.
func (s *Server) newGitHubImportJob(spec transfer.GitHubImport) *importJob {
	j := s.newImportJob(spec.JobID, ghSource{c: s.gh, repo: spec.Repo, assetID: spec.AssetID}, githubImportCodes)
	if f := s.validateGitHubImport(j, spec); f != nil {
		j.phase, j.errCode, j.errMsg = transfer.PhaseFailed, f.code, f.msg
		return j
	}
	s.setupImport(j)
	return j
}

// ghInvalid is a github.invalid_request failure.
func ghInvalid(msg string) *jobFailure { return &jobFailure{errGitHubInvalidRequest, msg} }

// validateGitHubImport checks the import and resolves its package, storage
// root, package directory, staging and single file into j. An asset without
// a digest is github.asset_no_digest: nothing unverifiable enters the
// catalog.
func (s *Server) validateGitHubImport(j *importJob, g transfer.GitHubImport) *jobFailure {
	if !j.validJob {
		return ghInvalid("invalid job id")
	}
	if f := checkGitHubAsset(g); f != nil {
		return f
	}
	format := ghArchiveFormat(g.AssetName)
	if format == "" {
		return ghInvalid("the asset is not a .zip or .tar.gz archive")
	}
	rel, f := ghArchiveRel(g, format)
	if f != nil {
		return f
	}
	rootName, pkgDir, err := packageDir(pkgfmt.KindBinary, "", g.Name, g.Version, g.Variant)
	if err != nil {
		return ghInvalid("invalid package coordinates")
	}
	root, dir := s.rootFor(rootName)
	if root == nil {
		return &jobFailure{errDirNotConfigured, "no storage directory is configured for this package kind"}
	}
	j.root, j.rootDir, j.pkgDir = root, dir, pkgDir
	j.staging = stagingDirName + "/" + j.jobID
	j.pkg = transfer.PackageSpec{
		ID: g.PackageID, Kind: pkgfmt.KindBinary, Name: g.Name, Version: g.Version, Variant: g.Variant,
		Platform: g.Platform, ArchiveFormat: format, Shared: g.Shared,
		Files: []transfer.FileSpec{{RelPath: rel, Size: g.Size}},
	}
	j.files = []*importFile{{
		spec:   transfer.HFFileSpec{Path: g.AssetName, RelPath: rel, Size: g.Size, LFSSHA256: g.SHA256},
		staged: j.staging + "/files/0",
	}}
	return nil
}

// checkGitHubAsset checks the import's package id, repository, tag and
// asset fields.
func checkGitHubAsset(g transfer.GitHubImport) *jobFailure {
	switch {
	case !validID(g.PackageID):
		return ghInvalid("invalid package id")
	case !validGitHubRepo(g.Repo):
		return ghInvalid("invalid repository")
	case !validGitHubText(g.Tag):
		return ghInvalid("invalid release tag")
	case g.AssetID <= 0 || !validGitHubAssetName(g.AssetName):
		return ghInvalid("invalid asset")
	case g.Size <= 0 || g.Size > maxUploadFileSize:
		return ghInvalid("invalid asset size")
	case g.SHA256 == "":
		return &jobFailure{errGitHubAssetNoDigest, "the asset has no sha-256 digest on github"}
	case !pkgfmt.ValidSHA256(g.SHA256):
		return ghInvalid("invalid asset sha-256")
	}
	return nil
}

// ghArchiveFormat is the archive format an asset name ends in, "" for
// anything else.
func ghArchiveFormat(name string) string {
	for _, format := range []string{pkgfmt.FormatZip, pkgfmt.FormatTarGz} {
		if ext := pkgfmt.ArchiveExt(format); strings.HasSuffix(name, ext) && len(name) > len(ext) {
			return format
		}
	}
	return ""
}

// ghArchiveRel is the archive's rel_path below the package directory
// (binaries/<name>): <version><ext>, or
// <version>/<platform|_>/<variant|_><ext>.
func ghArchiveRel(g transfer.GitHubImport, format string) (string, *jobFailure) {
	if g.Platform != "" && !pkgfmt.ValidPlatform(g.Platform) {
		return "", ghInvalid("invalid platform")
	}
	full, err := archiveRel(g.Name, g.Version, g.Variant, g.Platform, pkgfmt.ArchiveExt(format))
	if err != nil {
		return "", ghInvalid("invalid package coordinates")
	}
	rel := strings.TrimPrefix(full, rootBinaries+"/"+g.Name+"/")
	if !validBinaryArchiveRel(g.Version, format, rel) {
		return "", ghInvalid("invalid package coordinates")
	}
	return rel, nil
}

// ghList is one GitHub list request.
type ghList = listJob[transfer.GitHubList, transfer.GitHubListResult]

// runGitHubList lists one repository's releases, bounded for the report.
func (s *Server) runGitHubList(ctx context.Context, req transfer.GitHubList) transfer.GitHubListResult {
	res := transfer.GitHubListResult{ID: req.ID}
	rels, err := s.gh.ListReleases(ctx, req.Repo, ghListReleases)
	if err != nil {
		var fe *fetchError
		if !errors.As(err, &fe) {
			res.ErrorCode, res.ErrorMessage = errGitHubUnavailable, "github could not be listed"
			return res
		}
		res.ErrorCode, res.ErrorMessage = fe.code, fe.msg
		if !fe.resetAt.IsZero() {
			reset := fe.resetAt.UTC()
			res.RateLimitReset = &reset
		}
		return res
	}
	res.Releases = make([]transfer.GitHubRelease, 0, len(rels))
	for _, r := range rels {
		tr := transfer.GitHubRelease{Tag: r.Tag, PublishedAt: r.PublishedAt, Prerelease: r.Prerelease, AssetsTruncated: r.AssetsTruncated, Assets: make([]transfer.GitHubAsset, 0, len(r.Assets))}
		for _, a := range r.Assets {
			tr.Assets = append(tr.Assets, transfer.GitHubAsset{ID: a.ID, Name: a.Name, Size: a.Size, SHA256: a.SHA256})
		}
		res.Releases = append(res.Releases, tr)
	}
	return transfer.BoundGitHubListResult(res)
}

// applyGitHubListsLocked applies the document's GitHub list requests.
// Called with s.mu held.
func (s *Server) applyGitHubListsLocked(reqs []transfer.GitHubList) {
	applyListsLocked(s, s.ghLists, reqs, func(r transfer.GitHubList) string { return r.ID }, s.runGitHubList)
}

// boundGitHubListReport keeps the finished GitHub list results of one report
// within transfer.MaxGitHubListReportBytes, in order; a result that does not
// fit waits for a later report (the first always goes).
func boundGitHubListReport(list []transfer.GitHubListResult) []transfer.GitHubListResult {
	out := make([]transfer.GitHubListResult, 0, len(list))
	left := transfer.MaxGitHubListReportBytes
	for i, r := range list {
		n := transfer.EncodedLen(r)
		if i > 0 && n > left {
			continue
		}
		left -= n
		out = append(out, r)
	}
	return out
}
