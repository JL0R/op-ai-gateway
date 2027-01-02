// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mcpgw

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// The raw relay of an agent container (agent workloads): the same router
// dance as a container MCP server's stdio relay, but the caller keeps the
// connection and speaks its own protocol (ACP) over it.

// agentRouterTransport is the router transport of target: its token, the
// target's header budget, and the environment for an instance the router does
// not know yet.
func agentRouterTransport(target RouterTarget) *routerTransport {
	budget := target.StartBudget
	if budget <= 0 {
		budget = defaultStartBudget
	}
	return &routerTransport{base: baseTransport(target.Client), token: target.Token, pause: instanceStoppingPause, headerBudget: budget}
}

// headerBootID is the response header every router answer carries: the boot id
// of the agent process that gave it, 32 lowercase hex characters. A changed id
// means the agent restarted.
const headerBootID = "X-OP-Agent-Boot-Id"

// ErrInstanceNotFound: the router has no such live instance (404).
var ErrInstanceNotFound = errors.New("mcpgw: the router does not know the instance")

// ErrMaskLimit: the instance's log masker would hold too many values (400
// mask_limit).
var ErrMaskLimit = errors.New("mcpgw: the instance's log masker is full")

// bootIDFrom is the boot id of a router answer, "" for a missing or malformed
// header.
func bootIDFrom(h http.Header) string {
	v := h.Get(headerBootID)
	if len(v) != 32 {
		return ""
	}
	for _, c := range v {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return ""
		}
	}
	return v
}

// DialInstanceRelay opens GET <target>/u/<instanceKey>/stdio with the
// op-mcp-stdio upgrade and returns the raw connection after the 101. The
// router's 409 instance_env_required is answered once with env
// (X-OP-Instance-Env) and, when areas is set, the areas (X-OP-Instance-Areas,
// the encoded value). A router 503 is an *UnavailableError carrying the
// router's reason; any other router refusal is a plain error. The string is
// the boot id of the 101 ("" when it carried none).
func DialInstanceRelay(ctx context.Context, target RouterTarget, instanceKey string, env map[string]string, areas string) (io.ReadWriteCloser, string, error) {
	return dialInstanceRelay(ctx, target, instanceKey, &requestAuth{env: env, areas: areas})
}

// DialInstanceRelayLazy is DialInstanceRelay with the environment and areas
// made by build only when the router has to create the instance: a redial of
// an instance that is still there never builds them. A build error fails the
// dial.
func DialInstanceRelayLazy(ctx context.Context, target RouterTarget, instanceKey string, build func(ctx context.Context) (map[string]string, string, error)) (io.ReadWriteCloser, string, error) {
	return dialInstanceRelay(ctx, target, instanceKey, &requestAuth{build: build})
}

func dialInstanceRelay(ctx context.Context, target RouterTarget, instanceKey string, auth *requestAuth) (io.ReadWriteCloser, string, error) {
	ctx = withRequestAuth(ctx, auth)
	endpoint := strings.TrimSuffix(target.BaseURL, "/") + "/u/" + instanceKey + stdioPath
	conn, boot, err := dialStdio(ctx, endpoint, agentRouterTransport(target))
	return conn, boot, routerFailure(err)
}

// LastStderr is the masked stderr tail of an instance. Text is empty when the
// instance wrote none; Live says it was read from the running instance (false:
// the tail the router kept after the instance was removed); BootID is the
// answering process's.
type LastStderr struct {
	Text      string
	Truncated bool
	Live      bool
	BootID    string
}

