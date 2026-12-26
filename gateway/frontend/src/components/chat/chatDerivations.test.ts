// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import { describe, expect, it } from 'vitest';
import type { AgentTemplateRef, ImageModelOptions, ModelOption } from '../../api';
import { messages } from '../../i18n';
import { IMAGE_N_MAX, type ChatUiMessage } from './ChatStore';
import {
  agentModeOf,
  attachTooltipOf,
  defaultHint,
  imageCountMax,
  imageHintsOf,
  isReported,
  lastShownIndex,
  modelHelperTextOf,
  modelPickerOptionsOf,
  promptTextsOf,
  reasoningOptionsOf,
  threadKindFlags,
} from './chatDerivations';

const t = messages.en;

const tpl = (id: string): AgentTemplateRef => ({ id }) as AgentTemplateRef;
const msg = (role: string): ChatUiMessage => ({ id: role, role }) as unknown as ChatUiMessage;

describe('isReported / imageCountMax / defaultHint', () => {
  it('treats 0 and -1 as reported, undefined and NaN as not', () => {
    expect(isReported(0)).toBe(true);
    expect(isReported(-1)).toBe(true);
    expect(isReported(undefined)).toBe(false);
    expect(isReported(Number.NaN)).toBe(false);
  });

  it('narrows the image count to the model report and caps it', () => {
    expect(imageCountMax(null)).toBe(IMAGE_N_MAX);
    expect(imageCountMax({ max_batch_count: 4.9 } as ImageModelOptions)).toBe(4);
    expect(imageCountMax({ max_batch_count: 16 } as ImageModelOptions)).toBe(IMAGE_N_MAX);
    expect(imageCountMax({ max_batch_count: 0 } as ImageModelOptions)).toBe(IMAGE_N_MAX);
  });

  it('hints a reported default only', () => {
    expect(defaultHint('Default', 0)).toBe('Default: 0');
    expect(defaultHint('Default', 'x')).toBe('Default: x');
    expect(defaultHint('Default', '')).toBeUndefined();
    expect(defaultHint('Default', undefined)).toBeUndefined();
    expect(defaultHint('Default', Number.NaN)).toBeUndefined();
  });
});

describe('agentModeOf', () => {
  const base = {
    agentApiPresent: true,
    agentTemplateId: '',
    agentsTab: false,
    agentDraft: { chatId: null, templateId: '' },
    activeChatId: 'c1' as string | null,
    messageCount: 0,
    templates: [tpl('a'), tpl('b')],
  };

  it('offers the picker on an empty unbound chat with templates', () => {
    const r = agentModeOf(base);
    expect(r.showAgentPicker).toBe(true);
    expect(r.agentMode).toBe(false);
    expect(r.agentTemplate).toBeNull();
  });

  it('enters agent mode from the draft pick on the agents tab of the same chat', () => {
    const r = agentModeOf({
      ...base,
      agentsTab: true,
      agentDraft: { chatId: 'c1', templateId: 'b' },
    });
    expect(r.draftTemplateId).toBe('b');
    expect(r.agentMode).toBe(true);
    expect(r.agentTemplate?.id).toBe('b');
  });

  it('ignores a draft of another chat, a non-empty chat, or the other tab', () => {
    const draft = { chatId: 'other', templateId: 'b' };
    expect(agentModeOf({ ...base, agentsTab: true, agentDraft: draft }).draftTemplateId).toBe('');
    const mine = { chatId: 'c1', templateId: 'b' };
    expect(
      agentModeOf({ ...base, agentsTab: true, agentDraft: mine, messageCount: 1 }).draftTemplateId,
    ).toBe('');
    expect(agentModeOf({ ...base, agentDraft: mine }).draftTemplateId).toBe('');
  });

  it('prefers the bound template, and shows no picker once bound, non-empty or without api', () => {
    const bound = agentModeOf({ ...base, agentTemplateId: 'a', messageCount: 2 });
    expect(bound.agentMode).toBe(true);
    expect(bound.agentTemplate?.id).toBe('a');
    expect(bound.showAgentPicker).toBe(false);
    expect(agentModeOf({ ...base, agentApiPresent: false }).showAgentPicker).toBe(false);
    expect(agentModeOf({ ...base, templates: [] }).showAgentPicker).toBe(false);
  });

  it('is not agent mode without an api even when bound', () => {
    expect(agentModeOf({ ...base, agentApiPresent: false, agentTemplateId: 'a' }).agentMode).toBe(
      false,
    );
  });
});

describe('lastShownIndex', () => {
  it('skips trailing tool messages and returns -1 for none', () => {
    expect(lastShownIndex([])).toBe(-1);
    expect(lastShownIndex([msg('tool')])).toBe(-1);
    expect(lastShownIndex([msg('user'), msg('assistant'), msg('tool')])).toBe(1);
  });
});

describe('modelPickerOptionsOf', () => {
  const modelOptions = [
    { id: 'a', display_name: 'A', loaded: true },
    { id: 'alias', display_name: 'Target', original_model_id: 'real' },
    { id: 'same', display_name: 'Same', original_model_id: 'same' },
  ] as unknown as ModelOption[];

  it('lists the reachable models with alias labels and loaded metadata', () => {
    const r = modelPickerOptionsOf(
      { effectiveServerOverride: '', serverOverrideModels: [], modelOptions },
      t,
    );
    expect(r.map((o) => o.label)).toEqual(['A', 'alias (real)', 'Same']);
    expect(r[0]).toMatchObject({ value: 'a', loaded: true, loadedTitle: t.chatModelLoaded });
  });

  it('narrows to the override server listing without loaded metadata', () => {
    const r = modelPickerOptionsOf(
      {
        effectiveServerOverride: 'srv',
        serverOverrideModels: [{ id: 'm', display_name: 'M' }],
        modelOptions,
      },
      t,
    );
    expect(r).toEqual([{ value: 'm', label: 'M' }]);
  });
});

