# GoNotify

A self-hosted Go notification service prototype with a persistent SQLite queue, bounded workers, retries, delivery history, dead-letter replay, and a local dashboard. It is intended for development and evaluation—not production deployment.

## Dashboard preview

![GoNotify dashboard](docs/screenshots/dashboard-full.png)

Captured from the actual loopback application at 1440 × 4000 with synthetic local data. It shows the single-page dashboard: notifications, one notification’s details/attempt/audit history, worker counts, inbox, DLQ state, and live SSE events. At a 390px mobile width, content collapses to one column; the notification table wraps in the current compact UI. These are sections on one dashboard, not separate management pages. Unsupported screens are not represented.

## Screenshot gallery

Only genuine rendered application states are included. The inbox, worker metrics, DLQ summary and detail history are sections of the dashboard, not separate routes/pages.

| Screenshot | View |
|---|---|
| [Full dashboard](docs/screenshots/dashboard-full.png) | 1440px desktop; notification list, detail/history, worker counts, inbox, DLQ and SSE panels |
| [Mobile dashboard](docs/screenshots/mobile-dashboard.png) | 390px viewport; responsive single-column layout |
| [Original dashboard preview](docs/screenshots/dashboard-local-preview.png) | Earlier unauthenticated prototype capture; retained for history, not representative of the current UI |

No separate queue, worker, retry-history, DLQ-detail, replay-history, event-stream or settings screenshots exist because those separate pages are not implemented. The dashboard does not expose a settings editor or retry/replay-history view.

## Features currently implemented

- Go `net/http` API; SQLite queue, versioned migrations, atomic capacity admission, durable retries, lease recovery, token-fenced completion.
- Configurable bounded worker pool (`GONOTIFY_WORKERS`, default `4`, range `1..64`); active/idle counters at `/metrics/workers`.
- Graceful SIGINT/SIGTERM handling, intake/readiness shutdown gate, bounded SSE/HTTP close, worker drain (`GONOTIFY_SHUTDOWN_GRACE`, default `15s`), then database close.
- In-app inbox with recipient-scoped bearer principals and persistent read state.
- Principal-scoped persistent `Idempotency-Key`: matching requests reuse accepted work; changed payloads conflict.
- SQLite v4 persistent delivery attempts and append-only audit events; authenticated attempt, audit, DLQ inspection and replay routes.
- Simulated adapter; optional SMTP adapter (off by default), supporting disabled, required STARTTLS, or implicit TLS.
- Embedded vanilla HTML/JavaScript dashboard, bound to `127.0.0.1:8080`, with notification create/list/cancel/detail, attempt/audit inspection, live worker counts, recipient inbox view, DLQ replay controls and live SSE updates. These are sections on one dashboard, not distinct management pages.

## Quick start

Requires Go 1.27.4 or newer. Use a private random API key of at least 32 characters. For example, in a POSIX shell:

```sh
export GONOTIFY_API_KEY="$(openssl rand -hex 32)"
go run ./cmd/gonotify
```

SQLite defaults to `./data/gonotify.db`; override with `GONOTIFY_DB_PATH`. Open <http://127.0.0.1:8080> and enter the key. The service binds loopback only by default. Do not expose this prototype to a network or use production data/credentials.

## Configuration

| Variable | Default | Purpose |
|---|---|---|
| `GONOTIFY_API_KEY` | required | Administrator bearer/API key; minimum 32 characters |
| `GONOTIFY_DB_PATH` | `./data/gonotify.db` | SQLite database path (`:memory:` supported) |
| `GONOTIFY_PRINCIPALS_JSON` | unset | JSON map of recipient bearer tokens to recipient IDs; tokens must be at least 32 characters |
| `GONOTIFY_WORKERS` | `4` | Worker count, integer `1..64` |
| `GONOTIFY_SHUTDOWN_GRACE` | `15s` | Positive Go duration for worker draining |
| `GONOTIFY_SMTP_ENABLED` | `false` | Enable optional SMTP delivery when set to `true` |
| `GONOTIFY_SMTP_HOST` | unset | SMTP hostname; required when SMTP enabled |
| `GONOTIFY_SMTP_PORT` | `587` | SMTP TCP port |
| `GONOTIFY_SMTP_FROM` | unset | Sender address; required when SMTP enabled |
| `GONOTIFY_SMTP_TLS_MODE` | unset | `starttls-required`, `implicit`, or `disabled`; credentials require TLS |
| `GONOTIFY_SMTP_USERNAME` / `GONOTIFY_SMTP_PASSWORD` | unset | Optional SMTP credentials; never commit these |

