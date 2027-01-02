// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useEffect, useState } from 'react';
import { Alert, Box, Button, Stack, Typography } from '@mui/material';
import ContentCopyIcon from '@mui/icons-material/ContentCopy';
import { IMAGE_REGISTRY_HOST, type WorkloadImageProblem } from '../api';
import type { PortalApi, Translation } from './shared/types';
import { formatChatRunErrorCode, formatDate, formatPortalError } from './shared/format';
import { IconAction } from './shared/IconAction';
import { Panel } from './shared/Panel';
import { problemRemedy } from './workloadImageProblemRemedy';
import {
  WorkloadImageSwitchDialog,
  type WorkloadImageSwitchApi,
} from './WorkloadImageSwitchDialog';
import { useResource } from './shared/useResource';
import { useToast } from './shared/ToastProvider';

export type WorkloadImageProblemsApi = Pick<
  PortalApi,
  | 'listWorkloadImageProblems'
  | 'retryWorkloadImageProblem'
  | 'dismissWorkloadImageProblem'
  | 'forceWorkloadImageSwitch'
> &
  WorkloadImageSwitchApi;

const NOT_ALLOWED = 'image.not_allowed';

// The rows that count: severity "problem". Info rows are listed but not counted.
export function isCountedProblem(p: WorkloadImageProblem): boolean {
  return p.severity !== 'info';
}

function ProblemRow({
  t,
  problem,
  busy,
  onAction,
  onSwitch,
}: Readonly<{
  t: Translation;
  problem: WorkloadImageProblem;
  busy: boolean;
  onAction: (problem: WorkloadImageProblem, action: 'retry' | 'switch_now' | 'dismiss') => void;
  // Opens the switch dialog for the row's definition (the switch action).
  onSwitch: (problem: WorkloadImageProblem) => void;
}>) {
  const { showSuccess, showError } = useToast();
  // "Switch now" ends live work: it asks once more, as the switch dialog does.
  const [confirmingNow, setConfirmingNow] = useState(false);
  const allowEntry = problem.image ? `${IMAGE_REGISTRY_HOST}/${problem.image}` : '';
  async function copyEntry() {
    try {
      await navigator.clipboard.writeText(allowEntry);
      showSuccess(t.copied);
    } catch {
      showError(t.copyFailed);
    }
  }
  const where = [
    problem.definition_name,
    problem.server_name || problem.server_id,
    problem.image,
    problem.version,
  ]
    .filter(Boolean)
    .join(' · ');
  const actions = problem.actions ?? [];
  const remedy = problemRemedy(t, problem);
  return (
    <Box component="li" sx={{ listStyle: 'none', py: 1, borderBottom: 1, borderColor: 'divider' }}>
      <Stack direction="row" spacing={1} sx={{ alignItems: 'flex-start', flexWrap: 'wrap' }}>
        <Box sx={{ flex: 1, minWidth: 240 }}>
          {where && (
            <Typography variant="body2" sx={{ fontWeight: 700 }}>
              {where}
            </Typography>
          )}
          <Typography variant="body2" color={isCountedProblem(problem) ? 'error' : 'text.primary'}>
            {formatChatRunErrorCode(problem.code, t)}
          </Typography>
          {remedy && (
            <Typography variant="caption" color="text.secondary" component="div">
              {`${t.workloadImageProblemRemedy}: ${remedy}`}
            </Typography>
          )}
          {problem.retry_at && (
            <Typography variant="caption" color="text.secondary" component="div">
              {t.workloadImageProblemNextAttempt(formatDate(problem.retry_at, ''))}
            </Typography>
          )}
          {problem.since && !problem.since.startsWith('0001-') && (
            <Typography variant="caption" color="text.secondary" component="div">
              {formatDate(problem.since, '')}
            </Typography>
          )}
        </Box>
        {problem.code === NOT_ALLOWED && allowEntry && (
          <IconAction
            label={t.workloadImageRolloutCopyEntry}
            icon={<ContentCopyIcon fontSize="small" />}
            onClick={() => void copyEntry()}
          />
        )}
        {actions.includes('retry') && (
          <Button
            size="small"
            type="button"
            disabled={busy}
            aria-label={`${t.workloadImageProblemRetry}: ${where}`}
            onClick={() => onAction(problem, 'retry')}
          >
            {t.workloadImageProblemRetry}
          </Button>
        )}
        {actions.includes('switch') &&
          problem.definition_id &&
          problem.image &&
          problem.latest_version && (
            <Button
              size="small"
              type="button"
              disabled={busy}
              aria-label={`${t.workloadImageSwitchAction}: ${where}`}
              onClick={() => onSwitch(problem)}
            >
              {t.workloadImageSwitchAction}
            </Button>
          )}
        {actions.includes('switch_now') &&
          problem.switch_id &&
          (confirmingNow ? (
            <>
              <Button
                size="small"
                color="warning"
                variant="contained"
                type="button"
                disabled={busy}
                aria-label={`${t.workloadImageSwitchForceConfirm}: ${where}`}
                onClick={() => {
                  setConfirmingNow(false);
                  onAction(problem, 'switch_now');
                }}
              >
                {t.workloadImageSwitchForceConfirm}
              </Button>
              <Button size="small" type="button" onClick={() => setConfirmingNow(false)}>
                {t.cancel}
              </Button>
            </>
          ) : (
            <Button
              size="small"
              type="button"
              disabled={busy}
              aria-label={`${t.workloadImageProblemSwitchNow}: ${where}`}
              onClick={() => setConfirmingNow(true)}
            >
              {t.workloadImageProblemSwitchNow}
            </Button>
          ))}
        {actions.includes('dismiss') && (
          <Button
            size="small"
            type="button"
            disabled={busy}
            aria-label={`${t.workloadImageProblemDismiss}: ${where}`}
            onClick={() => onAction(problem, 'dismiss')}
          >
            {t.workloadImageProblemDismiss}
          </Button>
        )}
      </Stack>
    </Box>
  );
}

