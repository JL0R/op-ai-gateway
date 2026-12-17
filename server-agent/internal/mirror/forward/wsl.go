// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package forward

import (
	"context"
	"encoding/json"
	"log/slog"
	"op-ai-server-agent/internal/mirror/clientcfg"
	"op-ai-server-agent/internal/sample"
	"slices"
	"strings"
	"time"
)

// HelperCaller is the client's view of one WSL distro's install helper. The
// production implementation is an adapter over install.WSLTarget (main.go).
//
// Contract for the adapter:
//
//   - Distro is the configured distro name; HelperPath is the Linux path of
//     the distro's helper binary (install_wsl_helpers), reported as the
//     setup Binary.
//   - Running reports whether the distro is in wsl.exe --list --running. It
//     must never start a stopped distro (the VM-boot rule); a failing list
//     counts as not running.
//   - Features is the "features" list of the helper's `install-helper
//     version` answer (nil for a helper that lists none). An error means no
//     answer (the call failed or timed out); the client then changes
//     nothing for the distro.
//   - MirrorConfig runs `install-helper mirror-config` with header (a value
//     to marshal as the framed JSON header) and returns the answer's
//     "files" and "setup". A helper failure answer that still carries them
//     (copy.io_failed when one file failed: "files" are the files that
//     succeeded, "setup" as on success) is returned as files and setup
//     together with the non-nil error -- install.WSLTarget.Call decodes a
//     failure answer into its out value too, so the adapter decodes into
//     one struct and returns both. A call without an answer returns only
//     the error.
//
// Every method is called from the client's WSL pass goroutine, never from
// EnvFor, Caps or Apply, each bounded by a 30 s context.
type HelperCaller interface {
	Distro() string
	HelperPath() string
	Running(ctx context.Context) bool
	Features(ctx context.Context) ([]string, error)
	MirrorConfig(ctx context.Context, header any) (files []clientcfg.FileStatus, setup json.RawMessage, err error)
}

// Helper features (install-helper version) the client relies on: mirror_env
// (run-script accepts the clientcfg.EnvNamesV1 entries), mirror_config (the
// mirror-config command), mirror_env_hf (the Hugging Face and files names
// of clientcfg.EnvNamesHF, and the mirror-setup hf and no-pypi flags),
// mirror_setup_apt_oci (the mirror-setup apt, oci and docker flags) and
// mirror_conda_npm_maven (every clientcfg.EnvNames entry, the per-file
// mirror-config header with the .condarc, .npmrc and settings.xml
// contents, and the mirror-setup conda, npm and maven flags).
const (
	featureMirrorEnv           = "mirror_env"
	featureMirrorConfig        = "mirror_config"
	featureMirrorEnvHF         = "mirror_env_hf"
	featureMirrorSetupAptOCI   = "mirror_setup_apt_oci"
	featureMirrorCondaNPMMaven = "mirror_conda_npm_maven"
)

// wslCallTimeout bounds each helper call of the WSL pass.
const wslCallTimeout = 30 * time.Second

// mirrorConfigHeader is the mirror-config header (installhelper's
// mirrorConfigHeader): the contents, or remove alone. A helper without
// mirror_conda_npm_maven takes pip_conf and uv_toml both or remove; one with
// it takes any non-empty subset of the five (an absent content removes the
// agent's own file).
type mirrorConfigHeader struct {
	PipConf    string `json:"pip_conf,omitempty"`
	UVToml     string `json:"uv_toml,omitempty"`
	Condarc    string `json:"condarc,omitempty"`
	Npmrc      string `json:"npmrc,omitempty"`
	M2Settings string `json:"m2_settings,omitempty"`
	Remove     bool   `json:"remove,omitempty"`
}

// wslHeaders are the two mirror-config headers of one pass: old for a
// helper without mirror_conda_npm_maven, perFile for one with it.
type wslHeaders struct {
	old, perFile mirrorConfigHeader
}

// pick is the header for a helper listing features.
func (h wslHeaders) pick(features []string) mirrorConfigHeader {
	if slices.Contains(features, featureMirrorCondaNPMMaven) {
		return h.perFile
	}
	return h.old
}

// wslState is what the client knows of one distro, guarded by Client.mu.
type wslState struct {
	h HelperCaller
	// features is the features list of the last pass that reached the
	// helper (kept while the distro is stopped); known is false before.
	features []string
	known    bool
	// config is the last mirror-config outcome, for the document
	// generation configGen; nil before the first.
	config    *sample.MirrorConfigStatus
	configGen uint64
	// setup is the raw setup state from the last mirror-config answer that
	// carried one (nil inside: absent); setupSeen is false before. The
	// status is computed against the current document (setupRow), so a
	// profile change shows at once, not at the next pass.
	setup     []byte
	setupSeen bool
}

func (s *wslState) target() string { return "wsl:" + s.h.Distro() }

// has reports whether the last reached helper listed feature.
func (s *wslState) has(feature string) bool { return s.known && slices.Contains(s.features, feature) }

// outdated reports whether the last reached helper lacks a feature the
// client needs.
func (s *wslState) outdated() bool {
	return s.known && (!slices.Contains(s.features, featureMirrorEnv) || !slices.Contains(s.features, featureMirrorConfig))
}

// configRow is the distro's config status: helper_outdated for an outdated
// helper, pending until mirror-config ran for the current document
// generation, else the outcome of that run.
func (s *wslState) configRow(gen uint64) sample.MirrorConfigStatus {
	switch {
	case s.outdated():
		return sample.MirrorConfigStatus{Target: s.target(), State: configHelperOutdated, Files: []sample.MirrorConfigFile{}}
	case s.config == nil || s.configGen != gen:
		return sample.MirrorConfigStatus{Target: s.target(), State: configPending, Files: []sample.MirrorConfigFile{}}
	}
	row := *s.config
	row.Files = slices.Clone(row.Files)
	return row
}

