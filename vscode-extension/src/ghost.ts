// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// The state behind ghost text: the full model list, the selected model, the
// last unresolved error and the status item's content. The UI is injected.
import type { Credentials } from './auth';
import type { GatewayClient, GatewayModel } from './gatewayClient';

/** Where the model list stands: fetched, signed out, or not fetched yet/failed. */
export type ListState = 'loaded' | 'signedOut' | 'notLoaded';

export interface GhostView {
  text: string;
  tooltip: string;
  warning: boolean;
}

export interface GhostStatusInput {
  id: string;
  model: GatewayModel | undefined;
  list: ListState;
  error: string | undefined;
}

export function ghostStatus(i: GhostStatusInput): GhostView {
  if (i.id === '') {
    return {
      text: '$(circle-slash) Ghost Text aus',
      tooltip: i.error ?? 'Ghost Text ist aus. Klicken, um ein Completion-Modell zu wählen.',
      warning: i.error !== undefined,
    };
  }
  const text = `$(sparkle) ${i.model?.name ?? i.id}`;
  if (i.list === 'loaded' && !i.model) {
    return {
      text,
      tooltip: `Das Completion-Modell "${i.id}" gibt es im Gateway nicht mehr. Klicken, um ein anderes zu wählen.`,
      warning: true,
    };
  }
  if (i.error !== undefined) return { text, tooltip: i.error, warning: true };
  if (i.list === 'signedOut') {
    return { text, tooltip: 'Nicht beim Gateway angemeldet.', warning: false };
  }
  if (i.list === 'notLoaded') {
    return { text, tooltip: 'Die Modellliste ist noch nicht geladen.', warning: false };
  }
  return { text, tooltip: 'Ghost-Text-Modell. Klicken, um es zu ändern.', warning: false };
}

export interface GhostState {
  setModels(models: GatewayModel[], list: ListState): void;
  models(): GatewayModel[];
  selectedId(): string;
  selectedModel(): GatewayModel | undefined;
  /** A failure the engine reported; stays until cleared. */
  setError(message: string): void;
  /** A gateway request completed (or the model changed): the warning is resolved. */
  clearError(): void;
  render(): void;
}

export function createGhostState(deps: {
  /** The trimmed `opAiGateway.completions.model` setting. */
  selectedId(): string;
  show(view: GhostView): void;
}): GhostState {
  let models: GatewayModel[] = [];
  let list: ListState = 'notLoaded';
  let error: string | undefined;
  const selectedModel = (): GatewayModel | undefined => {
    const id = deps.selectedId();
    return id === '' ? undefined : models.find((m) => m.id === id);
  };
  const render = (): void =>
    deps.show(ghostStatus({ id: deps.selectedId(), model: selectedModel(), list, error }));
  return {
    setModels(next, state) {
      models = next;
      list = state;
      render();
    },
    models: () => models,
    selectedId: deps.selectedId,
    selectedModel,
    setError(message) {
      error = message;
      render();
    },
    clearError() {
      if (error === undefined) return;
      error = undefined;
      render();
    },
    render,
  };
}

/**
 * One GatewayClient per credential set (the engine's 401 latch is keyed on the
 * instance). `reset()` drops it so the next call builds a new one.
 */
export function memoClient(
  load: () => Promise<Credentials | undefined>,
  make: (creds: Credentials) => GatewayClient,
): { get(): Promise<GatewayClient | undefined>; reset(): void } {
  let memo: { url: string; token: string; client: GatewayClient } | undefined;
  return {
    async get() {
      const creds = await load();
      if (!creds) return undefined;
      if (memo?.url !== creds.url || memo.token !== creds.token) {
        memo = { url: creds.url, token: creds.token, client: make(creds) };
      }
      return memo.client;
    },
    reset() {
      memo = undefined;
    },
  };
}
