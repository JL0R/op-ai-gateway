// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// The editors of one prefill entry's spec. A pypi entry is a plain text line;
// a huggingface entry is a JSON object (repo, repo_type, revision, include,
// exclude) and a files entry one (url, optional sha256), both edited as
// fields and sent as compact JSON in the gateway's canonical key order (the
// gateway canonicalises and checks them again). An apt, oci, conda, npm or
// maven entry is one text line checked against the gateway's rule.

import { useState, type ReactNode } from 'react';
import { Stack, Typography } from '@mui/material';
import type { MirrorType } from '../../api';
import type { Translation } from '../shared/types';
import { Field } from '../shared/Field';
import { SelectField } from '../shared/SelectField';

export interface HFPrefillSpec {
  repo: string;
  repo_type: 'model' | 'dataset';
  revision: string;
  include: string[];
  exclude: string[];
}

export interface FilesPrefillSpec {
  url: string;
  sha256?: string;
}

function parseObject(spec: string): Record<string, unknown> | null {
  try {
    const v: unknown = JSON.parse(spec);
    return v !== null && typeof v === 'object' && !Array.isArray(v)
      ? (v as Record<string, unknown>)
      : null;
  } catch {
    return null;
  }
}

const str = (v: unknown): string => (typeof v === 'string' ? v : '');
const strList = (v: unknown): string[] =>
  Array.isArray(v) ? v.filter((x): x is string => typeof x === 'string') : [];

export function parseHFSpec(spec: string): HFPrefillSpec | null {
  const o = parseObject(spec);
  if (!o || typeof o.repo !== 'string') return null;
  return {
    repo: o.repo,
    repo_type: o.repo_type === 'dataset' ? 'dataset' : 'model',
    revision: str(o.revision),
    include: strList(o.include),
    exclude: strList(o.exclude),
  };
}

export function formatHFSpec(s: HFPrefillSpec): string {
  return JSON.stringify({
    repo: s.repo,
    repo_type: s.repo_type,
    revision: s.revision,
    include: s.include,
    exclude: s.exclude,
  });
}

export function parseFilesSpec(spec: string): FilesPrefillSpec | null {
  const o = parseObject(spec);
  if (!o || typeof o.url !== 'string') return null;
  const sha256 = str(o.sha256);
  return sha256 === '' ? { url: o.url } : { url: o.url, sha256 };
}

export function formatFilesSpec(s: FilesPrefillSpec): string {
  return JSON.stringify(s.sha256 ? { url: s.url, sha256: s.sha256 } : { url: s.url });
}

// The types whose profile sources carry a primary flag, from the descriptors.
export function primaryTypes(types: readonly MirrorType[]): string[] {
  return types.filter((ty) => ty.primary === true).map((ty) => ty.type);
}

// The gateway's apt package spec rule: a package name, optionally =version.
const aptSpecRE = /^[a-z0-9][a-z0-9+.-]+(=\d[A-Za-z0-9.+~:-]{0,127})?$/;
const maxAptSpecBytes = 200;
const byteLength = (s: string): number => new TextEncoder().encode(s).length;

export function validAptSpec(spec: string): boolean {
  return byteLength(spec) <= maxAptSpecBytes && aptSpecRE.test(spec);
}

// The docker reference grammar of the gateway's oci check:
// [domain/]name[:tag|@sha256:<hex>].
const maxOciNameBytes = 255;
const ociNameComponentRE = /^[a-z0-9]+((\.|_|__|-+)[a-z0-9]+)*$/;
const ociTagRE = /^\w[\w.-]{0,127}$/;
const ociDigestRE = /^sha256:[a-f0-9]{64}$/;
const ociDomainLabelRE = /^[a-z0-9]([a-z0-9-]*[a-z0-9])?$/;
const ociPortRE = /^\d{1,5}$/;

// One or more "/"-separated name components.
const validOciName = (name: string): boolean =>
  name.split('/').every((c) => ociNameComponentRE.test(c));