// InstanceLastStderr sends GET <target>/u/<instanceKey>/last-stderr. An
// instance the router does not know is ErrInstanceNotFound, returned together
// with the boot id of the 404; a 503 or no answer at all (refused connection,
// the context's deadline) is an *UnavailableError.
func InstanceLastStderr(ctx context.Context, target RouterTarget, instanceKey string) (LastStderr, error) {
	endpoint := strings.TrimSuffix(target.BaseURL, "/") + "/u/" + instanceKey + "/last-stderr"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return LastStderr{}, err
	}
	res, boot, err := doInstanceRequest(ctx, target, req)
	if err != nil {
		return LastStderr{BootID: boot}, err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return LastStderr{BootID: boot}, &routerError{status: res.StatusCode, bootID: boot}
	}
	var body struct {
		Text      string `json:"text"`
		Truncated bool   `json:"truncated"`
		Live      bool   `json:"live"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, maxInstanceAnswerBody)).Decode(&body); err != nil {
		return LastStderr{BootID: boot}, fmt.Errorf("mcpgw: the last-stderr answer: %w", err)
	}
	return LastStderr{Text: body.Text, Truncated: body.Truncated, Live: body.Live, BootID: boot}, nil
}

// AreaSyncState is one area working copy of an agent instance as the router
// reports it (server-agent wlrt.AreaSyncState): its root ("" with Kind
// "state" for the session's state area), the effective sync mode, the path
// it reaches the area by ("direct" or "relay"), the measured round-trip
// time, the local changes not pushed yet, the last push and pull (nil before
// the first), the conflict copies made, whether no target can be reached
// and the problem code the last operation reported.
type AreaSyncState struct {
	Root         string     `json:"root"`
	Kind         string     `json:"kind,omitempty"`
	Mode         string     `json:"mode"`
	Path         string     `json:"path"`
	RTTMillis    int        `json:"rtt_ms"`
	PendingLocal int        `json:"pending_local"`
	LastPush     *time.Time `json:"last_push"`
	LastPull     *time.Time `json:"last_pull"`
	Conflicts    int        `json:"conflicts"`
	Paused       bool       `json:"paused"`
	Error        string     `json:"error"`
}

// InstanceAreaStates sends GET <target>/u/<instanceKey>/areas: the sync state
// of the instance's area working copies (empty without areas). An instance
// the router does not know is ErrInstanceNotFound; a 503 or no answer is an
// *UnavailableError.
func InstanceAreaStates(ctx context.Context, target RouterTarget, instanceKey string) ([]AreaSyncState, error) {
	endpoint := strings.TrimSuffix(target.BaseURL, "/") + "/u/" + instanceKey + "/areas"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	res, boot, err := doInstanceRequest(ctx, target, req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return nil, &routerError{status: res.StatusCode, bootID: boot}
	}
	var states []AreaSyncState
	if err := json.NewDecoder(io.LimitReader(res.Body, maxInstanceAnswerBody)).Decode(&states); err != nil {
		return nil, fmt.Errorf("mcpgw: the areas answer: %w", err)
	}
	if states == nil {
		states = []AreaSyncState{}
	}
	return states, nil
}

// MaskValue is one vault value to mask and the name its placeholder carries.
type MaskValue struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// MaskResult is the router's answer to a mask push: how many of the values
// the instance's log masker holds now, and the answering process's boot id.
type MaskResult struct {
	Masked int
	BootID string
}

// MaskInstance sends POST <target>/u/<instanceKey>/mask: the router adds
// values to the instance's log masker. Errors: ErrInstanceNotFound (404),
// ErrMaskLimit (400 mask_limit), an *UnavailableError (503 or no answer);
// the boot id of a refusal still comes back in the result.
func MaskInstance(ctx context.Context, target RouterTarget, instanceKey string, values []MaskValue) (MaskResult, error) {
	payload, err := json.Marshal(struct {
		Values []MaskValue `json:"values"`
	}{values})
	if err != nil {
		return MaskResult{}, err
	}
	endpoint := strings.TrimSuffix(target.BaseURL, "/") + "/u/" + instanceKey + "/mask"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return MaskResult{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	res, boot, err := doInstanceRequest(ctx, target, req)
	if err != nil {
		var re *routerError
		if errors.As(err, &re) && re.status == http.StatusBadRequest && re.code == codeMaskLimit {
			err = ErrMaskLimit
		}
		return MaskResult{BootID: boot}, err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return MaskResult{BootID: boot}, &routerError{status: res.StatusCode, bootID: boot}
	}
	var body struct {
		Masked int `json:"masked"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, maxInstanceAnswerBody)).Decode(&body); err != nil {
		return MaskResult{BootID: boot}, fmt.Errorf("mcpgw: the mask answer: %w", err)
	}
	return MaskResult{Masked: body.Masked, BootID: boot}, nil
}

