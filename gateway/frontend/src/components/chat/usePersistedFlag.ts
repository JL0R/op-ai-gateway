// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { useState } from 'react';

// The stored value of a per-browser flag ('1' = on). Storage that is missing or throws
// reads as off.
export function readStoredFlag(key: string): boolean {
  try {
    return window.localStorage?.getItem(key) === '1';
  } catch {
    return false;
  }
}

// Remembers the flag, best-effort: a storage that refuses leaves the flag working for this
// page only.
export function writeStoredFlag(key: string, value: boolean): void {
  try {
    window.localStorage?.setItem(key, value ? '1' : '0');
  } catch {
    /* best-effort */
  }
}

// A boolean toggle that survives a reload (the sidebar's collapsed flag, the files panel's open
// flag).
export function usePersistedFlag(key: string): [boolean, () => void] {
  const [flag, setFlag] = useState<boolean>(() => readStoredFlag(key));
  const toggle = () =>
    setFlag((prev) => {
      const next = !prev;
      writeStoredFlag(key, next);
      return next;
    });
  return [flag, toggle];
}
