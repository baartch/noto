# Web Profile Files Implementation Plan

> **For agentic workers:** Use the executing-plans skill to implement this plan task-by-task. Steps use checkboxes for tracking.

**Goal:** Let users list, import, index, replace, and delete the active profile's files from a fourth sidebar tab.

**Architecture:** Extend the existing profile-scoped reference service so it owns safe filesystem mutations, catalog cleanup, and asynchronous scans; expose it through the current chat session and web runtime. Add a same-origin files API and a Files tab that refreshes indexing status while work is running.

**Tech Stack:** Go, SQLite, existing reference indexer, vanilla JavaScript, Tailwind, Bun, Playwright.

**Spec:** Approved chat design on 2026-11-29: list profile files including subdirectories and unsupported files; upload `.txt`, `.md`, `.pdf`; ask before replacement; show a spinner during indexing; delete source and indexed content.

## Global Constraints

- Reuse the existing reference indexer and 16 MiB source size limit; add no dependencies.
- Never follow symlinks or permit filesystem traversal; preserve unrelated profile data.
- Indexing is model-backed and may fail; show a failure state without discarding the uploaded file.
- Keep profile switches, runtime closure, chat preparation, and concurrent file mutations safe.
- Rebuild embedded web assets; run `make fmt lint test`.

## Review Focus

- Profile changes during upload or indexing must not write into the new profile or use a closed runtime.
- Traversal paths, symlinks, nested paths, and malicious filenames must never escape the profile root.
- Replacement must require confirmation even when a concurrent upload creates the same name.
- Deletion during indexing must not leave a recreated catalog record or stale selected attachment.
- Upload failure, unavailable model, invalid PDF, and excessive file size must produce visible errors and preserve existing files.

### Task 1: Profile file operations

**Files:** Modify `internal/reference/service.go`, `internal/reference/scan.go`, `internal/chat/session.go`; create `internal/reference/files.go`, `internal/reference/files_test.go`.

**Interfaces:** Add `reference.FileInfo` with `Path` and `Status` fields, and methods `(*reference.Service).ListFiles(context.Context) ([]reference.FileInfo, error)`, `ImportFile(context.Context, string, io.Reader, bool) error`, and `DeleteFile(context.Context, string) error`. Add a typed existing-file error. Expose these operations plus `Scan` through `chat.Session` using a narrow optional interface for web consumers.

- [x] Write tests for nested regular files, unsupported files, pending/ready/failed catalog states, and removal of a file, its catalog row, and any cached attachment.
- [x] Write tests for traversal, symlink paths, size limits, failed uploads, duplicate names without overwrite, and explicit replacement; assert original contents survive failures.
- [x] Write tests for concurrent scan/delete and scan/replace ensuring no stale catalog row or attachment survives.
- [x] Run `go test ./internal/reference ./internal/chat`; confirm the new tests fail because the operations do not exist.
- [x] Implement root-confined enumeration and mutations with safe temporary writes, explicit no-overwrite handling, and synchronization with `scanMu` and `Prepare`; use catalog statuses and never expose source contents or provider error bodies.
- [x] Run `go test ./internal/reference ./internal/chat`; expect PASS.

### Task 2: Web files API and indexing lifecycle

**Files:** Modify `internal/web/server.go`, `internal/web/service.go`, `internal/web/dto.go`; create `internal/web/files.go`, `internal/web/files_test.go`.

**Interfaces:** Add `GET /api/files?profile=<slug>` returning `{ "items": [{ "path": "...", "status": "ready|indexing|failed|unsupported|unindexed" }] }`; add `POST /api/files` with a multipart `file`, `profile`, and `replace` flag; add `DELETE /api/files` with JSON `profile` and `path`. Return 409 for existing files unless `replace` is true or for a stale profile; retain existing same-origin checks.

- [x] Write API tests for listing, upload, duplicate conflict, confirmed replacement, deletion, unsupported extension, invalid or oversized body, stale profile, host/origin checks, and unavailable reference service.
- [x] Write tests using a blocking fake indexer to show `indexing` immediately after upload, then `ready` or `failed`; verify switching profile and shutdown cannot close a runtime while its indexing operation uses it.
- [x] Run `go test ./internal/web`; confirm new tests fail for missing endpoints.
- [x] Implement profile-validated operations with runtime read leases; start indexing after a successful import and track queued/running file paths until the scan returns. Ensure scans use service-owned cancellation, never an HTTP request context, and cannot publish status to a different profile.
- [x] Map indexing failures to safe visible statuses, enforce upload limits and one-file multipart requests, and return explicit errors without exposing filesystem paths or provider responses.
- [x] Run `go test ./internal/web`; expect PASS.

### Task 3: Sidebar and browser behavior

**Files:** Modify `internal/web/ui/index.html`, `internal/web/ui/app.js`, `internal/web/ui/app.test.js`, `internal/web/ui/browser/web.spec.js`, `internal/web/ui/browser/fixture-server.js`, generated files in `internal/web/static/`.

**Interfaces:** Reuse the Task 2 API; keep the selected tab accessible with the existing tablist keyboard and ARIA conventions. File paths are text, never HTML.

- [ ] Add UI tests for tab selection, nested and unsupported files, empty list, file picker, spinner, successful/failed indexing, deletion, and replacement cancel/confirm.
- [ ] Add tests for a delayed list response after profile change and an upload conflict caused by a concurrent creation; stale results must not appear and replacement still requires confirmation.
- [ ] Run `bun run test` from `internal/web/ui`; confirm the new tests fail.
- [ ] Implement the Files tab and browser file picker, per-file trash action, replacement confirmation, status/error display, and polling only while indexing; refresh profile-scoped state when switching profiles.
- [ ] Run `bun run test` and `bun run build` from `internal/web/ui`; expect PASS and regenerated assets.
- [ ] Run `bun run test:browser` from `internal/web/ui`; expect PASS or document environment limitations.

### Task 4: Final verification

**Files:** All changed files.

- [ ] Run `make fmt lint test`; expect all commands to succeed.
- [ ] Review `git diff` and confirm generated assets are included and no unrelated changes or dependencies were introduced.
