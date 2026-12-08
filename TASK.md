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
- [ ] Overall multi-instance deployment remains unsupported: browser sessions and SSE subscribers are process-local; no shared event/session store, graceful worker drain/restart test, nor end-to-end browser suite. Linux race verification pending CI. Windows race detector unavailable locally (CGO missing); Playwright package unavailable locally.
- [x] Current prototype README, PRD, SECURITY, STYLEGUIDE, TECHSTACK, SKILLS status docs written.

## M4 worker lifecycle — local partial, unpublished
- [x] M3 baseline acceptance reviewed against current code/tests: SQLite v4 attempt/audit/replay schema, lifecycle transitions and fencing, authenticated DLQ/attempt/audit routes, principal-scoped replay/idempotency, transactional capacity admission, original failure rows retained, restart and legacy migration tests present. The published M3 exact-head checks remain evidence; current local M4 suite rerun also passes.
- [x] Existing worker path now accepts bounded `GONOTIFY_WORKERS` (default 4, max 64); active/idle counters reflect workers; shutdown gate prevents claims and POST notification/replay requests; `/readyz` and `/healthz` return 503 during shutdown.
- [x] SIGINT/SIGTERM control path marks stopping, performs HTTP shutdown (SSE handlers get request cancellation), drains workers up to `GONOTIFY_SHUTDOWN_GRACE` (default 15s), cancels contexts after deadline, then closes DB after worker join. Job adapter execution remains context-deadline bounded; lease heartbeat is joined before fenced completion.
- [x] Adapter panic is contained at adapter execution boundary; sanitized panic type/outcome logged, attempt marked interrupted/uncertain and claim recovered, worker continues.
- [x] Focused shutdown/worker/in-app-attempt/SQLite subprocess tests pass. Full `go test -count=1 ./...`, `go vet ./...`, `go build ./...`, `go mod verify`, and `git diff --check` pass. Coverage measured 65.7%. Focused shutdown/SSE/worker/SQLite recovery tests passed; the earlier shutdown/worker/SQLite subset passed 10 repetitions. SMTP local-fixture timeout test and existing restart/process-recovery tests passed in targeted runs.
- [ ] M4 incomplete: add/verify shutdown timeout/SSE/subprocess cases, SMTP network cancellation/deadline behavior, repeated contention and process recovery; CI race, commit and push pending. Local Windows race unavailable (CGO disabled). Do not describe this partial slice as M4 complete.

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
