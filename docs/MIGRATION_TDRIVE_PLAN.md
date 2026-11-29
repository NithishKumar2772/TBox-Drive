# TDrive source migration plan

## Current state

- Target repository: NithishKumar2772/TBox-Drive
- Working branch: migration/tdrive-foundation
- Base commit: 0249ff6ece62cbe9fd489dc2bcc0aea3fb1017cb
- Source archive: TDrive-master.zip (verified ZIP; 1,670 files; 68,996,265 uncompressed bytes)
- Source stack: Go 1.26.11, Wails v3.0.0-beta.22, Svelte 5, TypeScript
- Target stack: Go 1.26.0, Wails v2.15.0, React 18, TypeScript

## Migration policy

Do not copy the TDrive repository wholesale over TBox-Drive. The two projects have incompatible Wails major versions and frontend frameworks. Preserve the existing TBox-Drive TeraBox provider, OAuth flow, credential vault, SQLite state, React UI and Windows build. Port reusable backend concepts and platform-independent components in isolated modules, with explicit adapters at the boundary.

## Required work sequence

1. Import the source archive into this branch with full Git history excluded unless separately needed; preserve LICENSE and attribution notices.
2. Inventory TDrive packages and classify each as reusable, adaptable, provider-specific, platform-specific, or not applicable.
3. Compare transfer engine, queue persistence, retry/resume, multipart planning, file listing, virtual-drive, sync, media, crypto, and test coverage against TBox-Drive implementations.
4. Port only selected capabilities; do not import Telegram-specific provider code as TeraBox code.
5. Add focused unit/integration tests and keep CI green.
6. Verify Windows build and tests; add Linux/macOS CI coverage for portable modules where available.
7. Open a draft PR from this branch and report exact files, changes, tests, and remaining live-account/device validation.

## Acceptance criteria

- TBox-Drive existing behavior remains intact.
- No secrets, tokens, cookies, account data, generated binaries, caches, or private user data are committed.
- Provider limits and service restrictions are respected; no unlimited-transfer or limit-bypass claims.
- All imported code retains applicable license headers and notices.
- Build/test evidence is reported accurately.