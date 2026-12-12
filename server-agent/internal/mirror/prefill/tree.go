// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package prefill

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// unquotable are the characters a tree path may not hold: the tools'
// configuration files (apt.conf, settings.xml, .condarc) name paths below
// the tree verbatim, and none of them could quote these.
const unquotable = "\"\\\r\n<>&"

// errUnquotableTree: the temporary directory's path holds a character a
// tool's configuration cannot hold.
var errUnquotableTree = errors.New("prefill: the temporary directory's path cannot be written to a tool's configuration")

// newTree creates a run's private tree: a fresh 0700 directory below tempDir
// whose name starts with prefix (os.MkdirTemp creates it 0700, which a
// umask can only narrow), returned as its real path: a tool that resolves
// symbolic links in the paths it is given (npm does, for --prefix) must see
// the same path the agent uses, or its output names the tree differently
// (npm's lockfile keys turn into ../ paths). A path holding one of ", \,
// CR, LF, <, > or & is refused (and the directory removed again).
func newTree(tempDir, prefix string) (string, error) {
	made, err := os.MkdirTemp(tempDir, prefix)
	if err != nil {
		return "", err
	}
	tree, err := filepath.EvalSymlinks(made)
	if err != nil {
		_ = os.RemoveAll(made)
		return "", err
	}
	if strings.ContainsAny(tree, unquotable) {
		_ = os.RemoveAll(tree)
		return "", errUnquotableTree
	}
	return tree, nil
}

// writePrivate creates path with content, readable by the agent's user only
// (0600); it is used for new files of a run's tree.
func writePrivate(path, content string) error {
	return os.WriteFile(path, []byte(content), 0o600)
}

// runTool runs one prefill tool call: the program at path (named tool in
// the log) with exactly args and toolEnv, no stdin, in the working
// directory dir ("" = the agent's own), bounded by Options.Timeout. It
// returns the tool's stdout and the call's error code ("" = ok). A run that
// was cancelled, timed out or failed is mirror.prefill_resolve_failed; a
// program that is not there is mirror.prefill_tool_missing. A failure's
// stdout and stderr are logged at debug level, each redacted and bounded
// (boundedOutput): some tools (mvn, micromamba --json) report their errors
// on stdout. Every occurrence of the run's token is redacted, whatever its
// spelling (redactToken). Arguments are never logged but the call
// (toolCall).
func (r *Runner) runTool(ctx context.Context, env *entryEnv, tool, path, dir string, args, toolEnv []string) (stdout []byte, code string) {
	callCtx, cancel := context.WithTimeout(ctx, r.opts.Timeout)
	defer cancel()
	out, stderr, err := r.opts.Run(callCtx, dir, path, args, toolEnv, nil)
	if err == nil {
		return out, ""
	}
	runID, index, call, tok := env.run.RunID, env.entry, toolCall(args), runToken(env.base)
	switch {
	case ctx.Err() != nil:
		r.log.Debug("mirror: prefill tool stopped, the run was cancelled", "run", runID, "entry", index, "tool", tool)
		return nil, codeResolveFailed
	case toolNotFound(err):
		r.log.Warn("mirror: prefill tool not found", "run", runID, "entry", index, "tool", tool)
		return nil, codeToolMissing
	case errors.Is(callCtx.Err(), context.DeadlineExceeded):
		r.log.Warn("mirror: prefill tool timed out", "run", runID, "entry", index, "tool", tool, "call", call, "timeout", r.opts.Timeout)
	default:
		r.log.Warn("mirror: prefill tool failed", "run", runID, "entry", index, "tool", tool, "call", call, "error", redactToken(err.Error(), tok))
	}
	r.log.Debug("mirror: prefill tool output", "run", runID, "entry", index, "tool", tool, "call", call, "stdout", boundedOutput(out, tok), "stderr", boundedOutput(stderr, tok))
	return nil, codeResolveFailed
}

// toolCall is the first argument that is neither an option nor an
// absolute path (an option's value, such as mvn's settings file) ("" =
// none): the subcommand ("update", "install", ...) or mvn's goal.
func toolCall(args []string) string {
	for _, a := range args {
		if !strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "/") {
			return a
		}
	}
	return ""
}
