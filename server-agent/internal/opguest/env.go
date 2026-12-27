// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package opguest

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// defaultPath is the PATH a workload gets when neither the image nor the
// start config sets one (Docker's default).
const defaultPath = "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

// MergeEnv returns the image env overlaid with the start env: a start entry
// replaces the image entry with the same key in place, new keys are appended
// in order, and PATH gets defaultPath when neither sets it.
func MergeEnv(image, start []string) []string {
	out := make([]string, 0, len(image)+len(start)+1)
	at := map[string]int{}
	add := func(e string) {
		k := envKey(e)
		if i, ok := at[k]; ok {
			out[i] = e
			return
		}
		at[k] = len(out)
		out = append(out, e)
	}
	for _, e := range image {
		add(e)
	}
	for _, e := range start {
		add(e)
	}
	if _, ok := at["PATH"]; !ok {
		out = append(out, defaultPath)
	}
	return out
}

func envKey(e string) string {
	k, _, _ := strings.Cut(e, "=")
	return k
}

// ResolvConf is the guest's /etc/resolv.conf: the one resolver passt
// forwards to the host's (--dns-forward).
func ResolvConf(dns string) []byte {
	return []byte("nameserver " + dns + "\n")
}

// imageEnv reads the image's Env from <root>/.op/config.json, the OCI image
// config the preparation VM stored there. A root without the file (or the
// empty root of a test) has no image env.
func imageEnv(root string) ([]string, error) {
	if root == "" {
		return nil, nil
	}
	p, err := scopedPath(root, configDir+"/config.json")
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var cfg struct {
		Config struct {
			Env []string `json:"Env"`
		} `json:"config"`
	}
	if err := json.Unmarshal(b, &cfg); err != nil {
		return nil, err
	}
	return cfg.Config.Env, nil
}

// scopedPath maps name below root with every component resolved, the last
// one included, so the result is never a symlink that leads out of root.
// ScopedJoin leaves the last component alone; a dummy last component makes
// it resolve name entirely.
func scopedPath(root, name string) (string, error) {
	p, err := ScopedJoin(root, name+"/_")
	if err != nil {
		return "", err
	}
	return filepath.Dir(p), nil
}
