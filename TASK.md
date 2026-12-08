# GoNotify delivery checklist

## Current verified slice
- [x] Go 1.27.4 toolchain obtained from official archive; SHA-256 matched official release metadata.
- [x] Minimal Go server compiles, `go test ./...`, `go vet ./...`, `go build ./...`, and `go mod verify` pass on Windows/amd64.
- [x] DB-backed atomic claim and bounded intake: capacity gate + insert use one SQL statement; no in-memory queue dependency. Claim uses short transaction, lease expiry, unique per-claim token for fenced completion.
- [x] Restart/recovery tests: file-backed DB close/reopen, expired processing lease reclaimed; queue saturation returns 503 without persisting rejected record; stale completion token rejected.
- [x] SSE browser session: short-lived HttpOnly/SameSite=Strict cookie created after API-key auth; SSE uses cookie, no key in URL/storage. Unit coverage added.
- [x] Go unit tests, vet, build, module verification passed on Windows/amd64; repeat runs passed. Live browser login, cookie-backed SSE, create request, delivered status and visible events verified.
- [x] Two independent Go test subprocesses sharing one file-backed SQLite DB: all 40 seeded jobs uniquely claimed; two-process queue-capacity race accepted exactly 5 and rejected 15. Both scenarios passed 5 repeated runs on Windows/amd64.
- [x] Production claim processor now bounds adapter work by context timeout, renews the lease at one-third lease intervals, cancels work if renewal fails, and fences completion by claim token. Delayed processing + independent recovery subprocess test passed 3 repetitions on Windows/amd64.
- [x] Full-server subprocess integration: two HTTP servers share one file-backed SQLite DB; second server leaves a valid lease untouched; killing the owner lets the peer recover and deliver exactly once. Focused test passed 5 repetitions on Windows/amd64.
- [ ] Overall multi-instance deployment remains unsupported: browser sessions and SSE subscribers are process-local; no shared event/session store, graceful worker drain/restart test, nor end-to-end browser suite. Exact-head Linux race CI passed for published M4 SHA; Windows race detector unavailable locally (CGO missing).
- [x] Current prototype README, PRD, SECURITY, STYLEGUIDE, TECHSTACK, SKILLS status docs written.

## M4 worker lifecycle — published implementation; overall product still incomplete
- [x] M3 baseline reviewed against implementation and test evidence: SQLite v4 attempts/audit/replay, lifecycle fencing, authenticated DLQ/attempt/audit routes, principal-scoped replay/idempotency, capacity admission, preserved original failure history, restart and migration coverage. Published M3 exact-head CI was green.
- [x] Bounded workers via `GONOTIFY_WORKERS` (default 4, range 1..64); runtime active/idle counts; claim and intake shutdown fencing; readiness returns 503 while stopping.
- [x] SIGINT/SIGTERM shutdown: stop claims, bounded HTTP/SSE close, drain jobs up to `GONOTIFY_SHUTDOWN_GRACE` (default 15s), cancel contexts, join workers, then close DB. Adapter panic recovery marks delivery uncertain, preserves attempt history, recovers claim.
- [x] Focused shutdown/SSE/worker/SQLite recovery tests passed; shutdown/worker/SQLite subset passed 10 repetitions. SMTP local fixture timeout and existing process/restart recovery tests passed.
- [x] Windows/amd64 final checks passed after final code changes: `go test -count=1 ./...`, `go vet ./...`, `go build ./...`, `go mod verify`, `git diff --check`; coverage 65.4% on final committed code.
- [x] Commit `3e941fd388a7af8edf3bb350a0a56af936359ce3` pushed to `main`; exact-head Actions run `47962034221` passed, including `go test -race -count=1 ./...`: https://github.com/0xyz-exe/gonotify/actions/runs/47962034221
- [ ] Product DoD remains incomplete: shutdown process-level signal/grace timing test, full SMTP cancellation/interoperability, Linux race beyond current single CI run, security hardening, durable SSE replay, complete dashboard, Docker, cross-browser/accessibility tests and 80% coverage target. Keep loopback-only; no release.

## Remaining product gaps (not blockers for the published prototype)
- [ ] Full API security lifecycle: login throttling, API rate limits, CSRF/origin validation, session revocation and credential rotation need review/implementation.
- [ ] Durable SSE event replay, slow-consumer limits and broader lifecycle leak coverage.
- [ ] Separate management pages (details, queue, worker monitor, retry history, DLQ/replay, inbox, event-stream, settings) are not present in the embedded UI. Do not create fictional screenshots; only the actual dashboard screenshot is currently published. Mobile screenshot inventory and functional-page screenshots remain unmet.
- [ ] Docker/Compose, OpenAPI, migration/retention guide, govulncheck, benchmark and automated Playwright E2E.
- [ ] Shutdown signal/grace timeout process-level integration test; successful SMTP provider STARTTLS/auth interoperability. SMTP fixture tests do not validate a real provider. Adapter goroutines must cooperate with context cancellation.
- [ ] Statement coverage is 65.4%, below the 80% target. Windows race detection unavailable locally; exact-head Linux race CI passed.
- [ ] GitHub Actions `actions/checkout@v4` and `actions/setup-go@v5` emit Node.js 20 deprecation warnings.
- [x] Actual desktop dashboard screenshot, complete prototype README, MIT license and repository metadata are published. Screenshot is a real authenticated local application state populated with synthetic data; mobile view was inspected but is not an authenticated artifact.
- [x] Latest docs commit `5c3b0997fcb473244ca03db637301aac08a528e1`; exact-head Actions run `47965203582` passed all Go checks including Linux race. Remote `main` matches local HEAD; README and `docs/screenshots/dashboard-full.png` resolve on GitHub.
- [x] Repository is public, default branch `main`, MIT license. Description and 20 topics are configured.
- [x] Latest documentation/source commit `5c3b0997fcb473244ca03db637301aac08a528e1` has exact-head Go checks and Linux race CI pass (`47965203582`). README and desktop dashboard image are remotely readable; repository metadata queried successfully.

## Publication / release gate
Publish only the explicitly authorized early-development preview. Keep the repository description, screenshot caption, and README clear that this is a local prototype. Do not create a versioned release, deploy, or claim production/multi-instance support while material unchecked requirements remain.
