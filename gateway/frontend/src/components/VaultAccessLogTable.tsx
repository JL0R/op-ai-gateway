// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useEffect } from 'react';
import type { VaultAccess } from '../api';
import type { Translation } from './shared/types';
import { formatDate } from './shared/format';
import { ListTable, listTableLabels, type ListColumn } from './shared/ListTable';
import { useResource } from './shared/useResource';
import { useToast } from './shared/ToastProvider';

// The access log of one vault entry (never a value). `load` must be stable.
export function VaultAccessLogTable({
  t,
  load,
}: Readonly<{ t: Translation; load: () => Promise<VaultAccess[]> }>) {
  const { showError } = useToast();
  const { data, error, loading } = useResource(() => load(), [load, t], t);
  useEffect(() => {
    if (error) showError(error);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [error]);
  const columns: ListColumn<VaultAccess>[] = [
    {
      id: 'at',
      label: t.vaultLogAt,
      value: (r) => r.at,
      render: (r) => formatDate(r.at, r.at),
    },
    { id: 'kind', label: t.vaultLogKind, value: (r) => r.kind, filter: 'enum' },
    { id: 'outcome', label: t.vaultLogOutcome, value: (r) => r.outcome, filter: 'enum' },
    { id: 'bytes', label: t.vaultLogBytes, value: (r) => String(r.bytes), numeric: true },
    {
      id: 'session',
      label: t.vaultLogSession,
      value: (r) => r.agent_session_id,
      render: (r) => <span style={{ fontFamily: 'monospace' }}>{r.agent_session_id}</span>,
    },
    { id: 'user', label: t.agentSessionUser, value: (r) => r.user_id, defaultHidden: true },
  ];
  return (
    <ListTable
      rows={data ?? []}
      columns={columns}
      rowKey={(r) => r.id}
      storageKey="op.vaultLog"
      labels={listTableLabels(t, { empty: t.vaultLogEmpty })}
      loading={loading && data === null}
    />
  );
}
