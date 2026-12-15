# Storage Catalog: Versions, Variants, Shared Packages and GitHub Releases — Design

Status: draft for approval. Branch `feat/storage-package-versions`. One pull request, built in
phases (the user's decision: "mehrere Phasen aber ein PR").

Canonical context: `docs/architecture/cross-cutting/storage-servers.md` (cited as SS§n),
`docs/architecture/cross-cutting/storage-mirror.md`, ADR-131..ADR-139 and ADR-150 (the latest
ADR on `main` when this was written).

## 1. Intent and why

Operators keep several builds of a model server and several releases or quantizations of a model
side by side, for example llama.cpp `b13334` and `b13335`, each once for CUDA 12.4, Vulkan and
ROCm, or a Qwen-VL model as BF16 and as Q8_0. Today:

- a binary has a `version`, but a backend variant can only be smuggled into the version string
  (the upload dialog turns `llama-b6100-bin-ubuntu-x64.zip` into version `b6100-bin-ubuntu-x64`);
- a model has **no** version at all (`400 storage.version_not_allowed`), and its AI-server path
  `<install_models_dir>/<category>/<name>/` has no room for a second one;
- new llama.cpp builds (several per day) have to be downloaded by hand and uploaded;
- files that several packages need are stored once per package, on the storage server and on
  every AI server (an `mmproj-BF16.gguf` used by both the BF16 and the Q8_0 package; the
  `cudart-llama-bin-win-cuda-12.4-x64.zip` that is byte-identical in every llama.cpp build).

The feature makes version and variant first-class, lets a storage server fetch GitHub releases
the way it imports from Hugging Face (manually, with a notice, or automatically with retention),
and stores identical bytes once: implicitly by content everywhere it is safe, and explicitly as
**shared packages** the operator sees and manages.

## 2. Goals

1. **Version and variant on every package.**
   - Binary: `name`, `version` (required, as today), `variant` (optional, e.g. `cuda-12.4`,
     `vulkan`, `rocm-10.0`, `cpu`), `platform` (os-arch, e.g. `windows-x64`, `linux-x64`).
   - Model: `category`, `name`, `version` (now optional, free text; a Hugging Face import
     pre-fills the resolved commit, shortened), `variant` (optional, e.g. a quantization `Q8_0`).
   - Several versions and variants of one name coexist on the storage server **and** on an AI
     server.
2. **Shared packages** (user's decision: explicit, visible, managed).
   - A shared package is its own catalog entry (`kind` stays binary or model, plus a `shared`
     marker) with name, version, variant and platform like any other, for example
     "CUDA runtime 12.4 (windows-x64)" or "mmproj Qwen3-VL-8B".
   - A normal package lists the shared packages it depends on. A shared package is not tied to
     one name or version: llama.cpp `b13334` and `b13335` can both depend on the same CUDA runtime.
   - Copying a package to an AI server also installs its shared packages there unless already
     installed; each shared package is installed once per AI server.
3. **Compare and extract.** The operator selects two or more packages of the same kind; the portal
   lists the files they have in common (same SHA-256); one action moves those files into a new or
   existing shared package and makes the originals depend on it.
4. **Check on new packages.** When an upload, Hugging Face import or GitHub download becomes
   `ready`, the gateway checks its files against the files of existing shared packages and offers
   to drop the duplicates and depend on the shared package instead.
5. **Implicit content deduplication** (user's decision: automatic, as recommended).
   - **Storage server, always on:** identical files (same SHA-256) are stored once.
   - **AI server, selectable** (user's decision: "A oder B einstellbar"):
     - **Mode A (hardlinks):** installed files are hard links into an agent-owned content store
       on the same volume, so identical files of any installed packages exist once.
     - **Mode B (off):** each installed package holds its own files; only shared packages save
       space on the AI server.
   - In both modes shared **binary** packages are never copied into the dependent package's
     directory: the agent puts the shared package's library directories on `PATH` (Windows) or
     `LD_LIBRARY_PATH` (Linux) of the process it starts. A shared **model** file stays in the
     shared package's directory and the portal shows its path (for example for `--mmproj`).
6. **GitHub release source.**
   - Per storage server, any number of sources, each a GitHub repository `owner/repo`.
   - Manual download: list releases (including pre-releases; llama.cpp marks every build as one,
     so "latest release" is useless), pick a release, tick assets. Each asset becomes a binary
     package, or a shared package (a `cudart-*` asset is offered as one). Name, version, variant
     and platform are pre-filled from the asset name (a llama.cpp parser for
     `llama-<build>-bin-<os>-<variant>-<arch>.<zip|tar.gz>` and `cudart-llama-bin-<os>-<variant>-<arch>.zip`;
     anything else: version = tag, the rest typed by the operator).
   - Every download is verified against GitHub's per-asset `digest` (`sha256:...`). All current
     llama.cpp assets carry one (checked on 2026-12-15).
   - Per source a **mode**: `manual`, `notify` (the portal shows "llama.cpp b13340 available"
     with a download action) or `auto` (new builds of the tracked assets are fetched as normal
     jobs).
   - Per source a **check interval** (user: "Prüfungsintervall einstellbar"), default 6 h.
7. **Retention for `auto`.**
   - The operator sets how many versions stay, counted **per (source, name, variant, platform)**,
     so a new Vulkan build never pushes out a CUDA build.
   - Never removed: a package installed on any AI server (per the installed-packages inventory,
     SS§19, installed counts as used, running or not), a package the operator marked "exclude from
     clean-up", and every shared package a kept package depends on.
   - A shared package is removed only when no remaining package depends on it, it is not
     installed anywhere and not excluded.
   - Every automatic download and every removal appears in the job history with its reason.

## 3. Non-goals

- GitHub Enterprise hosts, GitLab or other forges; GitHub Actions artifacts; source archives.
- Building binaries from source.
- Automatic wiring of installed packages into runtime specs (still out of scope, SS intro): the
  portal keeps showing absolute paths to paste.
- Retention for anything but `auto` GitHub sources (uploads and HF imports are never cleaned up
  automatically).
- Hardlink deduplication inside WSL install targets (SS§20.4) and for install packages that run
  an install script (SS§20): see constraint C4.
- Copy-on-write clones (btrfs/XFS/ReFS/APFS only; not on the common ext4/NTFS).
- Validating that a binary really is the backend its variant claims (the variant is a label;
  `device_backend` on runtime specs keeps its existing meaning).

## 4. Anti-goals (failure even if everything else works)

- Any regression of the SS intro guarantees: nothing lands on an AI server except an authorized
  operator's catalogued package, in its own install directories, hash-verified before it becomes
  visible.
- The gateway alone being able to turn hardlink mode on, or to make the agent link to a file it
  did not itself verify and record.
- A write through one installed package changing another package's bytes unnoticed.
- An install script ever running on a hard-linked file.
- A runtime start using a shared library whose hashes were not re-verified like the binary's own
  files (ADR-137 extends to dependencies).
- An existing installed path (and so an existing runtime spec) moving or breaking because of the
  migration.
- Automatic retention deleting something that is installed, excluded, or still needed as a shared
  dependency.
- A GitHub asset without a verifiable SHA-256 entering the catalog.

## 5. Constraints

- **C1 Paths never nest, legacy paths stay.** Existing packages keep their keys and paths. New
  final paths add one segment per set field:
  binary `<install_binaries_dir>/<name>/<version>/` (no variant, as today) or
  `<name>/<version>/<variant>/`; model `<install_models_dir>/<category>/<name>/` (no version,
  as today), `<category>/<name>/<version>/` or `<category>/<name>/<version>/<variant>/`. A model
  variant requires a version. Because a set field adds a segment below an unset one, an install
  whose final path lies inside, or would contain, another recorded package's directory is refused
  (`install.target_nested`, new code); the same rule applies to the storage server's layout
  (SS§7). Shared packages install below `<install_dir>/.shared/` with the same segment rules.
  The model-owns-its-directory rule (SS§7) becomes "owns its final directory".
- **C2 Keys.** Binary: `(name, version, variant, platform)`. Model: `(category, name, version,
  variant)`. Empty string means unset; existing rows migrate with `''`. The
  `storage.version_not_allowed` refusal goes away; a model variant without a version is
  `400 storage.variant_requires_version`. All segments pass `pkgfmt.ValidSegment`.
- **C3 Platform.** A binary's `platform` is filled from its descriptor (SS§20), from the GitHub
  asset name, or typed in the upload dialog; `''` means unknown (legacy). Copying a binary whose
  platform is known to an AI server reporting a different os-arch is refused
  (`copy.platform_mismatch`); unknown stays allowed as today.
- **C4 Hardlink mode is a local opt-in.** Mode A is the agent-local setting
  `install_dedup_hardlinks` (file or environment only; nothing the gateway sends can set it,
  ADR-024), default off (mode B). It never applies to: install packages whose descriptor names a
  script (their final tree is written by the script), WSL targets, and files on a volume other
  than the content store's (then the file is copied). The ledger's alias rules (SS§18:
  recorded canonical path, `os.SameFile`, real directories, refused folded aliases) stay; what
  changes is that a recorded file may have more than one link **if and only if** every link is a
  recorded path of a ledger record or the store entry itself. The store is
  `<install_dir>/.blobs/sha256/<aa>/<hash>-<mode>`: the file mode (executable or not) is part of
  the entry, so an executable and a non-executable copy of the same bytes never share an inode.
  Removing a package unlinks; it never truncates or writes. Files in the store are read-only.
- **C5 Re-verification covers dependencies.** Before every start of an installed binary, the
  whole package **and** each shared package it depends on are re-hashed against the ledger (as
  ADR-137 does for the package today). A missing or mismatching dependency refuses the start
  (`runtime.dependency_mismatch`, new code).
- **C6 Library path injection** happens only for shared packages the ledger records as
  dependencies of the started package, prepends the recorded library directories (default: the
  shared package's root; a descriptor field `library_dirs` may list relative sub-directories) to
  `PATH` (Windows) or `LD_LIBRARY_PATH` (Linux), and never adds a directory outside the install
  directories.
- **C7 Storage-side content store.** On the storage server each storage directory gets
  `.blobs/sha256/...`; package paths of SS§7 become hard links into it (same volume, the agent
  already owns these directories through an `os.Root`). Different volumes for binaries and models
  mean one store per volume. The agent still never creates symlinks.
- **C8 Binaries stay one archive** on the storage server and on the wire (SS intro: "binaries as
  one archive"). Implicit storage-side dedup therefore works on whole archives (the identical
  `cudart` zip of every build); extracting files that sit *inside* archives into a shared package
  repacks the originals (constraint C9). On an AI server in mode A, dedup works per extracted
  file, so identical DLLs inside different builds share an inode there automatically.
- **C9 Extraction keeps installed copies valid.** Moving files out of a package into a shared
  package changes the package's content. Installed copies on AI servers were verified against the
  old content and their ledger records are self-contained, so they keep working and verifying; the
  portal shows them as "installed from an earlier content of this package". A repacked archive
  records both its new SHA-256 and the original upstream digest.
- **C10 Outbound policy for GitHub.** https only, TLS 1.2+, no proxy, the API host `api.github.com`
  plus the redirect hosts GitHub uses for release assets (`github.com`,
  `release-assets.githubusercontent.com`, `objects.githubusercontent.com`), at most 5 redirects,
  anything else refused (`github.host_not_allowed`). An optional token is read on the storage
  server from the environment variable named by `storage_github_token_env` (like the HF token,
  SS§11: it never reaches the gateway). Unauthenticated use is allowed (60 API requests per hour);
  rate-limit answers back off until the reset time and surface as a source state, not as a failed
  job.
- **C11 Desired-state, not commands** (ADR-133). Listings, downloads, repacks and deletes are
  entries of the existing per-agent transfer document with reports upward. The **gateway**
  schedules checks per source interval and decides auto downloads and retention; the agent only
  executes.
- **C12 Feature negotiation.** Each agent-side capability ships behind its own feature flag
  (Agent runtime §7): version/variant paths, shared packages, the storage content store, GitHub
  source, hardlink mode. An older agent is delivered nothing it does not declare; the portal hides
  what a server cannot do.
- **C13 Storage module.** Everything sits under the existing storage module switch (SS§25); no new
  switch. The mirror module is unaffected.
- **C14 Rights.** Same gates as the existing catalog routes (SS§2): managing sources, modes,
  retention, exclusions, extraction and shared packages needs the storage-manage right on that
  storage server; installing shared packages follows the copy rights of the dependent package.

## 6. Approaches

| Question | Chosen | Considered |
|---|---|---|
| Implicit dedup on AI servers | **Selectable per AI server**: hardlinks into an agent-owned store (A) or off (B), local opt-in (user's decision) | Only A (changes a security rule on every server); only B (deviates from "automatic on AI servers too"); copy-on-write clones (filesystem-specific) |
| Shared files | **Explicit shared packages with dependencies**, plus compare-and-extract and check-on-new (user's decision) | Purely implicit content dedup with no visible concept (simpler, but no control and no "CUDA runtime" entry) |
| Shared binaries at runtime | **`PATH` / `LD_LIBRARY_PATH` injection** for recorded dependencies (user's decision) | Hard links into the application directory (same-volume only, and in mode B not available) |
| GitHub update behaviour | **Per source: manual, notify or auto**, interval configurable, retention per (source, name, variant, platform) with in-use and exclusion protection (user's decision) | Manual only; a global setting per storage server |
| Model version meaning | **Free text, pre-filled with the HF commit** (user's decision) | Strictly the HF commit; model generations as versions |
| Binary unit | **One archive, as today**; extraction repacks | Storing binaries unpacked on the storage server (reverses an ADR, doubles work on the wire) |

## 7. Phases (one pull request)

1. **Version, variant, platform.** Schema migration (keys of C2, `variant`, model `version`
   optional), API/DTOs, storage-server layout and AI-server final paths (C1), nesting refusal,
   upload dialog and HF import fields (HF pre-fills the short commit), copy platform check (C3),
   catalog view grouped by name → version → variant.
2. **Storage-side content store** (C7): ingest writes into `.blobs/` and links the package path;
   delete unlinks and garbage-collects unreferenced blobs; migration of existing packages on the
   storage agent at start (link identical files, idempotent, crash-safe).
3. **Shared packages.** Shared marker and dependency list in the catalog; creating a shared
   package (upload, import, GitHub); copy jobs install missing dependencies first; ledger records
   dependencies; delete rules (a shared package with dependants is `409 storage.package_in_use`
   on the storage server; on an AI server it is removed with its last installed dependant);
   library-path injection (C6) and dependency re-verification (C5); portal shows shared model file
   paths.
4. **Compare, extract, check on new.** Ingest reports per-entry SHA-256 for archives; compare view;
   extract job (models: re-link blobs; binaries: repack, C8/C9); check-on-new offer after `ready`.
5. **GitHub source, manual.** Source configuration per storage server, release listing (agent),
   asset picker with parsers, verified download jobs, shared-package creation from `cudart` assets,
   outbound policy (C10).
6. **Notify, auto, retention.** Gateway scheduler per source interval, notices in the portal, auto
   downloads, retention with exclusions, in-use and dependency protection, job-history reasons.
7. **AI-side hardlink mode** (C4): content store per install volume, linking on install, ledger
   link-count rule, unlink-only removal, migration of already installed packages when the opt-in is
   switched on (optional re-link pass, off by default).

Each phase lands as its own commit series with tests; docs (SS chapters, data model, API surface,
config reference, error codes, ADRs from ADR-151 on) are updated in the phase that changes them.

## 8. Left to the builder

- Table and column names, the shape of the dependency relation, job kinds and their DTOs.
- The exact portal layout of the grouped catalog, the compare view and the source settings.
- The llama.cpp asset parser's handling of unusual names (`android`, `xcframework`, `ui`), which
  are offered with empty variant/platform for the operator to fill.
- How the scheduler spreads source checks over time.
- Whether the storage-side migration of existing packages into the content store runs in one pass
  or incrementally.
