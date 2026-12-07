# Security

## Current status
Prototype only; not safe for untrusted networks or production. Authentication is a single environment-supplied bearer key; no session login, CSRF protection, scopes, rate limits, rotations, or secret hashing at rest. Anyone with the key can list all stored recipient content. Keep the process bound to loopback and use synthetic data.

## Intended threat model
Protect notification content, API/admin credentials, recipient isolation, queue integrity, and service availability against unauthenticated or unauthorized clients, hostile request bodies, injection, XSS, CSRF, queue exhaustion, and slow SSE consumers. Trusted boundary includes host operator and process environment. Reverse proxies are not trusted unless explicitly configured.

## Implemented prototype controls
Loopback bind; minimum API key length; constant-time bearer comparison; strict single-document JSON decoding, unknown-field rejection, and bounded bodies; SQL parameters; static embedded UI; CSP and standard browser headers; SQLite WAL/busy timeout; random short-lived browser session cookie (HttpOnly, SameSite=Strict) for SSE, minted after API-key validation. Browser-session state is process-local and lost at restart; no logout or CSRF-protected session mutations exist. Full-server subprocess test verifies two HTTP servers share a DB, valid leases remain untouched, and a peer recovers after owner termination without duplicate delivery. Lease timestamps now use fixed-width UTC encoding for lexical ordering. Multi-instance deployment remains unsupported: browser sessions/SSE subscribers remain process-local; graceful worker draining, shared event/session state, and browser E2E are not verified. These controls do not compensate for missing full authentication and authorization.

## Required before production
Implement per-client key hashes/scopes and rotation; admin sessions, CSRF, recipient authorization; rate limiting; bounded SSE client/replay controls; SMTP TLS verification; secret redaction; security tests; vulnerability scan; hardened deployment. Shared-DB job recovery now has a full-server subprocess test, but multi-instance support remains disabled until worker shutdown, shared browser sessions/SSE, broader security/E2E, and platform CI checks pass. Use TLS at a trusted edge only after proxy trust is configured. Never expose this prototype publicly.

## Delivery limitations
No external provider integration. Prototype simulated processing has no at-least-once guarantee, no retries, no DLQ, and no exactly-once semantics.

## Vulnerability reporting
Do not submit real credentials or user content. Report security concerns privately to the repository owner after publication instructions are established.