// A registry domain: localhost or dot-separated labels, then an optional :port.
function validOciDomain(domain: string): boolean {
  const colon = domain.indexOf(':');
  const host = colon < 0 ? domain : domain.slice(0, colon);
  if (colon >= 0 && !ociPortRE.test(domain.slice(colon + 1))) return false;
  return host === 'localhost' || host.split('.').every((l) => ociDomainLabelRE.test(l));
}

// The tag after the last "/", split off; null when it is not a valid tag.
function cutOciTag(s: string): { rest: string; tag: string } | null {
  const i = s.lastIndexOf(':');
  if (i <= s.lastIndexOf('/')) return { rest: s, tag: '' };
  const tag = s.slice(i + 1);
  return ociTagRE.test(tag) ? { rest: s.slice(0, i), tag } : null;
}

// The registry domain (lower-cased) of the first component, when it is one;
// null when that domain is malformed.
function cutOciDomain(s: string): { domain: string; name: string } | null {
  const slash = s.indexOf('/');
  if (slash < 0) return { domain: '', name: s };
  const first = s.slice(0, slash);
  const isDomain = /[.:]/.test(first) || first === 'localhost' || first.toLowerCase() !== first;
  if (!isDomain) return { domain: '', name: s };
  const domain = first.toLowerCase();
  return validOciDomain(domain) ? { domain, name: s.slice(slash + 1) } : null;
}

export function validOciSpec(spec: string): boolean {
  const at = spec.indexOf('@');
  const digest = at < 0 ? '' : spec.slice(at + 1);
  if (at >= 0 && !ociDigestRE.test(digest)) return false;
  const tagged = cutOciTag(at < 0 ? spec : spec.slice(0, at));
  if (!tagged || (at >= 0 && tagged.tag !== '')) return false;
  const split = cutOciDomain(tagged.rest);
  if (!split) return false;
  const { domain, name } = split;
  if (byteLength(name) > maxOciNameBytes || !validOciName(name)) return false;
  return domain === '' || byteLength(domain) + 1 + byteLength(name) <= maxOciNameBytes;
}

// The gateway's conda rule: a match spec without a channel, bracket
// selector, path or URL: a lower-case name, then optionally a version part
// (after spaces, or starting with an operator) and one space-separated build.
// Split into the three parts (each followed by a character the previous part
// cannot contain, so greedy prefix matching is exact).
const condaNameRE = /^[a-z0-9_][a-z0-9_.-]{0,127}/;
const condaVersionRE =
  /^(?: +[A-Za-z0-9.*+_!,|<>=~-]{1,128}|[<>=!~][A-Za-z0-9.*+_!,|<>=~-]{0,127})/;
const condaBuildRE = /^ +[A-Za-z0-9_.*+-]{1,64}$/;
const maxCondaSpecBytes = 256;

export function validCondaSpec(spec: string): boolean {
  if (byteLength(spec) > maxCondaSpecBytes) return false;
  const name = condaNameRE.exec(spec);
  if (!name) return false;
  const afterName = spec.slice(name[0].length);
  if (afterName === '') return true;
  const version = condaVersionRE.exec(afterName);
  if (!version) return false;
  const afterVersion = afterName.slice(version[0].length);
  return afterVersion === '' || condaBuildRE.test(afterVersion);
}

// The gateway's npm rule: "<name>" or "@<scope>/<name>" (each part of
// [A-Za-z0-9._~-], not starting with "." or "_", at most 214 bytes in all)
// with an optional "@<range>".
const npmNamePartRE = /^[A-Za-z0-9~-][A-Za-z0-9._~-]*$/;
const npmRangeRE = /^[A-Za-z0-9.*^~<>=| +_-]{1,128}$/;
const maxNpmSpecBytes = 256;
const maxNpmNameBytes = 214;

function validNpmName(name: string): boolean {
  if (name === '' || byteLength(name) > maxNpmNameBytes) return false;
  const slash = name.indexOf('/');
  if (slash < 0) return npmNamePartRE.test(name);
  const scope = name.slice(0, slash);
  return (
    scope.startsWith('@') &&
    npmNamePartRE.test(scope.slice(1)) &&
    npmNamePartRE.test(name.slice(slash + 1))
  );
}

