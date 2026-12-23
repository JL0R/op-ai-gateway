// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { TextField } from '@mui/material';
import type { TextFieldProps } from '@mui/material';
import { useCallback, useEffect, useLayoutEffect, useRef, useState } from 'react';
import type {
  ChangeEvent,
  FocusEvent,
  KeyboardEvent,
  ReactNode,
  Ref,
  RefCallback,
  SyntheticEvent,
} from 'react';

export type GhostTextFieldProps = TextFieldProps & {
  /** The ghost text to show at the caret; '' shows none. Never part of `value`. */
  suggestion: string;
  /** Called after Tab inserted `suggestion` through `onChange` (the caret already sits after it). */
  onAccept(): void;
  /** Called on Esc, on a caret move, on a click and on blur while a suggestion shows. */
  onDismiss(): void;
  /**
   * Called whenever the draft, the caret, the selection or the IME composition
   * state changed (after typing, select, click, keyup, focus,
   * compositionstart/compositionend), after the caller's `onChange`. Never
   * called twice in a row for the same state, so Esc's keyup or a click that
   * leaves the caret where it was does not restart a suggestion.
   */
  onCaretChange?(caret: number, hasSelection: boolean, composing: boolean): void;
};

type Field = HTMLTextAreaElement | HTMLInputElement;
type Snapshot = { value: string; start: number; end: number; composing: boolean };
type Props = Record<string, unknown>;
type Handler = (e: SyntheticEvent) => void;

// Everything that decides where a glyph lands: typography, the box model and
// wrapping. Copied from the textarea's computed style so the mirror's text
// wraps exactly like the textarea's.
const COPIED_STYLE = [
  'direction',
  'font-family',
  'font-size',
  'font-style',
  'font-variant',
  'font-weight',
  'font-stretch',
  'font-feature-settings',
  'line-height',
  'letter-spacing',
  'word-spacing',
  'text-indent',
  'text-transform',
  'text-rendering',
  'tab-size',
  'word-break',
  'padding-top',
  'padding-right',
  'padding-bottom',
  'padding-left',
  'border-top-width',
  'border-right-width',
  'border-bottom-width',
  'border-left-width',
] as const;

function px(v: string) {
  const n = Number.parseFloat(v);
  return Number.isFinite(n) ? n : 0;
}

function snapshot(el: Field, composing: boolean): Snapshot {
  const start = el.selectionStart ?? el.value.length;
  return { value: el.value, start, end: el.selectionEnd ?? start, composing };
}

function sameSnapshot(a: Snapshot, b: Snapshot) {
  return (
    a.value === b.value && a.start === b.start && a.end === b.end && a.composing === b.composing
  );
}

function assignRef<T>(ref: Ref<T> | undefined, node: T | null) {
  if (typeof ref === 'function') ref(node);
  else if (ref) ref.current = node;
}

// Calls the caller's handler (if any) first, then ours.
function chain(theirs: unknown, ours: Handler): Handler {
  return (e) => {
    if (typeof theirs === 'function') (theirs as Handler)(e);
    ours(e);
  };
}

// A slot's props may be an object or a function of the owner state.
function extendSlot(slot: unknown, extend: (p: Props) => Props): unknown {
  if (typeof slot === 'function') {
    return (ownerState: unknown) =>
      extend(((slot as (o: unknown) => Props)(ownerState) ?? {}) as Props);
  }
  return extend((slot ?? {}) as Props);
}

// Sets a controlled field's value the way user input does, so React's
// onChange (and with it the parent's single writer) sees the change.
function setValueAsInput(el: Field, next: string) {
  const proto = el instanceof HTMLTextAreaElement ? HTMLTextAreaElement : HTMLInputElement;
  Object.getOwnPropertyDescriptor(proto.prototype, 'value')?.set?.call(el, next);
  el.dispatchEvent(new Event('input', { bubbles: true }));
}

// The browser's own insertion keeps the native undo stack (Ctrl+Z undoes an
// accepted suggestion); it raises a real input event, so onChange still runs.
// S1874: no non-deprecated API inserts text into the native undo stack.
function insertTextNatively(text: string) {
  if (typeof document.execCommand !== 'function') return false; // NOSONAR
  try {
    return document.execCommand('insertText', false, text); // NOSONAR
  } catch {
    return false;
  }
}

/**
 * A drop-in for MUI's `TextField` that shows `suggestion` as ghost text at the
 * caret. The ghost text lives in an `aria-hidden`, non-interactive mirror
 * layer behind the (transparent) textarea; the textarea's value never
 * contains it. Tab (with a suggestion, no modifier, no selection, no IME
 * composition) inserts it at the caret through `onChange`; Esc dismisses it;
 * every other key goes to the caller's `onKeyDown` unchanged. Meant for a
 * controlled field (`value` + `onChange`).
 */
