// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package acphub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"op-ai-gateway/internal/acp"
	"op-ai-gateway/internal/routing"
)

// Gateway permission option ids.
const (
	optGatewayAllowOnce   = "allow_once"
	optGatewayAllowAlways = "allow_always"
	optGatewayRejectOnce  = "reject_once"

	// maxGatewayPermissionArgs bounds the tool arguments shown on the card: a larger
	// document is left out (the card says so) rather than stored in the chat document.
	maxGatewayPermissionArgs = 16 << 10
)

// RequestGatewayPermission raises a gateway permission request in the session and waits for
// the decision (spec 5.1). It is the same machinery as the agent's own permission requests
// (fan-out, first answer wins, AnswerPermission, agent_permission_resolved, the task wait),
// with the hub as the requester: nothing is sent to the agent, and the answer returns here.
//
// A template with approval auto_reject answers DecisionDeny at once; an allow_always given
// earlier for the same server and tool answers DecisionAllow. An ended session is
// DecisionCanceled. The wait ends with DecisionTimedOut after the template's
// approval_wait_seconds, or with ctx's error when the caller's request is gone; in both
// cases the request is withdrawn in every frontend.
func (h *Hub) RequestGatewayPermission(ctx context.Context, sessionID string, req GatewayPermission) (Decision, error) {
	s, err := h.lookup(sessionID)
	switch {
	case errors.Is(err, ErrSessionEnded):
		return DecisionCanceled, nil
	case err != nil:
		return 0, err
	}
	type raised struct {
		id       string
		decision Decision // set when no card was raised
	}
	answer := make(chan Decision, 1)
	raisedCh := make(chan raised, 1)
	if !s.post(func() {
		if ctx.Err() != nil {
			// The caller is gone before the card was raised: raise nothing.
			raisedCh <- raised{decision: DecisionCanceled}
			return
		}
		id, d := s.raiseGatewayPermission(req, answer)
		raisedCh <- raised{id: id, decision: d}
	}) {
		return DecisionCanceled, nil
	}
	var r raised
	select {
	case r = <-raisedCh:
	case <-s.done:
		return DecisionCanceled, nil
	case <-ctx.Done():
		// The closure may still raise the card (it checked ctx before it was done):
		// withdraw it once it has.
		go func() {
			select {
			case r := <-raisedCh:
				if r.id != "" {
					s.withdrawGatewayPermission(r.id)
				}
			case <-s.done:
			}
		}()
		return 0, ctx.Err()
	}
	if r.decision != 0 {
		return r.decision, nil
	}
	timeout := h.d.After(secondsOr(s.tpl.ApprovalWaitSeconds, defaultApprovalWaitSecs))
	select {
	case d := <-answer:
		return d, nil
	case <-s.done:
		// The session ended: cancelPending answered the request before done closed.
		select {
		case d := <-answer:
			return d, nil
		default:
			return DecisionCanceled, nil
		}
	case <-timeout:
		s.withdrawGatewayPermission(r.id)
		return DecisionTimedOut, nil
	case <-ctx.Done():
		s.withdrawGatewayPermission(r.id)
		return 0, ctx.Err()
	}
}

// withdrawGatewayPermission resolves the request cancelled when it is still open, which
// tells every frontend to drop its card. Nobody reads the reply any more.
func (s *session) withdrawGatewayPermission(id string) {
	s.post(func() {
		if p := s.pending[id]; p != nil {
			s.resolve(p, cancelledOutcome())
		}
	})
}

// gatewayPermissionKey identifies a (server, tool) pair for allow_always, a
// saving call (Saves) under a key of its own.
func gatewayPermissionKey(req GatewayPermission) string {
	key := req.ServerSlug + "\x00" + req.Tool
	if req.Saves {
		key += "\x00save_to"
	}
	return key
}

// raiseGatewayPermission runs on the session goroutine. It either decides at once (the
// decision is non-zero, no card) or raises the card and returns its request id; the final
// decision then arrives on answer.
func (s *session) raiseGatewayPermission(req GatewayPermission, answer chan<- Decision) (string, Decision) {
	switch {
	case s.ending:
		return "", DecisionCanceled
	case s.tpl.Approval == routing.AgentApprovalAutoReject:
		return "", DecisionDeny
	case s.alwaysAllowed[gatewayPermissionKey(req)]:
		return "", DecisionAllow
	}
	raw := gatewayPermissionParams(s.row.ACPSessionID, s.nextGatewayCall(), req)
	reply := func(out any, rpcErr *acp.RPCError) {
		d := DecisionCanceled
		if resp, ok := out.(acp.RequestPermissionResponse); ok && rpcErr == nil && resp.Outcome.Outcome == acp.OutcomeSelected {
			switch resp.Outcome.OptionID {
			case optGatewayAllowAlways:
				// Posted before the answer is handed on, so a later call of the agent
				// (which comes after the answer) finds it.
				s.post(func() { s.rememberAlways(gatewayPermissionKey(req)) })
				d = DecisionAllow
			case optGatewayAllowOnce:
				d = DecisionAllow
			default:
				d = DecisionDeny
			}
		}
		answer <- d
	}
	return s.raisePermission(raw, gatewayPermissionOptions(), reply).id, 0
}

func (s *session) rememberAlways(key string) {
	if s.alwaysAllowed == nil {
		s.alwaysAllowed = map[string]bool{}
	}
	s.alwaysAllowed[key] = true
}

func (s *session) nextGatewayCall() int {
	s.nextGwCall++
	return s.nextGwCall
}

func gatewayPermissionOptions() []acp.PermissionOption {
	return []acp.PermissionOption{
		{OptionID: optGatewayAllowOnce, Name: "Allow once", Kind: acp.OptionAllowOnce},
		{OptionID: optGatewayAllowAlways, Name: "Allow always", Kind: acp.OptionAllowAlways},
		{OptionID: optGatewayRejectOnce, Name: "Reject", Kind: acp.OptionRejectOnce},
	}
}

// gatewayPermissionParams is the session/request_permission params a frontend sees for a
// gateway permission: the tool call titled "<server>: <tool>", the three options, and
// _meta["op-ai-gateway"].source = "mcp" (kept, unlike the _meta of the agent's requests).
// gatewayPermissionTitle is the card's title: "<server>: <tool>", with
// " (save_to)" for a call that saves into the file area.
func gatewayPermissionTitle(req GatewayPermission) string {
	title := req.ServerSlug + ": " + req.Tool
	if req.Saves {
		title += " (save_to)"
	}
	return title
}

func gatewayPermissionParams(acpSessionID string, n int, req GatewayPermission) json.RawMessage {
	call := map[string]any{
		"toolCallId": fmt.Sprintf("gw_mcp_%d", n),
		"title":      gatewayPermissionTitle(req),
		"kind":       "other",
		"status":     "pending",
	}
	switch {
	case len(req.Arguments) == 0:
	case len(req.Arguments) > maxGatewayPermissionArgs || !json.Valid(req.Arguments):
		call["rawInput"] = map[string]any{"arguments_omitted": true}
	default:
		call["rawInput"] = req.Arguments
	}
	toolCall, _ := json.Marshal(call)
	out, _ := json.Marshal(acp.RequestPermissionRequest{
		SessionID: acpSessionID,
		ToolCall:  toolCall,
		Options:   gatewayPermissionOptions(),
		Meta:      json.RawMessage(`{"op-ai-gateway":{"source":"mcp"}}`),
	})
	return out
}
