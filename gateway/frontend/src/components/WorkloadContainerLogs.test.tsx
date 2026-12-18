// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { act, cleanup, render, screen } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import type {
  WorkloadContainer,
  WorkloadContainerLogBatch,
  WorkloadContainerLogState,
} from '../api';
import { messages } from '../i18n';
import { WorkloadContainerLogs } from './WorkloadContainerLogs';

afterEach(cleanup);

const container = { id: 'c1', slug: 'web', name: 'Web' } as WorkloadContainer;

describe.each(['de', 'en'] as const)('WorkloadContainerLogs [%s]', (locale) => {
  const t = messages[locale];

  function setup() {
    let pushBatch: (b: WorkloadContainerLogBatch) => void = () => {};
    let pushState: (s: WorkloadContainerLogState) => void = () => {};
    let pushStatus: (s: 'open' | 'error') => void = () => {};
    const unsubscribe = vi.fn();
    const api = {
      subscribeWorkloadContainerLogs: vi.fn(
        (
          _id: string,
          onBatch: (b: WorkloadContainerLogBatch) => void,
          onState: (s: WorkloadContainerLogState) => void,
          onStatus?: (s: 'open' | 'error') => void,
        ) => {
          pushBatch = onBatch;
          pushState = onState;
          pushStatus = onStatus ?? (() => {});
          return unsubscribe;
        },
      ),
    };
    const onClose = vi.fn();
    const view = render(
      <WorkloadContainerLogs t={t} api={api} container={container} onClose={onClose} />,
    );
    return {
      api,
      unsubscribe,
      view,
      batch: (b: WorkloadContainerLogBatch) => act(() => pushBatch(b)),
      state: (s: WorkloadContainerLogState) => act(() => pushState(s)),
      status: (s: 'open' | 'error') => act(() => pushStatus(s)),
    };
  }

  it('opens the live log panel and renders masked entries as received', () => {
    const h = setup();
    expect(h.api.subscribeWorkloadContainerLogs).toHaveBeenCalledTimes(1);
    expect(h.api.subscribeWorkloadContainerLogs.mock.calls[0][0]).toBe('c1');
    h.state('streaming');
    h.batch({
      scrollback: true,
      entries: [
        { at: '2026-12-18T10:00:00Z', stream: 'stdout', text: 'token=${secret:API_TOKEN}\n' },
        { stream: 'stderr', text: 'auth ${registry_auth} ${registry_password}\n' },
      ],
    });
    const log = screen.getByRole('log');
    expect(log).toHaveTextContent('token=${secret:API_TOKEN}');
    expect(log).toHaveTextContent('auth ${registry_auth} ${registry_password}');
  });

  it('renders lifecycle events distinguishably from stdout and stderr', () => {
    const h = setup();
    h.state('streaming');
    h.batch({
      scrollback: true,
      entries: [
        { stream: 'event', event: 'started' },
        { stream: 'stdout', text: 'out\n' },
        { stream: 'stderr', text: 'err\n' },
        { stream: 'event', event: 'exited', exit_code: 137 },
        { stream: 'event', event: 'stopped' },
        { stream: 'event', event: 'dropped', dropped_bytes: 42 },
      ],
    });
    const log = screen.getByRole('log');
    expect(log).toHaveTextContent(t.workloadContainerLogEventStarted);
    expect(log).toHaveTextContent(t.workloadContainerLogEventExited(137));
    expect(log).toHaveTextContent(t.workloadContainerLogEventStopped);
    expect(log).toHaveTextContent(t.runtimeLogsDropped(42));
    // The event lines are not the plain output lines, and stderr is marked.
    expect(screen.getByText(`── ${t.workloadContainerLogEventStarted} ──`)).toBeInTheDocument();
    expect(screen.getByTitle(t.workloadContainerLogStderr)).toHaveTextContent('err');
    expect(screen.queryByTitle('started')).not.toBeInTheDocument();
    // No process command block for a container.
    expect(screen.queryByText(t.runtimeCommandTitle)).not.toBeInTheDocument();
    expect(screen.queryByText(t.runtimeCommandNotRetained)).not.toBeInTheDocument();
  });

  it('shows an exit without a reported code as "exited", never as code 0', () => {
    const h = setup();
    h.state('streaming');
    h.batch({ scrollback: true, entries: [{ stream: 'event', event: 'exited' }] });
    const log = screen.getByRole('log');
    expect(screen.getByText(`── ${t.workloadContainerLogEventExited()} ──`)).toBeInTheDocument();
    expect(log).not.toHaveTextContent(t.workloadContainerLogEventExited(0));
  });

  it('explains an unsupported agent and a lost connection', () => {
    const h = setup();
    h.state('unsupported');
    expect(screen.getByText(t.runtimeLogsUnsupported)).toBeInTheDocument();
    h.status('error');
    expect(screen.getByText(t.runtimeLogsDisconnected)).toBeInTheDocument();
  });

  it('uses container wording for the title and intro', () => {
    setup();
    expect(screen.getByText(`${t.workloadContainerLogsDialogTitle} — Web`)).toBeInTheDocument();
    expect(screen.getByText(t.workloadContainerLogsIntro)).toBeInTheDocument();
    expect(screen.queryByText(t.runtimeLogsIntro)).not.toBeInTheDocument();
  });

  it('unsubscribes when unmounted', () => {
    const h = setup();
    h.view.unmount();
    expect(h.unsubscribe).toHaveBeenCalledTimes(1);
  });
});