export function GhostTextField(props: GhostTextFieldProps) {
  const {
    suggestion,
    onAccept,
    onDismiss,
    onCaretChange,
    inputRef,
    onChange,
    onKeyDown,
    onBlur,
    onFocus,
    slotProps,
    sx,
    value,
    ...rest
  } = props;

  const fieldRef = useRef<Field | null>(null);
  const mirrorRef = useRef<HTMLDivElement | null>(null);
  const lastRef = useRef<Snapshot>({ value: '', start: 0, end: 0, composing: false });
  const composingRef = useRef(false);
  // The value + caret an accepted suggestion must leave behind.
  const pendingRef = useRef<{ value: string; caret: number } | undefined>(undefined);
  const [caret, setCaret] = useState(0);

  const latest = useRef({ suggestion, onDismiss, onCaretChange });
  latest.current = { suggestion, onDismiss, onCaretChange };

  const setFieldRef = useCallback(
    (node: Field | null) => {
      fieldRef.current = node;
      assignRef(inputRef as Ref<Field> | undefined, node);
    },
    [inputRef],
  ) as RefCallback<Field>;

  // kind 'input': the draft changed; 'move': the caret may have moved (a move
  // with the same text dismisses a shown suggestion); 'click' always does.
  const report = useCallback((kind: 'input' | 'move' | 'click') => {
    const el = fieldRef.current;
    if (!el) return;
    const next = snapshot(el, composingRef.current);
    const prev = lastRef.current;
    const shown = latest.current.suggestion !== '';
    const moved = next.value === prev.value && (next.start !== prev.start || next.end !== prev.end);
    if (shown && (kind === 'click' || (kind === 'move' && moved))) latest.current.onDismiss();
    if (sameSnapshot(next, prev)) return;
    lastRef.current = next;
    setCaret(next.start);
    latest.current.onCaretChange?.(next.start, next.start !== next.end, next.composing);
  }, []);

  const measure = useCallback(() => {
    const el = fieldRef.current;
    const m = mirrorRef.current;
    if (!el || !m) return;
    const cs = window.getComputedStyle(el);
    for (const name of COPIED_STYLE) m.style.setProperty(name, cs.getPropertyValue(name));
    // A scrollbar narrows the textarea's text box; the mirror has none, so
    // pad it by the scrollbar's width to wrap at the same column.
    const borders = px(cs.borderLeftWidth) + px(cs.borderRightWidth);
    const scrollbar = Math.max(0, el.offsetWidth - el.clientWidth - borders);
    if (scrollbar > 0) m.style.paddingRight = `${px(cs.paddingRight) + scrollbar}px`;
    m.style.top = `${el.offsetTop}px`;
    m.style.left = `${el.offsetLeft}px`;
    m.style.width = `${el.offsetWidth}px`;
    m.style.height = `${el.offsetHeight}px`;
    m.scrollTop = el.scrollTop;
    if (latest.current.suggestion === '') {
      el.style.minHeight = '';
      return;
    }
    // Grow the textarea until the whole ghost text is visible: Tab must never
    // insert text the user could not see. The mirror is collapsed first so its
    // scrollHeight is the content height, not the box it was last given.
    m.style.height = '0px';
    const content = m.scrollHeight;
    m.style.height = `${el.offsetHeight}px`;
    m.scrollTop = el.scrollTop;
    const grow =
      cs.boxSizing === 'border-box'
        ? content + px(cs.borderTopWidth) + px(cs.borderBottomWidth)
        : content - px(cs.paddingTop) - px(cs.paddingBottom);
    el.style.minHeight = `${Math.max(0, grow)}px`;
  }, []);

  // Size + typography on mount and on every resize; scroll kept in step.
  useEffect(() => {
    const el = fieldRef.current;
    if (!el) return undefined;
    measure();
    const onScroll = () => {
      if (mirrorRef.current) mirrorRef.current.scrollTop = el.scrollTop;
    };
    el.addEventListener('scroll', onScroll, { passive: true });
    const observer =
      typeof ResizeObserver === 'undefined' ? undefined : new ResizeObserver(measure);
    observer?.observe(el);
    return () => {
      el.removeEventListener('scroll', onScroll);
      observer?.disconnect();
    };
  }, [measure]);

  const shown = suggestion !== '';
  // Re-align when a suggestion appears or changes (fonts may have loaded since
  // mount) and let the field grow to fit it; clears the growth when it goes.
  useLayoutEffect(() => {
    measure();
  }, [shown, suggestion, caret, measure]);

  // Value changes the parent made itself (no input event, e.g. clearing the
  // draft after send) only re-sync the snapshot; an accepted suggestion gets
  // its caret back once the parent re-rendered with the new value.
  useLayoutEffect(() => {
    const el = fieldRef.current;
    if (!el) return;
    const p = pendingRef.current;
    pendingRef.current = undefined;
    if (p?.value === el.value) el.setSelectionRange(p.caret, p.caret);
    if (el.value !== lastRef.current.value || p) {
      lastRef.current = snapshot(el, composingRef.current);
      setCaret(lastRef.current.start);
    }
  }, [value]);

  const accept = (el: Field) => {
    const original = el.value;
    const start = el.selectionStart ?? original.length;
    const next = original.slice(0, start) + suggestion + original.slice(start);
    const at = start + suggestion.length;
    pendingRef.current = { value: next, caret: at };
    if (!insertTextNatively(suggestion) && el.value === original) setValueAsInput(el, next);
    if (el.value === next) el.setSelectionRange(at, at);
    onAccept();
  };

  const handleKeyDown = (e: KeyboardEvent<HTMLDivElement>) => {
    const el = fieldRef.current;
    const live = el !== null && e.target === el && shown;
    const idle = !e.nativeEvent.isComposing && !composingRef.current;
    if (live && idle) {
      const plain = !e.shiftKey && !e.altKey && !e.ctrlKey && !e.metaKey;
      if (e.key === 'Tab' && plain && el.selectionStart === el.selectionEnd) {
        e.preventDefault();
        accept(el);
        return;
      }
      if (e.key === 'Escape') {
        // Consumed: an enclosing dialog must not close on the same Esc.
        e.preventDefault();
        e.stopPropagation();
        onDismiss();
        return;
      }
    }
    onKeyDown?.(e);
  };

  const handleChange = (e: ChangeEvent<HTMLTextAreaElement | HTMLInputElement>) => {
    const p = pendingRef.current;
    if (p?.value === e.target.value) e.target.setSelectionRange(p.caret, p.caret);
    onChange?.(e);
    report('input');
  };

  const handleBlur = (e: FocusEvent<HTMLTextAreaElement | HTMLInputElement>) => {
    if (shown) onDismiss();
    onBlur?.(e);
  };

  const handleFocus = (e: FocusEvent<HTMLTextAreaElement | HTMLInputElement>) => {
    onFocus?.(e);
    report('move');
  };

  const text = typeof value === 'string' ? value : '';
  const mirror = (
    <div
      ref={mirrorRef}
      data-ghost-mirror=""
      aria-hidden="true"
      style={{
        position: 'absolute',
        top: 0,
        left: 0,
        margin: 0,
        zIndex: 0,
        boxSizing: 'border-box',
        borderStyle: 'solid',
        borderColor: 'transparent',
        overflow: 'hidden',
        whiteSpace: 'pre-wrap',
        overflowWrap: 'break-word',
        color: 'transparent',
        pointerEvents: 'none',
        userSelect: 'none',
      }}
    >
      {shown && (
        <>
          <span style={{ color: 'transparent' }}>{text.slice(0, caret)}</span>
          <span style={{ color: 'var(--muted)' }}>{suggestion}</span>
        </>
      )}
    </div>
  );

  const mergedSlotProps = {
    ...slotProps,
    // The mirror rides in the InputBase root as an absolutely positioned
    // "end adornment": out of the flex flow, so the field's layout is unchanged.
    input: extendSlot(slotProps?.input, (p) => ({
      ...p,
      endAdornment: (
        <>
          {p.endAdornment as ReactNode}
          {mirror}
        </>
      ),
    })),
    htmlInput: extendSlot(slotProps?.htmlInput, (p) => ({
      ...p,
      onSelect: chain(p.onSelect, () => report('move')),
      onClick: chain(p.onClick, () => report('click')),
      onKeyUp: chain(p.onKeyUp, () => report('move')),
      onCompositionStart: chain(p.onCompositionStart, () => {
        composingRef.current = true;
        report('input');
      }),
      onCompositionEnd: chain(p.onCompositionEnd, () => {
        composingRef.current = false;
        report('input');
      }),
    })),
  } as TextFieldProps['slotProps'];

  const ownSx = {
    // The textarea paints above the mirror; transparent so the ghost shows through.
    '& .MuiInputBase-input': {
      position: 'relative',
      zIndex: 1,
      ...(shown && { backgroundColor: 'transparent' }),
    },
  };

  const callerSx = sx === undefined ? [] : [sx];

  return (
    <TextField
      {...rest}
      value={value}
      inputRef={setFieldRef}
      onChange={handleChange}
      onKeyDown={handleKeyDown}
      onBlur={handleBlur}
      onFocus={handleFocus}
      slotProps={mergedSlotProps}
      sx={[ownSx, ...(Array.isArray(sx) ? sx : callerSx)]}
    />
  );
}
