// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { act, renderHook } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import type { WorkloadImageProblem } from '../../api';
import { useWorkloadImageProblemCount } from './useWorkloadImageProblemCount';

const row = (severity: string): WorkloadImageProblem => ({
  key: `k${Math.random()}`,
  kind: 'copy_failed',
  severity,
  code: 'image.copy_stalled',
  remedy: '',
  since: '',
  actions: [],
});

afterEach(() => {
  vi.useRealTimers();
});

describe('useWorkloadImageProblemCount', () => {
  it('counts problems only, polls every interval and stops on unmount', async () => {
    vi.useFakeTimers();
    const list = vi.fn(async () => [row('problem'), row('problem'), row('info')]);
    const { result, unmount } = renderHook(() => useWorkloadImageProblemCount(list, true, 1000));
    await act(async () => {});
    expect(result.current.count).toBe(2);
    expect(list).toHaveBeenCalledTimes(1);
    await act(async () => {
      await vi.advanceTimersByTimeAsync(1000);
    });
    expect(list).toHaveBeenCalledTimes(2);
    act(() => result.current.refresh());
    await act(async () => {});
    expect(list).toHaveBeenCalledTimes(3);
    unmount();
    await act(async () => {
      await vi.advanceTimersByTimeAsync(5000);
    });
    expect(list).toHaveBeenCalledTimes(3);
  });

  it('does not poll while disabled and keeps the last count on a failed poll', async () => {
    vi.useFakeTimers();
    const off = vi.fn(async () => []);
    renderHook(() => useWorkloadImageProblemCount(off, false, 1000));
    await act(async () => {
      await vi.advanceTimersByTimeAsync(5000);
    });
    expect(off).not.toHaveBeenCalled();

    const list = vi
      .fn()
      .mockResolvedValueOnce([row('problem')])
      .mockRejectedValue(new Error('x'));
    const { result } = renderHook(() => useWorkloadImageProblemCount(list, true, 1000));
    await act(async () => {});
    expect(result.current.count).toBe(1);
    await act(async () => {
      await vi.advanceTimersByTimeAsync(1000);
    });
    expect(result.current.count).toBe(1);
  });
});
