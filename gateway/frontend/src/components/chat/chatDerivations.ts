// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Pure derivations of the Chat view: what its markup shows follows from the store's state
// and the translation, and none of that needs React. Kept out of Chat so each rule is read
// and tested on its own.

import type { AgentTemplateRef, ImageModelOptions, ReasoningLevel } from '../../api';
import type { SearchableOption } from '../shared/SearchableSelect';
import { reasoningLevelLabel } from '../shared/reasoningLevels';
import type { Translation } from '../shared/types';
import { IMAGE_N_MAX, type ChatUiMessage } from './ChatStore';
import { loadedTitleOf } from './suggest/useChatSuggestions';

// A bound or default the model actually reported. The options endpoint omits
// (omitempty) whatever it does not know, so `undefined` is the ONLY "not
// reported" signal: 0 and -1 are real values (clip_skip and seed report -1, a
// width/height/steps default can be 0) and must never be read as "unset". It
// also keeps an absent bound out of Math.min/Math.max (NaN) and out of a <=/>=
// comparison (silently false).
export function isReported(value: number | undefined): value is number {
  return typeof value === 'number' && Number.isFinite(value);
}

// The most images one request may ask for. IMAGE_N_MAX is the portal's HARD cap
// (not a model limit), so the picked model's reported max
// batch count may only NARROW it: a usable (>= 1) report is clamped to the cap
// (a model reporting 16 still gets 8), and an absent or unusable one leaves the
// cap itself.
export function imageCountMax(options: ImageModelOptions | null): number {
  const reported = options?.max_batch_count;
  return isReported(reported) && reported >= 1
    ? Math.min(Math.floor(reported), IMAGE_N_MAX)
    : IMAGE_N_MAX;
}

// "<prefix>: <value>" for a default the model reported, else undefined. Reported
// means present: a number's 0 / -1 count, but an empty string says nothing.
export function defaultHint(
  prefix: string,
  value: string | number | undefined,
): string | undefined {
  const known =
    typeof value === 'number' ? Number.isFinite(value) : value !== undefined && value !== '';
  return known ? `${prefix}: ${value}` : undefined;
}

// Agent mode (spec §4): the model selector's second tab lists the usable agent templates.
export interface AgentModeInput {
  agentApiPresent: boolean;
  // The template the chat is already bound to ('' for none).
  agentTemplateId: string;
  agentsTab: boolean;
  agentDraft: { chatId: string | null; templateId: string };
  activeChatId: string | null;
  messageCount: number;
  templates: AgentTemplateRef[];
}

export interface AgentModeState {
  draftTemplateId: string;
  agentMode: boolean;
  agentTemplate: AgentTemplateRef | null;
  showAgentPicker: boolean;
}

export function agentModeOf(input: AgentModeInput): AgentModeState {
  const { agentApiPresent, agentTemplateId, agentsTab, agentDraft, templates } = input;
  const empty = input.messageCount === 0;
  const draftTemplateId =
    agentsTab && agentDraft.chatId === input.activeChatId && empty ? agentDraft.templateId : '';
  const chatTemplateId = agentTemplateId || draftTemplateId;
  return {
    draftTemplateId,
    agentMode: agentApiPresent && chatTemplateId !== '',
    agentTemplate: templates.find((tpl) => tpl.id === chatTemplateId) ?? null,
    showAgentPicker: agentApiPresent && templates.length > 0 && agentTemplateId === '' && empty,
  };
}

// The last message that is a row (a tool message is not); -1 for none.
export function lastShownIndex(messages: readonly ChatUiMessage[]): number {
  for (let i = messages.length - 1; i >= 0; i--) {
    if (messages[i].role !== 'tool') return i;
  }
  return -1;
}

interface ModelPickerInput {
  effectiveServerOverride: string;
  serverOverrideModels: { id: string; display_name: string }[];
  modelOptions: Parameters<typeof loadedTitleOf>[0][];
}

// The label of a model row. A generated alias row (the name a token offers for
// another model) reads "offered name (original name)". Not display_name: on an
// alias row that is the TARGET's label, which would hide the name the user picks.
// The chat's model picker and the agent start panel share this rule.
export function modelOptionLabel(option: {
  id: string;
  display_name: string;
  original_model_id?: string;
}): string {
  return option.original_model_id && option.original_model_id !== option.id
    ? `${option.id} (${option.original_model_id})`
    : option.display_name;
}

// Once a server override is IN EFFECT (the chat's own picked server, or the
// run-as token's server when it locks the chat -- see effectiveServerOverride),
// narrow the model dropdown to what that server actually offers (api.serverModels,
// fetched by the store); otherwise show the normal reachable-models list.
// serverOverrideModels carries no loaded/vision metadata (it is a plain
// per-server model listing), so those fields are simply omitted for the
// filtered options.
export function modelPickerOptionsOf(c: ModelPickerInput, t: Translation): SearchableOption[] {
  if (c.effectiveServerOverride !== '') {
    return c.serverOverrideModels.map((option) => ({
      value: option.id,
      label: option.display_name,
    }));
  }
  return c.modelOptions.map((option) => ({
    value: option.id,
    label: modelOptionLabel(option),
    loaded: option.loaded,
    loadedTitle: loadedTitleOf(option, t),
  }));
}

