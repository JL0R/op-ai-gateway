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

// withHome appends HOME=home when env has no HOME, as runc does.
func withHome(env []string, home string) []string {
	for _, e := range env {
		if envKey(e) == "HOME" {
			return env
		}
	}
	return append(env, "HOME="+home)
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

// guestHostname is the hostname of every workload VM. The start config
// carries no instance id, and a fixed name keeps the guest free of host
// detail; Docker uses the container id instead.
const guestHostname = "op-workload"

// HostsFile is the /etc/hosts a guest gets when the image has none. The
// hostname maps to loopback, not to the guest address: the agent reaches the
// workload through 127.0.0.1 inside the guest, so a workload that binds to
// its own hostname stays reachable.
func HostsFile(hostname string) []byte {
	return []byte("127.0.0.1\tlocalhost " + hostname + "\n::1\tlocalhost ip6-localhost ip6-loopback\n")
}

// writeHostsIfMissing writes HostsFile into the writable root, resolved
// inside it, unless the image brings its own /etc/hosts.
func writeHostsIfMissing(root, hostname string) error {
	p, err := scopedPath(root, "etc/hosts")
	if err != nil {
		return err
	}
	if _, err := os.Lstat(p); !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	return os.WriteFile(p, HostsFile(hostname), 0o644)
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
