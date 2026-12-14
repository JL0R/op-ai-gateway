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
import { DIRECT_COPILOT_WARNING, createDirectCopilotGuard } from './guard';
import { GatewayChatProvider, type PartClasses } from './provider';
import { runSelfUpdate } from './selfUpdate';
import { StatusBar } from './status';
import { createWarningReporter } from './warnings';

const REFRESH_INTERVAL_MS = 15 * 60 * 1000;
const UPDATE_INTERVAL_MS = 24 * 60 * 60 * 1000;
const SIGN_IN_ACTION = 'OP AI Gateway: Sign in';
const RELOAD_ACTION = 'Neu laden';

// Part classes newer than the @types/vscode floor are looked up at runtime;
// without them data parts and thinking are dropped.
function partClasses(): PartClasses {
  const api = vscode as unknown as Record<string, unknown>;
  return {
    Text: vscode.LanguageModelTextPart,
    ToolCall: vscode.LanguageModelToolCallPart,
    ToolResult: vscode.LanguageModelToolResultPart,
    Data:
      typeof api.LanguageModelDataPart === 'function'
        ? (api.LanguageModelDataPart as PartClasses['Data'])
        : undefined,
    Thinking:
      typeof api.LanguageModelThinkingPart === 'function'
        ? (api.LanguageModelThinkingPart as PartClasses['Thinking'])
        : undefined,
  };
}

export function activate(context: vscode.ExtensionContext): void {
  const out = vscode.window.createOutputChannel('OP AI Gateway');
  const status = new StatusBar();
  const secrets = context.secrets;
  const state = context.globalState;
  const storageDir = context.globalStorageUri.fsPath;
  const modelsChanged = new vscode.EventEmitter<void>();
  const roles = vscode.LanguageModelChatMessageRole as unknown as Record<
    string,
    number | undefined
  >;

  let signInOffered = false;
  const offerSignIn = (): void => {
    if (signInOffered) return;
    signInOffered = true;
    void vscode.window
      .showErrorMessage('OP AI Gateway rejected the request: sign in again.', SIGN_IN_ACTION)
      .then((pick) => {
        signInOffered = false;
        if (pick === SIGN_IN_ACTION) void vscode.commands.executeCommand('opAiGateway.signIn');
      });
  };

  const provider = new GatewayChatProvider({
    parts: partClasses(),
    roles: {
      user: vscode.LanguageModelChatMessageRole.User,
      assistant: vscode.LanguageModelChatMessageRole.Assistant,
      system: roles.System,
    },
    client: async () => {
      const creds = await loadCredentials(secrets, state);
      return creds ? new GatewayClient(creds) : undefined;
    },
    onUnauthorized: offerSignIn,
    onDidChange: modelsChanged.event,
  });
  const setModels = (models: GatewayModel[]): void => {
    if (provider.setModels(models)) modelsChanged.fire();
  };
  // The gateway the current list came from: a failed refresh keeps that list.
  let listedUrl: string | undefined;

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
      listedUrl = undefined;
      setModels([]);
      status.set('signedOut', handoffWarning);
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
    if (failure === undefined) {
      listedUrl = creds.url;
      setModels(result);
      reportWarnings(client);
      status.set(
        'reachable',
        [`${result.length} models`, handoffWarning].filter(Boolean).join('\n'),
      );
    } else {
      // A transient failure keeps the last list of the same gateway.
      if (listedUrl !== creds.url) {
        listedUrl = undefined;
        setModels([]);
      }
      out.appendLine(`Model list failed: ${failure}`);
      status.set('unreachable', [failure, handoffWarning].filter(Boolean).join('\n'));
    }
  };

  let installedVersion = String(context.extension.packageJSON.version ?? '');
  let updating = false;
  const selfUpdate = async (): Promise<void> => {
    if (updating) return;
    if (!vscode.workspace.getConfiguration('opAiGateway').get<boolean>('autoUpdate', true)) return;
    const creds = await loadCredentials(secrets, state);
    if (!creds) return;
    updating = true;
    try {
      const result = await runSelfUpdate(new GatewayClient(creds), installedVersion, {
        install: (path) =>
          Promise.resolve(
            vscode.commands.executeCommand(
              'workbench.extensions.installExtension',
              vscode.Uri.file(path),
            ),
          ),
        log: (m) => out.appendLine(m),
      });
      if (!result) return;
      installedVersion = result.version;
      out.appendLine(`Installed version ${result.version} from the gateway.`);
      const pick = await vscode.window.showInformationMessage(
        `OP AI Gateway wurde auf Version ${result.version} aktualisiert.`,
        RELOAD_ACTION,
      );
      if (pick === RELOAD_ACTION) {
        await vscode.commands.executeCommand('workbench.action.reloadWindow');
      }
    } catch (e) {
      // runSelfUpdate logs its own failures; this catches the VS Code calls around it.
      out.appendLine(`Self-update failed: ${e instanceof Error ? e.message : 'unknown error'}`);
    } finally {
      updating = false;
    }
  };

  const guardItem = vscode.window.createStatusBarItem(vscode.StatusBarAlignment.Right, 49);
  guardItem.text = '$(warning) GitHub Copilot direkt';
  guardItem.tooltip = DIRECT_COPILOT_WARNING;
  guardItem.backgroundColor = new vscode.ThemeColor('statusBarItem.warningBackground');
  const checkGuard = createDirectCopilotGuard(vscode.lm, {
    show: () => guardItem.show(),
    hide: () => guardItem.hide(),
    notify: (m) => void vscode.window.showWarningMessage(m),
  });

  const refreshTimer = setInterval(() => void refresh(), REFRESH_INTERVAL_MS);
  const updateTimer = setInterval(() => void selfUpdate(), UPDATE_INTERVAL_MS);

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
    guardItem,
    { dispose: () => clearInterval(refreshTimer) },
    { dispose: () => clearInterval(updateTimer) },
    vscode.lm.registerLanguageModelChatProvider('op-ai-gateway', provider),
    vscode.lm.onDidChangeChatModels(() => void checkGuard()),
    vscode.commands.registerCommand('opAiGateway.signIn', async () => {
      const handoff = await consumeHandoff(storageDir, secrets, state, warn);
      const creds = handoff ?? (await prompt());
      if (creds) {
        if (!handoff) await storeCredentials(creds, secrets, state);
        handoffWarning = undefined;
      }
      await refresh();
      if (creds) void selfUpdate();
    }),
    vscode.commands.registerCommand('opAiGateway.signOut', async () => {
      await signOut(secrets, state);
      await refresh();
    }),
    vscode.commands.registerCommand('opAiGateway.refreshModels', refresh),
  );

  void checkGuard();

  void (async () => {
    try {
      if (await consumeHandoff(storageDir, secrets, state, warn)) handoffWarning = undefined;
    } catch {
      warn('Handoff file could not be consumed.');
    }
    await refresh();
    await selfUpdate();
  })();
}

export function deactivate(): void {}
