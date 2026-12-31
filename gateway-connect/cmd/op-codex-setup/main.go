// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Command op-codex-setup runs before every codex-acp start in the Codex agent
// image: it installs the gateway's model catalog and feature settings into
// CODEX_HOME. It writes only to stderr and never blocks a start for long.
package main

import (
	"context"
	"errors"
	"fmt"
	"op-ai-gateway-connect/internal/agentsetup"
	"os"
)

func main() {
	os.Exit(run())
}

func onOff(b bool) string {
	if b {
		return "on"
	}
	return "off"
}

func run() int {
	c, err := agentsetup.ConfigFromEnv(os.Getenv)
	if err == nil {
		c.Stderr = os.Stderr
		var summary agentsetup.Summary
		summary, err = agentsetup.Run(context.Background(), c)
		if err == nil {
			fmt.Fprintf(os.Stderr, "op-codex-setup: %d models, image generation %s, web search %s\n",
				summary.Models, onOff(summary.ImageGeneration), onOff(summary.WebSearch))
			return 0
		}
	}
	var featuresErr *agentsetup.FeaturesError
	var configErr *agentsetup.ConfigError
	switch {
	case errors.As(err, &configErr):
		fmt.Fprintf(os.Stderr, "op-codex-setup: warning: %v; config.toml was not updated, so image generation and web search stay as before\n", err)
	case errors.As(err, &featuresErr):
		fmt.Fprintf(os.Stderr, "op-codex-setup: warning: %v; image generation and web search stay as before\n", err)
	default:
		fmt.Fprintf(os.Stderr, "op-codex-setup: warning: %v; the agent starts with its previous model list\n", err)
	}
	return 1
}
