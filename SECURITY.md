# Security

## Current status
Prototype only; not safe for untrusted networks or production. Authentication is a single environment-supplied bearer key; no session login, CSRF protection, scopes, rate limits, rotations, or secret hashing at rest. Anyone with the key can list all stored recipient content. Keep the process bound to loopback and use synthetic data.

## Intended threat model
Protect notification content, API/admin credentials, recipient isolation, queue integrity, and service availability against unauthenticated or unauthorized clients, hostile request bodies, injection, XSS, CSRF, queue exhaustion, and slow SSE consumers. Trusted boundary includes host operator and process environment. Reverse proxies are not trusted unless explicitly configured.

## Implemented prototype controls
Loopback bind; minimum API key length; constant-time bearer comparison; body bound; SQL parameters; static embedded UI; CSP and standard browser headers; SQLite WAL/busy timeout; random short-lived browser session cookie (HttpOnly, SameSite=Strict) for SSE, minted after API-key validation. Browser-session state is process-local and lost at restart; no logout or CSRF-protected session mutations exist. Cross-process claim/capacity and delayed lease-renewal recovery tests pass using child test processes. Production claim processing uses bounded contexts and token-fenced completion. Multi-instance deployment remains unsupported: no full HTTP server lifecycle/restart test exists, and browser sessions/SSE subscribers are process-local. These controls do not compensate for missing full authentication and authorization.

## Required before production
Implement per-client key hashes/scopes and rotation; admin sessions, CSRF, recipient authorization; rate limiting; bounded SSE client/replay controls; SMTP TLS verification; secret redaction; security tests; vulnerability scan; hardened deployment. Full multi-instance process safety remains unverified despite persisted lease renewal/fencing primitives. Use TLS at a trusted edge only after proxy trust is configured. Never expose this prototype publicly.

## Delivery limitations
No external provider integration. Prototype simulated processing has no at-least-once guarantee, no retries, no DLQ, and no exactly-once semantics.

## Vulnerability reporting
Do not submit real credentials or user content. Report security concerns privately to the repository owner after publication instructions are established.
