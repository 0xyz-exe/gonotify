# GoNotify — Asynchronous Notification Engine

Early development preview. Current code is a small local prototype, not a complete or production-ready notification service.

## Dashboard preview

![GoNotify local dashboard preview](docs/screenshots/dashboard-local-preview.png)

Captured from the actual application running locally. This unauthenticated view shows the API-key connection form; it is not a hosted demo.

## Current implementation

- Go `net/http` API, SQLite persistence, embedded vanilla HTML/JS dashboard.
- Bearer API-key check; bounded request; SQLite-backed pending queue with atomic capacity admission, transactional claims, expiring leases, renewal, and token-fenced completion; four local simulated workers; browser SSE protected by an HttpOnly/SameSite cookie session minted after API-key auth.
- Runs on `127.0.0.1:8080` only.

**Not implemented yet:** full admin authentication/CSRF, true in-app inbox, email adapter, retries, DLQ, idempotency, full API, rate limits, metrics, Docker, complete documentation, E2E/security testing. GitHub Actions verifies formatting, vet, race tests, build, and module integrity on each main push. Two-process SQLite claim/capacity tests and delayed lease-renewal/recovery tests pass using child test processes. Worker claim processing now has bounded context timeout, periodic lease renewal, and token-fenced completion. Multi-instance deployment remains unsupported: tests do not run two complete HTTP server lifecycles or restart a server during delayed work; browser sessions/SSE subscribers remain process-local. The current worker's `delivered` state represents prototype local processing only—not external delivery.

## Run

Requires Go 1.27.4 or newer. Set a private random API key (32+ characters), then:

```sh
GONOTIFY_API_KEY='replace-with-a-private-random-32-character-key' go run ./cmd/gonotify
```

SQLite file defaults to `./data/gonotify.db`. The server binds to localhost. Open http://127.0.0.1:8080 and enter the same key. Do not expose this prototype to a network or use production credentials/data.

Create a notification:

```sh
curl -i http://127.0.0.1:8080/api/v1/notifications \
  -H 'Authorization: Bearer YOUR_API_KEY' -H 'Content-Type: application/json' \
  -d '{"channel":"simulated","recipient":"demo-user","subject":"Hello","message":"Synthetic test","priority":"normal"}'
```

## License and status

MIT; see [`LICENSE`](LICENSE). This is an early local prototype, not production-ready. No hosted demo, external delivery, or release is claimed. Local tests pass on Windows/amd64; Linux race CI and security/E2E coverage remain pending. Multi-instance deployment is unsupported.
