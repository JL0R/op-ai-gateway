// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { describe, expect, it, vi } from 'vitest';
import { createPortalApi } from '../api';

describe('workload image problems api', () => {
  const key = 'copy_failed|w1|sha256:abc|image.copy_stalled|job_1';
  const encoded = 'copy_failed%7Cw1%7Csha256%3Aabc%7Cimage.copy_stalled%7Cjob_1';

  it('lists from {"data":[...]}', async () => {
    const fetcher = vi.fn().mockResolvedValue(
      new Response(JSON.stringify({ data: [{ key }] }), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      }),
    );
    const got = await createPortalApi(fetcher).listWorkloadImageProblems();
    expect(fetcher.mock.calls[0][0]).toBe('/api/portal/workload-image-problems');
    expect(got[0].key).toBe(key);
  });

  it('POSTs retry and dismiss with the key percent-encoded in the path', async () => {
    const fetcher = vi.fn().mockImplementation(async () => new Response(null, { status: 204 }));
    const api = createPortalApi(fetcher);
    await api.retryWorkloadImageProblem(key);
    await api.dismissWorkloadImageProblem(key);
    expect(fetcher.mock.calls[0][0]).toBe(`/api/portal/workload-image-problems/${encoded}/retry`);
    expect(fetcher.mock.calls[0][1].method).toBe('POST');
    expect(fetcher.mock.calls[1][0]).toBe(`/api/portal/workload-image-problems/${encoded}/dismiss`);
  });
});
