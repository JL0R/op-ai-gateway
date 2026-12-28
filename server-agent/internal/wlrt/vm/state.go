// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package vm

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

const (
	// KindInstance is a workload instance VM; KindPrep a rootfs preparation VM.
	KindInstance = "instance"
	KindPrep     = "prep"

	stateFormat = 1
	stateFile   = "instance.json"
)

var errStateFormat = errors.New("vm: unsupported instance state format")

// PIDs are the processes that make up one VM.
type PIDs struct {
	QEMU      int   `json:"qemu"`
	Virtiofsd []int `json:"virtiofsd,omitempty"`
	Passt     int   `json:"passt,omitempty"`
}

// InstanceState is the persisted record of one VM (Format 1). Kind "" reads
// as KindInstance; a prep VM's RuntimeID is "prep-<16 hex>".
type InstanceState struct {
	Format       int       `json:"format"`
	Kind         string    `json:"kind,omitempty"`
	RuntimeID    string    `json:"runtime_id"`
	SpecHash     string    `json:"spec_hash"`
	CID          uint32    `json:"cid"`
	PIDs         PIDs      `json:"pids"`
	QMPSocket    string    `json:"qmp_socket"`
	Proto        int       `json:"proto"`
	Shares       []string  `json:"shares,omitempty"`
	Areas        []string  `json:"areas,omitempty"`
	StartedAt    time.Time `json:"started_at"`
	AgentVersion string    `json:"agent_version"`
}

// runDir is the per-VM state dir: <dir>/run/<runtime id>.
func runDir(dir, runtimeID string) string { return filepath.Join(dir, "run", runtimeID) }

// sockDir holds the VM's sockets, keyed by CID to keep sun_path short.
func sockDir(dir string, cid uint32) string {
	return filepath.Join(dir, "sock", fmt.Sprint(cid))
}

func shareSocket(dir string, cid uint32, i int) string {
	return filepath.Join(sockDir(dir, cid), fmt.Sprintf("fs%d.sock", i))
}

func netSocket(dir string, cid uint32) string { return filepath.Join(sockDir(dir, cid), "net.sock") }

func qmpSocket(dir string, cid uint32) string { return filepath.Join(sockDir(dir, cid), "qmp.sock") }

func passtPidfile(dir string, cid uint32) string {
	return filepath.Join(sockDir(dir, cid), "passt.pid")
}

// writeState persists s as <dir>/instance.json (dir is the VM's runDir):
// temp file, fsync, rename.
func writeState(dir string, s InstanceState) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	s.Format = stateFormat
	data, err := json.Marshal(s)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, stateFile+".tmp-*")
	if err != nil {
		return err
	}
	cleanup := func() { _ = tmp.Close(); _ = os.Remove(tmp.Name()) }
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	if err := os.Rename(tmp.Name(), filepath.Join(dir, stateFile)); err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	return syncDir(dir)
}

// syncDir fsyncs a directory so a rename into it survives a power loss.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	if err := d.Sync(); err != nil {
		_ = d.Close()
		return err
	}
	return d.Close()
}

// readState loads <dir>/instance.json. A Format other than 1 yields
// errStateFormat together with the decoded state, so the PIDs can still be
// used to clean up.
func readState(dir string) (InstanceState, error) {
	data, err := os.ReadFile(filepath.Join(dir, stateFile))
	if err != nil {
		return InstanceState{}, err
	}
	var s InstanceState
	if err := json.Unmarshal(data, &s); err != nil {
		return InstanceState{}, err
	}
	if s.Kind == "" {
		s.Kind = KindInstance
	}
	if s.Format != stateFormat {
		return s, errStateFormat
	}
	return s, nil
}

// stateCIDs returns the CIDs recorded in <dir>/run/*/instance.json, the
// inUse set of cidAlloc.Reserve. A state of another format still counts.
func stateCIDs(dir string) map[uint32]bool {
	out := map[uint32]bool{}
	entries, _ := os.ReadDir(filepath.Join(dir, "run"))
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		s, err := readState(filepath.Join(dir, "run", e.Name()))
		if (err == nil || errors.Is(err, errStateFormat)) && s.CID != 0 {
			out[s.CID] = true
		}
	}
	return out
}
