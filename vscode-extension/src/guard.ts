// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Warns while GitHub Copilot's own models are usable: requests to them bypass
// the gateway. Only types come from `vscode`; the UI is injected.
import type * as vscode from 'vscode';

export const DIRECT_COPILOT_WARNING =
  'GitHub Copilot ist direkt nutzbar – Anfragen laufen dann am Gateway vorbei. Melde VS Code bei GitHub Copilot ab.';

export const DIRECT_COPILOT_COMPLETIONS_HINT =
  'Copilots eigene Code-Vervollständigung ist noch an. `gateway-connect vscode update` schaltet sie ab.';

/**
 * True while Copilot's own completions can still fire: `github.copilot.enable`
 * (language key, else "*", else on) or next edit suggestions. Off only when
 * "*" is false with no language switched on, and NES is false.
 */
export function copilotCompletionsOn(enable: unknown, nes: unknown): boolean {
  let enableOff = false;
  if (typeof enable === 'object' && enable !== null) {
    const map = enable as Record<string, unknown>;
    enableOff = map['*'] === false && !Object.values(map).some((v) => v === true);
  }
  return !(enableOff && nes === false);
}

type Lm = Pick<typeof vscode.lm, 'selectChatModels'>;

/** True when a `copilot`-vendor model is selectable, i.e. VS Code is signed in to GitHub Copilot. */
export async function checkDirectCopilot(lm: Lm): Promise<boolean> {
  return (await lm.selectChatModels({ vendor: 'copilot' })).length > 0;
}

export interface GuardUi {
  /** Shows the persistent warning status-bar item with this tooltip. */
  show(tooltip: string): void;
  hide(): void;
  notify(message: string): void;
}

/**
 * Returns a check to run on activation and on every lm.onDidChangeChatModels.
 * The item follows the latest result; the notification comes once per session.
 * A failed lookup leaves the state unchanged.
 */
export function createDirectCopilotGuard(
  lm: Lm,
  ui: GuardUi,
  completionsOn: () => boolean = () => false,
): () => Promise<void> {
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
    const message = completionsOn()
      ? `${DIRECT_COPILOT_WARNING}\n${DIRECT_COPILOT_COMPLETIONS_HINT}`
      : DIRECT_COPILOT_WARNING;
    ui.show(message);
    if (!notified) {
      notified = true;
      ui.notify(message);
    }
  };
}
