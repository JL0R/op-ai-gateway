// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import * as vscode from 'vscode';
import {
  INSTALLED_SHA_KEY,
  consumeHandoff,
  loadCredentials,
  normalizeUrl,
  signOut,
  storeCredentials,
  type Credentials,
} from './auth';
import { pickerItems } from './completionPicker';
import { CompletionEngine } from './completions/engine';
import { createGhostState, memoClient, type ListState } from './ghost';
import { GatewayClient, type GatewayModel } from './gatewayClient';
import { DIRECT_COPILOT_WARNING, copilotCompletionsOn, createDirectCopilotGuard } from './guard';
import { createInlineProvider } from './inline';
import { GatewayChatProvider, type PartClasses } from './provider';
import { type InstalledBuild, runSelfUpdate } from './selfUpdate';
import { StatusBar } from './status';
import { createWarningReporter } from './warnings';

const REFRESH_INTERVAL_MS = 15 * 60 * 1000;
const UPDATE_INTERVAL_MS = 24 * 60 * 60 * 1000;
const SIGN_IN_ACTION = 'OP AI Gateway: Sign in';
const RELOAD_ACTION = 'Neu laden';
const EXTENSION_ID = 'op-ai-gateway.op-ai-gateway';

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
  const offerSignIn = (reason: 'signedOut' | 'rejected'): void => {
    if (signInOffered) return;
    signInOffered = true;
    const message =
      reason === 'signedOut'
        ? 'Not signed in to OP AI Gateway.'
        : 'OP AI Gateway rejected the token: sign in again.';
    void vscode.window.showErrorMessage(message, SIGN_IN_ACTION).then((pick) => {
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
  // The full list (chat and completion rows) lives in `ghost` for the picker
  // and the engine; the chat provider filters to chat rows itself.
  const setModels = (models: GatewayModel[], list: ListState): void => {
    ghost.setModels(models, list);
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
      setModels([], 'signedOut');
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
      setModels(result, 'loaded');
      reportWarnings(client);
      status.set(
        'reachable',
        [`${result.length} models`, handoffWarning].filter(Boolean).join('\n'),
      );
    } else {
      // A transient failure keeps the last list of the same gateway.
      if (listedUrl !== creds.url) {
        listedUrl = undefined;
        setModels([], 'notLoaded');
      }
      out.appendLine(`Model list failed: ${failure}`);
      status.set('unreachable', [failure, handoffWarning].filter(Boolean).join('\n'));
    }
  };

  let currentVersion = String(context.extension.packageJSON.version ?? '');
  // The build installed this session: not offered again before a reload, even
  // when the VSIX's own version differs from the gateway's manifest. Its
  // checksum is also stored (INSTALLED_SHA_KEY), which keys the check across
  // sessions.
  let installed: InstalledBuild | undefined;
  let updating = false;
  const selfUpdate = async (): Promise<void> => {
    if (updating) return;
    if (!vscode.workspace.getConfiguration('opAiGateway').get<boolean>('autoUpdate', true)) return;
    updating = true;
    let result: InstalledBuild | undefined;
    try {
      const creds = await loadCredentials(secrets, state);
      if (!creds) return;
      result = await runSelfUpdate(new GatewayClient(creds), currentVersion, {
        install: (path) =>
          Promise.resolve(
            vscode.commands.executeCommand(
              'workbench.extensions.installExtension',
              vscode.Uri.file(path),
            ),
          ),
        skip: installed,
        installedSha256: state.get<string>(INSTALLED_SHA_KEY),
        log: (m) => out.appendLine(m),
      });
      if (result) await state.update(INSTALLED_SHA_KEY, result.sha256);
    } catch (e) {
      // runSelfUpdate logs its own failures; this catches the VS Code calls around it.
      out.appendLine(`Self-update failed: ${e instanceof Error ? e.message : 'unknown error'}`);
    } finally {
      // Settled before the notification below, which may never be answered.
      updating = false;
    }
    if (!result) return;
    installed = result;
    const reported: unknown = vscode.extensions.getExtension(EXTENSION_ID)?.packageJSON?.version;
    currentVersion = typeof reported === 'string' && reported ? reported : result.version;
    out.appendLine(`Installed version ${result.version} from the gateway.`);
    const pick = await vscode.window.showInformationMessage(
      `OP AI Gateway wurde auf Version ${result.version} aktualisiert.`,
      RELOAD_ACTION,
    );
    if (pick === RELOAD_ACTION) {
      await vscode.commands.executeCommand('workbench.action.reloadWindow');
    }
  };

  const guardItem = vscode.window.createStatusBarItem(vscode.StatusBarAlignment.Right, 49);
  guardItem.text = '$(warning) GitHub Copilot direkt';
  guardItem.tooltip = DIRECT_COPILOT_WARNING;
  guardItem.backgroundColor = new vscode.ThemeColor('statusBarItem.warningBackground');
  const copilotOn = (): boolean => {
    const copilot = vscode.workspace.getConfiguration('github.copilot');
    return copilotCompletionsOn(copilot.get('enable'), copilot.get('nextEditSuggestions.enabled'));
  };
  const checkGuard = createDirectCopilotGuard(
    vscode.lm,
    {
      show: (tooltip) => {
        guardItem.tooltip = tooltip;
        guardItem.show();
      },
      hide: () => guardItem.hide(),
      notify: (m) => void vscode.window.showWarningMessage(m),
    },
    copilotOn,
  );

  // Ghost text. One GatewayClient per credential set: the engine's 401 latch is
  // keyed on the instance, so a changed token (new instance) lifts it.
  const completionConfig = () => vscode.workspace.getConfiguration('opAiGateway.completions');
  const ghostItem = vscode.window.createStatusBarItem(vscode.StatusBarAlignment.Right, 48);
  ghostItem.command = 'opAiGateway.selectCompletionModel';
  const ghost = createGhostState({
    selectedId: () => (completionConfig().get<string>('model') ?? '').trim(),
    show: (view) => {
      ghostItem.text = view.text;
      ghostItem.tooltip = view.tooltip;
      ghostItem.backgroundColor = view.warning
        ? new vscode.ThemeColor('statusBarItem.warningBackground')
        : undefined;
    },
  });
  const ghostClient = memoClient(
    () => loadCredentials(secrets, state),
    (creds) => new GatewayClient(creds),
  );
  const engine = new CompletionEngine({
    client: ghostClient.get,
    model: ghost.selectedModel,
    onUnauthorized: () => offerSignIn('rejected'),
    onError: (message) => {
      out.appendLine(message);
      ghost.setError(message);
    },
    onSuccess: ghost.clearError,
  });
  const inline = createInlineProvider({
    engine,
    modelId: ghost.selectedId,
    enable: () => completionConfig().get('enable'),
    relativePath: (uri) => vscode.workspace.asRelativePath(uri),
    makeItem: (text, position) =>
      new vscode.InlineCompletionItem(text, new vscode.Range(position, position)),
    invokeKind: vscode.InlineCompletionTriggerKind.Invoke,
  });
  ghost.render();
  ghostItem.show();

  const refreshTimer = setInterval(() => void refresh(), REFRESH_INTERVAL_MS);
  const updateTimer = setInterval(() => void selfUpdate(), UPDATE_INTERVAL_MS);

  const prompt = async (): Promise<Credentials | undefined> => {
    const url = await vscode.window.showInputBox({
      title: 'OP AI Gateway: URL',
      prompt: 'Gateway URL, e.g. https://gateway.example.com',
      ignoreFocusOut: true,
      validateInput: (v) =>
        normalizeUrl(v)
          ? undefined
          : 'Enter an https:// URL without credentials, query or fragment (http:// only for localhost or a loopback IP)',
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
    ghostItem,
    engine,
    { dispose: () => clearInterval(refreshTimer) },
    { dispose: () => clearInterval(updateTimer) },
    vscode.lm.registerLanguageModelChatProvider('op-ai-gateway', provider),
    vscode.lm.onDidChangeChatModels(() => void checkGuard()),
    vscode.languages.registerInlineCompletionItemProvider({ pattern: '**' }, inline),
    vscode.workspace.onDidChangeConfiguration((e) => {
      if (e.affectsConfiguration('opAiGateway.completions.model')) {
        ghost.clearError();
        ghost.render();
      }
      if (
        e.affectsConfiguration('github.copilot.enable') ||
        e.affectsConfiguration('github.copilot.nextEditSuggestions.enabled')
      ) {
        void checkGuard();
      }
    }),
    vscode.commands.registerCommand('opAiGateway.selectCompletionModel', async () => {
      const current = ghost.selectedId();
      const models = ghost.models();
      const items = pickerItems(models, current);
      const pick = await vscode.window.showQuickPick(
        items.map((i) => ({ label: i.label, description: i.description, id: i.id })),
        {
          title: 'OP AI Gateway: Select completion model',
          placeHolder:
            models.length === 0
              ? 'No models loaded (sign in or refresh models first)'
              : current === ''
                ? 'Off'
                : current,
        },
      );
      if (!pick) return;
      await completionConfig().update('model', pick.id, vscode.ConfigurationTarget.Global);
    }),
    vscode.commands.registerCommand('opAiGateway.signIn', async () => {
      const handoff = await consumeHandoff(storageDir, secrets, state, warn);
      const creds = handoff ?? (await prompt());
      if (creds) {
        if (!handoff) await storeCredentials(creds, secrets, state);
        handoffWarning = undefined;
      }
      ghostClient.reset();
      await refresh();
      if (creds) void selfUpdate();
    }),
    vscode.commands.registerCommand('opAiGateway.signOut', async () => {
      await signOut(secrets, state);
      ghostClient.reset();
      await refresh();
    }),
    // A manual refresh also lifts the ghost-text 401 latch (a fresh client
    // instance), so a token fixed on the gateway side works without a re-sign-in.
    vscode.commands.registerCommand('opAiGateway.refreshModels', async () => {
      ghostClient.reset();
      await refresh();
    }),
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
