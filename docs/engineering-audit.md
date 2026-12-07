# Engineering audit

Updated: 2026-12-07. Scope: local notification engine only; no GoWatch monitoring, public deployment, release, or visibility change.

## Baseline evidence

- M2 published commit `99d3d32d3f833c4ac91fee177fe0aaf66d458f02`; exact-head GitHub Actions run `47855700524` passed, including Linux race detection. M3 remains local and uncommitted.
- M3 local verification: `go test -count=1 ./...`, `go vet ./...`, `go build ./...`, `go mod verify`, `git diff --check` passed; statement coverage 64.0%. Exact-head M3 CI has not run.
- SMTP STARTTLS/auth success remains unverified; only loopback protocol fixture tested. GitHub Actions warned `actions/checkout@v4` and `actions/setup-go@v5` use deprecated Node.js 20. Preserve both as technical debt.
- Local Windows race testing unavailable with current CGO-disabled toolchain. Earlier audit evidence below describes a superseded starting baseline, not current state.
- M3 local `main` descends from the published M2 commit; no M3 commit/push performed.
- Official Go 1.27.4 Windows/amd64 archive verified against release metadata SHA-256 `178ab98950ac69ab25069307dc6ade79f3816e414cce95b4da166a115cde1e7e` and used from scratch (not globally installed).
- Baseline full tests: PASS. Baseline repository coverage: 37.0% (`go test -count=1 -coverpkg=./... -coverprofile=coverage.out ./...`).
- Baseline `go test -count=1 ./...`, `go vet ./...`, `go build ./...`, `go mod verify`: PASS.
- GitHub Actions run `47798586108` on exact SHA `f42911858397e37f0f18bcec1e0bc770f0ebe61b`: PASS, including Linux race test. This does not cover local modifications.
- GitHub repo metadata read: public, default branch `main`, description identifies a local prototype. No PRs reported by `gh pr list`; no tags listed locally.
- Current local changes: `cmd/gonotify/main.go`, `cmd/gonotify/main_test.go`; no commit/push performed.

## Traceability matrix

| Requirement | Evidence location | Status | Acceptance criteria / gap |
|---|---|---|---|
| Loopback-only default; keep notification scope | `cmd/gonotify/main.go:119`, `README.md`, `PRD.md` | Implemented and verified | Listener binds `127.0.0.1`; no GoWatch checks. No deployment performed. |
| Retry delay helper, exponential cap, bounded jitter | `cmd/gonotify/main.go:309`, `cmd/gonotify/main_test.go` | Implemented and verified | Unit test covers cap, jitter endpoints, huge attempt, invalid inputs, maximum duration. Helper is not integrated into worker state. |
| Durable retry / lifecycle / attempt history / DLQ | `cmd/gonotify/main.go` | Implemented locally for M1/M3; M3 final verification pending | SQLite v4 adds durable attempts/audit/replay keys. Fenced claim creates an attempt; delivered/retry/failed update and history are transactional; expired claims record `interrupted`/uncertain before requeue. Failed records form DLQ. Focused replay-to-worker and recovery checks pass; full matrix and exact-head CI remain pending. |
| Versioned migration, upgrade, rollback/preservation | `cmd/gonotify/main.go:migrate`; `cmd/gonotify/main_test.go:TestVersionedMigrationPreservesLegacyNotificationRows` | Implemented locally; M3 final verification pending | SQLite user_version 4 adds attempt/audit/replay tables idempotently; legacy notification/inbox/idempotency data preservation tests pending for M3 changes. |
| Atomic capacity and persistent claim leases | `cmd/gonotify/main.go:247,289-307,405-439`; `cmd/gonotify/main_test.go` | Implemented but unverified | Existing tests cover saturation, subprocess claims, lease recovery. Full cross-process/multi-instance operational guarantees are not enabled. |
| In-app persistent inbox, recipient scoping, read state | `cmd/gonotify/main.go` schema/API; M2 integration tests | Implemented and verified at M2 | Transactional insert/read, recipient-scoped access, cross-recipient denial, restart persistence. |
| Persistent idempotency key and conflict semantics | `cmd/gonotify/main.go` schema/API; M2 integration tests | Implemented and verified at M2 | Principal-scoped fingerprints, duplicate/capacity concurrency, restart persistence. |
| Delivery adapters, SMTP safety | `cmd/gonotify/main.go` | Implemented at M2; SMTP TLS/auth interoperability pending | Simulated and SMTP adapters; SMTP remains opt-in. Local protocol fixture and required-TLS downgrade refusal verified; no successful STARTTLS/auth interoperability test. |
| AuthN/AuthZ, session expiry/revocation, CSRF/origin, throttling | `cmd/gonotify/main.go:133-208` | Partially implemented | API bearer auth and process-local expiring SSE cookie exist. Principal/recipient scopes, revocation, CSRF/origin defense, rate limits, and security regression matrix missing. |
| Authenticated SSE, durable replay, recipient privacy | `cmd/gonotify/main.go:141-150,495-527` | Partially implemented | Session-protected transient broadcast/heartbeat only; no durable IDs, replay, limits, or shared session state. |
| Bounded worker pool, panic containment, graceful drain | `cmd/gonotify/main.go:116-129,442-481` | Partially implemented | Four goroutines exist, each serially claims work. No concurrency config, panic containment or verified drain/restart lifecycle. |
| Dashboard data, accessibility, browser E2E | `cmd/gonotify/web/*`, `web/*`, `docs/screenshots/*` | Partially implemented | Embedded dashboard and a local screenshot exist; full persistent feature views, accessibility audit and Playwright flows are not verified. |
| Docker/deployment, non-root, persistent volume | Tracked files inventory | Missing | No Dockerfile, Compose, or deployment verification. |
| OpenAPI, architecture/testing/deployment/accessibility docs | `docs/*` | Missing | Required docs/OpenAPI absent; this audit is the only newly added doc. |
| Test/coverage/race/security gates | `cmd/gonotify/main_test.go`, `.github/workflows/ci.yml` | Partially implemented | Current local suite/vet/build/module verification pass; coverage below 80%. Local race, fuzz, govulncheck, Docker, browser engines not run. Prior exact-head Linux CI race is not local-change evidence. |
| Repo metadata, screenshots, release | GitHub metadata, `README.md`, `docs/screenshots/` | Partially implemented | Public prototype metadata and one screenshot exist. No release/tag; screenshots do not cover required delivery states. |
| Multi-instance | `cmd/gonotify/main.go:112-114`, `TASK.md:13` | Blocked | Explicitly unsupported: sessions and SSE are process-local. Do not enable absent shared state and full-server tests. |

## Current slice and remaining gates

The local helper's extreme-duration assertion first failed due to duration conversion overflow; the helper was corrected. The durable retry milestone is now implemented locally: atomic SQLite schema migration, persisted attempt/max-attempt/due/failure fields, due-only claims, token-fenced failure transition, retry classification, and worker integration. Current tests, vet, build, module verification, and `git diff --check` pass on Windows/amd64; repository coverage is 60.2%. The local race detector remains unavailable because CGO is disabled. Publication and exact-head CI remain pending. Broader release gates remain open; no release or deployment was made.
