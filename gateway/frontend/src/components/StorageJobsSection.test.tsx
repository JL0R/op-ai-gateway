// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { act, cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { StorageJobsSection } from './StorageJobsSection';
import { messages } from '../i18n';
import type { StorageJob } from '../api';

const t = messages.de;
afterEach(cleanup);

function job(over: Partial<StorageJob>): StorageJob {
  return {
    id: 'j1',
    kind: 'upload',
    state: 'running',
    initiated_by: 'u1',
    initiated_by_name: 'Ada',
    source_server_id: '',
    target_server_id: 'srv_1',
    package_id: 'p1',
    error_code: '',
    error_message: '',
    package: { name: 'qwen', category: 'chat' },
    bytes_total: 100,
    created_at: '2026-01-01T00:00:00Z',
    started_at: null,
    finished_at: null,
    ...over,
  };
}

const progress = {
  phase: 'transferring',
  bytes_done: 1024,
  bytes_total: 4096,
  rate_bps: 2048,
  eta_seconds: 90,
  current_file: 'm.gguf',
  updated_at: '2026-01-01T00:00:00Z',
};

describe('StorageJobsSection', () => {
  it('renders progress, and stops polling once nothing is active', async () => {
    const active = [job({ progress })];
    const listStorageJobs = vi.fn(async (_id: string, opts: { active?: boolean } = {}) =>
      opts.active ? active.splice(0, active.length) : [],
    );
    // First poll wait: let the test decide when it ends.
    let tick: () => void = () => undefined;
    const sleep = vi.fn(
      () =>
        new Promise<void>((resolve) => {
          tick = resolve;
        }),
    );
    render(
      <StorageJobsSection
        t={t}
        api={{ listStorageJobs, cancelStorageJob: vi.fn() } as never}
        serverId="srv_1"
        scope="storage"
        sleep={sleep}
      />,
    );
    const row = await screen.findByTestId('storage-active-job-j1');
    expect(row).toHaveTextContent('qwen');
    expect(row).toHaveTextContent(t.storageJobPhaseTransferring);
    expect(row).toHaveTextContent('1.00 KiB / 4.00 KiB');
    expect(row).toHaveTextContent('2.00 KiB/s');
    expect(row).toHaveTextContent('1:30');
    expect(row).toHaveTextContent('m.gguf');
    expect(sleep).toHaveBeenCalledWith(1000, expect.anything());
    const before = listStorageJobs.mock.calls.length;
    await act(async () => {
      tick();
    });
    // The second poll sees no active job and ends the loop.
    await screen.findByText(t.storageJobsNoneActive);
    const after = listStorageJobs.mock.calls.length;
    expect(after).toBeGreaterThan(before);
    expect(sleep).toHaveBeenCalledTimes(1);
  });

  it('stops polling on unmount', async () => {
    const listStorageJobs = vi.fn(async (_id: string, opts: { active?: boolean } = {}) =>
      opts.active ? [job({ progress })] : [],
    );
    let release: () => void = () => undefined;
    const sleep = vi.fn(
      (_ms: number, signal: AbortSignal) =>
        new Promise<void>((resolve, reject) => {
          release = resolve;
          signal.addEventListener('abort', () => reject(new Error('aborted')));
        }),
    );
    const { unmount } = render(
      <StorageJobsSection
        t={t}
        api={{ listStorageJobs, cancelStorageJob: vi.fn() } as never}
        serverId="s"
        scope="storage"
        sleep={sleep}
      />,
    );
    await waitFor(() => expect(sleep).toHaveBeenCalledTimes(1));
    const calls = listStorageJobs.mock.calls.length;
    unmount();
    release();
    await Promise.resolve();
    expect(listStorageJobs.mock.calls).toHaveLength(calls);
  });

  it('cancels an active job', async () => {
    const cancelStorageJob = vi.fn(async () => undefined);
    const listStorageJobs = vi.fn(async (_id: string, opts: { active?: boolean } = {}) =>
      opts.active ? [job({ progress })] : [],
    );
    const sleep = vi.fn(() => new Promise<void>(() => undefined));
    render(
      <StorageJobsSection
        t={t}
        api={{ listStorageJobs, cancelStorageJob } as never}
        serverId="s"
        scope="storage"
        sleep={sleep}
        canManage
      />,
    );
    const btn = await screen.findByRole('button', { name: t.storageJobsCancel });
    fireEvent.click(btn);
    fireEvent.click(btn);
    await waitFor(() => expect(cancelStorageJob).toHaveBeenCalledWith('j1'));
    expect(cancelStorageJob).toHaveBeenCalledTimes(1);
  });

  it('shows the history with localized errors and loads more', async () => {
    const hist = (n: number) =>
      Array.from({ length: n }, (_, i) =>
        job({
          id: `h${i}`,
          state: 'failed',
          error_code: 'job.cancelled_installed',
          package: { name: `pkg${i}` },
        }),
      );
    const listStorageJobs = vi.fn(
      async (_id: string, opts: { active?: boolean; limit?: number } = {}) =>
        opts.active ? [] : hist(opts.limit ?? 0),
    );
    render(
      <StorageJobsSection
        t={t}
        api={{ listStorageJobs, cancelStorageJob: vi.fn() } as never}
        serverId="s"
        scope="storage"
      />,
    );
    expect(await screen.findAllByText(t.errorJobCancelledInstalled)).toHaveLength(50);
    fireEvent.click(screen.getByRole('button', { name: t.storageJobsLoadMore }));
    await waitFor(() =>
      expect(screen.getAllByText(t.errorJobCancelledInstalled)).toHaveLength(100),
    );
  });

  it('hides cancel when the caller cannot manage the server', async () => {
    const listStorageJobs = vi.fn(async (_id: string, opts: { active?: boolean } = {}) =>
      opts.active ? [job({ progress })] : [],
    );
    const getStorageCatalog = vi.fn(async () => ({ can_manage: false }));
    render(
      <StorageJobsSection
        t={t}
        api={{ listStorageJobs, cancelStorageJob: vi.fn(), getStorageCatalog } as never}
        serverId="s"
        scope="storage"
        sleep={() => new Promise<void>(() => undefined)}
      />,
    );
    await screen.findByTestId('storage-active-job-j1');
    await waitFor(() => expect(getStorageCatalog).toHaveBeenCalled());
    expect(screen.queryByRole('button', { name: t.storageJobsCancel })).not.toBeInTheDocument();
  });

  it('keeps polling after a transient fetch error', async () => {
    let calls = 0;
    const listStorageJobs = vi.fn(async (_id: string, opts: { active?: boolean } = {}) => {
      if (!opts.active) return [];
      calls++;
      if (calls === 1) throw new Error('boom');
      return [job({ progress })];
    });
    const waits: number[] = [];
    const sleep = vi.fn(async (ms: number) => {
      waits.push(ms);
      await new Promise((r) => setTimeout(r, 0));
      if (waits.length > 1) await new Promise<void>(() => undefined);
    });
    render(
      <StorageJobsSection
        t={t}
        api={{ listStorageJobs, cancelStorageJob: vi.fn() } as never}
        serverId="s"
        scope="storage"
        sleep={sleep}
      />,
    );
    expect(await screen.findByTestId('storage-active-job-j1')).toBeInTheDocument();
    expect(waits[0]).toBe(1000);
    expect(calls).toBe(2);
  });

  it('shows the error inline and caps the retry wait at 5 s', async () => {
    const listStorageJobs = vi.fn(async () => {
      throw new Error('down');
    });
    const waits: number[] = [];
    const sleep = vi.fn(async (ms: number) => {
      waits.push(ms);
      await new Promise((r) => setTimeout(r, 0));
      if (waits.length >= 5) await new Promise<void>(() => undefined);
    });
    render(
      <StorageJobsSection
        t={t}
        api={{ listStorageJobs, cancelStorageJob: vi.fn() } as never}
        serverId="s"
        scope="storage"
        sleep={sleep}
      />,
    );
    expect(await screen.findByText('down')).toBeInTheDocument();
    await waitFor(() => expect(waits).toEqual([1000, 2000, 4000, 5000, 5000]));
  });

  it('labels an extract job', async () => {
    const active = [job({ kind: 'storage_extract', progress })];
    const listStorageJobs = vi.fn(async (_id: string, opts: { active?: boolean } = {}) =>
      opts.active ? active.splice(0, active.length) : [],
    );
    render(
      <StorageJobsSection
        t={t}
        api={{ listStorageJobs, cancelStorageJob: vi.fn() } as never}
        serverId="srv_1"
        scope="storage"
        sleep={() => new Promise<void>(() => undefined)}
      />,
    );
    const row = await screen.findByTestId('storage-active-job-j1');
    expect(row).toHaveTextContent(t.storageJobKindExtract);
  });

  it('lists the copy jobs onto an AI server in the server scope and lets the viewer cancel', async () => {
    const copy = job({
      id: 'c1',
      kind: 'copy',
      source_server_id: 'st1',
      target_server_id: 'ai1',
      progress: { ...progress, phase: 'verifying' },
    });
    const listServerStorageJobs = vi.fn(async (_id: string, opts: { active?: boolean } = {}) =>
      opts.active ? [copy] : [],
    );
    const listStorageJobs = vi.fn(async () => []);
    const cancelStorageJob = vi.fn(async () => undefined);
    let tick: () => void = () => undefined;
    const sleep = vi.fn(
      () =>
        new Promise<void>((resolve) => {
          tick = resolve;
        }),
    );
    render(
      <StorageJobsSection
        t={t}
        api={{ listServerStorageJobs, listStorageJobs, cancelStorageJob } as never}
        serverId="ai1"
        scope="server"
        sleep={sleep}
      />,
    );
    const row = await screen.findByTestId('storage-active-job-c1');
    expect(row).toHaveTextContent(t.storageJobKindCopy);
    expect(row).toHaveTextContent(t.storageJobPhaseVerifying);
    expect(listServerStorageJobs).toHaveBeenCalledWith('ai1', { active: true });
    expect(listStorageJobs).not.toHaveBeenCalled();
    // No catalog read decides cancel here: it is offered right away.
    fireEvent.click(within(row).getByRole('button', { name: t.storageJobsCancel }));
    await waitFor(() => expect(cancelStorageJob).toHaveBeenCalledWith('c1'));
    tick();
  });

  it('labels a failed copy job by its code in the history', async () => {
    const failed = job({
      id: 'c2',
      kind: 'copy',
      state: 'failed',
      error_code: 'copy.hash_mismatch',
    });
    const listServerStorageJobs = vi.fn(async (_id: string, opts: { active?: boolean } = {}) =>
      opts.active ? [] : [failed],
    );
    render(
      <StorageJobsSection
        t={t}
        api={{ listServerStorageJobs, cancelStorageJob: vi.fn() } as never}
        serverId="ai1"
        scope="server"
        sleep={vi.fn()}
      />,
    );
    expect(await screen.findByText(t.errorCopyHashMismatch)).toBeInTheDocument();
  });
  it.each([
    ['importing', t.storageJobPhaseImporting],
    ['preparing', t.storageJobPhasePreparing],
  ])('labels the %s phase of an image copy', async (phase, text) => {
    const copy = job({ id: 'c9', kind: 'copy', progress: { ...progress, phase } });
    const listServerStorageJobs = vi.fn(async (_id: string, opts: { active?: boolean } = {}) =>
      opts.active ? [copy] : [],
    );
    render(
      <StorageJobsSection
        t={t}
        api={{ listServerStorageJobs, cancelStorageJob: vi.fn() } as never}
        serverId="ai1"
        scope="server"
        sleep={() => new Promise<void>(() => undefined)}
      />,
    );
    expect(await screen.findByTestId('storage-active-job-c9')).toHaveTextContent(text);
  });

  it('highlights the job named by the job query parameter', async () => {
    window.history.replaceState(null, '', '/storage-servers?server=ai1&job=c7');
    try {
      const jobs = [job({ id: 'c6', state: 'done' }), job({ id: 'c7', state: 'done' })];
      const listServerStorageJobs = vi.fn(async (_id: string, opts: { active?: boolean } = {}) =>
        opts.active ? [] : jobs,
      );
      render(
        <StorageJobsSection
          t={t}
          api={{ listServerStorageJobs, cancelStorageJob: vi.fn() } as never}
          serverId="ai1"
          scope="server"
          sleep={() => new Promise<void>(() => undefined)}
        />,
      );
      await waitFor(() => expect(screen.getByTestId('storage-history-job-c7')).toBeInTheDocument());
      expect(screen.getByTestId('storage-history-job-c7')).toHaveAttribute('aria-current', 'true');
      expect(screen.getByTestId('storage-history-job-c6')).not.toHaveAttribute('aria-current');
      // The address bar changes without a remount: the highlight follows.
      window.history.replaceState(null, '', '/storage-servers?server=ai1&job=c6');
      act(() => {
        window.dispatchEvent(new PopStateEvent('popstate'));
      });
      await waitFor(() =>
        expect(screen.getByTestId('storage-history-job-c6')).toHaveAttribute(
          'aria-current',
          'true',
        ),
      );
      expect(screen.getByTestId('storage-history-job-c7')).not.toHaveAttribute('aria-current');
    } finally {
      window.history.replaceState(null, '', '/');
    }
  });

  it('labels the scripting phase and the WSL target of a copy', async () => {
    const copy = job({
      id: 'c3',
      kind: 'copy',
      install_target: 'wsl:Ubuntu-24.04',
      progress: { ...progress, phase: 'scripting' },
    });
    const listServerStorageJobs = vi.fn(async (_id: string, opts: { active?: boolean } = {}) =>
      opts.active ? [copy] : [],
    );
    render(
      <StorageJobsSection
        t={t}
        api={{ listServerStorageJobs, cancelStorageJob: vi.fn() } as never}
        serverId="ai1"
        scope="server"
        sleep={() => new Promise<void>(() => undefined)}
      />,
    );
    const row = await screen.findByTestId('storage-active-job-c3');
    expect(row).toHaveTextContent(t.storageJobPhaseScripting);
    expect(row).toHaveTextContent('qwen · WSL Ubuntu-24.04');
  });

  it('shows the script log of a job collapsed, as plain monospace text without ANSI escapes', async () => {
    const log = '\u001b[31merror\u001b[0m: pip <b>failed</b>\u001b]0;title\u0007\nline two\u001bc';
    const failed = job({
      id: 'c4',
      kind: 'copy',
      state: 'failed',
      error_code: 'install.script_failed',
      script_log: log,
    });
    const listServerStorageJobs = vi.fn(async (_id: string, opts: { active?: boolean } = {}) =>
      opts.active ? [] : [failed],
    );
    render(
      <StorageJobsSection
        t={t}
        api={{ listServerStorageJobs, cancelStorageJob: vi.fn() } as never}
        serverId="ai1"
        scope="server"
        sleep={vi.fn()}
      />,
    );
    expect(await screen.findByText(t.errorInstallScriptFailed)).toBeInTheDocument();
    const toggle = screen.getByRole('button', { name: t.storageJobShowScriptLog });
    expect(toggle).toHaveAttribute('aria-expanded', 'false');
    expect(screen.queryByTestId('script-log-c4')).toBeNull();
    fireEvent.click(toggle);
    const pre = await screen.findByTestId('script-log-c4');
    expect(pre.tagName).toBe('PRE');
    expect(pre.textContent).toBe('error: pip <b>failed</b>\nline two');
    expect(pre.querySelector('b')).toBeNull();
    expect(screen.getByRole('button', { name: t.storageJobHideScriptLog })).toHaveAttribute(
      'aria-expanded',
      'true',
    );
  });

  it('hides the script log from a caller who cannot manage the server', async () => {
    const failed = job({ id: 'c5', state: 'failed', script_log: 'secret output' });
    const listStorageJobs = vi.fn(async (_id: string, opts: { active?: boolean } = {}) =>
      opts.active ? [] : [failed],
    );
    render(
      <StorageJobsSection
        t={t}
        api={{ listStorageJobs, cancelStorageJob: vi.fn() } as never}
        serverId="s"
        scope="storage"
        canManage={false}
        sleep={vi.fn()}
      />,
    );
    expect(await screen.findByText('chat/qwen')).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: t.storageJobShowScriptLog })).toBeNull();
    expect(screen.queryByText('secret output')).toBeNull();
  });

  it('labels a job with the variant and platform of its package', async () => {
    const build = (id: string, variant: string) =>
      job({
        id,
        kind: 'github_import',
        package: { name: 'llama', version: 'b6000', variant, platform: 'windows-x86_64' },
      });
    render(
      <StorageJobsSection
        t={t}
        api={
          {
            listStorageJobs: vi.fn(async (_id: string, opts: { active?: boolean } = {}) =>
              opts.active ? [build('j1', 'cuda'), build('j2', 'vulkan')] : [],
            ),
            cancelStorageJob: vi.fn(),
          } as never
        }
        serverId="srv_1"
        scope="storage"
        sleep={() => new Promise<void>(() => undefined)}
      />,
    );
    expect(await screen.findByTestId('storage-active-job-j1')).toHaveTextContent(
      'llama b6000 (cuda, windows-x86_64)',
    );
    expect(screen.getByTestId('storage-active-job-j2')).toHaveTextContent(
      'llama b6000 (vulkan, windows-x86_64)',
    );
  });

  it('shows the dependency wait reason of a queued active job', async () => {
    const queued = job({
      state: 'running',
      progress: { ...progress, phase: 'queued', reason: 'install.dependency_pending' },
    });
    render(
      <StorageJobsSection
        t={t}
        api={
          {
            listStorageJobs: vi.fn(async (_id: string, opts: { active?: boolean } = {}) =>
              opts.active ? [queued] : [],
            ),
            cancelStorageJob: vi.fn(),
          } as never
        }
        serverId="srv_1"
        scope="storage"
        sleep={() => new Promise<void>(() => undefined)}
      />,
    );
    const row = await screen.findByTestId('storage-active-job-j1');
    expect(row).toHaveTextContent(t.storageJobPhaseQueued);
    expect(row).toHaveTextContent(t.errorInstallDependencyPending);
  });

  it('shows a GitHub import waiting for the rate limit with its reset time', async () => {
    const reset = '2026-12-16T12:30:00Z';
    const waiting = job({
      kind: 'github_import',
      state: 'running',
      package: { name: 'llama', version: 'b4500' },
      progress: {
        ...progress,
        phase: 'queued',
        bytes_done: 0,
        reason: 'github.rate_limited',
        reset_at: reset,
      },
    });
    render(
      <StorageJobsSection
        t={t}
        api={
          {
            listStorageJobs: vi.fn(async (_id: string, opts: { active?: boolean } = {}) =>
              opts.active ? [waiting] : [],
            ),
            cancelStorageJob: vi.fn(),
          } as never
        }
        serverId="srv_1"
        scope="storage"
        sleep={() => new Promise<void>(() => undefined)}
      />,
    );
    const row = await screen.findByTestId('storage-active-job-j1');
    expect(row).toHaveTextContent(`${t.storageJobKindGitHubImport}: llama b4500`);
    expect(row).toHaveTextContent(t.storageJobWaitingGitHubRateLimit);
    expect(row).toHaveTextContent(t.githubRateLimitResetAt(new Date(reset).toLocaleString()));
    // It reads as a rate-limit wait, not as a job that has not started.
    expect(row).not.toHaveTextContent(`${t.storageJobPhaseQueued} ·`);
  });

  it('shows a rate-limit wait without a reset time when GitHub named none', async () => {
    const waiting = job({
      kind: 'github_import',
      state: 'running',
      progress: { ...progress, phase: 'queued', reason: 'github.rate_limited' },
    });
    render(
      <StorageJobsSection
        t={t}
        api={
          {
            listStorageJobs: vi.fn(async (_id: string, opts: { active?: boolean } = {}) =>
              opts.active ? [waiting] : [],
            ),
            cancelStorageJob: vi.fn(),
          } as never
        }
        serverId="srv_1"
        scope="storage"
        sleep={() => new Promise<void>(() => undefined)}
      />,
    );
    const row = await screen.findByTestId('storage-active-job-j1');
    expect(row).toHaveTextContent(t.storageJobWaitingGitHubRateLimit);
    // No reset line at all: not even its fixed wording (an unparsable time
    // would still render it).
    const resetPrefix = t.githubRateLimitResetAt('\u0000').split('\u0000')[0];
    expect(resetPrefix.length).toBeGreaterThan(5);
    expect(row).not.toHaveTextContent(resetPrefix);
  });

  it('labels the jobs the gateway created by itself with their reason', async () => {
    const rows = [
      job({
        id: 'r1',
        kind: 'storage_delete',
        state: 'done',
        initiated_by: '',
        initiated_by_name: '',
        package: { kind: 'binary', name: 'llama', version: 'b1', reason: 'retention' },
      }),
      job({
        id: 'r2',
        kind: 'github_import',
        state: 'done',
        initiated_by: '',
        initiated_by_name: '',
        package: { kind: 'binary', name: 'llama', version: 'b2', reason: 'auto_download' },
      }),
      job({ id: 'r3', kind: 'storage_delete', state: 'done', package: { name: 'qwen' } }),
    ];
    const active = [
      job({
        id: 'a1',
        kind: 'github_import',
        state: 'queued',
        package: { name: 'llama', version: 'b3', reason: 'auto_download' },
      }),
    ];
    const listStorageJobs = vi.fn(async (_id: string, opts: { active?: boolean } = {}) =>
      opts.active ? active : rows,
    );
    render(
      <StorageJobsSection
        t={t}
        api={{ listStorageJobs, cancelStorageJob: vi.fn() } as never}
        serverId="s"
        scope="storage"
        sleep={() => new Promise<void>(() => undefined)}
      />,
    );
    expect(await screen.findByText(t.storageJobReasonRetention)).toBeInTheDocument();
    const retention = screen.getByText(t.storageJobReasonRetention).closest('tr') as HTMLElement;
    expect(retention).toHaveTextContent('llama b1');
    const auto = screen.getAllByText(t.storageJobReasonAutoDownload);
    // The history row and the active job.
    expect(auto).toHaveLength(2);
    expect(screen.getByTestId('storage-active-job-a1')).toHaveTextContent(
      t.storageJobReasonAutoDownload,
    );
    const manual = screen.getByText('qwen').closest('tr') as HTMLElement;
    expect(manual).not.toHaveTextContent(t.storageJobReasonRetention);
  });
});
