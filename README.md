# GoNotify — Asynchronous Notification Engine

Early development preview. Current code is a small local prototype, not a complete or production-ready notification service.

## Dashboard preview

![GoNotify local dashboard preview](docs/screenshots/dashboard-local-preview.png)

Captured from the actual application running locally. This unauthenticated view shows the API-key connection form; it is not a hosted demo.

## Current implementation

- Go `net/http` API, SQLite persistence, embedded vanilla HTML/JS dashboard.
- Authenticated notification intake, atomic queue admission, durable retry scheduling, lease renewal and token-fenced completion.
- Local in-app inbox with persistent read state and recipient-scoped bearer principals; admin principal configured by `GONOTIFY_API_KEY`, optional recipient credential map by `GONOTIFY_PRINCIPALS_JSON` (JSON token-to-principal map).
- Persistent `Idempotency-Key` handling, scoped per authenticated principal; identical validated requests return the accepted notification, changed payloads return HTTP 409.
- SQLite v4 delivery attempt history and append-only runtime audit events; inspect via authenticated attempts/audit APIs.
- Failed notifications form the Dead Letter Queue; authenticated filters/pagination, detail inspection, safe replay to a new notification ID with principal-scoped idempotency.
- Cancellation is limited to pending/scheduled notifications. Processing/external SMTP side effects cannot be guaranteed cancelled once accepted.
- Simulated adapter for deterministic/local use. Optional SMTP adapter stays disabled unless `GONOTIFY_SMTP_ENABLED=true`; supports disabled, required STARTTLS, or implicit TLS modes.
- Runs on `127.0.0.1:8080` only.

SMTP uses at-least-once processing: a relay may accept a message before process failure prevents local completion, causing duplicate external mail. Request idempotency prevents duplicate acceptance only; it does not ensure exactly-once SMTP delivery. Recipient tokens are supplied through environment configuration; there is no rotation/revocation UI. SMTP protocol delivery and required-TLS downgrade refusal are tested against loopback fixtures; successful TLS negotiation/auth interoperability is not yet verified. No external recipient is contacted. Full security redesign, rate limits, metrics, Docker and complete E2E remain outside this prototype. Browser sessions/SSE remain process-local; multi-instance deployment is unsupported.

## Run

Requires Go 1.27.4 or newer. Set a private random API key (32+ characters), then:

```sh
GONOTIFY_API_KEY='replace-with-a-private-random-32-character-key' go run ./cmd/gonotify
```

SQLite file defaults to `./data/gonotify.db`. The server binds to localhost. Open http://127.0.0.1:8080 and enter the same key. Do not expose this prototype to a network or use production credentials/data.

Optional recipient credentials use `GONOTIFY_PRINCIPALS_JSON`, a JSON object mapping bearer tokens (minimum 32 characters) to recipient IDs. Never commit these values. SMTP remains disabled unless `GONOTIFY_SMTP_ENABLED=true`; when enabled, configure `GONOTIFY_SMTP_HOST`, `GONOTIFY_SMTP_FROM`, and `GONOTIFY_SMTP_TLS_MODE` (`starttls-required` recommended, or `implicit`; `disabled` is unauthenticated plaintext only). Optional port defaults to 587; optional username/password require TLS. SMTP delivery may duplicate after relay acceptance and process failure; request idempotency is not exactly-once delivery.

Create a notification:

```sh
curl -i http://127.0.0.1:8080/api/v1/notifications \
  -H 'Authorization: Bearer YOUR_API_KEY' -H 'Content-Type: application/json' \
  -d '{"channel":"simulated","recipient":"demo-user","subject":"Hello","message":"Synthetic test","priority":"normal"}'
```

## License and status

MIT; see [`LICENSE`](LICENSE). This is an early local prototype, not production-ready. No hosted demo, external delivery, or release is claimed. Local tests pass on Windows/amd64; Linux race CI and security/E2E coverage remain pending. Multi-instance deployment is unsupported.
