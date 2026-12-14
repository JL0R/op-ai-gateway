// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import * as vscode from 'vscode';
import {
  consumeHandoff,
  loadCredentials,
  normalizeUrl,
  signOut,
  storeCredentials,
  type Credentials,
} from './auth';
import { GatewayClient, type GatewayModel } from './gatewayClient';
import { StatusBar } from './status';

export function activate(context: vscode.ExtensionContext): void {
  const out = vscode.window.createOutputChannel('OP AI Gateway');
  const status = new StatusBar();
  const secrets = context.secrets;
  const state = context.globalState;
  const storageDir = context.globalStorageUri.fsPath;
  let models: GatewayModel[] = [];
  const modelsChanged = new vscode.EventEmitter<void>();

  // Placeholder so the languageModelChatProviders contribution is valid; the
  // real provider replaces it later.
  const provider: vscode.LanguageModelChatProvider = {
    onDidChangeLanguageModelChatInformation: modelsChanged.event,
    provideLanguageModelChatInformation: async () => [],
    provideLanguageModelChatResponse: async () => {},
    provideTokenCount: async () => 0,
  };

  const refresh = async (): Promise<void> => {
    const creds = await loadCredentials(secrets, state);
    if (!creds) {
      models = [];
      status.set('signedOut');
      modelsChanged.fire();
      return;
    }
    const client = new GatewayClient(creds);
    try {
      models = await client.listModels();
      for (const w of client.warnings) out.appendLine(w);
      status.set('reachable', `${models.length} models`);
    } catch (e) {
      models = [];
      const msg = e instanceof Error ? e.message : 'Gateway unreachable';
      out.appendLine(`Model list failed: ${msg}`);
      status.set('unreachable', msg);
    }
    modelsChanged.fire();
  };

  const prompt = async (): Promise<Credentials | undefined> => {
    const url = await vscode.window.showInputBox({
      title: 'OP AI Gateway: URL',
      prompt: 'Gateway URL, e.g. https://gateway.example.com',
      ignoreFocusOut: true,
      validateInput: (v) => (normalizeUrl(v) ? undefined : 'Enter an http(s) URL'),
    });
    const normalized = normalizeUrl(url);
    if (!normalized) return undefined;
    const token = await vscode.window.showInputBox({
      title: 'OP AI Gateway: token',
      prompt: 'API token',
      password: true,
      ignoreFocusOut: true,
    });
    if (!token?.trim()) return undefined;
    return { url: normalized, token: token.trim() };
  };

  const warn = (m: string) => {
    out.appendLine(m);
    status.set('signedOut', m);
  };

  context.subscriptions.push(
    out,
    status,
    modelsChanged,
    vscode.lm.registerLanguageModelChatProvider('op-ai-gateway', provider),
    vscode.commands.registerCommand('opAiGateway.signIn', async () => {
      const creds = (await consumeHandoff(storageDir, secrets, state, warn)) ?? (await prompt());
      if (creds) await storeCredentials(creds, secrets, state);
      await refresh();
    }),
    vscode.commands.registerCommand('opAiGateway.signOut', async () => {
      await signOut(secrets, state);
      await refresh();
    }),
    vscode.commands.registerCommand('opAiGateway.refreshModels', refresh),
  );

  void (async () => {
    await consumeHandoff(storageDir, secrets, state, warn);
    await refresh();
  })();
}

export function deactivate(): void {}
