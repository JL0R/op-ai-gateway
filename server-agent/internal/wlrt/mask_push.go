// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package wlrt

import (
	"context"
	"errors"
)

// A live mask push. The gateway releases vault values to an agent instance on
// demand, after the instance started, so the values the log masker was built
// with at start no longer cover everything the process can echo. The gateway
// therefore pushes each value here before the release; output written after
// the push shows ${secret:vault:<name>} in its place.

// maxMaskPairs bounds the values one log masker holds (start-time secrets
// included, after dedupe); the masker scans every byte of output against all
// of them.
const maxMaskPairs = 256

// ErrMaskLimit: the push would take the masker past maxMaskPairs.
var ErrMaskLimit = errors.New("workload log mask: too many masked values")

// MaskValue is one vault value to mask and the name its placeholder carries.
type MaskValue struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// addMask adds values to the masker of id's live log and of every follower
// still running on it. It returns how many of the values are masked now
// (distinct, at least minMaskedSecretLen bytes). ErrNotFound: id has no live
// log (unknown, or removed with its ring only kept for a pending drain).
// ErrMaskLimit: the masker would hold more than maxMaskPairs values; nothing
// changes then.
func (h *logHub) addMask(id string, values []MaskValue) (int, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	l := h.logs[id]
	if l == nil || h.draining[id] != nil {
		return 0, ErrNotFound
	}
	var pairs []maskPair
	if l.masker != nil {
		pairs = append(pairs, l.masker.pairs...)
	}
	added := make([]maskPair, 0, len(values))
	for _, v := range values {
		added = append(added, maskPair{value: v.Value, mask: "${secret:vault:" + v.Name + "}"})
	}
	// The existing pairs come first: a value already masked keeps its
	// placeholder.
	next := newSecretMasker(append(pairs, added...))
	if next != nil && len(next.pairs) > maxMaskPairs {
		return 0, ErrMaskLimit
	}
	masked := newSecretMasker(added).count()
	l.masker = next
	// Each follower merges from its own pairs: one that started before a
	// rotation still masks the value the log no longer holds.
	for sm := range l.followers {
		var own []maskPair
		if sm.m != nil {
			own = append(own, sm.m.pairs...)
		}
		sm.m = newSecretMasker(append(own, added...))
	}
	return masked, nil
}

// count is the number of values m masks (nil: none).
func (m *secretMasker) count() int {
	if m == nil {
		return 0
	}
	return len(m.pairs)
}

// AddInstanceMask adds vault values to the log masker of agent definition
// id's live instance key (see logHub.addMask). ErrNotFound when there is no
// such live instance, ErrMaskLimit when it would hold too many values.
func (r *Runtime) AddInstanceMask(_ context.Context, id, key string, values []MaskValue) (masked int, err error) {
	return r.logs.addMask(InstanceID(id, key), values)
}
