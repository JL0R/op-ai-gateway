// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package vm

import "errors"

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
)

// Error is a VM failure with a stable reason code.
type Error struct{ Reason string }

func (e *Error) Error() string { return "vm: " + e.Reason }

// reasonOf returns the reason of the first *Error in err's chain, or "".
func reasonOf(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Reason
	}
	return ""
}
