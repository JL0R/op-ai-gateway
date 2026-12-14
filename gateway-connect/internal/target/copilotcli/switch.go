// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package copilotcli

import (
	"context"
	"op-ai-gateway-connect/internal/target"
	"op-ai-gateway-connect/internal/targetutil"
)

const msgNoSwitch = "GitHub Copilot CLI unterstützt on/off noch nicht."

// Switch is not supported yet (Supports reports false for on and off).
func (cli) Switch(context.Context, target.Env, bool, target.Options) (target.Result, error) {
	return target.Result{}, targetutil.Fail(msgNoSwitch)
}
