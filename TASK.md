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
- [ ] Test uses the real queue processing function in child test processes, not two complete HTTP servers; no process restart during the delayed job. Multi-instance deployment remains unsupported pending full-server lifecycle, worker shutdown/restart, SSE/session behavior, and Linux race verification. Race detector unavailable locally (CGO missing); no full Playwright suite.
- [x] Current prototype README, PRD, SECURITY, STYLEGUIDE, TECHSTACK, SKILLS status docs written.

## Not done / not verified
- [ ] Correct HTTP route/static JS wiring, secure request processing, durable capacity/backpressure.
- [ ] Tests: unit, integration, concurrency, race detector, fuzz, security regression, coverage.
- [ ] Production-grade persistent queue, state machine, retries, leases/fencing, DLQ, idempotency, audit.
- [ ] Full API/auth/session/CSRF/scopes/rate limiting/recipient authorization.
- [ ] In-app inbox, simulated adapter semantics, SMTP.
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
