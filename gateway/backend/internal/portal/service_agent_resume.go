// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"errors"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/storeerr"
	"slices"
)

// AgentResumePlan is how a new session continues an ended agent chat
// (agent-workloads.md §4.9): Mode is routing.AgentResumeState, AgentResumeTranscript or
// AgentResumeNone.
type AgentResumePlan struct {
	Mode string
	// ResumedFrom is the session whose state area and thread the new session
	// takes over (state), else the previous session's id.
	ResumedFrom string
	// ACPSessionID is the thread to load (state only).
	ACPSessionID string
	// WorktreeKey is the inherited worktree key, or "" (the new session uses
	// its own id).
	WorktreeKey string
	// Transcript is the chat text for the first prompt: the transcript mode's
	// memory and the state mode's fallback if the load is refused; "" for none.
	Transcript string
}

// agentResumeSource reports whether sess can be the source of a resume: it
// ended with a reason a user could continue from, or it is a failed start of a
// state resume (it never reached ready and still carries the thread). Whether
// the state survives (clean stop, live area) is a condition of the state
// plan, not of the source.
func agentResumeSource(sess routing.AgentSession) bool {
	switch sess.State {
	case routing.AgentStateEnded:
		return routing.AgentEndResumable(sess.EndReason)
	case routing.AgentStateFailed:
		return sess.ResumeMode == routing.AgentResumeState
	}
	return false
}

// PlanAgentResume decides how the new session described by plan continues the
// chat chatID, whose bound session prev has ended (agent-workloads.md §4.9): from the agent's
// state when every condition holds, else from the chat text, else from
// nothing. A failed lookup is an error; a row or area that is gone is a
// condition that does not hold.
func (s *Service) PlanAgentResume(ctx context.Context, owner auth.Token, chatID string, prev routing.AgentSession, plan AgentStartPlan) (AgentResumePlan, error) {
	_, doc, err := s.readableAgentChatDoc(ctx, owner, chatID)
	if err != nil {
		return AgentResumePlan{}, err
	}
	out := AgentResumePlan{
		Mode:        routing.AgentResumeNone,
		ResumedFrom: prev.ID,
		Transcript:  AgentTranscript(doc.Messages, AgentTranscriptCapBytes),
	}
	if out.Transcript != "" {
		out.Mode = routing.AgentResumeTranscript
	}
	if out.WorktreeKey, err = s.agentResumeWorktreeKey(ctx, prev, plan); err != nil {
		return AgentResumePlan{}, err
	}
	stateOwner, ok, err := s.agentResumeStateOwner(ctx, prev, plan)
	if err != nil {
		return AgentResumePlan{}, err
	}
	if ok {
		out.Mode, out.ResumedFrom, out.ACPSessionID = routing.AgentResumeState, stateOwner, prev.ACPSessionID
	}
	return out, nil
}

// agentResumeWorktreeKey is the worktree key the new session inherits: the
// previous session's effective key when both use the same repository and
// ref and the previous session holds no area keys any more (no instance of it
// can still sync into the shared worktree area); else "".
func (s *Service) agentResumeWorktreeKey(ctx context.Context, prev routing.AgentSession, plan AgentStartPlan) (string, error) {
	if prev.RepoURL == "" || plan.RepoURL != prev.RepoURL || plan.RepoRef != prev.RepoRef {
		return "", nil
	}
	holders, err := s.AgentSessionsWithAreaKeys(ctx)
	if err != nil {
		return "", err
	}
	if slices.Contains(holders, prev.ID) {
		return "", nil
	}
	return prev.EffectiveWorktreeKey(), nil
}

// agentResumeStateOwner returns the session that owns the live state area a
// state resume takes over, and whether every condition of the state mode
// holds (agent-workloads.md §4.9).
func (s *Service) agentResumeStateOwner(ctx context.Context, prev routing.AgentSession, plan AgentStartPlan) (string, bool, error) {
	if !agentResumeStateMatches(prev, plan) || s.fileAreas == nil || s.routes == nil {
		return "", false, nil
	}
	if err := s.areasReady(ctx); err != nil {
		if errors.Is(err, ErrFilesModuleDisabled) || errors.Is(err, ErrStorageModuleDisabled) {
			return "", false, nil
		}
		return "", false, err
	}
	c, err := s.routes.WorkloadContainer(ctx, plan.Template.ContainerID)
	if errors.Is(err, storeerr.ErrNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if s.agentFeatures == nil || !s.agentFeatures.Has(c.ServerID, AgentFeatureAreaSync) {
		return "", false, nil
	}
	return s.liveStateAreaOwner(ctx, prev)
}

// agentResumeStateMatches reports whether the previous session and the new
// start agree on everything a state resume needs: a resume source with an
// agent session to load and a clean state area, the same template, repository,
// ref and state directory, and every vault entry of the previous session
// still granted.
func agentResumeStateMatches(prev routing.AgentSession, plan AgentStartPlan) bool {
	if !agentResumeSource(prev) || prev.ACPSessionID == "" || !prev.StateClean ||
		plan.Template.ID != prev.TemplateID ||
		plan.RepoURL != prev.RepoURL || plan.RepoRef != prev.RepoRef ||
		plan.Template.StateDir == "" || plan.Template.StateDir != prev.StateDir {
		return false
	}
	for _, id := range prev.VaultEntryIDs {
		if !slices.Contains(plan.VaultEntryIDs, id) {
			return false
		}
	}
	return true
}

// liveStateAreaOwner returns the first of the previous session and the session
// it resumed from (when that was a state resume) that still has a live state
// area; false when neither has.
func (s *Service) liveStateAreaOwner(ctx context.Context, prev routing.AgentSession) (string, bool, error) {
	candidates := []string{prev.ID}
	if prev.ResumeMode == routing.AgentResumeState && prev.ResumedFrom != "" {
		candidates = append(candidates, prev.ResumedFrom)
	}
	for _, id := range candidates {
		_, err := s.fileAreas.LiveFileAreaFor(ctx, AreaOwnerSession, id, AreaScopeState, "")
		if errors.Is(err, storeerr.ErrNotFound) {
			continue
		}
		if err != nil {
			return "", false, err
		}
		return id, true, nil
	}
	return "", false, nil
}
