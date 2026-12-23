// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { act, fireEvent, render, screen } from '@testing-library/react';
import { useState } from 'react';
import type { KeyboardEvent } from 'react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { GhostTextField } from './GhostTextField';

type HarnessProps = {
  initial?: string;
  suggestion?: string;
  onAccept?: () => void;
  onDismiss?: () => void;
  onKeyDown?: (e: KeyboardEvent<HTMLDivElement>) => void;
  onCaretChange?: (caret: number, hasSelection: boolean, composing: boolean) => void;
  onBlur?: () => void;
};

// A controlled parent like Chat.tsx: its setValue is the single writer.
function Harness({
  initial = '',
  suggestion = '',
  onAccept = () => undefined,
  onDismiss = () => undefined,
  onKeyDown,
  onCaretChange,
  onBlur,
}: Readonly<HarnessProps>) {
  const [value, setValue] = useState(initial);
  return (
    <GhostTextField
      id="chat-message"
      label="Message"
      multiline
      minRows={4}
      fullWidth
      slotProps={{ inputLabel: { shrink: true }, input: { notched: true } }}
      value={value}
      onChange={(e) => setValue(e.target.value)}
      onKeyDown={onKeyDown}
      onBlur={onBlur}
      suggestion={suggestion}
      onAccept={onAccept}
      onDismiss={onDismiss}
      onCaretChange={onCaretChange}
    />
  );
}

function textarea() {
  return screen.getByRole('textbox', { name: 'Message' }) as HTMLTextAreaElement;
}

function mirror(container: HTMLElement) {
  const el = container.querySelector('[data-ghost-mirror]');
  if (!(el instanceof HTMLElement)) throw new Error('mirror not rendered');
  return el;
}

function moveCaret(el: HTMLTextAreaElement, start: number, end = start) {
  el.setSelectionRange(start, end);
  fireEvent.select(el);
}

// Focus with the caret after the last character, where it is after typing.
function focusAtEnd(el: HTMLTextAreaElement) {
  el.focus();
  moveCaret(el, el.value.length);
}