// The reasoning picker: present only when the selected model offers levels. The
// empty value is "the model's own default": named with the level the gateway
// then sends when the model publishes one, plain when it publishes none (the
// backend's own default applies).
export function reasoningOptionsOf(
  reasoning: { levels: string[]; default?: string } | undefined,
  t: Translation,
): SearchableOption[] | null {
  if (!reasoning || reasoning.levels.length === 0) return null;
  const defaultLabel = reasoning.default
    ? t.chatReasoningModelDefault(reasoningLevelLabel(reasoning.default as ReasoningLevel, t))
    : t.chatReasoningModelDefaultUnset;
  return [
    { value: '', label: defaultLabel },
    ...reasoning.levels.map((level) => ({
      value: level,
      label: reasoningLevelLabel(level as ReasoningLevel, t),
    })),
  ];
}

// The THREAD's kind, not the picked model's capability: a text thread stays
// a text thread even if an image model is selected afterwards (the backend
// pins the kind at the first send and forces it from then on), and an image
// thread keeps its composer even while its model is momentarily unreachable.
// A speech thread keeps its text input but its settings become the speech knobs
// and the reply is audio; a transcription thread's prompt gives way to an audio
// input, its settings become the transcription knobs, and the reply is text.
export interface ThreadKindFlags {
  isImageThread: boolean;
  isSpeechThread: boolean;
  isTranscriptionThread: boolean;
  isTextThread: boolean;
}

export function threadKindFlags(chatKind: string): ThreadKindFlags {
  const isImageThread = chatKind === 'image';
  const isSpeechThread = chatKind === 'speech';
  const isTranscriptionThread = chatKind === 'transcription';
  return {
    isImageThread,
    isSpeechThread,
    isTranscriptionThread,
    isTextThread: !isImageThread && !isSpeechThread && !isTranscriptionThread,
  };
}

// The attach control follows ONE predicate, the store's attachMode (the
// thread's kind and the picked model -- ADR-043 R1): 'edit' offers the image as
// the source of an edit, 'vision' as an input the model reads, 'none' refuses.
//
// Which capability a REFUSED attach button is about: the two are different -- an
// image GENERATOR (that cannot be edited) emits images and accepts none, while a
// non-vision model simply cannot read one. Saying "does not support images" on
// a generator told the user the opposite of the truth.
export function attachTooltipOf(
  c: {
    attachMode: string;
    isSpeechThread: boolean;
    modelImageCapable: boolean;
    modelVisionCapable: boolean;
  },
  t: Translation,
): string {
  if (c.attachMode === 'edit') return t.chatAttachImageEdit;
  if (c.attachMode !== 'none') return t.chatAttachImage;
  // A speech thread takes no image whatever the picked model can read (the thread's
  // kind decides, as for an image thread), so a vision-capable model must not leave
  // the disabled button reading as a plain "attach an image".
  if (c.isSpeechThread) return t.chatSpeechNoImageInput;
  if (c.modelImageCapable) return t.chatImageGeneratorNoInput;
  if (!c.modelVisionCapable) return t.chatImageModelUnsupported;
  return t.chatAttachImage;
}

// The prompt field's label and helper text. The helper is on an image or speech thread only.
// An edit-capable model's image thread also edits: the hint says what an attachment does
// there (there is no mode to switch, the image is the operand). A generator that cannot be
// edited keeps the old wording.
export function promptTextsOf(
  c: { isImageThread: boolean; isSpeechThread: boolean; attachMode: string },
  t: Translation,
): { promptLabel: string; promptHelperText: string | undefined } {
  if (c.isImageThread) {
    return {
      promptLabel: t.chatImagePromptLabel,
      promptHelperText: c.attachMode === 'edit' ? t.chatImageEditHint : t.chatImageOnlyHint,
    };
  }
  if (c.isSpeechThread) {
    return { promptLabel: t.chatSpeechPromptLabel, promptHelperText: t.chatSpeechOnlyHint };
  }
  return { promptLabel: t.messageLabel, promptHelperText: undefined };
}

// The model field's helper text: why the picker is locked or narrowed, or that the
// run-as token's scoped list is still loading.
export function modelHelperTextOf(
  c: { overrideModel: string; effectiveServerOverride: string; modelsLoading: boolean },
  t: Translation,
): string | undefined {
  if (c.overrideModel !== '') return `${t.chatModelFromToken}: ${c.overrideModel}`;
  if (c.effectiveServerOverride !== '') return t.serverOverrideFilteredHint;
  if (c.modelsLoading) return t.chatModelsLoadingForToken;
  return undefined;
}

// The advanced image controls follow the PICKED model: each dropdown offers
// what that model reports (store: modelImageOptions, null until fetched or when
// the model reports nothing) and falls back to the static sd-cpp superset
// otherwise. The model's reported defaults are shown as hints only, never
// written into the knobs: a blank knob must stay blank so the run omits it and
// sd-server keeps its own default.
export interface ImageHints {
  // The picked model's reported defaults, and the label that stands for "the model's own".
  imageDefaults: ImageModelOptions['defaults'];
  defaultLabel: string;
  imageCountCeiling: number;
  hintOr: (value: number | undefined) => string;
  sizeDefaultHint: string | undefined;
}

export function imageHintsOf(options: ImageModelOptions | null, t: Translation): ImageHints {
  const defaults = options?.defaults;
  const defaultLabel = t.chatImageAdvancedDefault;
  return {
    imageDefaults: defaults,
    defaultLabel,
    imageCountCeiling: imageCountMax(options),
    hintOr: (value) => defaultHint(defaultLabel, value) ?? defaultLabel,
    sizeDefaultHint:
      isReported(defaults?.width) && isReported(defaults?.height)
        ? defaultHint(defaultLabel, `${defaults.width}x${defaults.height}`)
        : undefined,
  };
}
