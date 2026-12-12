// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package conda is the mirror adapter for conda channels (micromamba,
// conda). A source serves its one channel below the channel's name,
// "/<source>/<channel>/<subdir>/<file>", so a .condarc can map the channel
// name onto the forwarder whatever the source is called; the channel
// segment is stripped for the upstream request ("<base_url><subdir>/<file>")
// and kept in the store key. Repodata and channeldata.json pass byte for
// byte (no rewrite: a channel whose repodata names an info.base_url is not
// supported, and warned about once per source). A package file is verified
// against the sha256 the held repodata of its subdir lists, through a
// bounded in-memory index of (name hash, sum) pairs; what the repodata does
// not list is a plain 404 without asking the upstream. Sharded repodata,
// .jlap patches and labels are not served, so clients fall back to the
// whole repodata.
package conda

import (
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"op-ai-server-agent/internal/mirror"
	"op-ai-server-agent/internal/mirror/clientcfg"
	"op-ai-server-agent/internal/sample"
	"regexp"
	"slices"
	"strings"
	"time"
)

const (
	// BaseURLField and ChannelField are the source's config fields: the
	// channel's upstream URL and the channel name it is served below.
	BaseURLField = "base_url"
	ChannelField = "channel"
	// TargetSubdir, TargetPython, TargetCUDA and TargetGlibc are the
	// profile's target fields: the conda subdir a prefill resolves for and
	// the virtual packages it assumes.
	TargetSubdir = "conda_subdir"
	TargetPython = "python_version"
	TargetCUDA   = "conda_cuda"
	TargetGlibc  = "conda_glibc"
	// DefaultSubdir is the target subdir when the target names none.
	DefaultSubdir = "linux-64"
)

const (
	// repodataTTL is how long a stored repodata answers without a refresh
	// (and the max-age clients are told).
	repodataTTL = 20 * time.Minute
	// channeldataTTL is that of channeldata.json.
	channeldataTTL = time.Hour
	// maxIndexEntries bounds the (name hash, sum) pairs of all indexes an
	// adapter keeps (40 bytes each).
	maxIndexEntries = 3000000
)

// The descriptor's patterns (the gateway matches them whole). The python
// pattern is pypi's, byte for byte: the gateway checks a target field two
// types share against both descriptors.
const (
	channelPattern = "[a-z0-9][a-z0-9._-]{0,62}"
	pythonPattern  = `^3\.[0-9]{1,2}$`
	cudaPattern    = `[0-9]{1,2}(\.[0-9]{1,2})?`
	glibcPattern   = `2\.[0-9]{1,2}`

	maxSubdirLen   = 32
	maxFilenameLen = 255
	maxSpecLen     = 256
)

