// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useEffect, useState } from 'react';
import {
  Box,
  Button,
  Checkbox,
  Chip,
  FormControlLabel,
  FormHelperText,
  Stack,
} from '@mui/material';
import type { WorkloadImageChoice, WorkloadImageFields } from '../api';
import type { PortalApi, Translation } from './shared/types';
import { WorkloadImagePicker } from './WorkloadImagePicker';
import {
  WorkloadImageSwitchDialog,
  type WorkloadImageSwitchApi,
} from './WorkloadImageSwitchDialog';

export type WorkloadImageEditorApi = Pick<PortalApi, 'listWorkloadImageChoices'> &
  WorkloadImageSwitchApi;

// The catalog's picker choices; empty while loading and when they cannot be
// read (the picker is an aid, so a failure leaves the plain reference field).
export function useWorkloadImageChoices(
  api: Pick<WorkloadImageEditorApi, 'listWorkloadImageChoices'>,
): WorkloadImageChoice[] {
  const [choices, setChoices] = useState<WorkloadImageChoice[]>([]);
  useEffect(() => {
    let live = true;
    Promise.resolve()
      .then(() => api.listWorkloadImageChoices())
      .then(
        (list) => {
          if (live) setChoices(list);
        },
        () => undefined,
      );
    return () => {
      live = false;
    };
  }, [api]);
  return choices;
}

// What the switch dialog is open for.
type Open = { kind: 'move'; name: string; version: string } | { kind: 'rollback' } | null;

// The image controls of a definition editor beside the reference field: the
// catalog picker, the auto-update toggle, "move to the catalog image" and
// "roll back" for a saved definition. onSwitched runs once the dialog closes
// after a switch was recorded: the saved definition changed under the form.
export function WorkloadImageEditorSection({
  t,
  api,
  idPrefix,
  choices,
  image,
  onImageChange,
  autoUpdate,
  onAutoUpdateChange,
  fields,
  definitionId,
  savedImage,
  definitionName,
  onSwitched,
}: Readonly<{
  t: Translation;
  api: WorkloadImageEditorApi;
  idPrefix: string;
  choices: WorkloadImageChoice[];
  image: string;
  onImageChange: (reference: string) => void;
  autoUpdate: boolean;
  onAutoUpdateChange: (on: boolean) => void;
  // The saved definition's image fields; undefined on a create form.
  fields?: WorkloadImageFields;
  // The container id of the saved definition ('' before the first save).
  definitionId: string;
  // The saved definition's image: the move is offered while the field still shows it.
  savedImage: string;
  // The saved definition's name, for the rollback result and the buttons' labels.
  definitionName: string;
  onSwitched: () => void;
}>) {
  const [open, setOpen] = useState<Open>(null);
  const [changed, setChanged] = useState(false);
  const move = fields?.image_move;
  const last = fields?.latest_applied_switch;
  const showMove = Boolean(definitionId && move && image.trim() === savedImage);

  function close() {
    setOpen(null);
    if (changed) {
      setChanged(false);
      onSwitched();
    }
  }

  return (
    <Box sx={{ display: 'grid', gap: 1 }}>
      <WorkloadImagePicker
        t={t}
        idPrefix={idPrefix}
        choices={choices}
        value={image}
        onPick={onImageChange}
      />
      <Box>
        <FormControlLabel
          label={t.workloadImageAutoUpdateLabel}
          control={
            <Checkbox checked={autoUpdate} onChange={(e) => onAutoUpdateChange(e.target.checked)} />
          }
        />
        <FormHelperText sx={{ mt: -0.5, ml: 4 }}>{t.workloadImageAutoUpdateHelp}</FormHelperText>
      </Box>
      {(showMove || (definitionId && last)) && (
        <Stack direction="row" spacing={1} sx={{ flexWrap: 'wrap' }}>
          {showMove && move && (
            <Button
              size="small"
              variant="outlined"
              type="button"
              aria-label={`${t.workloadImageMoveAction(move.name)}: ${definitionName}`}
              onClick={() =>
                setOpen({ kind: 'move', name: move.name, version: move.latest_version })
              }
            >
              {t.workloadImageMoveAction(move.name)}
            </Button>
          )}
          {definitionId && last && (
            <Button
              size="small"
              variant="outlined"
              type="button"
              aria-label={`${t.workloadImageRollbackAction}: ${definitionName}`}
              onClick={() => setOpen({ kind: 'rollback' })}
            >
              {t.workloadImageRollbackAction}
            </Button>
          )}
        </Stack>
      )}
      {showMove && move && (
        <FormHelperText sx={{ mt: -0.5 }}>
          {t.workloadImageMoveHelp(move.latest_version)}
        </FormHelperText>
      )}
      {open && (
        <WorkloadImageSwitchDialog
          open
          onClose={close}
          onDone={() => setChanged(true)}
          t={t}
          api={api}
          name={open.kind === 'move' ? open.name : ''}
          toVersion={open.kind === 'move' ? open.version : ''}
          definitionIds={[definitionId]}
          rollback={open.kind === 'rollback' ? last : undefined}
          definitionName={definitionName}
        />
      )}
    </Box>
  );
}

// The "new version" badge of a definition list row, with its switch button.
// Only a definition with auto-update off and a newer catalog version has one:
// with auto-update on, the gateway switches by itself.
export function WorkloadImageHintBadge({
  t,
  fields,
  definitionName,
  onSwitch,
}: Readonly<{
  t: Translation;
  fields: WorkloadImageFields;
  definitionName: string;
  onSwitch: () => void;
}>) {
  const hint = fields.image_update;
  if (!hint || fields.image_auto_update) return null;
  return (
    <Stack direction="row" spacing={0.5} sx={{ alignItems: 'center', mt: 0.5 }}>
      <Chip
        size="small"
        color="info"
        variant="outlined"
        label={t.workloadImageNewVersionBadge(hint.latest_version)}
        title={`${t.workloadImageNewVersionHint(hint.current_version, hint.latest_version)}${
          hint.ready_on_server ? '' : `. ${t.workloadImageNewVersionNotReady}`
        }`}
      />
      <Button
        size="small"
        type="button"
        aria-label={`${t.workloadImageSwitchAction}: ${definitionName}`}
        onClick={onSwitch}
      >
        {t.workloadImageSwitchAction}
      </Button>
    </Stack>
  );
}
