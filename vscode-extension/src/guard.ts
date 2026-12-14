// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Warns while GitHub Copilot's own models are usable: requests to them bypass
// the gateway. Only types come from `vscode`; the UI is injected.
import type * as vscode from 'vscode';

export const DIRECT_COPILOT_WARNING =
  'GitHub Copilot ist direkt nutzbar – Anfragen laufen dann am Gateway vorbei. Melde VS Code bei GitHub Copilot ab.';

type Lm = Pick<typeof vscode.lm, 'selectChatModels'>;

/** True when a `copilot`-vendor model is selectable, i.e. VS Code is signed in to GitHub Copilot. */
export async function checkDirectCopilot(lm: Lm): Promise<boolean> {
  return (await lm.selectChatModels({ vendor: 'copilot' })).length > 0;
}

export interface GuardUi {
  /** Shows the persistent warning status-bar item. */
  show(): void;
  hide(): void;
  notify(message: string): void;
}

/**
 * Returns a check to run on activation and on every lm.onDidChangeChatModels.
 * The item follows the latest result; the notification comes once per session.
 * A failed lookup leaves the state unchanged.
 */
export function createDirectCopilotGuard(lm: Lm, ui: GuardUi): () => Promise<void> {
  let seq = 0;
  let notified = false;
  return async () => {
    const mine = ++seq;
    let direct: boolean;
    try {
      direct = await checkDirectCopilot(lm);
    } catch {
      return;
    }
    if (mine !== seq) return; // a newer check superseded this one
    if (!direct) {
      ui.hide();
      return;
    }
    ui.show();
    if (!notified) {
      notified = true;
      ui.notify(DIRECT_COPILOT_WARNING);
    }
  };
}