export function validNpmSpec(spec: string): boolean {
  if (byteLength(spec) > maxNpmSpecBytes || spec.startsWith('-')) return false;
  // The version "@" is the first one after a leading scope "@".
  const at = spec.indexOf('@', 1);
  if (at < 0) return validNpmName(spec);
  return validNpmName(spec.slice(0, at)) && npmRangeRE.test(spec.slice(at + 1));
}

// The gateway's maven rule: groupId:artifactId:version[:packaging[:classifier]],
// none empty, the version no snapshot (ending in "SNAPSHOT" in any case).
const mavenPartRE = /^[A-Za-z0-9_.-]+$/;
const mavenVersionRE = /^[A-Za-z0-9_.+-]+$/;
const mavenPackagingRE = /^[a-z0-9-]+$/;
const maxMavenCoordinateBytes = 256;
const mavenPartRules = [mavenPartRE, mavenPartRE, mavenVersionRE, mavenPackagingRE, mavenPartRE];

export function validMavenCoordinate(spec: string): boolean {
  if (byteLength(spec) > maxMavenCoordinateBytes || spec.startsWith('-')) return false;
  const parts = spec.split(':');
  if (parts.length < 3 || parts.length > 5) return false;
  if (parts[2].toUpperCase().endsWith('SNAPSHOT')) return false;
  return parts.every((part, i) => mavenPartRules[i].test(part));
}

// Patterns split on commas, trimmed, empties dropped.
const splitPatterns = (text: string): string[] =>
  text
    .split(',')
    .map((p) => p.trim())
    .filter((p) => p !== '');

type Props = Readonly<{
  idPrefix: string;
  type: string;
  spec: string;
  onChange: (spec: string) => void;
  // The profile's target values (oci, conda and npm show theirs).
  target?: Readonly<Record<string, string>>;
  t: Translation;
}>;

type HFDraft = {
  repo: string;
  repoType: 'model' | 'dataset';
  revision: string;
  include: string;
  exclude: string;
};

// The fields keep their typed text (a trailing comma must survive the
// keystroke), so the draft lives here and only the formatted spec goes up.
function HFFields({ idPrefix, spec, onChange, t }: Omit<Props, 'type'>) {
  const [d, setD] = useState<HFDraft>(() => {
    const p = parseHFSpec(spec);
    return {
      repo: p?.repo ?? '',
      repoType: p?.repo_type ?? 'model',
      revision: p?.revision ?? '',
      include: p?.include.join(', ') ?? '',
      exclude: p?.exclude.join(', ') ?? '',
    };
  });
  const update = (patch: Partial<HFDraft>) => {
    const n = { ...d, ...patch };
    setD(n);
    const blank = [n.repo, n.revision, n.include, n.exclude].every((x) => x.trim() === '');
    onChange(
      blank
        ? ''
        : formatHFSpec({
            repo: n.repo.trim(),
            repo_type: n.repoType,
            revision: n.revision.trim(),
            include: splitPatterns(n.include),
            exclude: splitPatterns(n.exclude),
          }),
    );
  };
  // Hints only; the gateway stays the authority. Quiet until a field is set.
  const includeCount = splitPatterns(d.include).length;
  const started = [d.repo, d.revision, d.include, d.exclude].some((x) => x.trim() !== '');
  const includeBad = started && (includeCount < 1 || includeCount > 32);
  return (
    <Stack spacing={1} sx={{ flexGrow: 1 }}>
      <Stack direction="row" spacing={1}>
        <Field
          id={`${idPrefix}-repo`}
          label={t.mirrorPrefillRepo}
          value={d.repo}
          onChange={(e) => update({ repo: e.target.value })}
          sx={{ flexGrow: 1 }}
        />
        <SelectField
          id={`${idPrefix}-repo-type`}
          label={t.mirrorPrefillRepoType}
          value={d.repoType}
          onChange={(e) => update({ repoType: e.target.value === 'dataset' ? 'dataset' : 'model' })}
          sx={{ minWidth: 140 }}
        >
          <option value="model">{t.mirrorRepoTypeModel}</option>
          <option value="dataset">{t.mirrorRepoTypeDataset}</option>
        </SelectField>
        <Field
          id={`${idPrefix}-revision`}
          label={t.mirrorPrefillRevision}
          placeholder="main"
          value={d.revision}
          onChange={(e) => update({ revision: e.target.value })}
        />
      </Stack>
      <Field
        id={`${idPrefix}-include`}
        label={t.mirrorPrefillInclude}
        required
        error={includeBad}
        helperText={t.mirrorPrefillIncludeHint}
        value={d.include}
        onChange={(e) => update({ include: e.target.value })}
      />
      <Field
        id={`${idPrefix}-exclude`}
        label={t.mirrorPrefillExclude}
        value={d.exclude}
        onChange={(e) => update({ exclude: e.target.value })}
      />
    </Stack>
  );
}

