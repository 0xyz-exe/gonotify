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

## Not done / not verified
- [ ] Correct HTTP route/static JS wiring, secure request processing, durable capacity/backpressure.
- [ ] Tests: unit, integration, concurrency, race detector, fuzz, security regression, coverage.
- [ ] Production-grade persistent queue, lifecycle, DLQ, idempotency, audit.
- [x] Durable retry milestone (local): versioned SQLite schema extension persists attempts, max attempts, due time, sanitized failure detail; worker schedules token-fenced transient retries, claims only due jobs, terminalizes permanent/exhausted failures. Legacy rows preserved; repeated migration is safe. Integration tests cover worker availability during backoff, due gating, restart persistence, success after retry, permanent failure, exhaustion, cancelled/stale token rejection. Local Windows/amd64 tests, vet, build, module verification and diff check passed; publication/CI pending.
- [ ] Full API/auth/session/CSRF/scopes/rate limiting/recipient authorization.
- [ ] M2 implementation (local, uncommitted): SQLite `user_version=3` adds durable inbox and idempotency tables; existing records preserved by migration tests. In-app worker commit transaction couples inbox insertion with token-fenced delivered state; authenticated inbox list/get/read isolates recipient principals. `GONOTIFY_PRINCIPALS_JSON` config maps recipient bearer tokens; API key is administrator. Persistent `Idempotency-Key` (1–128 ASCII alphanumeric/dot/underscore/hyphen) is scoped by principal and SHA-256 fingerprint of validated fields; duplicate requests return prior record without using another capacity slot. Simulated adapter supports deterministic result sequence and actual context deadline. SMTP disabled unless `GONOTIFY_SMTP_ENABLED=true`; explicit `disabled`, `starttls-required`, `implicit` modes, optional auth under TLS, sanitized permanent/temporary failures, timeout, local SMTP fixture. Focused restart, migration, concurrent capacity/idempotency, worker retry/permanent/exhaustion, recipient isolation, timeout and SMTP loopback/TLS refusal tests pass. Final local full checks pass; coverage is 65.3% (same repository-wide method as baseline). Local Windows race detector unavailable (CGO disabled); exact-head CI, commit and push remain pending. SMTP was verified against a loopback SMTP protocol fixture, not Mailpit; STARTTLS-success/auth interoperability and real external email delivery remain unverified.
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
