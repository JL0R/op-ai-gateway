// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"errors"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/store"
	"op-ai-gateway/internal/storeerr"
	"op-ai-gateway/internal/usage"
	"strings"
	"time"
)

// AgentSessionUsage is one session's drill-down (spec §5 "usage attribution",
// §9 "energy per session"): its LLM requests and tokens, the cost of those
// requests (the token usage view's EUR figure: energy at the server prices
// plus the vendor cost), its MCP calls and vault accesses, and the energy its
// instance drew. PromptTokens counts the input, cached and cache-write tokens,
// so Prompt + Completion is the usage view's total.
type AgentSessionUsage struct {
	Requests         int64   `json:"requests"`
	PromptTokens     int64   `json:"prompt_tokens"`
	CompletionTokens int64   `json:"completion_tokens"`
	CostEUR          float64 `json:"cost_eur"`
	McpCalls         int64   `json:"mcp_calls"`
	VaultAccesses    int64   `json:"vault_accesses"`
	EnergyWh         float64 `json:"energy_wh"`
}

// maxTokenAgentSessions caps the per-token session list (newest first), which
// also keeps its grouped usage query far below usageGroupsLimit.
const maxTokenAgentSessions = 200

// agentSessionUsages sums the usage of sessions, all of principal's, with one
// grouped query per source (usage events, MCP calls, vault log, energy
// buckets), never one per session. tokenID, when set, is the one parent token
// the sessions share and narrows the usage query; with a single session the
// query pins its id instead.
func (s *Service) agentSessionUsages(ctx context.Context, principal auth.Token, sessions []routing.AgentSession, tokenID string) (map[string]AgentSessionUsage, error) {
	out := make(map[string]AgentSessionUsage, len(sessions))
	if len(sessions) == 0 {
		return out, nil
	}
	ids := make([]string, 0, len(sessions))
	for _, sess := range sessions {
		ids = append(ids, sess.ID)
	}
	if err := s.addAgentRequestUsage(principal, agentUsageQuery(sessions, tokenID), ids, out); err != nil {
		return nil, err
	}
	calls, err := s.routes.McpToolCallCountsBySession(ctx, ids)
	if err != nil {
		return nil, err
	}
	vault, err := s.routes.VaultAccessCountsBySession(ctx, ids)
	if err != nil {
		return nil, err
	}
	energy, err := s.agentSessionEnergy(ctx, sessions)
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		u := out[id]
		u.McpCalls, u.VaultAccesses, u.EnergyWh = calls[id], vault[id], energy[id]
		out[id] = u
	}
	return out, nil
}

// agentUsageQuery is the grouped usage query for sessions: agent traffic,
// pinned to the one session's id, else narrowed to the shared parent token
// when there is one.
func agentUsageQuery(sessions []routing.AgentSession, tokenID string) usage.Query {
	q := usage.Query{SessionSource: "agent"}
	switch {
	case len(sessions) == 1:
		q.SessionIDExact, q.HasSessionIDExact = sessions[0].ID, true
	case tokenID != "":
		q.TokenID, q.HasTokenFilter = tokenID, true
	}
	return q
}

// addAgentRequestUsage runs the grouped usage query q and stores the request,
// token and cost sums of the sessions in ids into out (other groups are
// dropped). Without a usage store it adds nothing.
func (s *Service) addAgentRequestUsage(principal auth.Token, q usage.Query, ids []string, out map[string]AgentSessionUsage) error {
	if s.usage == nil {
		return nil
	}
	groups, err := s.UsageGroups(principal, q, "session")
	if err != nil {
		return err
	}
	want := make(map[string]bool, len(ids))
	for _, id := range ids {
		want[id] = true
	}
	for _, g := range groups {
		if !want[g.Key] {
			continue
		}
		out[g.Key] = AgentSessionUsage{
			Requests:         int64(g.Count),
			PromptTokens:     int64(g.InputTokens + g.CachedTokens + g.CacheWriteTokens),
			CompletionTokens: int64(g.OutputTokens),
			CostEUR:          g.CostEUR + g.VendorCostEUR,
		}
	}
	return nil
}

