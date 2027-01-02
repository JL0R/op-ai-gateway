// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useCallback, useEffect, useState } from 'react';
import type { WorkloadImageProblem } from '../../api';

export const PROBLEM_COUNT_POLL_MS = 60_000;

/**
 * The number of open workload image problems (severity "problem"; info rows
 * are not counted) for the nav badge. Reads once and then every 60 s while
 * `enabled` (the workload and storage modules are on); a failed poll keeps the
 * last count and is silent; refresh() reads at once (after an action in the panel). The interval is cleared on unmount or when
 * `enabled` turns off.
 */
export function useWorkloadImageProblemCount(
  list: () => Promise<WorkloadImageProblem[]>,
  enabled: boolean,
  intervalMs: number = PROBLEM_COUNT_POLL_MS,
): { count: number; refresh: () => void } {
  const [count, setCount] = useState(0);
  const [tickNo, setTickNo] = useState(0);
  const refresh = useCallback(() => setTickNo((n) => n + 1), []);
  useEffect(() => {
    if (!enabled) {
      setCount(0);
      return;
    }
    let cancelled = false;
    let seq = 0;
    const tick = () => {
      const mine = ++seq;
      list()
        .then((rows) => {
          if (cancelled || mine !== seq) return;
          setCount(rows.filter((p) => p.severity !== 'info').length);
        })
        .catch(() => {
          /* silent: keep the last count on a transient error */
        });
    };
    tick();
    const id = setInterval(tick, intervalMs);
    return () => {
      cancelled = true;
      clearInterval(id);
    };
  }, [list, enabled, intervalMs, tickNo]);
  return { count, refresh };
}
