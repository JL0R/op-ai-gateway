// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Wraps a loader so that calls made while one is in flight share its promise:
// two components that load the same list in the same render pass (the token
// dialog's MCP access and hosted web search fields) cause one request. Once the
// promise settles, the next call loads afresh, so nothing is cached for longer.
export function shareInFlight<T>(load: () => Promise<T>): () => Promise<T> {
  let pending: Promise<T> | null = null;
  return () => {
    pending ??= load().finally(() => {
      pending = null;
    });
    return pending;
  };
}