describe('reasoningOptionsOf', () => {
  it('is null without levels', () => {
    expect(reasoningOptionsOf(undefined, t)).toBeNull();
    expect(reasoningOptionsOf({ levels: [] }, t)).toBeNull();
  });

  it('names the default entry after the published default, or plain without one', () => {
    const named = reasoningOptionsOf({ levels: ['low', 'high'], default: 'low' }, t);
    expect(named?.map((o) => o.value)).toEqual(['', 'low', 'high']);
    expect(named?.[0].label).toBe(t.chatReasoningModelDefault(t.reasoningLevelLow));
    const plain = reasoningOptionsOf({ levels: ['low'] }, t);
    expect(plain?.[0].label).toBe(t.chatReasoningModelDefaultUnset);
  });
});

describe('threadKindFlags', () => {
  it('sets exactly one flag per kind', () => {
    expect(threadKindFlags('image')).toEqual({
      isImageThread: true,
      isSpeechThread: false,
      isTranscriptionThread: false,
      isTextThread: false,
    });
    expect(threadKindFlags('speech').isSpeechThread).toBe(true);
    expect(threadKindFlags('transcription').isTranscriptionThread).toBe(true);
    expect(threadKindFlags('text').isTextThread).toBe(true);
    expect(threadKindFlags('').isTextThread).toBe(true);
  });
});

describe('attachTooltipOf', () => {
  const flags = {
    attachMode: 'none',
    isSpeechThread: false,
    modelImageCapable: false,
    modelVisionCapable: false,
  };

  it('follows the attach mode, then the refusal reason', () => {
    expect(attachTooltipOf({ ...flags, attachMode: 'edit' }, t)).toBe(t.chatAttachImageEdit);
    expect(attachTooltipOf({ ...flags, attachMode: 'vision' }, t)).toBe(t.chatAttachImage);
    expect(attachTooltipOf({ ...flags, isSpeechThread: true, modelVisionCapable: true }, t)).toBe(
      t.chatSpeechNoImageInput,
    );
    expect(attachTooltipOf({ ...flags, modelImageCapable: true }, t)).toBe(
      t.chatImageGeneratorNoInput,
    );
    expect(attachTooltipOf(flags, t)).toBe(t.chatImageModelUnsupported);
    expect(attachTooltipOf({ ...flags, modelVisionCapable: true }, t)).toBe(t.chatAttachImage);
  });
});

describe('promptTextsOf', () => {
  const k = { isImageThread: false, isSpeechThread: false, attachMode: 'none' };

  it('labels per thread kind', () => {
    expect(promptTextsOf(k, t)).toEqual({
      promptLabel: t.messageLabel,
      promptHelperText: undefined,
    });
    expect(promptTextsOf({ ...k, isImageThread: true }, t)).toEqual({
      promptLabel: t.chatImagePromptLabel,
      promptHelperText: t.chatImageOnlyHint,
    });
    expect(
      promptTextsOf({ ...k, isImageThread: true, attachMode: 'edit' }, t).promptHelperText,
    ).toBe(t.chatImageEditHint);
    expect(promptTextsOf({ ...k, isSpeechThread: true }, t)).toEqual({
      promptLabel: t.chatSpeechPromptLabel,
      promptHelperText: t.chatSpeechOnlyHint,
    });
  });
});

describe('modelHelperTextOf', () => {
  const k = { overrideModel: '', effectiveServerOverride: '', modelsLoading: false };

  it('prefers the token model, then the server filter, then the loading note', () => {
    expect(modelHelperTextOf({ ...k, overrideModel: 'qwen', modelsLoading: true }, t)).toBe(
      `${t.chatModelFromToken}: qwen`,
    );
    expect(modelHelperTextOf({ ...k, effectiveServerOverride: 's', modelsLoading: true }, t)).toBe(
      t.serverOverrideFilteredHint,
    );
    expect(modelHelperTextOf({ ...k, modelsLoading: true }, t)).toBe(t.chatModelsLoadingForToken);
    expect(modelHelperTextOf(k, t)).toBeUndefined();
  });
});

describe('imageHintsOf', () => {
  it('falls back to the cap and the bare label without a report', () => {
    const r = imageHintsOf(null, t);
    expect(r.imageCountCeiling).toBe(IMAGE_N_MAX);
    expect(r.sizeDefaultHint).toBeUndefined();
    expect(r.hintOr(undefined)).toBe(t.chatImageAdvancedDefault);
  });

  it('hints the reported size and numeric defaults', () => {
    const r = imageHintsOf(
      { max_batch_count: 2, defaults: { width: 512, height: 768 } } as ImageModelOptions,
      t,
    );
    expect(r.imageCountCeiling).toBe(2);
    expect(r.imageDefaults).toEqual({ width: 512, height: 768 });
    expect(r.defaultLabel).toBe(t.chatImageAdvancedDefault);
    expect(r.sizeDefaultHint).toBe(`${t.chatImageAdvancedDefault}: 512x768`);
    expect(r.hintOr(0)).toBe(`${t.chatImageAdvancedDefault}: 0`);
  });

  it('needs both width and height for the size hint', () => {
    expect(
      imageHintsOf({ defaults: { width: 512 } } as ImageModelOptions, t).sizeDefaultHint,
    ).toBeUndefined();
  });
});