`GONOTIFY_PRINCIPALS_JSON` is a JSON object such as `{"<long-random-token>":"recipient-id"}`. Keep real tokens in a secret manager or protected environment, never source control. No credential rotation/revocation UI exists.

## API example

```sh
curl -i http://127.0.0.1:8080/api/v1/notifications \
  -H "Authorization: Bearer $GONOTIFY_API_KEY" \
  -H 'Content-Type: application/json' \
  -H 'Idempotency-Key: demo-request-001' \
  -d '{"channel":"simulated","recipient":"demo-user","subject":"Hello","message":"Synthetic test","priority":"normal"}'
```

The API also exposes authenticated notification/inbox operations, attempt and audit history, DLQ listing/detail/replay, session creation, and SSE at `/api/v1/events`. Route behavior is the source of truth; there is not yet a maintained OpenAPI document. Replay creates a new notification and preserves the original failure history.

## Delivery and operational limits

Processing is at-least-once. An SMTP relay can accept a message before local completion is recorded; recovery can therefore send duplicates. Idempotency applies to request acceptance, not remote mail delivery. Token fencing protects local state only. SMTP protocol and TLS-downgrade behavior have loopback fixture tests; successful STARTTLS/auth interoperability against a real provider remains unverified. No external recipient was contacted for testing.

Adapters must honor cancellation. Go cannot forcibly stop an arbitrary non-cooperative goroutine; such an adapter can prevent bounded process exit. Browser sessions and SSE subscriber state are process-local; multi-instance deployment is unsupported. Login throttling, API rate limits, durable SSE replay, full credential lifecycle, a complete management dashboard, Docker packaging, cross-browser E2E and automated accessibility scans are not implemented. There is no public demo or release.

## Development checks

```sh
gofmt -w cmd/gonotify/*.go
go test -count=1 ./...
go vet ./...
go build ./...
go mod verify
go test -count=1 -coverpkg=./... -coverprofile=coverage.out ./...
git diff --check
```

Latest local validation: tests, vet, build, module verification and diff check passed; measured statement coverage was 66.6%. GitHub Actions Linux race run passed on commit `3e941fd388a7af8edf3bb350a0a56af936359ce3`: <https://github.com/0xyz-exe/gonotify/actions/runs/47962034221>. This does not establish the remaining product/security requirements or an 80% coverage target. CI currently emits Node.js 20 deprecation warnings from its action versions.

## Architecture

```mermaid
flowchart LR
  Client --> HTTP[Loopback HTTP API]
  HTTP --> SQLite[(SQLite queue, attempts, audit)]
  SQLite --> Workers[Bounded worker pool]
  Workers --> Adapters[In-app / simulated / optional SMTP]
  Workers -->|SSE updates| Browser[Embedded dashboard]
```

## Project layout

- `cmd/gonotify/main.go` — HTTP handlers, SQLite migrations, queue, workers and adapters.
- `cmd/gonotify/main_test.go` — unit, integration, subprocess and recovery tests.
- `cmd/gonotify/web/` — embedded HTML and JavaScript UI.
- `docs/architecture.md` — current architecture and lifecycle notes.
- `TASK.md` — milestone status and outstanding requirements.

## License and author

MIT — see [`LICENSE`](LICENSE).

**Daniel Achmad Farizki** · [GitHub](https://github.com/0xyz-exe) · [LinkedIn](https://www.linkedin.com/in/danielachmadfarizki/) · [Portfolio](https://vicedev-portfolio.vercel.app)

---

This repository remains an early-stage local prototype. Do not treat it as production-ready.
