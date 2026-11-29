# TDrive source assessment and reuse matrix

This document records the inspection of the uploaded `TDrive-master.zip` archive against the current TBox-Drive migration branch. It is an engineering assessment, not a claim that TDrive code has already been imported.

## Source archive verification

- Archive: `TDrive-master.zip`
- ZIP integrity: passed (`ZipFile.testzip()` returned no corrupt member)
- ZIP entries: 1,834 including the top-level directory
- Source files extracted: 1,833 entries beneath `TDrive-master/`
- Go module: `TDrive`
- Go version: `1.26.11`
- Desktop runtime: `github.com/wailsapp/wails/v3 v3.0.0-beta.22`
- Frontend: Svelte 5 + TypeScript, with `@wailsio/runtime` v3 beta.22
- License: MIT, copyright Jeetraj (2026)
- Primary transport dependency: `github.com/gotd/td`
- Domain identity: Telegram-backed storage and synchronization

## Critical compatibility findings

TDrive is not a provider-neutral cloud drive implementation. Its central engine, sync and file services are built around Telegram peers, channels, messages, message IDs, Telegram flood waits and `gotd/td`. Those concepts cannot be treated as TeraBox operations.

The frontend/runtime also differs from the target. TDrive uses Wails 3 beta.22 and Svelte 5; TBox-Drive currently uses Wails 2.15 and React 18. Replacing the target's root module, app entry point, frontend or Wails bindings with TDrive versions would break the current target architecture.

TBox-Drive already has the correct high-level provider boundary: shared Go application and transfer services, a provider interface, an official TeraBox adapter, SQLite persistence and an OS credential vault. TDrive additions must fit behind these existing boundaries.

## Package reuse matrix

| TDrive area | Classification | Migration decision |
|---|---|---|
| `backend/tgclient` | Telegram transport | Do not port as a TeraBox provider. Keep provider-specific code out of TBox core. |
| `backend/core`, Telegram sync and projection | Telegram domain model | Do not copy directly. Extract only independently testable algorithms after reviewing their actual dependencies and semantics. |
| `backend/services/file` | Telegram message-backed file operations | Do not transplant wholesale. Compare retry, resume, multipart, cancellation and crash-recovery invariants to TBox transfer services; port only provider-neutral algorithms with new tests. |
| `backend/mount*` | Telegram-backed mount implementation | Reuse selected design concepts only. TBox needs a TeraBox-backed filesystem adapter and its existing WinFsp boundary. Review path safety, cache ownership, writeback, invalidation and cancellation separately. |
| `backend/media`, `backend/nativeplayer`, `backend/thumbnail`, `backend/galleryimage` | Media and preview | Candidate for selective port only after dependency audit. Remove Telegram-specific media resolution and route through TBox media/provider interfaces. |
| `backend/crypto` and encryption services | Encryption lifecycle | Do not copy formats or key handling without compatibility/security review. Preserve TBox's own encryption format and threat model. |
| `backend/photobackup` | Backup workflow | Candidate for adapting product-level workflow and ledger concepts; all remote I/O must use TBox provider operations and TeraBox limits. |
| `backend/updater` | Update mechanism | Compare with TBox release/update implementation; port only if a concrete gap is confirmed. |
| `frontend/src/ui/*` | Svelte UI | Do not copy directly into React. Reuse interaction patterns, design concepts and requirements as implementation references. |
| `frontend/src/ui/gallery` | Gallery UX and performance patterns | Candidate for React adaptation; preserve TBox API, accessibility and bounded rendering patterns. |
| CLI and daemon | TDrive runtime | Do not import as-is. Only port protocol-agnostic command/daemon concepts where TBox has a verified use case. |

## TBox-Drive capabilities confirmed from its own documentation

The inspected target branch already documents and implements foundations for:

- Official TeraBox Open Platform OAuth device authorization and rotating token refresh.
- TeraBox file listing, quota, download URL retrieval and multipart upload/finalization.
- Durable transfer tasks, part/session state, resume reconciliation and bounded retry.
- SQLite metadata plus operating-system credential-vault references.
- Windows Wails/React client and local-only self-hosted browser client.
- A Windows WinFsp virtual-drive prototype.

Target documentation explicitly leaves live approved-account acceptance tests, empty-file upload, some folder operations, production virtual-drive streaming/offline cache, full queue recovery UX, two-way sync and non-Windows clients as unfinished work. A passing compile/CI run is not proof of live TeraBox acceptance.

## Recommended migration phases

### Phase 1 — Establish baseline
1. Preserve the TBox-Drive provider interface, OAuth, token vault, transfer persistence and React/Wails v2 runtime.
2. Run and record current target Go, frontend and Windows CI status before code changes.
3. Inventory actual source/target files and dependencies for each candidate package.

### Phase 2 — Port platform-neutral capabilities
1. Select isolated utilities only where they solve a documented TBox gap.
2. Adapt media and thumbnail code behind TBox's provider-neutral read interfaces.
3. Adapt gallery/photo-backup workflow patterns to the TBox account model.
4. Keep all provider requests in the official TeraBox adapter.

