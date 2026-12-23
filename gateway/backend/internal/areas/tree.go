// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package areas

import (
	"errors"
	"op-ai-gateway/internal/areacrypt"
	"sort"
	"strings"
	"time"
)

// tree is an area's namespace at journal seq: every live entry by path. It
// is built from the latest checkpoint plus the journal records after it and
// is not safe for concurrent use (areaState guards it).
type tree struct {
	seq uint64
	// time is the storage server's time of record seq (zero at seq 0, and
	// for a checkpoint that does not carry it).
	time  time.Time
	nodes map[string]*treeEntry // by clean path
	byID  map[string]string     // file id -> path
}

type treeEntry struct {
	node  Node
	plain []byte // the plaintext put payload, for a checkpoint
}

// errGap is a record that does not follow the tree's seq.
var errGap = errors.New("areas: journal record out of sequence")

func newTree() *tree {
	return &tree{nodes: map[string]*treeEntry{}, byID: map[string]string{}}
}

func (t *tree) put(n Node, plain []byte) {
	t.nodes[n.Path] = &treeEntry{node: n, plain: plain}
	t.byID[n.FileID] = n.Path
}

// apply applies the next record. A record that fails partway leaves the tree
// half-applied, so the caller drops the tree on any error.
func (t *tree) apply(k *areacrypt.Keys, rec *wireRecord) error {
	if rec.Seq != t.seq+1 {
		return errGap
	}
	for i := range rec.Entries {
		e := &rec.Entries[i]
		plain, err := k.OpenEntry(e.FileID, e.NewVersionID, e.Payload)
		if err != nil {
			return errPayload
		}
		switch e.Kind {
		case kindPut:
			n, err := decodePut(k, e.FileID, e.NewVersionID, plain)
			if err != nil {
				return err
			}
			t.put(n, plain)
		case kindDelete:
			if path, ok := t.byID[e.FileID]; ok {
				delete(t.nodes, path)
				delete(t.byID, e.FileID)
			}
		default:
			return errPayload
		}
	}
	t.seq, t.time = rec.Seq, rec.Time
	return nil
}

// lookup returns the node at a clean path; the root is an implicit dir.
func (t *tree) lookup(p string) (Node, bool) {
	if p == "/" {
		return Node{Path: "/", Type: typeDir}, true
	}
	e, ok := t.nodes[p]
	if !ok {
		return Node{}, false
	}
	return e.node, true
}

func (t *tree) sortedPaths() []string {
	out := make([]string, 0, len(t.nodes))
	for p := range t.nodes {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// below returns the nodes under dir (not dir itself) at most depth levels
// down (depth <= 0: all), sorted by path.
func (t *tree) below(dir string, depth int) []Node {
	prefix := dir + "/"
	if dir == "/" {
		prefix = "/"
	}
	var out []Node
	for p, e := range t.nodes {
		if !strings.HasPrefix(p, prefix) {
			continue
		}
		if depth > 0 && strings.Count(p[len(prefix):], "/") >= depth {
			continue
		}
		out = append(out, e.node)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

// missingParents returns the ancestors of p the tree lacks, outermost
// first, or ErrExists when one of them is not a directory.
func (t *tree) missingParents(p string) ([]string, error) {
	var out []string
	for _, d := range ancestors(p) {
		n, ok := t.lookup(d)
		switch {
		case !ok:
			out = append(out, d)
		case n.Type != typeDir:
			return nil, ErrExists
		}
	}
	return out, nil
}
