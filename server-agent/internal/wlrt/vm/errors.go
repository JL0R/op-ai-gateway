// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package vm

import (
	"errors"
	"op-ai-server-agent/internal/vmproto"
)

// Stable reason codes carried by *Error; never paths.
const (
	ReasonNotFound            = "not_found"
	ReasonExited              = "exited"
	ReasonStartTimeout        = "start_timeout"
	ReasonGuestMismatch       = "guest_mismatch"
	ReasonStartFailed         = "start_failed"
	ReasonRootfsPrepareFailed = "rootfs_prepare_failed"
	ReasonImagePullFailed     = "image_pull_failed"
	ReasonImageDigestRequired = "image_digest_required"
	// ReasonImageNotDelivered: a storage-delivered image
	// (op-images.invalid/...) the image store does not hold, or whose
	// layout no longer verifies. It is never pulled.
	ReasonImageNotDelivered = "image_not_delivered"
	// ReasonNotRunning: the instance's workload does not run (exec, dial,
	// attach, pause, stats).
	ReasonNotRunning = "not_running"
	// ReasonExecFailed: the guest refused an exec, or the VM went away
	// before its result.
	ReasonExecFailed = "exec_failed"
	// ReasonDialFailed: a data connection could not be opened (a
	// malformed address, a vsock failure, or the guest's refusal).
	ReasonDialFailed = "dial_failed"
	// ReasonAttachBusy: another stdio attachment is open.
	ReasonAttachBusy = "attach_busy"
	// ReasonQMPFailed: a QMP command (pause, unpause) failed.
	ReasonQMPFailed = "qmp_failed"
	// ReasonStatsUnavailable: qemu's usage could not be read.
	ReasonStatsUnavailable = "stats_unavailable"
	// ReasonImageInUse: a created instance runs on the image.
	ReasonImageInUse = "image_in_use"
	// ReasonImageRemoveFailed: the image or its blobs could not be removed.
	ReasonImageRemoveFailed = "image_remove_failed"
)

// Error is a VM failure with a stable reason code.
type Error struct{ Reason string }

func (e *Error) Error() string { return "vm: " + e.Reason }

// guestCode is the code of a guest's error frame for the agent log: one of
// vmproto's guest failure codes, else "unrecognised", so no guest-chosen
// text reaches the log.
func guestCode(m vmproto.Msg) string {
	if m.Error != nil && vmproto.IsGuestFailureCode(m.Error.Code) {
		return m.Error.Code
	}
	return "unrecognised"
}

// reasonOf returns the reason of the first *Error in err's chain, or "".
func reasonOf(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Reason
	}
	return ""
}
