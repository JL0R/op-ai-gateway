// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package installhelper

import (
	"encoding/json"
	"io"
	"op-ai-server-agent/internal/install"
	"op-ai-server-agent/internal/mirror/clientcfg"
	"os"
	"os/user"
	"path/filepath"
)

// setupStatePath is the state file mirror-setup writes (in a WSL distro, the
// distro's own /etc); a package var so a test can point it elsewhere.
var setupStatePath = "/etc/op-ai-mirror/state.json"

// maxSetupStateBytes bounds the setup state mirror-config passes on; a larger
// file is reported as null (the whole answer must stay within the agent's
// install.WSLAnswerMax).
const maxSetupStateBytes = 64 << 10

// maxClientConfigBytes bounds each file mirror-config writes.
const maxClientConfigBytes = 64 << 10

// cmdMirrorConfig: header {"pip_conf","uv_toml","condarc","npmrc",
// "m2_settings"} (any non-empty subset) or {"remove":true}. Handles the
// user-level client config files of the running user (clientcfg.UserFiles
// below $HOME: .config/pip/pip.conf, .config/uv/uv.toml, .condarc, .npmrc,
// .m2/settings.xml): a file with content is written with
// clientcfg.WriteManaged (each content must be clientcfg.Managed, so the
// agent keeps owning what it writes), a file without one (and every file on
// remove) is removed with clientcfg.RemoveManaged. A file the user owns is
// never touched. An older agent's pip_conf and uv_toml header stays valid:
// the three newer files are then removed if they are the agent's. It takes
// no --root and ignores the one WSLTarget.Call adds.
//
// Answers {"files":[{"name","state"}, ...],"setup":<the setup state, or
// null>}, the files in clientcfg.UserFiles order (pip.conf, uv.toml,
// .condarc, .npmrc, settings.xml), the setup the state file of mirror-setup
// verbatim when it is valid JSON, else null. Each file is attempted on its
// own; when one fails the answer is copy.io_failed carrying "files" (the
// states of the files that succeeded), "failed" (the names of those that did
// not) and "setup". The file states stay written, unchanged, user_owned and
// removed.
func cmdMirrorConfig(_ *opts, stdin io.Reader) (answer, error) {
	var h mirrorConfigHeader
	if err := readHeader(stdin, &h); err != nil {
		return nil, err
	}
	if err := checkMirrorConfig(h); err != nil {
		return nil, err
	}
	home, err := userHome()
	if err != nil {
		return nil, err
	}
	targets := clientcfg.UserFiles(home)
	files := make([]clientcfg.FileStatus, 0, len(targets))
	var failed []string
	for _, f := range targets {
		var st clientcfg.FileState
		var err error
		if content := h.content(f.Name); h.Remove || content == "" {
			st, err = clientcfg.RemoveManaged(f.Path)
		} else {
			st, err = clientcfg.WriteManaged(f.Path, []byte(content))
		}
		if err != nil {
			failed = append(failed, f.Name)
			continue
		}
		files = append(files, clientcfg.FileStatus{Name: f.Name, State: st})
	}
	ans := answer{"files": files, "setup": readSetupState()}
	if len(failed) > 0 {
		ans["failed"] = failed
		return nil, &failure{code: install.CodeIOFailed, extra: ans}
	}
	return ans, nil
}

// checkMirrorConfig requires either remove alone or at least one non-empty
// content, each non-empty one clientcfg.Managed and at most
// maxClientConfigBytes long.
func checkMirrorConfig(h mirrorConfigHeader) error {
	given := 0
	for _, c := range h.contents() {
		if c == "" {
			continue
		}
		if h.Remove || !clientcfg.Managed([]byte(c)) || len(c) > maxClientConfigBytes {
			return fail(CodeBadArgs)
		}
		given++
	}
	if !h.Remove && given == 0 {
		return fail(CodeBadArgs)
	}
	return nil
}

// userHome is the running user's home: $HOME, else the account's. It must
// be an absolute path other than /, or nothing is written.
func userHome() (string, error) {
	home := os.Getenv("HOME")
	if home == "" {
		if u, err := user.Current(); err == nil {
			home = u.HomeDir
		}
	}
	if !filepath.IsAbs(home) || filepath.Clean(home) == "/" {
		return "", fail(install.CodeIOFailed)
	}
	return home, nil
}

// readSetupState is the setup state for mirror-config's answer: the file's
// JSON verbatim, nil (null) when it is absent, unreadable, too large or not
// valid JSON. Its schema is mirror-setup's, not read here.
func readSetupState() json.RawMessage {
	f, err := os.Open(setupStatePath)
	if err != nil {
		return nil
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxSetupStateBytes+1))
	if err != nil || len(raw) > maxSetupStateBytes || !json.Valid(raw) {
		return nil
	}
	return json.RawMessage(raw)
}
