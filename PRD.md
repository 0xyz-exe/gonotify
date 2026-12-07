# GoNotify Product Requirements

## Status
Early prototype. The product requirements below are the intended target; they are not a statement that features are implemented.

## Problem and users
Self-hosted service for applications needing durable asynchronous notification intake, delivery retries, and operational visibility. Intended users: SaaS, ERP, commerce, and internal-tool developers.

## Core workflows
1. An authenticated client submits a bounded, validated notification request; the service persists it before returning `202 Accepted`.
2. A bounded worker pool atomically claims due work, records attempts, delivers through an explicitly identified adapter, and persists success or retry/DLQ state.
3. An authenticated operator inspects queue, delivery history, worker health, and inbox; same-origin SSE streams bounded, replayable sanitized events.
4. Operators cancel or replay jobs with state-transition and audit guarantees.

## Requirements
- Persistent SQLite queue with migrations, atomic claims, lease fencing, bounded capacity, restart recovery.
- Idempotency keys with conflict detection; explicit at-least-once semantics and no exactly-once external-delivery claim.
- Backoff with bounded jitter and durable scheduling; terminal failure/DLQ and replay audit.
- API-key client authentication; secure admin session, CSRF, scoped authorization; localhost default bind.
- In-app and clearly simulated adapters; optional secure SMTP.
- Responsive, accessible dashboard, queue/worker/notification/inbox views, native authenticated SSE.
- Health/readiness, sanitized structured logs, metrics, Docker, CI, OpenAPI, and reproducible tests.

## Acceptance gates
See `TASK.md`. An item is complete only after the implementation and its named verification evidence exist. Untested or absent features remain open.