// agentSessionEnergy is each session's energy in Wh: the sum of its instance
// key's per-minute buckets from its start to its end (now while it lives).
// Only the instance's own buckets count, never host_busy_seconds (which every
// instance bucket carries as the host-wide divisor), and a bucket not priced
// yet counts 0 until the energy reconciler prices it. One query covers all
// sessions; each key's own window is cut out in memory.
func (s *Service) agentSessionEnergy(ctx context.Context, sessions []routing.AgentSession) (map[string]float64, error) {
	now := s.clock().UTC()
	byKey := make(map[string]energyWindow, len(sessions))
	keys := make([]string, 0, len(sessions))
	var from, to time.Time
	for _, sess := range sessions {
		if sess.InstanceKey == "" {
			continue
		}
		w := sessionEnergyWindow(sess, now)
		byKey[sess.InstanceKey] = w
		keys = append(keys, sess.InstanceKey)
		if from.IsZero() || w.from.Before(from) {
			from = w.from
		}
		if w.to.After(to) {
			to = w.to
		}
	}
	out := make(map[string]float64, len(keys))
	if len(keys) == 0 {
		return out, nil
	}
	buckets, err := s.routes.WorkloadEnergyByInstances(ctx, keys, from, to)
	if err != nil {
		return nil, err
	}
	for _, b := range buckets {
		w, ok := byKey[b.InstanceKey]
		if !ok || b.BucketStart.Before(w.from) || !b.BucketStart.Before(w.to) {
			continue
		}
		out[w.id] += b.EnergyWh
	}
	return out, nil
}

// energyWindow is the bucket range [from, to) a session's energy is summed
// over.
type energyWindow struct {
	id       string
	from, to time.Time
}

// sessionEnergyWindow is the session's bucket range: buckets are UTC minutes,
// so it runs from the minute the session started in (created, when it never
// started) through the minute it ended in (now while it lives).
func sessionEnergyWindow(sess routing.AgentSession, now time.Time) energyWindow {
	start := sess.CreatedAt
	if sess.StartedAt != nil {
		start = *sess.StartedAt
	}
	end := now
	if sess.EndedAt != nil {
		end = *sess.EndedAt
	}
	return energyWindow{id: sess.ID, from: start.UTC().Truncate(time.Minute), to: end.UTC().Truncate(time.Minute).Add(time.Minute)}
}

// TokenAgentSessions lists the agent sessions started under one parent token,
// newest first (at most maxTokenAgentSessions), each with its usage. Only the
// token's owner reads it: a service token, another user's token and an unknown
// id are all ErrTokenNotFound.
func (s *Service) TokenAgentSessions(ctx context.Context, principal auth.Token, tokenID string) ([]AgentSessionDTO, error) {
	if err := s.RequireAgentsModule(ctx); err != nil {
		return nil, err
	}
	tokenID = strings.TrimSpace(tokenID)
	if tokenID == "" || tokenID == ChatSessionTokenID || principal.UserID == "" {
		return nil, ErrTokenNotFound
	}
	record, err := s.tokens.TokenByID(ctx, tokenID)
	if errors.Is(err, storeerr.ErrNotFound) {
		return nil, ErrTokenNotFound
	}
	if err != nil {
		return nil, err
	}
	if record.Kind == store.TokenKindService || record.UserID != principal.UserID {
		return nil, ErrTokenNotFound
	}
	rows, err := s.routes.AgentSessionsByUser(ctx, principal.UserID)
	if err != nil {
		return nil, err
	}
	mine := make([]routing.AgentSession, 0, len(rows))
	for _, r := range rows {
		if r.ParentTokenID == tokenID && len(mine) < maxTokenAgentSessions {
			mine = append(mine, r)
		}
	}
	usages, err := s.agentSessionUsages(ctx, principal, mine, tokenID)
	if err != nil {
		return nil, err
	}
	names := s.newAgentSessionNames()
	out := make([]AgentSessionDTO, 0, len(mine))
	for _, r := range mine {
		d := names.dto(ctx, r, true)
		u := usages[r.ID]
		d.Usage = &u
		out = append(out, d)
	}
	return out, nil
}