// setupRow is the distro's setup status. The flags are the ones its
// helper's mirror-setup supports (by feature): hf and no-pypi with
// mirror_env_hf, apt, oci and docker with mirror_setup_apt_oci, conda, npm
// and maven with mirror_conda_npm_maven. setupMatches compares only
// the parts of those flags, which is the gate; clearing the part of want a
// missing flag would set is redundant with it and kept only so want never
// holds a value the target cannot have set up.
func (s *wslState) setupRow(want setupWant) sample.MirrorSetupStatus {
	var flags []string
	if s.has(featureMirrorEnvHF) {
		flags = append(flags, setupFlagsHF()...)
	} else {
		want.HF = ""
	}
	if s.has(featureMirrorSetupAptOCI) {
		flags = append(flags, setupFlagsAptOCI()...)
	} else {
		want.Apt, want.OCI, want.Docker = nil, nil, ""
	}
	if s.has(featureMirrorCondaNPMMaven) {
		flags = append(flags, setupFlagsPkg()...)
	} else {
		want.Conda, want.NPM, want.Maven = nil, "", ""
	}
	if !s.setupSeen {
		return sample.MirrorSetupStatus{Target: s.target(), Binary: s.h.HelperPath(), State: setupUnknown, Flags: flags}
	}
	return setupStatus(s.target(), s.h.HelperPath(), s.setup, want, flags)
}

// wslLoop runs the WSL config pass now and then every minute until ctx ends.
func (c *Client) wslLoop(ctx context.Context) {
	t := time.NewTicker(wslPassInterval)
	defer t.Stop()
	for {
		c.wslPass(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// wslPass hands the current client config to every running distro whose
// helper lists mirror_env and mirror_config. A stopped distro is not
// addressed. While a section is present the contents are sent on every
// pass (the answer refreshes the file and setup states); without one, the
// removal is sent until it succeeded once for this document generation.
// Nothing runs before the first document.
func (c *Client) wslPass(ctx context.Context) {
	c.mu.Lock()
	gen, active := c.gen, c.active
	hdrs := wslHeaders{old: c.wslHeaderLocked(), perFile: c.wslPerFileHeaderLocked()}
	states := slices.Clone(c.wsl)
	c.mu.Unlock()
	if gen == 0 {
		return
	}
	for _, st := range states {
		if ctx.Err() != nil {
			return
		}
		c.wslConfigure(ctx, st, gen, active, hdrs)
	}
}

// wslHeaderLocked is the mirror-config header of a helper without
// mirror_conda_npm_maven for the current state: the pip.conf and uv.toml
// contents, or remove when inactive or without pypi sources (the native
// side removes its files then too).
func (c *Client) wslHeaderLocked() mirrorConfigHeader {
	if !c.active || c.pipConf == nil || c.uvToml == nil {
		return mirrorConfigHeader{Remove: true}
	}
	return mirrorConfigHeader{PipConf: string(c.pipConf), UVToml: string(c.uvToml)}
}

// wslPerFileHeaderLocked is the mirror-config header of a helper with
// mirror_conda_npm_maven for the current state: every content the profile
// has (an absent one removes that file), or remove when inactive or without
// any content.
func (c *Client) wslPerFileHeaderLocked() mirrorConfigHeader {
	h := mirrorConfigHeader{
		PipConf: string(c.pipConf), UVToml: string(c.uvToml),
		Condarc: string(c.condarc), Npmrc: string(c.npmrc), M2Settings: string(c.m2Settings),
	}
	if !c.active || h == (mirrorConfigHeader{}) {
		return mirrorConfigHeader{Remove: true}
	}
	return h
}

func (c *Client) wslConfigure(ctx context.Context, st *wslState, gen uint64, active bool, hdrs wslHeaders) {
	if !call(ctx, st.h.Running) {
		return
	}
	fctx, cancel := context.WithTimeout(ctx, wslCallTimeout)
	features, err := st.h.Features(fctx)
	cancel()
	if err != nil {
		slog.Debug("mirror client: WSL helper features unavailable", "distro", st.h.Distro(), "error", logErr(err))
		return
	}
	hdr := hdrs.pick(features)
	c.mu.Lock()
	st.features, st.known = slices.Clone(features), true
	c.publishEnvLocked()
	send := !st.outdated() && (active || st.config == nil || st.configGen != gen || st.config.State == configFailed)
	c.mu.Unlock()
	if !send {
		return
	}
	mctx, cancel := context.WithTimeout(ctx, wslCallTimeout)
	files, setup, err := st.h.MirrorConfig(mctx, hdr)
	cancel()
	if err != nil {
		slog.Warn("mirror client: WSL mirror-config failed", "distro", st.h.Distro(), "error", logErr(err))
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.gen == gen {
		row := configStatus(st.target(), files, err)
		st.config, st.configGen = &row, gen
	}
	if err == nil || files != nil || setup != nil {
		st.setup, st.setupSeen = setupBytes(setup), true
	}
}

// call runs fn with a wslCallTimeout context.
func call(ctx context.Context, fn func(context.Context) bool) bool {
	cctx, cancel := context.WithTimeout(ctx, wslCallTimeout)
	defer cancel()
	return fn(cctx)
}

// setupBytes is the helper's setup answer as setupStatus reads it: nil for
// an absent state (null or nothing).
func setupBytes(raw json.RawMessage) []byte {
	if s := strings.TrimSpace(string(raw)); s == "" || s == "null" {
		return nil
	}
	return raw
}
