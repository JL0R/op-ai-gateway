// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"errors"
	"op-ai-gateway/internal/acphub"
	"op-ai-gateway/internal/routing"
	"strings"
	"testing"
)

// maskCall is one recorded push to the instance masker.
type maskCall struct {
	containerID, instanceKey string
	values                   []MaskValue
}

// fakeMasker records the pushes and answers err.
type fakeMasker struct {
	calls []maskCall
	err   error
	// deadline records whether the push ctx carried a deadline.
	hadDeadline bool
}

func (f *fakeMasker) MaskInstance(ctx context.Context, containerID, instanceKey string, values []MaskValue) (int, error) {
	_, f.hadDeadline = ctx.Deadline()
	f.calls = append(f.calls, maskCall{containerID, instanceKey, append([]MaskValue(nil), values...)})
	return len(values), f.err
}

const releaseInstanceKey = "0123456789abcdef01234567"

// maskFixture is the vault fixture with a session that has an instance key and
// one released entry "ok".
func newMaskFixture(t *testing.T, m *fakeMasker) (*vaultFixture, VaultEntryDTO, string) {
	t.Helper()
	x := newVaultFixture(t)
	x.sess.InstanceKey = releaseInstanceKey
	if err := x.s.routes.UpdateAgentSession(x.ctx, x.sess); err != nil {
		t.Fatal(err)
	}
	ok := x.selectedEntry(t, secretInput("ok"))
	tpl, err := x.s.routes.AgentTemplateByID(x.ctx, x.sess.TemplateID)
	if err != nil {
		t.Fatal(err)
	}
	x.s.SetInstanceMasker(m)
	return x, ok, tpl.ContainerID
}

func (x *vaultFixture) wantReleaseRow(t *testing.T, entryID, outcome string, bytes int64) {
	t.Helper()
	rows, err := x.s.routes.VaultAccessByEntry(x.ctx, entryID, 10)
	if err != nil || len(rows) != 1 || rows[0].Kind != routing.VaultAccessReleaseOnDemand || rows[0].Outcome != outcome || rows[0].Bytes != bytes {
		t.Fatalf("access rows = %+v, %v, want one release_on_demand %s with %d bytes", rows, err, outcome, bytes)
	}
}

func TestReleaseOnDemandMasksBeforeReturning(t *testing.T) {
	m := &fakeMasker{}
	x, ok, containerID := newMaskFixture(t, m)
	got, err := x.s.ReleaseOnDemand(x.ctx, x.runContext(), "ok")
	if err != nil || got.Value != vaultSecretValue {
		t.Fatalf("release = %+v, %v", got, err)
	}
	if len(m.calls) != 1 {
		t.Fatalf("mask calls = %+v, want one", m.calls)
	}
	c := m.calls[0]
	if c.containerID != containerID || containerID == "" || c.instanceKey != releaseInstanceKey ||
		len(c.values) != 1 || c.values[0] != (MaskValue{Name: "ok", Value: vaultSecretValue}) {
		t.Fatalf("mask call = %+v (container %q)", c, containerID)
	}
	if !m.hadDeadline {
		t.Fatal("the mask push ran without a deadline")
	}
	x.wantReleaseRow(t, ok.ID, vaultOutcomeOK, int64(len(vaultSecretValue)))
}

func TestReleaseOnDemandMaskFailureRefuses(t *testing.T) {
	for name, merr := range map[string]error{
		"generic":     errors.New("boom"),
		"gone":        acphub.ErrInstanceGone,
		"unreachable": acphub.ErrRouterUnreachable,
		"deadline":    context.DeadlineExceeded,
	} {
		t.Run(name, func(t *testing.T) {
			m := &fakeMasker{err: merr}
			x, ok, _ := newMaskFixture(t, m)
			got, err := x.s.ReleaseOnDemand(x.ctx, x.runContext(), "ok")
			if !errors.Is(err, ErrVaultMaskFailed) || got != (VaultReleaseDTO{}) {
				t.Fatalf("release = %+v, %v, want ErrVaultMaskFailed with no value", got, err)
			}
			x.wantReleaseRow(t, ok.ID, vaultOutcomeMaskFailed, 0)
		})
	}
}

func TestReleaseOnDemandMaskUnsupportedProceeds(t *testing.T) {
	m := &fakeMasker{err: ErrMaskUnsupported}
	x, ok, _ := newMaskFixture(t, m)
	got, err := x.s.ReleaseOnDemand(x.ctx, x.runContext(), "ok")
	if err != nil || got.Value != vaultSecretValue {
		t.Fatalf("release = %+v, %v", got, err)
	}
	x.wantReleaseRow(t, ok.ID, vaultOutcomeOK, int64(len(vaultSecretValue)))
}

func TestReleaseOnDemandNilMaskerProceeds(t *testing.T) {
	x := newVaultFixture(t)
	ok := x.selectedEntry(t, secretInput("ok"))
	got, err := x.s.ReleaseOnDemand(x.ctx, x.runContext(), "ok")
	if err != nil || got.Value != vaultSecretValue {
		t.Fatalf("release = %+v, %v", got, err)
	}
	x.wantReleaseRow(t, ok.ID, vaultOutcomeOK, int64(len(vaultSecretValue)))
}