// The problems overview at the top of the Workload images view (spec §5.10):
// the open problems first, then the info rows, folded. Each row has its
// remedy and the actions the server offers.
export function WorkloadImageProblemsPanel({
  t,
  api,
  onChanged,
  refreshToken = 0,
}: Readonly<{
  t: Translation;
  api: WorkloadImageProblemsApi;
  onChanged?: () => void;
  // A change re-reads the list: the view bumps it after an action elsewhere
  // (a switch, a rollout, a storage toggle) that can open or close problems.
  refreshToken?: number;
}>) {
  const { showError } = useToast();
  const { data, error, reload } = useResource(
    () => api.listWorkloadImageProblems(),
    [api, t, refreshToken],
    t,
  );
  const [switching, setSwitching] = useState<WorkloadImageProblem | null>(null);
  const [busy, setBusy] = useState(false);
  const [showInfo, setShowInfo] = useState(false);
  useEffect(() => {
    if (error) showError(error);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [error]);

  async function act(problem: WorkloadImageProblem, action: 'retry' | 'switch_now' | 'dismiss') {
    setBusy(true);
    try {
      if (action === 'retry') await api.retryWorkloadImageProblem(problem.key);
      else if (action === 'dismiss') await api.dismissWorkloadImageProblem(problem.key);
      else await api.forceWorkloadImageSwitch(problem.switch_id ?? '');
      await reload();
      onChanged?.();
    } catch (err) {
      showError(formatPortalError(err, t));
      // A stale row (404 problem_not_found, 409 problem_action_unavailable) goes with a re-read.
      await reload();
      onChanged?.();
    } finally {
      setBusy(false);
    }
  }

  const list = data ?? [];
  const problems = list.filter(isCountedProblem);
  const infos = list.filter((p) => !isCountedProblem(p));
  return (
    <Panel
      titleId="workload-image-problems-heading"
      title={t.workloadImageProblemsTitle}
      subtitle={problems.length > 0 ? t.workloadImageProblemsCount(problems.length) : undefined}
    >
      {error && data === null && <Alert severity="error">{t.workloadImageProblemLoadFailed}</Alert>}
      {data && list.length === 0 && (
        <Typography variant="body2">{t.workloadImageProblemsNone}</Typography>
      )}
      {problems.length > 0 && (
        <Box component="ul" aria-label={t.workloadImageProblemsTitle} sx={{ p: 0, m: 0 }}>
          {problems.map((p) => (
            <ProblemRow
              key={p.key}
              t={t}
              problem={p}
              busy={busy}
              onAction={(x, a) => void act(x, a)}
              onSwitch={setSwitching}
            />
          ))}
        </Box>
      )}
      {infos.length > 0 && (
        <Box sx={{ mt: 1 }}>
          <Button
            size="small"
            type="button"
            aria-expanded={showInfo}
            onClick={() => setShowInfo((v) => !v)}
          >
            {t.workloadImageProblemsInfoTitle(infos.length)}
          </Button>
          {showInfo && (
            <Box component="ul" sx={{ p: 0, m: 0 }}>
              {infos.map((p) => (
                <ProblemRow
                  key={p.key}
                  t={t}
                  problem={p}
                  busy={busy}
                  onAction={(x, a) => void act(x, a)}
                  onSwitch={setSwitching}
                />
              ))}
            </Box>
          )}
        </Box>
      )}
      {switching?.definition_id && (
        <WorkloadImageSwitchDialog
          open
          onClose={() => setSwitching(null)}
          onDone={() => {
            void reload();
            onChanged?.();
          }}
          t={t}
          api={api}
          name={switching.image ?? ''}
          toVersion={switching.latest_version ?? ''}
          definitionIds={[switching.definition_id]}
          definitionName={switching.definition_name}
          offerAutoUpdate
          autoUpdateDefault={false}
        />
      )}
    </Panel>
  );
}
