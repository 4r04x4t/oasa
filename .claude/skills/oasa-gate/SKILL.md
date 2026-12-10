---
name: oasa-gate
description: Run the OASA (Go audio-stream archiver) quality gate before committing — gofmt, build, vet, tests, JS syntax and i18n — with compact output, then commit with the project's conventions. Use before any OASA commit, after editing Go/JS/HTML in the OASA repo, or when asked "is it green", "run the tests" or "commit this".
---

# OASA gate

Run these from the root of the OASA checkout (a clone of github.com/4r04x4t/oasa).

```bash
gofmt -l ./cmd ./internal                       # must print nothing
go build ./... && go vet ./...
go test ./... 2>&1 | grep -v '^ok'               # no output = all packages passed
for f in internal/server/web/*.js; do node --check "$f" || echo "JS FAIL $f"; done
```

- If the work touched concurrency (recorder, poller, queues), also run
  `go test -race ./internal/... 2>&1 | grep -v '^ok'`.
- A failing i18n test means a new user-facing string has no Hungarian entry. Use
  the `oasa-i18n` skill.
- Never delete or skip a test to get green. If behaviour changed on purpose,
  update the test and say so in the commit body.

## Commit

- Add a `CHANGELOG.md` entry under `## Unreleased` (Added, Changed or Fixed, in
  Keep a Changelog 1.1.0 style).
- Update the docs in both languages: `docs/experimental-go.md` and
  `docs/experimental-go.hu.md`.
- `git add -A && git commit -q -F -` with an imperative subject and a short
  body. End the message with the attribution line your current instructions
  give you.
- Commit only when asked or when the task says to. Push only when the user asks.

## Never

- Use real Archive.org, S3, FTP or Telegram credentials in tests. Use httptest
  fakes.
- Upload audio publicly without the station's stored rights confirmation.
- Expose management APIs beyond admins, or change the loopback default listen
  address.
