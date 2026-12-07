# Technology stack

Implemented prototype: Go 1.27.4, `net/http`, `database/sql`, `log/slog`, `encoding/json`, `embed`, SQLite via `modernc.org/sqlite`, semantic HTML, CSS, vanilla JavaScript, browser `fetch`/`EventSource`.

Target stack remains intentionally lightweight. SQLite driver is pure Go; check module advisories and supported Go versions before releases. Node is development-only. No SMTP or browser test dependency is implemented yet.
