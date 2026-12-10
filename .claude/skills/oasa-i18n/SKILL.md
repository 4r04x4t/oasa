---
name: oasa-i18n
description: Add or fix Hungarian translations in OASA. Use when an OASA i18n test fails, or when adding any user-facing text: bot replies, API errors shown in the UI, t("...") calls in the web JS, data-i18n attributes in HTML, or settings labels and help.
---

# OASA translations

- `internal/i18n/hungarian.go` is the single source: a `map[string]string`
  from the exact English text, or fmt format, to Hungarian. Edit it directly;
  there is no generator anymore.
- Keys must match the source text **byte for byte**, including punctuation,
  `{placeholders}` and `%s`/`%d` verbs. The Hungarian text must keep the same
  placeholders and verbs.
- A duplicate key is a compile error. Grep before adding:
  `grep -nF '"Exact English text"' internal/i18n/hungarian.go`.
- After editing, run `gofmt -w internal/i18n/hungarian.go`, then run
  `go test ./internal/i18n ./internal/settings ./internal/server -run 'I18n|Translat|Hungarian' 2>&1 | grep -v '^ok'`.
- The tests scan Go strings, every embedded `web/*.js` `t("...")` call,
  `index.html` text, and settings labels, help and groups. A failure names the
  missing key, so add exactly that key.
- Agreed terms:

  | English | Hungarian |
  |---|---|
  | station | állomás |
  | upload | feltöltés |
  | Programme guide | Műsorújság |
  | EPG item | adás |
  | Current password | Jelenlegi jelszó |

  Keep "Archive.org", "Telegram", "S3", "FTP", "FLAC", "MP3" and "AAC" as they
  are.
- The Telegram /help text is built from separate lines, one key per line. Keep
  the whole help text under the bot's 3,900-byte limit in both languages.
- Style: Hungarian UI text uses sentence case and the formal (magázó) form, as
  the existing entries do: "Válasszon állomást.", "Adja meg…". Never use the
  informal "Add meg…".
