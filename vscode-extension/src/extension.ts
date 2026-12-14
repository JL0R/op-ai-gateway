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
import { createWarningReporter } from './warnings';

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

  // The last handoff refusal stays visible in the tooltip until a sign-in
  // succeeds.
  let handoffWarning: string | undefined;
  let generation = 0;
  const reportWarnings = createWarningReporter((m) => out.appendLine(m));

  const refresh = async (): Promise<void> => {
    const mine = ++generation;
    const creds = await loadCredentials(secrets, state);
    if (mine !== generation) return;
    if (!creds) {
      models = [];
      status.set('signedOut', handoffWarning);
      modelsChanged.fire();
      return;
    }
    const client = new GatewayClient(creds);
    let failure: string | undefined;
    let result: GatewayModel[] = [];
    try {
      result = await client.listModels();
    } catch (e) {
      failure = e instanceof Error ? e.message : 'Gateway unreachable';
    }
    if (mine !== generation) return; // a newer refresh superseded this one
    models = result;
    if (failure === undefined) {
      reportWarnings(client);
      status.set(
        'reachable',
        [`${models.length} models`, handoffWarning].filter(Boolean).join('\n'),
      );
    } else {
      out.appendLine(`Model list failed: ${failure}`);
      status.set('unreachable', [failure, handoffWarning].filter(Boolean).join('\n'));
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
    handoffWarning = m;
  };

  context.subscriptions.push(
    out,
    status,
    modelsChanged,
    vscode.lm.registerLanguageModelChatProvider('op-ai-gateway', provider),
    vscode.commands.registerCommand('opAiGateway.signIn', async () => {
      const handoff = await consumeHandoff(storageDir, secrets, state, warn);
      const creds = handoff ?? (await prompt());
      if (creds) {
        if (!handoff) await storeCredentials(creds, secrets, state);
        handoffWarning = undefined;
      }
      await refresh();
    }),
    vscode.commands.registerCommand('opAiGateway.signOut', async () => {
      await signOut(secrets, state);
      await refresh();
    }),
    vscode.commands.registerCommand('opAiGateway.refreshModels', refresh),
  );

  void (async () => {
    try {
      if (await consumeHandoff(storageDir, secrets, state, warn)) handoffWarning = undefined;
    } catch {
      warn('Handoff file could not be consumed.');
    }
    await refresh();
  })();
}

export function deactivate(): void {}