### Phase 3 — Harden transfers and virtual drive
1. Compare TDrive crash recovery, retry budgets, cancellation and partial-write handling with TBox transfer implementation.
2. Add only proven missing invariants, with fault-injection tests.
3. Complete TeraBox live-account tests using an approved application.
4. Continue WinFsp writeback, cache consistency, eviction, offline pinning and conflict handling as separate milestones.

### Phase 4 — Cross-platform roadmap
1. Separate portable application logic from Windows-only WinFsp and Wails integration.
2. Add macOS and Linux provider/core test targets before native file-provider integrations.
3. Build mobile/TV clients against stable shared APIs; do not claim availability until device packages and acceptance checks exist.

## Required checks before a migration PR is marked ready

- Go unit tests and race-sensitive tests for every changed package.
- `go vet` and `go build` on supported CI toolchains.
- Frontend typecheck, lint, tests and production build.
- Windows desktop and virtual-drive CI tests.
- Linux/macOS compile/test coverage for portable packages.
- License and attribution review for every imported source file.
- Secret scan: no OAuth credentials, tokens, cookies, private account data or logs.
- Review PR diff for Telegram imports and Telegram concepts leaking into provider-neutral TBox core.
- Live TeraBox tests explicitly labelled as not run until approved credentials and test account are configured.

## Source attribution

The uploaded source archive is MIT-licensed. Any substantial copied or adapted portion must retain the applicable MIT copyright and permission notice. The source license does not replace review of third-party dependency licences.

## Current status

- Source archive integrity and package structure: inspected (1,834 ZIP entries including archive root; no corrupt member).
- Source/target architecture comparison: completed.
- Reuse matrix and phased migration plan: recorded.
- Portable path validation adapted from TDrive `backend/mountpath/path.go` into the TBox virtual-drive path boundary. It normalizes Unicode to NFC and rejects traversal, malformed separators, Windows-reserved names, control/bidi characters, invalid UTF-8, non-portable characters and oversized paths.
- Generic weighted TTL LRU and cancellable keyed coalescer adapted from TDrive `backend/mountcache` into `internal/core/cache`.
- Bounded TeraBox virtual-drive directory snapshot cache: 128 folders, 32 MiB estimated metadata, 5-second TTL, defensive copies, up to eight distinct in-flight loads, duplicate request sharing, independent waiter cancellation and mutation-safe invalidation.
- Bounded virtual-drive file hydration: duplicate file revisions share one download, at most four distinct downloads, completed disk cache is checked before provider access, and size-mismatched local files are preserved.
- Each Windows mount has a cancellable context; unmount shuts down active directory and file hydration coalescers.
- Generic persistent `DiskCache` adapted from TDrive `backend/thumbnail/cache.go` into `internal/core/cache`. It provides bounded LRU bytes and entry count, sharded SHA-256 keys, private file/directory permissions, startup recovery, legacy flat-key compatibility, bounded reads and concurrent-write reservations.
- New provider-neutral thumbnail generation in `internal/core/media`: JPEG, PNG and GIF source support; input capped at 30 MiB, dimensions capped at 16 million pixels, PNG output capped at 512 px maximum edge and 4 MiB, persistent cache and duplicate-request coalescing.
- Desktop and self-hosted Web clients now provide on-demand image previews for JPG/JPEG, PNG and GIF files. The backend resolves each requested path inside the configured TeraBox application folder and verifies the current file before downloading. The Web route uses the existing loopback/same-origin local session protections. Thumbnail caches are separate per process under the OS cache directory and use restrictive file permissions.
- Focused tests cover path safety, memory/disk cache bounds and recovery, private permissions, concurrent disk writes, directory-load coalescing/invalidation, shared file hydration, mount shutdown, unsynced local-file preservation, thumbnail size/pixel limits, cache keys, duplicate preview loads, TeraBox path lookup and Web thumbnail route session/path-scope checks.
- TDrive MIT attribution for adapted path validation, LRU, coalescer and disk-cache components is recorded in `THIRD_PARTY_NOTICES.md`. The thumbnail generator and TeraBox integration are new TBox-Drive code.
- Latest fully successful validation: [GitHub Actions run 46254990349](https://github.com/NithishKumar2772/TBox-Drive/actions/runs/46254990349). Go tests, `govulncheck`, `go vet`, Go build, frontend install/audit/build, Windows desktop/Web build, WinFsp tests and desktop application tests all passed.
- Windows x64 CI artifact: `TBoxDrive-windows-amd64`, 17,122,411 bytes, SHA-256 `f8c20a06521a123741ed2f6e5fef64d160c791aab9d534f620af5917bff1408e`. This is a temporary Actions artifact, not a signed or published release.
- Full TDrive archive/files imported into the target repository: not done.
- Live TeraBox account acceptance: not performed.