// codeMaskLimit is the router's code for a push past the masker's capacity.
const codeMaskLimit = "mask_limit"

// maxInstanceAnswerBody bounds the JSON answer read from the router.
const maxInstanceAnswerBody = 1 << 20

// doInstanceRequest sends req through the router transport. A router refusal
// comes back as an error with its boot id: 404 as ErrInstanceNotFound, 503 as
// an *UnavailableError, any other as the *routerError. A transport failure (no
// answer, a refused connection, the context's deadline) is an
// *UnavailableError too, except the caller's own cancellation.
func doInstanceRequest(ctx context.Context, target RouterTarget, req *http.Request) (*http.Response, string, error) {
	client := &http.Client{Transport: agentRouterTransport(target), CheckRedirect: noRedirects}
	res, err := client.Do(req)
	if err == nil {
		return res, bootIDFrom(res.Header), nil
	}
	var re *routerError
	switch {
	case errors.As(err, &re) && re.status == http.StatusNotFound:
		return nil, re.bootID, ErrInstanceNotFound
	case errors.As(err, &re) && re.status == http.StatusServiceUnavailable:
		return nil, re.bootID, &UnavailableError{Reason: plainReason(re.reason)}
	case errors.As(err, &re):
		return nil, re.bootID, re
	case errors.Is(ctx.Err(), context.Canceled):
		return nil, "", err
	}
	return nil, "", &UnavailableError{Reason: "unreachable"}
}

// ErrContainerNotFound: the router does not know the container of a stop
// (404 without instance_not_found, e.g. a container the workload document
// dropped). Its instances may still run their stop there, so this is no
// confirmed stop.
var ErrContainerNotFound = errors.New("mcpgw: the router does not know the container")

// reasonInstanceNotFound is the router's 404 reason for an instance it does
// not have (any more).
const reasonInstanceNotFound = "instance_not_found"

// StopResult says what a confirmed instance stop did.
type StopResult int

const (
	// StopUnknown: the stop is not confirmed (the zero value, answered with an
	// error); nothing is known about the instance or its state.
	StopUnknown StopResult = iota
	// StopRemoved: the router stopped the instance, its final push is done and
	// the instance is removed (204 or 200).
	StopRemoved
	// StopNotFound: the router had no such instance (404 instance_not_found);
	// it was stopped already, and whether its state was saved is unknown.
	StopNotFound
)

// StopInstance sends DELETE <target>/u/<instanceKey>: the router closes any
// open relay, stops the instance and answers once it is gone. A nil error is
// a confirmed stop: StopRemoved for a 204, StopNotFound for the router's 404
// instance_not_found (stopped already). A 404 for an unknown container is
// ErrContainerNotFound; a 503 (final_push_failed included: the instance is
// gone but its area working copies have not pushed yet) an *UnavailableError.
// Every error comes with StopUnknown.
func StopInstance(ctx context.Context, target RouterTarget, instanceKey string) (StopResult, error) {
	endpoint := strings.TrimSuffix(target.BaseURL, "/") + "/u/" + instanceKey
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, endpoint, nil)
	if err != nil {
		return StopUnknown, err
	}
	client := &http.Client{Transport: agentRouterTransport(target), CheckRedirect: noRedirects}
	res, err := client.Do(req)
	if err != nil {
		var re *routerError
		if errors.As(err, &re) && re.status == http.StatusNotFound {
			if re.reason == reasonInstanceNotFound {
				return StopNotFound, nil
			}
			return StopUnknown, ErrContainerNotFound
		}
		return StopUnknown, routerFailure(err)
	}
	defer func() { _ = res.Body.Close() }()
	switch res.StatusCode {
	case http.StatusNoContent, http.StatusOK:
		return StopRemoved, nil
	}
	return StopUnknown, &routerError{status: res.StatusCode}
}

// routerFailure maps a router answer: 503 becomes an *UnavailableError with
// the router's reason (plainReason keeps only a short lowercase code), every
// other error is returned as it is.
func routerFailure(err error) error {
	var re *routerError
	if errors.As(err, &re) && re.status == http.StatusServiceUnavailable {
		return &UnavailableError{Reason: plainReason(re.reason)}
	}
	return err
}