// TestReleaseOnDemandRecoveringSessionRefused covers recovery: a recovering
// agent session is stored and reported as starting, so only ready and
// prompting may release. Every other state is refused without a mask push.
func TestReleaseOnDemandRecoveringSessionRefused(t *testing.T) {
	for _, state := range []string{
		routing.AgentStateStarting, // also a recovering session
		routing.AgentStateEnded,
		routing.AgentStateFailed,
	} {
		t.Run(state, func(t *testing.T) {
			m := &fakeMasker{}
			x, ok, _ := newMaskFixture(t, m)
			x.sess.State = state
			if err := x.s.routes.UpdateAgentSession(x.ctx, x.sess); err != nil {
				t.Fatal(err)
			}
			got, err := x.s.ReleaseOnDemand(x.ctx, x.runContext(), "ok")
			if !errors.Is(err, ErrVaultMaskFailed) || got != (VaultReleaseDTO{}) {
				t.Fatalf("release in %s = %+v, %v, want ErrVaultMaskFailed", state, got, err)
			}
			if len(m.calls) != 0 {
				t.Fatalf("masker called in %s: %+v", state, m.calls)
			}
			x.wantReleaseRow(t, ok.ID, vaultOutcomeMaskFailed, 0)
		})
	}
	for _, state := range []string{routing.AgentStatePrompting, routing.AgentStateAwaitingPermission} {
		t.Run(state, func(t *testing.T) {
			m := &fakeMasker{}
			x, _, _ := newMaskFixture(t, m)
			x.sess.State = state
			if err := x.s.routes.UpdateAgentSession(x.ctx, x.sess); err != nil {
				t.Fatal(err)
			}
			if got, err := x.s.ReleaseOnDemand(x.ctx, x.runContext(), "ok"); err != nil || got.Value != vaultSecretValue || len(m.calls) != 1 {
				t.Fatalf("release in %s = %+v, %v, calls %d", state, got, err, len(m.calls))
			}
		})
	}
}

func TestReleaseOnDemandRefusalsUnchanged(t *testing.T) {
	m := &fakeMasker{}
	x, _, _ := newMaskFixture(t, m)
	v := "tok"
	notReleased := x.selectedEntry(t, VaultEntryInput{Name: "gitonly", Kind: routing.VaultKindGit, Value: &v, Host: "github.com"})
	ns, _ := x.s.CreateVaultEntry(x.ctx, x.owner, false, secretInput("notselected"))
	for _, name := range []string{"ghost", "gitonly", "notselected"} {
		if got, err := x.s.ReleaseOnDemand(x.ctx, x.runContext(), name); !errors.Is(err, ErrVaultNotFound) || got != (VaultReleaseDTO{}) {
			t.Fatalf("%s = %+v, %v, want vault.not_found", name, got, err)
		}
	}
	if _, err := x.s.ReleaseOnDemand(x.ctx, RunContext{SessionID: "ags_ghost"}, "ok"); !errors.Is(err, ErrVaultNotFound) {
		t.Fatalf("unknown session = %v", err)
	}
	// A refused entry stays not found even when the session is not ready.
	x.sess.State = routing.AgentStateStarting
	if err := x.s.routes.UpdateAgentSession(x.ctx, x.sess); err != nil {
		t.Fatal(err)
	}
	if _, err := x.s.ReleaseOnDemand(x.ctx, x.runContext(), "ghost"); !errors.Is(err, ErrVaultNotFound) {
		t.Fatalf("ghost in starting = %v", err)
	}
	if len(m.calls) != 0 {
		t.Fatalf("masker called for a refused release: %+v", m.calls)
	}
	for _, id := range []string{notReleased.ID, ns.ID} {
		if rows, _ := x.s.routes.VaultAccessByEntry(x.ctx, id, 10); len(rows) != 0 {
			t.Fatalf("refused release logged a row: %+v", rows)
		}
	}
}

// A refused mask push leaves one Warn for the operator with the session, the
// entry name, the container and the error, and never the value.
func TestReleaseOnDemandMaskFailureLogsWithoutValue(t *testing.T) {
	m := &fakeMasker{err: errors.New("router said no")}
	x, _, containerID := newMaskFixture(t, m)
	var err error
	out := captureSlog(t, func() { _, err = x.s.ReleaseOnDemand(x.ctx, x.runContext(), "ok") })
	if !errors.Is(err, ErrVaultMaskFailed) {
		t.Fatalf("release = %v, want ErrVaultMaskFailed", err)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 1 || !strings.Contains(lines[0], "level=WARN") {
		t.Fatalf("log = %q, want one Warn line", out)
	}
	for _, want := range []string{"session_id=" + x.sess.ID, "entry_name=ok", "container_id=" + containerID, "router said no"} {
		if !strings.Contains(lines[0], want) {
			t.Errorf("log line %q lacks %q", lines[0], want)
		}
	}
	if strings.Contains(out, vaultSecretValue) {
		t.Fatalf("the log carries the value: %q", out)
	}
}
