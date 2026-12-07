# GoNotify architecture

## Delivery and persistence (M2)

The single-instance Go HTTP API authenticates bearer credentials and validates notification input. Persistent idempotency-key insertion and queue capacity admission/notification insertion run transactionally. Workers claim with fencing tokens, deliver outside DB transactions, and use the existing durable retry scheduler for transient failures.

- `in_app`: inbox insertion and token-fenced `delivered` transition share a SQLite transaction. A unique `notification_id` prevents duplicate inbox records. Authenticated list/get/read routes scope queries to the authenticated principal. The API key maps to the administrator principal; optional `GONOTIFY_PRINCIPALS_JSON` maps bearer tokens to recipient identities.
- `simulated`: local deterministic adapter supports test outcomes and honors context deadlines. It is simulation, not external delivery.
- `smtp`: disabled by default; opt in using `GONOTIFY_SMTP_ENABLED=true`. TLS must be explicitly selected as `disabled`, `starttls-required`, or `implicit`; credentials are rejected unless TLS is enabled. A stable `Message-ID` uses the notification ID, but SMTP itself does not provide idempotent delivery.

Processing is at-least-once. A relay can accept SMTP DATA before a process fails to persist the local `delivered` state, producing duplicate email after recovery. HTTP request idempotency prevents duplicate acceptance only; it does not provide exactly-once delivery.

Migrations set SQLite `user_version=3`; existing notification rows are retained. Multi-instance deployment remains unsupported because browser sessions, SSE subscribers, and principal configuration are process-local.
