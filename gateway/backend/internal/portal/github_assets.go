// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"op-ai-gateway/internal/routing"
	"strings"
)

// AssetGuess is what a GitHub release asset's name says about the package it
// becomes: the pre-filled name, version, variant and platform of the asset
// picker, whether it is a shared package, and Complete when name, version,
// variant and platform all resolved without operator input (only such an
// asset can be tracked). An empty field is one the operator fills in.
type AssetGuess struct {
	Name     string `json:"name"`
	Version  string `json:"version"`
	Variant  string `json:"variant"`
	Platform string `json:"platform"`
	Shared   bool   `json:"shared"`
	Complete bool   `json:"complete"`
}

// llamaRepoName is the repository name whose assets follow the llama.cpp
// naming (ggml-org/llama.cpp and its forks).
const llamaRepoName = "llama.cpp"

// Asset name parts of a llama.cpp release.
const (
	llamaPackageName  = "llama"
	cudartPackageName = "cudart-llama"
	llamaAssetPrefix  = "llama-"
	cudartAssetPrefix = "cudart-llama-bin-"
	llamaBinMarker    = "-bin-"
	cudaVariantPrefix = "cuda-"
)

// ParseReleaseAsset guesses the package of a release asset. A llama.cpp
// repository's assets follow two patterns:
//
//	llama-<build>-bin-<os>-<variant...>-<arch>.<zip|tar.gz>
//	cudart-llama-bin-<os>-<variant>-<arch>.zip
//
// The first is package llama at version <build>; the second is the shared
// package cudart-llama at the CUDA version of its variant (cuda-12.4 is
// version 12.4). The variant is the part between OS and architecture
// (empty when there is none). OS and architecture map to a platform by spec
// C3 (win, ubuntu or linux, macos; x64, arm64): a combination outside the
// vocabulary (Windows on arm64, macOS on x64, Android) leaves the platform
// empty and the guess incomplete, like any other llama.cpp asset (ui,
// xcframework), which keeps name llama and the build or tag as version. Any
// other repository's asset is named after the repository at the tag, the
// rest left to the operator.
func ParseReleaseAsset(repo, tag, assetName string) AssetGuess {
	_, name, _ := strings.Cut(repo, "/")
	if !strings.EqualFold(name, llamaRepoName) {
		return AssetGuess{Name: safeSegmentOrEmpty(name), Version: safeSegmentOrEmpty(tag)}
	}
	base, ok := trimArchiveExt(assetName)
	if !ok {
		return AssetGuess{Name: llamaPackageName, Version: safeSegmentOrEmpty(tag)}
	}
	if rest, ok := strings.CutPrefix(base, cudartAssetPrefix); ok {
		return parseCudartAsset(rest)
	}
	return parseLlamaAsset(base, tag)
}

// trimArchiveExt strips .zip or .tar.gz; ok is false for any other name.
func trimArchiveExt(name string) (string, bool) {
	for _, ext := range []string{".zip", ".tar.gz"} {
		if base, ok := strings.CutSuffix(name, ext); ok && base != "" {
			return base, true
		}
	}
	return "", false
}

// parseLlamaAsset parses llama-<build>-bin-<os>-<variant...>-<arch> (base
// without its extension); llama-<build>-<anything else> keeps the build as
// version and is incomplete.
func parseLlamaAsset(base, tag string) AssetGuess {
	g := AssetGuess{Name: llamaPackageName, Version: safeSegmentOrEmpty(tag)}
	rest, ok := strings.CutPrefix(base, llamaAssetPrefix)
	if !ok {
		return g
	}
	build, bin, isBin := strings.Cut(rest, llamaBinMarker)
	if !isBin {
		build, _, _ = strings.Cut(rest, "-")
	}
	if v := safeSegmentOrEmpty(build); v != "" {
		g.Version = v
	}
	if !isBin {
		return g
	}
	g.Variant, g.Platform = parseOSVariantArch(bin)
	g.Complete = g.Version != "" && g.Platform != "" && validAssetVariant(g.Variant)
	if !validAssetVariant(g.Variant) {
		g.Variant = ""
	}
	return g
}

// parseCudartAsset parses <os>-<variant>-<arch> of a CUDA runtime asset; the
// version is the CUDA version of a cuda-<x.y> variant.
func parseCudartAsset(rest string) AssetGuess {
	g := AssetGuess{Name: cudartPackageName, Shared: true}
	g.Variant, g.Platform = parseOSVariantArch(rest)
	if !validAssetVariant(g.Variant) {
		g.Variant = ""
	}
	if cuda, ok := strings.CutPrefix(g.Variant, cudaVariantPrefix); ok {
		g.Version = safeSegmentOrEmpty(cuda)
	}
	g.Complete = g.Version != "" && g.Variant != "" && g.Platform != ""
	return g
}

// parseOSVariantArch splits <os>-<variant...>-<arch> into the variant (the
// parts between, joined by "-") and the platform of OS and architecture.
func parseOSVariantArch(s string) (variant, platform string) {
	parts := strings.Split(s, "-")
	if len(parts) < 2 {
		return "", ""
	}
	os, arch := parts[0], parts[len(parts)-1]
	return strings.Join(parts[1:len(parts)-1], "-"), assetPlatform(os, arch)
}

// assetPlatform maps an asset's OS and architecture to the platform
// vocabulary (spec C3); anything outside it is "".
func assetPlatform(os, arch string) string {
	switch os {
	case "win":
		os = "windows"
	case "ubuntu", "linux":
		os = "linux"
	case "macos":
		os = "darwin"
	default:
		return ""
	}
	switch {
	case arch == "x64":
		arch = "x86_64"
	case arch == "arm64" && os == "linux":
		arch = "aarch64"
	case arch == "arm64" && os == "darwin":
	default:
		return ""
	}
	if p := os + "-" + arch; routing.ValidStoragePlatform(p) {
		return p
	}
	return ""
}

// validAssetVariant accepts an empty variant or one a package may carry.
func validAssetVariant(v string) bool {
	return validateStorageVariant(v) == nil
}

// safeSegmentOrEmpty is s when it is a safe name or version segment, else "".
func safeSegmentOrEmpty(s string) string {
	if routing.ValidStorageSegment(s) {
		return s
	}
	return ""
}