var (
	subdirs = []string{"linux-64", "linux-aarch64", "linux-ppc64le"}

	pythonRe   = wholeRe(pythonPattern)
	cudaRe     = wholeRe(cudaPattern)
	glibcRe    = wholeRe(glibcPattern)
	subdirRe   = regexp.MustCompile(`^(noarch|[a-z0-9]+-[a-z0-9_]+)$`)
	filenameRe = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._+-]*\.(conda|tar\.bz2)$`)
	// specRe: a name, then optionally a version part (after spaces, or
	// starting with an operator) and one space-separated build. Its classes
	// hold no ':', '/', '[' or ']', so neither a channel prefix ("::"), a
	// bracket selector, a path nor a URL can pass.
	specRe = regexp.MustCompile(`^[a-z0-9_][a-z0-9_.-]{0,127}` +
		`(( +[A-Za-z0-9.*+_!,|<>=~-]{1,128}|[<>=!~][A-Za-z0-9.*+_!,|<>=~-]{0,127})( +[A-Za-z0-9_.*+-]{1,64})?)?$`)
)

func wholeRe(pattern string) *regexp.Regexp { return regexp.MustCompile("^(?:" + pattern + ")$") }

type adapter struct{ st *state }

// New returns the conda adapter.
func New() mirror.Adapter { return adapter{st: newState(maxIndexEntries)} }

func (adapter) BaseURLField() string { return BaseURLField }

func (adapter) Type() sample.MirrorType {
	return sample.MirrorType{
		Type: "conda", AdapterVersion: 1, Tool: "micromamba",
		ConfigFields: []sample.MirrorField{
			{Name: BaseURLField, Kind: "url", Required: true},
			{Name: ChannelField, Kind: "pattern", Required: true, Pattern: channelPattern},
		},
		TargetFields: []sample.MirrorField{
			{Name: TargetSubdir, Kind: "enum", Enum: slices.Clone(subdirs), Default: DefaultSubdir},
			{Name: TargetPython, Kind: "pattern", Pattern: pythonPattern},
			{Name: TargetCUDA, Kind: "pattern", Pattern: cudaPattern},
			{Name: TargetGlibc, Kind: "pattern", Pattern: glibcPattern},
		},
		Presets: []sample.MirrorPreset{{
			Name: "conda-forge",
			Config: map[string]string{
				BaseURLField: "https://conda.anaconda.org/conda-forge/", ChannelField: "conda-forge",
			},
			RedirectHosts: []string{},
		}},
	}
}

func (a adapter) Handler(env mirror.Env) http.Handler {
	base, err := parseBase(env.Source.Config[env.Source.BaseURLField])
	if _, herr := env.Source.BaseHost(); err != nil || herr != nil {
		slog.Default().Error("mirror: conda source has no usable base URL", "source", env.Source.Name)
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			mirror.WriteError(w, mirror.ErrHostNotAllowed)
		})
	}
	channel := env.Source.Config[ChannelField]
	if !ValidChannel(channel) {
		slog.Default().Error("mirror: conda source has no valid channel; it serves nothing", "source", env.Source.Name)
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { notFound(w) })
	}
	st := a.st
	if st == nil { // the zero adapter
		st = newState(maxIndexEntries)
	}
	return &handler{env: env, base: base, channel: channel, st: st}
}

// parseBase returns a configured channel URL with its trailing slash
// (which may be missing).
func parseBase(raw string) (string, error) {
	raw = strings.TrimSuffix(raw, "/") + "/"
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return "", errors.New("conda: invalid base URL")
	}
	return raw, nil
}

// ValidChannel reports whether name is a channel name a source may serve:
// ^[a-z0-9][a-z0-9._-]{0,62}$ (clientcfg.ValidCondaChannel, the one rule
// the client config shares).
func ValidChannel(name string) bool { return clientcfg.ValidCondaChannel(name) }

// ValidSubdir reports whether s is a conda subdir: "noarch" or
// "<platform>-<arch>" of [a-z0-9] (arch also '_'), at most 32 bytes.
func ValidSubdir(s string) bool { return len(s) <= maxSubdirLen && subdirRe.MatchString(s) }

// ValidFilename reports whether fn is a package file name: [A-Za-z0-9._+-]
// not starting with '.', '+' or '-', ending in ".conda" or ".tar.bz2", at
// most 255 bytes.
func ValidFilename(fn string) bool { return len(fn) <= maxFilenameLen && filenameRe.MatchString(fn) }

// ValidSpec reports whether spec is a prefill package spec: a lower-case
// name, optionally followed by a version part (after spaces, or starting
// with an operator: "numpy>=1.26", "numpy 1.26.*", "python=3.12") and one
// space-separated build ("pytorch 2.5.* *cuda*"); no channel ("::"),
// bracket selector, path or URL; at most 256 bytes. A spec never starts
// with "-", so it cannot be read as an option.
func ValidSpec(spec string) bool { return len(spec) <= maxSpecLen && specRe.MatchString(spec) }

// ValidTarget checks a profile target's conda fields against the
// descriptor: the subdir (DefaultSubdir when empty) one of the enum, and
// python_version, conda_cuda and conda_glibc each empty or matching its
// pattern. It returns the values and true, else false.
func ValidTarget(fields map[string]string) (subdir, python, cuda, glibc string, ok bool) {
	subdir = fields[TargetSubdir]
	if subdir == "" {
		subdir = DefaultSubdir
	}
	python, cuda, glibc = fields[TargetPython], fields[TargetCUDA], fields[TargetGlibc]
	if !slices.Contains(subdirs, subdir) || !optional(pythonRe, python) || !optional(cudaRe, cuda) || !optional(glibcRe, glibc) {
		return "", "", "", "", false
	}
	return subdir, python, cuda, glibc, true
}

func optional(re *regexp.Regexp, v string) bool { return v == "" || re.MatchString(v) }
