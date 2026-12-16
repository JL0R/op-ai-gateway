// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import "testing"

// TestParseReleaseAsset covers the naming patterns of a llama.cpp release
// (b13335): every OS, architecture and variant family it ships, the shared
// CUDA runtime, and the assets the parser cannot place.
func TestParseReleaseAsset(t *testing.T) {
	const repo, tag = "ggml-org/llama.cpp", "b13335"
	llama := func(variant, platform string) AssetGuess {
		return AssetGuess{Name: "llama", Version: "b13335", Variant: variant, Platform: platform, Complete: platform != ""}
	}
	cudart := func(cuda, platform string) AssetGuess {
		return AssetGuess{Name: "cudart-llama", Version: cuda, Variant: "cuda-" + cuda, Platform: platform, Shared: true, Complete: platform != ""}
	}
	incomplete := func(variant, platform string) AssetGuess {
		g := llama(variant, platform)
		g.Complete = false
		return g
	}
	cases := map[string]AssetGuess{
		// The brief's examples.
		"llama-b13335-bin-win-cuda-12.4-x64.zip":       llama("cuda-12.4", "windows-x86_64"),
		"llama-b13335-bin-ubuntu-rocm-10.0-x64.tar.gz": llama("rocm-10.0", "linux-x86_64"),
		"llama-b13335-bin-ubuntu-vulkan-arm64.tar.gz":  llama("vulkan", "linux-aarch64"),
		"cudart-llama-bin-win-cuda-12.4-x64.zip":       cudart("12.4", "windows-x86_64"),
		"llama-b13335-ui.tar.gz":                       incomplete("", ""),
		// Windows x64.
		"llama-b13335-bin-win-cpu-x64.zip":        llama("cpu", "windows-x86_64"),
		"llama-b13335-bin-win-cuda-13.1-x64.zip":  llama("cuda-13.1", "windows-x86_64"),
		"llama-b13335-bin-win-vulkan-x64.zip":     llama("vulkan", "windows-x86_64"),
		"llama-b13335-bin-win-hip-radeon-x64.zip": llama("hip-radeon", "windows-x86_64"),
		"llama-b13335-bin-win-sycl-x64.zip":       llama("sycl", "windows-x86_64"),
		// Windows arm64: no such platform in the vocabulary.
		"llama-b13335-bin-win-cpu-arm64.zip":           incomplete("cpu", ""),
		"llama-b13335-bin-win-opencl-adreno-arm64.zip": incomplete("opencl-adreno", ""),
		// Ubuntu x64 and arm64.
		"llama-b13335-bin-ubuntu-x64.tar.gz":          llama("", "linux-x86_64"),
		"llama-b13335-bin-ubuntu-cpu-x64.tar.gz":      llama("cpu", "linux-x86_64"),
		"llama-b13335-bin-ubuntu-vulkan-x64.tar.gz":   llama("vulkan", "linux-x86_64"),
		"llama-b13335-bin-ubuntu-rocm-7.1-x64.tar.gz": llama("rocm-7.1", "linux-x86_64"),
		"llama-b13335-bin-ubuntu-arm64.tar.gz":        llama("", "linux-aarch64"),
		"llama-b13335-bin-ubuntu-cpu-arm64.tar.gz":    llama("cpu", "linux-aarch64"),
		"llama-b13335-bin-linux-cpu-x64.zip":          llama("cpu", "linux-x86_64"),
		// macOS: arm64 maps, x64 has no platform in the vocabulary.
		"llama-b13335-bin-macos-arm64.tar.gz": llama("", "darwin-arm64"),
		"llama-b13335-bin-macos-x64.tar.gz":   incomplete("", ""),
		// Assets the parser cannot place.
		"llama-b13335-xcframework.zip":            incomplete("", ""),
		"llama-b13335-bin-android-arm64.tar.gz":   incomplete("", ""),
		"llama-b13335-bin-openeuler-cann-x86.zip": incomplete("cann", ""),
		// The CUDA runtime of both CUDA lines.
		"cudart-llama-bin-win-cuda-13.1-x64.zip": cudart("13.1", "windows-x86_64"),
		// Not an archive the agent imports: name and version from the tag.
		"llama-b13335-bin-win-cuda-12.4-x64.7z": {Name: "llama", Version: "b13335"},
		"SHA256SUMS":                            {Name: "llama", Version: "b13335"},
	}
	for name, want := range cases {
		if got := ParseReleaseAsset(repo, tag, name); got != want {
			t.Errorf("ParseReleaseAsset(%q) = %+v, want %+v", name, got, want)
		}
	}
}

func TestParseReleaseAssetOtherRepositories(t *testing.T) {
	cases := []struct {
		repo, tag, asset string
		want             AssetGuess
	}{
		{"acme/tool", "v1.2.3", "tool-linux-amd64.tar.gz", AssetGuess{Name: "tool", Version: "v1.2.3"}},
		// A tag that is no safe segment and a repository name with a
		// trailing dot leave the fields to the operator.
		{"acme/tool.", "release/1", "tool.zip", AssetGuess{}},
		// Another llama.cpp fork is parsed by its name.
		{"someone/llama.cpp", "b1", "llama-b1-bin-win-cpu-x64.zip", AssetGuess{Name: "llama", Version: "b1", Variant: "cpu", Platform: "windows-x86_64", Complete: true}},
	}
	for _, c := range cases {
		if got := ParseReleaseAsset(c.repo, c.tag, c.asset); got != c.want {
			t.Errorf("ParseReleaseAsset(%q, %q, %q) = %+v, want %+v", c.repo, c.tag, c.asset, got, c.want)
		}
	}
}