function FilesFields({ idPrefix, spec, onChange, t }: Omit<Props, 'type'>) {
  const [d, setD] = useState(() => {
    const p = parseFilesSpec(spec);
    return { url: p?.url ?? '', sha256: p?.sha256 ?? '' };
  });
  const update = (patch: Partial<typeof d>) => {
    const n = { ...d, ...patch };
    setD(n);
    const url = n.url.trim();
    const sha256 = n.sha256.trim();
    onChange(url === '' && sha256 === '' ? '' : formatFilesSpec({ url, sha256 }));
  };
  const url = d.url.trim();
  const urlBad = url !== '' && !/^https:\/\//i.test(url);
  const shaBad = d.sha256.trim() !== '' && !/^[0-9a-fA-F]{64}$/.test(d.sha256.trim());
  return (
    <Stack spacing={1} sx={{ flexGrow: 1 }}>
      <Field
        id={`${idPrefix}-url`}
        label={t.mirrorPrefillUrl}
        required
        error={urlBad}
        helperText={urlBad ? t.mirrorPrefillUrlHttps : undefined}
        value={d.url}
        onChange={(e) => update({ url: e.target.value })}
      />
      <Field
        id={`${idPrefix}-sha256`}
        label={t.mirrorPrefillSha256}
        error={shaBad}
        helperText={shaBad ? t.mirrorPrefillSha256Invalid : undefined}
        value={d.sha256}
        onChange={(e) => update({ sha256: e.target.value })}
      />
    </Stack>
  );
}

// One text line whose non-blank value is checked by valid; the gateway stays
// the authority, so an invalid value is flagged but still passed on.
function CheckedSpecField({
  props,
  label,
  help,
  invalidText,
  valid,
  children,
}: Readonly<{
  props: Omit<Props, 'type'>;
  label: string;
  help: string;
  invalidText: string;
  valid: (spec: string) => boolean;
  children?: ReactNode;
}>) {
  const { idPrefix, spec, onChange } = props;
  const bad = spec.trim() !== '' && !valid(spec.trim());
  return (
    <Stack spacing={0.5} sx={{ flexGrow: 1 }}>
      <Field
        id={`${idPrefix}-spec`}
        label={label}
        error={bad}
        helperText={bad ? invalidText : help}
        value={spec}
        onChange={(ev) => onChange(ev.target.value)}
      />
      {children}
    </Stack>
  );
}

// A one-line editor: its texts, its check and, from the profile's target, an
// optional line (shown only when the target carries the value: the gateway
// fills the descriptor defaults, so the portal hard-codes none).
type CheckedEditor = Readonly<{
  label: (t: Translation) => string;
  help: (t: Translation) => string;
  invalid: (t: Translation) => string;
  valid: (spec: string) => boolean;
  line?: (target: Readonly<Record<string, string>>, t: Translation) => string;
}>;

