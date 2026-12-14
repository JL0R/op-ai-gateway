// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// The choices of "Select completion model". Pure: the quick pick is in extension.ts.
import type { GatewayModel } from './gatewayClient';

export interface PickerItem {
  id: string;
  label: string;
  description: string;
  picked: boolean;
}

/** "Off", then FIM models (Copilot completion rows marked), then chat models. */
export function pickerItems(models: GatewayModel[], current: string): PickerItem[] {
  const item = (id: string, label: string, description: string): PickerItem => ({
    id,
    label,
    description:
      id === current ? [description, 'current'].filter(Boolean).join(' · ') : description,
    picked: id === current,
  });
  return [
    item('', 'Off', ''),
    ...models
      .filter((m) => m.fim)
      .map((m) => item(m.id, m.name, m.kind === 'completion' ? 'Copilot · FIM' : 'FIM')),
    ...models.filter((m) => !m.fim).map((m) => item(m.id, m.name, 'Chat')),
  ];
}
