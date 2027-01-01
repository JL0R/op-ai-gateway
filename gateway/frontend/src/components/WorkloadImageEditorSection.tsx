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
type Open =
  { kind: 'move' | 'update'; name: string; version: string } | { kind: 'rollback' } | null;

// What a definition's image fields offer as a switch: a newer catalog version
// (auto-update off) or the move from a registry image to the catalog image.
// move is set for the move, whose switch also turns auto-update on.
export type WorkloadImageOffer = { name: string; version: string; move: boolean };

export function workloadImageOffer(
  fields: WorkloadImageFields | undefined,
): WorkloadImageOffer | null {
  if (!fields) return null;
  const hint = fields.image_update;
  if (hint && !fields.image_auto_update) {
    return { name: hint.name, version: hint.latest_version, move: false };
  }
  const move = fields.image_move;
  if (move) return { name: move.name, version: move.latest_version, move: true };
  return null;
}

// The image controls of a definition editor beside the reference field: the
// catalog picker, the auto-update toggle, "move to the catalog image" and
// "roll back" for a saved definition, and the "new version" hint with its
// switch button. They act on the saved definition, so they stay disabled
// while the form has unsaved changes (dirty): the form closes after a switch
// and would drop them. onSwitched runs once the dialog closes after a switch
// was recorded: the saved definition changed under the form.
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
  dirty,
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
  // The form differs from the saved definition.
  dirty: boolean;
  onSwitched: () => void;
}>) {
  const [open, setOpen] = useState<Open>(null);
  const [changed, setChanged] = useState(false);
  const move = fields?.image_move;
  const last = fields?.latest_applied_switch;
  const hint = fields?.image_update;
  const showMove = Boolean(definitionId && move && image.trim() === savedImage);
  const showUpdate = Boolean(definitionId && hint && !fields?.image_auto_update);
  const hasActions = showMove || showUpdate || Boolean(definitionId && last);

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
      {(showMove || showUpdate || (definitionId && last)) && (
        <Stack direction="row" spacing={1} sx={{ flexWrap: 'wrap', alignItems: 'center' }}>
          {showUpdate && hint && fields && (
            <WorkloadImageHintBadge
              t={t}
              fields={fields}
              definitionName={definitionName}
              disabled={dirty}
              onSwitch={() =>
                setOpen({ kind: 'update', name: hint.name, version: hint.latest_version })
              }
            />
          )}
          {showMove && move && (
            <Button
              size="small"
              variant="outlined"
              type="button"
              disabled={dirty}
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
              disabled={dirty}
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
      {hasActions && dirty && (
        <FormHelperText sx={{ mt: -0.5 }}>{t.workloadImageSaveFirst}</FormHelperText>
      )}
      {open && (
        <WorkloadImageSwitchDialog
          open
          onClose={close}
          onDone={() => setChanged(true)}
          t={t}
          api={api}
          name={open.kind === 'rollback' ? '' : open.name}
          toVersion={open.kind === 'rollback' ? '' : open.version}
          offerAutoUpdate={open.kind === 'move'}
          definitionIds={[definitionId]}
          rollback={open.kind === 'rollback' ? last : undefined}
          definitionName={definitionName}
        />
      )}
    </Box>
  );
}

// The "new version" or "move to the catalog" badge of a definition, with its
// switch button. Only a definition with auto-update off and a newer catalog
// version has the first: with auto-update on, the gateway switches by itself.
// The move is offered to a registry image the catalog holds.
export function WorkloadImageHintBadge({
  t,
  fields,
  definitionName,
  onSwitch,
  disabled = false,
}: Readonly<{
  t: Translation;
  fields: WorkloadImageFields;
  definitionName: string;
  onSwitch: () => void;
  disabled?: boolean;
}>) {
  const offer = workloadImageOffer(fields);
  if (!offer) return null;
  if (offer.move) {
    return (
      <Stack direction="row" spacing={0.5} sx={{ alignItems: 'center', mt: 0.5 }}>
        <Chip
          size="small"
          color="info"
          variant="outlined"
          label={t.workloadImageMoveBadge(offer.name)}
          title={t.workloadImageMoveHelp(offer.version)}
        />
        <Button
          size="small"
          type="button"
          disabled={disabled}
          aria-label={`${t.workloadImageMoveButton}: ${definitionName}`}
          onClick={onSwitch}
        >
          {t.workloadImageMoveButton}
        </Button>
      </Stack>
    );
  }
  const hint = fields.image_update;
  if (!hint) return null;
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
        disabled={disabled}
        aria-label={`${t.workloadImageSwitchAction}: ${definitionName}`}
        onClick={onSwitch}
      >
        {t.workloadImageSwitchAction}
      </Button>
    </Stack>
  );
}