const checkedEditors = new Map<string, CheckedEditor>([
  [
    'apt',
    {
      label: (t) => t.mirrorPrefillAptPackage,
      help: (t) => t.mirrorPrefillAptPackageHelp,
      invalid: (t) => t.mirrorPrefillAptPackageInvalid,
      valid: validAptSpec,
    },
  ],
  [
    'oci',
    {
      label: (t) => t.mirrorPrefillOciImage,
      help: (t) => t.mirrorPrefillOciImageHelp,
      invalid: (t) => t.mirrorPrefillOciImageInvalid,
      valid: validOciSpec,
      line: (tg, t) => (tg.oci_platform ? t.mirrorPrefillOciPlatform(tg.oci_platform) : ''),
    },
  ],
  [
    'conda',
    {
      label: (t) => t.mirrorPrefillCondaSpec,
      help: (t) => t.mirrorPrefillCondaSpecHelp,
      invalid: (t) => t.mirrorPrefillCondaSpecInvalid,
      valid: validCondaSpec,
      line: (tg, t) => (tg.conda_subdir ? t.mirrorPrefillCondaSubdir(tg.conda_subdir) : ''),
    },
  ],
  [
    'npm',
    {
      label: (t) => t.mirrorPrefillNpmSpec,
      help: (t) => t.mirrorPrefillNpmSpecHelp,
      invalid: (t) => t.mirrorPrefillNpmSpecInvalid,
      valid: validNpmSpec,
      line: (tg, t) =>
        tg.npm_os && tg.npm_cpu ? t.mirrorPrefillNpmPlatform(tg.npm_os, tg.npm_cpu) : '',
    },
  ],
  [
    'maven',
    {
      label: (t) => t.mirrorPrefillMavenCoordinate,
      help: (t) => t.mirrorPrefillMavenCoordinateHelp,
      invalid: (t) => t.mirrorPrefillMavenCoordinateInvalid,
      valid: validMavenCoordinate,
    },
  ],
]);

function CheckedEditorFields({
  editor,
  props,
}: Readonly<{ editor: CheckedEditor; props: Omit<Props, 'type'> }>) {
  const { t } = props;
  const line = editor.line?.(props.target ?? {}, t) ?? '';
  return (
    <CheckedSpecField
      props={props}
      label={editor.label(t)}
      help={editor.help(t)}
      invalidText={editor.invalid(t)}
      valid={editor.valid}
    >
      {line !== '' && (
        <Typography variant="caption" color="text.secondary">
          {line}
        </Typography>
      )}
    </CheckedSpecField>
  );
}

// The structured editors and when a stored spec is readable by them.
const structuredEditors = new Map<
  string,
  Readonly<{ readable: (spec: string) => boolean; Editor: typeof HFFields }>
>([
  ['huggingface', { readable: (spec) => parseHFSpec(spec) !== null, Editor: HFFields }],
  ['files', { readable: (spec) => parseFilesSpec(spec) !== null, Editor: FilesFields }],
]);

// The row's editor mode: its type when a one-line or structured editor
// handles it (a structured one only for a blank or readable spec), else
// 'text'.
function editorMode(type: string, spec: string): string {
  if (checkedEditors.has(type)) return type;
  const structured = structuredEditors.get(type);
  if (structured && (spec.trim() === '' || structured.readable(spec))) return type;
  return 'text';
}

// Which editor a row gets: by its type, falling back to the plain text field
// for a pypi (or unknown) type and for a stored spec the structured editor
// cannot read (it stays editable as text). Decided once on mount, so typing
// in the fallback never swaps the editor under the cursor.
export function PrefillSpecFields(props: Props) {
  const { type, spec } = props;
  const [mode] = useState(() => editorMode(type, spec));
  const structured = structuredEditors.get(mode);
  if (structured) return <structured.Editor {...props} />;
  const checked = checkedEditors.get(mode);
  if (checked) return <CheckedEditorFields editor={checked} props={props} />;
  return (
    <Field
      id={`${props.idPrefix}-spec`}
      label={props.t.mirrorPrefillSpec}
      value={spec}
      onChange={(ev) => props.onChange(ev.target.value)}
      sx={{ flexGrow: 1 }}
    />
  );
}
