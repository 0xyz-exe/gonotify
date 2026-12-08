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

## Not done / not verified
- [ ] Correct HTTP route/static JS wiring, secure request processing, durable capacity/backpressure.
- [ ] Tests: unit, integration, concurrency, race detector, fuzz, security regression, coverage.
- [ ] Full API/auth/session/CSRF/scopes/rate limiting/recipient authorization.
- [ ] M3 implementation remains local pending publication: SQLite v4 attempts/audit/replay keys; failed-state DLQ; bounded authenticated endpoints; idempotent linked replay through worker; cancellation and lease-expiry uncertainty handling. After in-app completion fencing fix, full checks passed (`go test -count=1 ./...`, `go vet ./...`, `go build ./...`, `go mod verify`, `git diff --check`); coverage 65.0% (`go test -count=1 -coverpkg=./... -coverprofile=coverage.out ./...`). Focused lifecycle/DLQ/replay tests passed. Local Windows race detector unavailable (CGO disabled); exact-head Linux race CI, commit and push remain pending. See `README.md` and `docs/architecture.md`.
- [ ] Preserve SMTP successful TLS/auth interoperability verification and GitHub Actions Node.js 20 deprecation warning as technical debt.
- [x] Durable retry milestone (local): versioned SQLite schema extension persists attempts, max attempts, due time, sanitized failure detail; worker schedules token-fenced transient retries, claims only due jobs, terminalizes permanent/exhausted failures. Legacy rows preserved; repeated migration is safe. Integration tests cover worker availability during backoff, due gating, restart persistence, success after retry, permanent failure, exhaustion, cancelled/stale token rejection. Local Windows/amd64 tests, vet, build, module verification and diff check passed; publication/CI pending.
- [ ] Full API/auth/session/CSRF/scopes/rate limiting/recipient authorization.
- [x] M2 published at `99d3d32d3f833c4ac91fee177fe0aaf66d458f02`; local full checks passed, coverage 65.3%, exact-head GitHub Actions run `47855700524` passed including Linux race. SMTP STARTTLS-success/auth interoperability remains unverified; CI Node.js 20 deprecation warnings for checkout@v4/setup-go@v5 remain technical debt. SMTP tested against loopback SMTP protocol fixture; no external email sent.
- [ ] SSE auth, IDs/replay, limits, slow-consumer tests, lifecycle leak checks.
- [ ] Dashboard requirements, accessibility, responsive/theme/user workflows.
- [ ] OpenAPI, architecture documentation, migration/retention policy.
- [ ] Docker/Compose, govulncheck, benchmarks, Playwright E2E.
- [x] Early-preview README, MIT LICENSE, local screenshot in README; full production documentation remains incomplete.
- [x] Local HTTP/UI smoke and browser screenshot of the actual loopback app; no full E2E suite or Docker startup test.
- [x] Public preview published to `0xyz-exe/gonotify` (`main`); initial commit `082632657ac2555ad03dabd7d7fb2effc51bb945`, README screenshot and repository metadata verified remotely; initial GitHub Actions run passed.
- [ ] Verify latest documentation commit and its exact-head Actions run after README, SECURITY, and TASK edits.

## Publication / release gate
Publish only the explicitly authorized early-development preview. Keep the repository description, screenshot caption, and README clear that this is a local prototype. Do not create a versioned release, deploy, or claim production/multi-instance support while material unchecked requirements remain.