afterEach(() => {
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

describe('GhostTextField', () => {
  it('Tab with a suggestion calls onAccept and prevents default', () => {
    const onAccept = vi.fn();
    render(<Harness initial="hello" suggestion=" world" onAccept={onAccept} />);
    const el = textarea();
    focusAtEnd(el);
    const notPrevented = fireEvent.keyDown(el, { key: 'Tab' });
    expect(notPrevented).toBe(false);
    expect(onAccept).toHaveBeenCalledTimes(1);
    expect(el.value).toBe('hello world');
    expect(el.selectionStart).toBe(11);
    expect(el.selectionEnd).toBe(11);
  });

  it('calls onAccept after the field holds the new value', () => {
    let seen = '';
    const onAccept = vi.fn(() => {
      seen = textarea().value;
    });
    render(<Harness initial="hello" suggestion=" world" onAccept={onAccept} />);
    focusAtEnd(textarea());
    fireEvent.keyDown(textarea(), { key: 'Tab' });
    expect(seen).toBe('hello world');
  });

  it('Tab without a suggestion keeps the default', () => {
    const onAccept = vi.fn();
    const onKeyDown = vi.fn();
    render(<Harness initial="hello" onAccept={onAccept} onKeyDown={onKeyDown} />);
    const el = textarea();
    el.focus();
    expect(fireEvent.keyDown(el, { key: 'Tab' })).toBe(true);
    expect(onAccept).not.toHaveBeenCalled();
    expect(el.value).toBe('hello');
    expect(onKeyDown).toHaveBeenCalledTimes(1);
  });

  it('Tab with a modifier or during IME composition keeps the default', () => {
    const onAccept = vi.fn();
    render(<Harness initial="hello" suggestion=" world" onAccept={onAccept} />);
    const el = textarea();
    el.focus();
    expect(fireEvent.keyDown(el, { key: 'Tab', shiftKey: true })).toBe(true);
    expect(fireEvent.keyDown(el, { key: 'Tab', isComposing: true })).toBe(true);
    expect(onAccept).not.toHaveBeenCalled();
    expect(el.value).toBe('hello');
  });

  it('Escape calls onDismiss and does not bubble', () => {
    const onDismiss = vi.fn();
    const outer = vi.fn();
    const onKeyDown = vi.fn();
    render(
      <div onKeyDown={outer}>
        <Harness initial="hello" suggestion=" world" onDismiss={onDismiss} onKeyDown={onKeyDown} />
      </div>,
    );
    const el = textarea();
    el.focus();
    expect(fireEvent.keyDown(el, { key: 'Escape' })).toBe(false);
    expect(onDismiss).toHaveBeenCalledTimes(1);
    expect(outer).not.toHaveBeenCalled();
    expect(onKeyDown).not.toHaveBeenCalled();
    expect(el.value).toBe('hello');
  });

  it('Escape without a suggestion is left alone', () => {
    const onDismiss = vi.fn();
    const outer = vi.fn();
    render(
      <div onKeyDown={outer}>
        <Harness initial="hello" onDismiss={onDismiss} />
      </div>,
    );
    expect(fireEvent.keyDown(textarea(), { key: 'Escape' })).toBe(true);
    expect(onDismiss).not.toHaveBeenCalled();
    expect(outer).toHaveBeenCalledTimes(1);
  });

  it("Enter is passed to the caller's onKeyDown unchanged", () => {
    const onAccept = vi.fn();
    const onDismiss = vi.fn();
    const keys: string[] = [];
    const onKeyDown = vi.fn((e: KeyboardEvent<HTMLDivElement>) => {
      keys.push(e.key);
      if (e.key === 'Enter') e.preventDefault();
    });
    render(
      <Harness
        initial="hello"
        suggestion=" world"
        onAccept={onAccept}
        onDismiss={onDismiss}
        onKeyDown={onKeyDown}
      />,
    );
    const el = textarea();
    el.focus();
    expect(fireEvent.keyDown(el, { key: 'Enter' })).toBe(false);
    expect(fireEvent.keyDown(el, { key: 'Enter', shiftKey: true })).toBe(false);
    expect(fireEvent.keyDown(el, { key: 'a' })).toBe(true);
    expect(keys).toEqual(['Enter', 'Enter', 'a']);
    expect(onKeyDown.mock.calls[1][0].shiftKey).toBe(true);
    expect(onAccept).not.toHaveBeenCalled();
    expect(onDismiss).not.toHaveBeenCalled();
    expect(el.value).toBe('hello');
  });

  it('inserts at the caret, not at the end', () => {
    const onAccept = vi.fn();
    render(<Harness initial="hello world" suggestion=" there" onAccept={onAccept} />);
    const el = textarea();
    el.focus();
    el.setSelectionRange(5, 5);
    fireEvent.keyDown(el, { key: 'Tab' });
    expect(el.value).toBe('hello there world');
    expect(el.selectionStart).toBe(11);
    expect(el.selectionEnd).toBe(11);
    expect(onAccept).toHaveBeenCalledTimes(1);
  });

  it("uses the browser's insertText when it has one, inserting once", () => {
    const execCommand = vi.fn((command: string, _ui?: boolean, text?: string) => {
      const el = document.activeElement as HTMLTextAreaElement;
      if (command !== 'insertText' || text === undefined) return false;
      el.setRangeText(text, el.selectionStart, el.selectionEnd, 'end');
      el.dispatchEvent(new Event('input', { bubbles: true }));
      return true;
    });
    Object.defineProperty(document, 'execCommand', {
      configurable: true,
      writable: true,
      value: execCommand,
    });
    try {
      render(<Harness initial="ab" suggestion="XY" />);
      const el = textarea();
      el.focus();
      el.setSelectionRange(1, 1);
      fireEvent.keyDown(el, { key: 'Tab' });
      expect(execCommand).toHaveBeenCalledWith('insertText', false, 'XY');
      expect(el.value).toBe('aXYb');
      expect(el.selectionStart).toBe(3);
    } finally {
      delete (document as { execCommand?: unknown }).execCommand;
    }
  });

  it('keeps the overlay scrolled with the textarea', () => {
    const { container } = render(<Harness initial="hello" suggestion=" world" />);
    const el = textarea();
    el.scrollTop = 40;
    fireEvent.scroll(el);
    expect(mirror(container).scrollTop).toBe(40);
  });

  it('the textarea value never contains the suggestion', () => {
    const { container, rerender } = render(<Harness initial="hello" suggestion=" world" />);
    focusAtEnd(textarea());
    expect(textarea().value).toBe('hello');
    expect(mirror(container).textContent).toBe('hello world');
    rerender(<Harness initial="hello" suggestion="" />);
    expect(textarea().value).toBe('hello');
    expect(mirror(container).textContent).toBe('');
  });

  it('draws the text before the caret transparent and the suggestion muted', () => {
    const { container } = render(<Harness initial="hello world" suggestion=" there" />);
    const el = textarea();
    el.focus();
    moveCaret(el, 5);
    const m = mirror(container);
    const [before, ghost] = Array.from(m.children) as HTMLElement[];
    expect(before.textContent).toBe('hello');
    expect(before.style.color).toBe('transparent');
    expect(ghost.textContent).toBe(' there');
    expect(ghost.style.color).toBe('var(--muted)');
  });

  it('grows the textarea to fit the whole ghost text and shrinks back after', () => {
    const height = vi
      .spyOn(HTMLElement.prototype, 'scrollHeight', 'get')
      .mockImplementation(function (this: HTMLElement) {
        return this.hasAttribute('data-ghost-mirror') ? 240 : 100;
      });
    const { rerender } = render(<Harness initial="hello" suggestion="" />);
    expect(textarea().style.minHeight).toBe('');
    rerender(<Harness initial="hello" suggestion=" a very long suggestion" />);
    expect(textarea().style.minHeight).toBe('240px');
    rerender(<Harness initial="hello" suggestion="" />);
    expect(textarea().style.minHeight).toBe('');
    height.mockRestore();
  });

  it('removes the growth after accepting', () => {
    vi.spyOn(HTMLElement.prototype, 'scrollHeight', 'get').mockImplementation(function (
      this: HTMLElement,
    ) {
      return this.hasAttribute('data-ghost-mirror') ? 240 : 100;
    });
    function Accepting() {
      const [s, setS] = useState(' more');
      return <Harness initial="hello" suggestion={s} onAccept={() => setS('')} />;
    }
    render(<Accepting />);
    const el = textarea();
    focusAtEnd(el);
    expect(el.style.minHeight).toBe('240px');
    fireEvent.keyDown(el, { key: 'Tab' });
    expect(el.style.minHeight).toBe('');
  });

  it('mirror is aria-hidden', () => {
    const { container } = render(<Harness initial="hello" suggestion=" world" />);
    const m = mirror(container);
    expect(m.getAttribute('aria-hidden')).toBe('true');
    expect(m.style.pointerEvents).toBe('none');
    expect(m.hasAttribute('tabindex')).toBe(false);
    expect(m.querySelector('[tabindex]')).toBeNull();
    expect(screen.getAllByRole('textbox')).toHaveLength(1);
  });

  it('moving the caret or clicking calls onDismiss', () => {
    const onDismiss = vi.fn();
    const { rerender } = render(<Harness initial="hello world" onDismiss={onDismiss} />);
    const el = textarea();
    focusAtEnd(el);
    rerender(<Harness initial="hello world" suggestion=" there" onDismiss={onDismiss} />);
    moveCaret(el, 11); // the caret did not move
    expect(onDismiss).not.toHaveBeenCalled();
    moveCaret(el, 3);
    expect(onDismiss).toHaveBeenCalledTimes(1);
    fireEvent.click(el);
    expect(onDismiss).toHaveBeenCalledTimes(2);
  });

  it('moving the caret without a suggestion does not call onDismiss', () => {
    const onDismiss = vi.fn();
    render(<Harness initial="hello world" onDismiss={onDismiss} />);
    const el = textarea();
    el.focus();
    moveCaret(el, 3);
    fireEvent.click(el);
    expect(onDismiss).not.toHaveBeenCalled();
  });

  it('typing does not call onDismiss (typing through is the hook’s job)', () => {
    const onDismiss = vi.fn();
    render(<Harness initial="hello" suggestion=" world" onDismiss={onDismiss} />);
    const el = textarea();
    el.focus();
    fireEvent.change(el, { target: { value: 'hello ' } });
    el.setSelectionRange(6, 6);
    fireEvent.select(el);
    fireEvent.keyUp(el, { key: ' ' });
    expect(onDismiss).not.toHaveBeenCalled();
    expect(el.value).toBe('hello ');
  });

  it('blurring the field calls onDismiss while a suggestion shows', () => {
    const onDismiss = vi.fn();
    const onBlur = vi.fn();
    render(<Harness initial="hello" suggestion=" world" onDismiss={onDismiss} onBlur={onBlur} />);
    fireEvent.blur(textarea());
    expect(onDismiss).toHaveBeenCalledTimes(1);
    expect(onBlur).toHaveBeenCalledTimes(1);
  });

  it('reports caret, selection and composition through onCaretChange', () => {
    const onCaretChange = vi.fn();
    render(<Harness initial="hello world" onCaretChange={onCaretChange} />);
    const el = textarea();
    el.focus();
    onCaretChange.mockClear();

    fireEvent.change(el, { target: { value: 'hello world!' } });
    expect(onCaretChange).toHaveBeenLastCalledWith(12, false, false);

    moveCaret(el, 2, 5);
    expect(onCaretChange).toHaveBeenLastCalledWith(2, true, false);

    el.setSelectionRange(4, 4);
    fireEvent.click(el);
    expect(onCaretChange).toHaveBeenLastCalledWith(4, false, false);

    el.setSelectionRange(6, 6);
    fireEvent.keyUp(el, { key: 'ArrowRight' });
    expect(onCaretChange).toHaveBeenLastCalledWith(6, false, false);

    fireEvent.compositionStart(el);
    expect(onCaretChange).toHaveBeenLastCalledWith(6, false, true);
    fireEvent.change(el, { target: { value: 'hello wかorld!' } });
    expect(onCaretChange).toHaveBeenLastCalledWith(13, false, true);
    el.setSelectionRange(7, 7);
    fireEvent.compositionEnd(el);
    expect(onCaretChange).toHaveBeenLastCalledWith(7, false, false);
  });

  it('does not report an unchanged state again (Esc keyup, a click in place)', () => {
    const onCaretChange = vi.fn();
    render(<Harness initial="hello" onCaretChange={onCaretChange} />);
    const el = textarea();
    focusAtEnd(el);
    onCaretChange.mockClear();
    fireEvent.keyUp(el, { key: 'Escape' });
    fireEvent.click(el);
    fireEvent.select(el);
    expect(onCaretChange).not.toHaveBeenCalled();
  });

  it('reports the caret after the inserted text when accepting', () => {
    const onCaretChange = vi.fn();
    const onDismiss = vi.fn();
    const { rerender } = render(
      <Harness initial="hello world" onCaretChange={onCaretChange} onDismiss={onDismiss} />,
    );
    const el = textarea();
    el.focus();
    moveCaret(el, 5);
    rerender(
      <Harness
        initial="hello world"
        suggestion=" there"
        onCaretChange={onCaretChange}
        onDismiss={onDismiss}
      />,
    );
    onCaretChange.mockClear();
    fireEvent.keyDown(el, { key: 'Tab' });
    // The new draft is reported once, with the caret after the insertion: never
    // with the caret the value write left at the end (17), and not as a caret move.
    expect(onCaretChange.mock.calls).toEqual([[11, false, false]]);
    expect(onDismiss).not.toHaveBeenCalled();
  });

  it('copies the textarea typography on resize and cleans up on unmount', () => {
    const observers: { cb: () => void; disconnect: ReturnType<typeof vi.fn> }[] = [];
    vi.stubGlobal(
      'ResizeObserver',
      class {
        disconnect = vi.fn();
        cb: () => void;
        constructor(cb: () => void) {
          this.cb = cb;
          observers.push(this);
        }
        observe() {}
        unobserve() {}
      },
    );
    const { container, unmount } = render(<Harness initial="hello" suggestion=" world" />);
    const el = textarea();
    const removeSpy = vi.spyOn(el, 'removeEventListener');
    el.style.fontSize = '17px';
    el.style.letterSpacing = '2px';
    el.style.lineHeight = '23px';
    // TextareaAutosize observes the textarea too; run every observer.
    expect(observers.length).toBeGreaterThan(0);
    act(() => observers.forEach((o) => o.cb()));
    const m = mirror(container);
    expect(m.style.fontSize).toBe('17px');
    expect(m.style.letterSpacing).toBe('2px');
    expect(m.style.lineHeight).toBe('23px');
    expect(m.style.whiteSpace).toBe('pre-wrap');
    expect(m.style.overflowWrap).toBe('break-word');
    expect(m.style.position).toBe('absolute');
    unmount();
    for (const o of observers) expect(o.disconnect).toHaveBeenCalledTimes(1);
    expect(removeSpy).toHaveBeenCalledWith('scroll', expect.any(Function));
  });

  it("keeps the caller's slot props, adornment and handlers", () => {
    const onClick = vi.fn();
    const { container } = render(
      <GhostTextField
        label="Message"
        multiline
        value="x"
        onChange={() => undefined}
        slotProps={{
          input: { endAdornment: <span data-testid="adorn" /> },
          htmlInput: { onClick, 'data-extra': 'yes' },
        }}
        suggestion=""
        onAccept={() => undefined}
        onDismiss={() => undefined}
      />,
    );
    fireEvent.click(textarea());
    expect(onClick).toHaveBeenCalledTimes(1);
    expect(textarea().getAttribute('data-extra')).toBe('yes');
    expect(screen.getByTestId('adorn')).toBeInTheDocument();
    expect(mirror(container)).toBeInTheDocument();
  });

  it("forwards the caller's inputRef", () => {
    let node: HTMLTextAreaElement | null = null;
    render(
      <GhostTextField
        label="Message"
        multiline
        value="x"
        onChange={() => undefined}
        inputRef={(n: HTMLTextAreaElement | null) => {
          node = n;
        }}
        suggestion=""
        onAccept={() => undefined}
        onDismiss={() => undefined}
      />,
    );
    expect(node).toBe(textarea());
  });
});
