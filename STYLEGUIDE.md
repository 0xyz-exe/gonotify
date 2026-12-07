# Style guide

- Format Go with `gofmt`; use standard library APIs unless a dependency is justified.
- Validate untrusted inputs; bound bodies, queues, connections, and work.
- Parameterize SQL; use contexts; never log credentials or notification payloads.
- Keep UI semantic, keyboard-accessible, responsive; render user data using `textContent` or autoescaping templates.
- Document guarantees and limitations from implemented behavior only.
- Tests must use isolated synthetic data and assert observable outcomes.
