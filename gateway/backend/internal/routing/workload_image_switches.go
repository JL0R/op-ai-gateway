// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package routing

import (
	"context"
	"errors"
	"time"
)

// How a workload image switch came about.
const (
	WorkloadImageSwitchManual   = "manual"
	WorkloadImageSwitchAuto     = "auto"
	WorkloadImageSwitchRollback = "rollback"
	WorkloadImageSwitchMove     = "move"
)

// The states of a workload image switch. queued and waiting_idle are open;
// every other state is final.
const (
	WorkloadImageSwitchQueued      = "queued"
	WorkloadImageSwitchWaitingIdle = "waiting_idle"
	WorkloadImageSwitchApplied     = "applied"
	WorkloadImageSwitchFailed      = "failed"
	WorkloadImageSwitchRolledBack  = "rolled_back"
	WorkloadImageSwitchSuperseded  = "superseded"
	WorkloadImageSwitchCancelled   = "cancelled"
)

// ErrWorkloadImageSwitchNotFound is the unknown switch id.
var ErrWorkloadImageSwitchNotFound = errors.New("workload image switch not found")

// WorkloadImageSwitch is one change of a container definition from one image
// version to another (migration 174). It has no foreign key: a deleted
// definition keeps its history. AppliedAt is nil until the switch took effect.
type WorkloadImageSwitch struct {
	ID          string
	ContainerID string
	ServerID    string
	ImageName   string
	FromImage   string
	ToImage     string
	Mode        string
	State       string
	InitiatedBy string
	ErrorCode   string
	CreatedAt   time.Time
	UpdatedAt   time.Time
	AppliedAt   *time.Time
	// FirstStartedAt is the first start of the new image the auto-rollback
	// saw (an agent definition's first session since the switch, a generic
	// or MCP definition's first reported start): its rollback window runs
	// from there. Set once (NoteWorkloadImageSwitchFirstStart), never by
	// UpdateWorkloadImageSwitch, so a gateway restart keeps it.
	FirstStartedAt *time.Time
}

// WorkloadImageSwitchStore persists the image switches.
type WorkloadImageSwitchStore interface {
	// CreateWorkloadImageSwitch stores a new switch.
	CreateWorkloadImageSwitch(ctx context.Context, sw WorkloadImageSwitch) error
	// UpdateWorkloadImageSwitch writes state, error_code, to_image, mode,
	// updated_at and applied_at; an unknown id is ErrWorkloadImageSwitchNotFound.
	UpdateWorkloadImageSwitch(ctx context.Context, sw WorkloadImageSwitch) error
	// NoteWorkloadImageSwitchFirstStart sets the switch's first_started_at
	// to at unless it is set already, and returns the stored value; an
	// unknown id is ErrWorkloadImageSwitchNotFound.
	NoteWorkloadImageSwitchFirstStart(ctx context.Context, id string, at time.Time) (time.Time, error)
	// WorkloadImageSwitch returns the switch by id, or
	// ErrWorkloadImageSwitchNotFound.
	WorkloadImageSwitch(ctx context.Context, id string) (WorkloadImageSwitch, error)
	// WorkloadImageSwitchesByContainer lists a definition's switches, newest
	// first; never nil.
	WorkloadImageSwitchesByContainer(ctx context.Context, containerID string) ([]WorkloadImageSwitch, error)
	// OpenWorkloadImageSwitches lists the queued and waiting_idle switches,
	// oldest first; never nil.
	OpenWorkloadImageSwitches(ctx context.Context) ([]WorkloadImageSwitch, error)
	// DismissWorkloadImageProblem records that by dismissed the workload
	// image problem key at at (migration 177); dismissing a key again
	// replaces who and when.
	DismissWorkloadImageProblem(ctx context.Context, key, by string, at time.Time) error
	// WorkloadImageProblemDismissals is every dismissed problem key with
	// when it was dismissed; never nil.
	WorkloadImageProblemDismissals(ctx context.Context) (map[string]time.Time, error)
}
