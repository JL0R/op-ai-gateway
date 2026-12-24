// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package target defines the interface every client application (Claude
// Desktop, Claude Code, Codex) implements so the CLI and menu can drive it.
package target

import (
	"context"
	"io"
	"op-ai-gateway-connect/internal/gatewayapi"
	"time"
)

// Action is one operation a target can perform.
type Action string

// The supported actions.
const (
	ActionSetup  Action = "setup"
	ActionOn     Action = "on"
	ActionOff    Action = "off"
	ActionUpdate Action = "update"
	// ActionFeatures re-syncs what the gateway offers the client; only a
	// target implementing FeatureSyncer supports it.
	ActionFeatures Action = "features"
)

// Env is the environment a target works in; everything is injectable so
// targets are testable without touching the real home directory.
type Env struct {
	Home   string
	Getenv func(string) string
	GOOS   string
	Out    io.Writer
	Now    func() time.Time
}

// Connection carries the gateway coordinates for setup.
type Connection struct {
	// Root is the gateway URL as entered/configured; each target normalises
	// it with gwurl (ClaudeRoot / CodexBase).
	Root   string
	Token  string
	Scheme gatewayapi.AuthScheme
}

// Options are the per-invocation settings shared by all actions.
type Options struct {
	DryRun  bool
	Timeout time.Duration
	// Extra holds target flag values as strings; bool flags are "true" when
	// present.
	Extra map[string]string
}

// Extra-flag names shared by several targets and the CLI.
const (
	FlagAuthScheme    = "auth-scheme"
	FlagConfigLibrary = "config-library"
	FlagDesktopConfig = "desktop-config"
)

// FlagSpec declares one target-specific command-line flag.
type FlagSpec struct {
	Name  string
	Usage string
	// Bool marks a flag without value; it is stored as "true" when present.
	Bool bool
}

// Status describes the current state of a target. Warnings name
// conditions that undermine the active configuration; they never contain
// a secret.
type Status struct {
	Installed, Configured, Active bool
	Detail                        string
	Warnings                      []string
}

// Result reports what an action did.
type Result struct {
	Changed   []string
	BackupDir string
	Warnings  []string
	// Message is the restart hint, e.g. "Claude vollständig neu starten.".
	Message string
}

// Target is one client application the gateway can be wired into.
type Target interface {
	ID() string
	Title() string
	Supports(a Action) bool
	Flags() []FlagSpec
	NeedsCredentials(a Action, o Options) bool
	Status(ctx context.Context, env Env, o Options) Status
	Setup(ctx context.Context, env Env, c Connection, o Options) (Result, error)
	Switch(ctx context.Context, env Env, on bool, o Options) (Result, error)
	Update(ctx context.Context, env Env, o Options) (Result, error)
}

// FeatureSyncer is implemented by targets that can re-sync the gateway
// capabilities they configured at setup (Codex: the image-generation actor
// header) from the stored provider, without the token. ActionFeatures is
// supported exactly by the targets implementing it, whatever Supports says.
type FeatureSyncer interface {
	SyncFeatures(ctx context.Context, env Env, o Options) (Result, error)
}

// Supported reports whether t offers action a: ActionFeatures needs
// FeatureSyncer, every other action is t.Supports.
func Supported(t Target, a Action) bool {
	if a == ActionFeatures {
		_, ok := t.(FeatureSyncer)
		return ok
	}
	return t.Supports(a)
}

// Preflighter is implemented by targets that can reject setup input before
// the token prompt, so a bad URL or a missing application fails before the
// user types a secret. It must not contact the gateway or write anything.
type Preflighter interface {
	PreflightSetup(ctx context.Context, env Env, rawURL string, o Options) error
}

// ChoiceOption is one answer to a SetupChoice: Value is the flag value,
// Label the menu text.
type ChoiceOption struct{ Value, Label string }

// SetupChoice is a decision setup needs from the user; Flag names the
// target flag that answers it on the command line.
type SetupChoice struct {
	Flag, Title string
	Options     []ChoiceOption
}

// SetupChooser is implemented by targets whose setup needs choices. The
// CLI asks every choice whose flag is absent before the URL and token
// prompts; without an interactive terminal it fails naming the flag.
type SetupChooser interface {
	SetupChoices(env Env, o Options) []SetupChoice
}

// TokenActor is implemented by targets that need the gateway token for an
// action other than setup because they never store it (VS Code BYOK leaves
// it in VS Code's own secret storage). NeedsCredentials(a, o) says the
// action may need the token; for on, off or update the CLI then asks
// NeedsToken, which can read the target's stored state. When it reports
// true the CLI prompts for the token (asking again on a rejected one) and
// calls RunWithToken; when false it calls Switch or Update as usual.
type TokenActor interface {
	// NeedsToken reports whether the action needs the token now; an error
	// rejects the action before any prompt. It must not contact the
	// gateway or write anything.
	NeedsToken(ctx context.Context, env Env, a Action, o Options) (bool, error)
	RunWithToken(ctx context.Context, env Env, a Action, token string, o Options) (Result, error)
}
