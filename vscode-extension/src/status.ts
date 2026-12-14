// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import * as vscode from 'vscode';

export type StatusState = 'signedOut' | 'reachable' | 'unreachable';

export class StatusBar implements vscode.Disposable {
  private readonly item = vscode.window.createStatusBarItem(vscode.StatusBarAlignment.Right, 50);

  constructor() {
    this.item.command = 'opAiGateway.refreshModels';
    this.set('signedOut');
    this.item.show();
  }

  set(state: StatusState, detail?: string): void {
    this.item.text =
      state === 'signedOut'
        ? '$(circle-slash) OP AI Gateway'
        : state === 'reachable'
          ? '$(check) OP AI Gateway'
          : '$(warning) OP AI Gateway';
    const tip =
      state === 'signedOut'
        ? 'Signed out. Run "OP AI Gateway: Sign in".'
        : state === 'reachable'
          ? 'Signed in, gateway reachable.'
          : 'Signed in, gateway unreachable.';
    this.item.tooltip = detail ? `${tip}\n${detail}` : tip;
  }

  dispose(): void {
    this.item.dispose();
  }
}
