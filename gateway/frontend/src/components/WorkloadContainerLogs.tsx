// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useCallback } from 'react';
import type { RuntimeLogEntry, WorkloadContainer, WorkloadContainerLogEntry } from '../api';
import type { PortalApi, Translation } from './shared/types';
import { RuntimeLogView, type RuntimeLogSubscribe } from './RuntimeLogView';

// A container entry as the log view reads it. The wire `stream` names the
// channel (stdout, stderr or event); the view's own `stream` is a runtime log
// FILE name, so the channel moves to `channel` and every entry belongs to the
// one output the view shows. Text is passed on exactly as received: secrets
// arrive already masked and are never touched here.
function toViewEntry(e: WorkloadContainerLogEntry): RuntimeLogEntry {
  const channel = e.stream === 'stderr' || e.stream === 'event' ? e.stream : 'stdout';
  return {
    at: e.at,
    text: e.text,
    event: e.event,
    exit_code: e.exit_code,
    dropped_bytes: e.dropped_bytes,
    channel,
  };
}

// The live log of one container, in the same dialog as a runtime process's.
// Mounting it subscribes -- which is what makes the agent stream -- and
// unmounting stops the stream, so the caller mounts it only while open.
export function WorkloadContainerLogs({
  t,
  api,
  container,
  onClose,
}: Readonly<{
  t: Translation;
  api: Pick<PortalApi, 'subscribeWorkloadContainerLogs'>;
  container: WorkloadContainer;
  onClose: () => void;
}>) {
  const id = container.id;
  const subscribe = useCallback<RuntimeLogSubscribe>(
    (onBatch, onState, onStatus) =>
      api.subscribeWorkloadContainerLogs(
        id,
        (batch) =>
          onBatch({
            spec_id: id,
            scrollback: batch.scrollback,
            entries: batch.entries.map(toViewEntry),
          }),
        onState,
        onStatus,
      ),
    [api, id],
  );
  return (
    <RuntimeLogView
      open
      onClose={onClose}
      t={t}
      title={container.name || container.slug}
      subscribe={subscribe}
      commands={false}
      heading={t.workloadContainerLogsDialogTitle}
      intro={t.workloadContainerLogsIntro}
    />
  );
}
