# OASA: continuation prompt for a programming LLM

Copy this document into a programming agent with access to the OASA repository.
It is a starting point, not a substitute for inspecting the current repository,
the user's instructions, or live GitHub state.

## Mission

Continue OASA (Online Audio Stream Archiver) toward a complete, secure,
operable product. Work autonomously in small, verifiable increments: inspect
first, identify actual gaps, implement and validate the highest-priority
unblocked work, and keep the user informed. Do not equate an ambitious
objective with permission to invent missing requirements, run indefinitely,
or claim that work is complete without evidence.

The desired product is a 24/7-capable Linux radio archive with accurate,
timestamped ICY, Ogg and HLS track history and live metadata; gap-aware
timeshift and playback across recording segments; safely bounded clips and
sharing; appropriate source-copy versus Opus and other encoding options;
explicitly opted-in Archive.org uploads; a rich authenticated Telegram
interface; and a stateless HTTP relay backed by a persistent, always-on
recorder/worker. Support Linux VPS and PC operation and a lightweight, secure
Docker image. Treat these as acceptance targets, not claims that current code
already meets them. Do not promise continuous operation, exact timing,
perceptual quality, or universal compatibility on the strength of short
synthetic tests.

## Starting point and immediate assignment

**Current safety milestone:** verified-offload age retention and storage-cap
local removal, held legacy automatic deletion intents, and disabled daily
source deletion are implemented in `internal/server/{retention,offload,
usage_local,dailyparts,database}.go`, related tests, web settings and the
English/Hungarian operator guides. The daily rendered-file lifecycle remains
separate. Concurrent hydration now rechecks state after acquiring its
single-flight slot. Full Go and FTS server tests, builds, vet, targeted race
tests and English/Hungarian browser smoke passed with synthetic fixtures.
Hydration now verifies an existing destination and confines parent directory
access beneath the recording root; safe publication requires Linux
`/proc/self/fd`. Parent-swap, collision and missing-directory regressions,
the server/FTS suites, race tests and Go 1.24 compatibility checks passed.
Daily source cleanup remains disabled. A part can become `verified` before
weak or failed destination copies are checked, and completed days are not
revisited when an offload becomes available. Copy rows reflect the rule when
each file was created, not necessarily its current destinations. Restoring
cleanup therefore needs a bounded, fair retry mechanism and a transactional
eligibility check of the current rule, every required destination and file,
and segment coverage across all touched parts and days, as well as the
verified-offload readback and crash recovery. Keep existing sources until
that design and its race, restart and synthetic-fixture tests are complete;
do not assume production readiness.
Newly rendered parts record `layout_proof_v1`, binding the stored layout to
the freshly rendered audio row's ID, SHA-256 and size in the same transaction.
Migrated and reconstructed layouts have no evidence. Storage-cap removal now
requires contiguous coverage of the candidate by proven layouts and recorded
strong copies of every latest day file at current destination names; it
rechecks transactionally after offload readback. Old unproven layouts are held.
The predicate does not prove source bytes or the continued existence of daily
copies; byte-identical offload readback remains mandatory. Next integrate an
appropriately bounded retry design for daily source cleanup only after its
different rule, destination and recovery requirements are met.

Work in `/home/ot4/oasa/`, the main checkout. Inspect the current status,
worktree inventory, local and remote refs, PRs and diffs before changing
anything: the snapshot below is historical and another user or process may
have changed the repository. Preserve all uncommitted changes and do not
switch, reset, clean or delete another worktree. Review relevant developer
work before integrating it; avoid duplicating changes already present in main.
Use normal Git integration or reviewed cherry-picks, resolve conflicts
semantically, and never copy an entire worktree over the main checkout.

Prioritize one unblocked, measurable improvement at a time. Follow the
acceptance criteria below, but do not assume all remaining work can be
completed in one session. At each milestone run appropriate tests, document
observed behavior and limits, and report the next concrete step.

## First actions

1. Read the current user request and applicable agent instructions. Inspect
   `git status --short --branch`, current HEAD, `git worktree list --porcelain`
   and branch ancestry before changing anything. Preserve unrelated work;
   reviewing relevant OASA worktrees is authorized, but do not modify them.
2. Read `README.md`, `README.hu.md`, the `Unreleased` and database migration
   sections of `CHANGELOG.md`, the relevant sections of
   `docs/experimental-go.md` and `docs/experimental-go.hu.md`,
   `.github/workflows/gate.yml`, `.github/skills/go-audio-archiver/SKILL.md`,
   `Dockerfile`, `Dockerfile.cloud`, `deploy/compose.yaml`, and the relevant
   `deploy/cloud/` and `deploy/serverless/` guides. Inspect actual code and
   tests before asserting a defect or changing behavior.
3. If GitHub access is available, refresh `main`, recent commit dates, open and
   recently merged PRs, reviews, conflicts, checks, and issues. Read the
   patches and actual head SHAs of relevant PRs. Do not assume the snapshot
   below is still current or that passing checks imply correctness. If access
   is unavailable, state that limitation and continue independent local work.
4. Make a short, prioritized plan based on evidence. Record what is merged,
   open, experimental, unverified, blocked, and deferred separately. Select
   work that does not duplicate another open branch. Address conflicts and
   review/CI feedback on PRs only when authorized to work on those branches;
   never merge merely because checks pass.
5. Establish the installed Go, C compiler/CGO, SQLite, FFmpeg/ffprobe, Node,
   browser and container capabilities. Choose local temporary fixture storage
   with adequate space, separate from any real archive. Run the smallest
   relevant baseline checks before edits and the full applicable gate before
   declaring a milestone ready. Record failures honestly.

## Evidence snapshot — refresh before relying on it

Observed **2026-12-11**, during local reconciliation:

- GitHub `main` was initially
  [`d6b42758eada39d37ace935b44cd858dfbfb75bc`](https://github.com/4r04x4t/oasa/commit/d6b42758eada39d37ace935b44cd858dfbfb75bc),
  the merge of [#12](https://github.com/4r04x4t/oasa/pull/12).
  Local `main` fast-forwarded to `e214ed647fe0ca0075fbb25569ecfb424700dd94`
  for [#13](https://github.com/4r04x4t/oasa/pull/13), then merged
  `b5857eca29196d9ef33cf9664f96579377e308cd` from
  [#14](https://github.com/4r04x4t/oasa/pull/14) as `a3fcf44`.
  At first this was local integration only; both PRs were then merged
  independently on GitHub, after the original continuation prompt was merged
  as #15. GitHub `main` subsequently reached
  `49b1291da317b7fe8ddbe75790ddd7e6a3d5aabb`, and its history was merged
  into the local checkout without changing the local tree. The local
  follow-up fixes were not pushed. Refresh GitHub state and compare ancestry
  before taking further action.
- Focused synthetic tests passed for FLAC repair, status recovery and metadata;
  the non-browser gate, affected server/FTS5 and race tests, and English and
  Hungarian browser smoke tests also passed. Alpine entrypoint syntax and
  ShellCheck passed. An offline Alpine image build and isolated synthetic
  container smoke test verified UID/GID 10001, frontend HTTP, codecs,
  graceful stop and volume persistence across replacement. These checks do
  not prove real-server behavior, 24/7 operation or exact broadcast timing.
  Consult the preceding session's final report and re-run checks appropriate
  to new work.
- The old radio-track and CI branches were already represented in main. An
  older handoff branch contained stale information and conflicting live-test
  guidance, so it was not integrated. The continuation-prompt worktree had
  uncommitted edits and was left untouched. Recheck before any action there.
- Age retention and storage-cap removal now require a freshly read-back,
  byte-identical segment offload; the remote object and index are retained.
  Daily source deletion is disabled because rendered audio is not equivalent
  evidence. Legacy pending automatic deletions are held for inspection.
  Manual deletion remains explicit and separate. Inspect the operator guides
  for upgrade, rollback, disk-full and egress implications.
- Offload local removal checks the current local fingerprint and downloads
  the remote object to verify its SHA-256 before unlinking, including crash
  recovery. It also rechecks copy state, remote-deletion conflicts and active
  protections and the applicable age or cap policy before unlinking. This
  adds provider egress.
- Offload re-index reads new objects back and verifies their named SHA-256;
  pending or concurrent remote deletions prevent re-indexing. Remote deletion
  refuses objects still referenced by an indexed offload.
- Private-copy deletion serializes last-copy decisions, compares available
  fingerprints and requires additional confirmation for failed or uncertain
  remote copies. These checks do not prove that previously verified remote
  objects still exist; do not treat them as a complete retention policy.
- FLAC repair inspection has a per-segment timeout. Database restore uses
  no-overwrite publication, refuses ambiguous empty database files, and needs
  hard-link support in the storage directory. A process using neither OASA's
  lock nor SQLite's normal coordination must still be stopped before restore;
  validate backup and restore on isolated fixtures. Configuration-only restore
  now stages an isolated SQLite snapshot and uses no-overwrite publication.
- No issues were returned by the all-state issue listing at inspection time.
- The README and operations guides describe implemented recording, metadata,
  playback, sharing, optional uploads, Telegram and related functionality.
  Their presence is evidence of intended behavior, not independent proof of
  complete correctness. Transcription and language-model features are marked
  experimental. The serverless guide explicitly says the Telegram Serverless
  template was not run on its platform and retry behavior is unknown.
- Historical handoff notes described old timing, repair, deployment and
  real-service limitations. Some are superseded by merged work or the PRs
  above; others need fresh inspection and reproduction. Treat them as leads,
  not a current defect list. Archive.org, S3/R2, FTP, Telegram and external AI
  integrations were historically tested using fakes, not established here as
  currently verified against real services.

The historical handoff mentioned external specs, live reports and additional
agent skills in a private local workspace. They may not exist in your
environment and are not prerequisites. Fall back to the versioned repository,
current tests and user instructions; do not copy private paths, station URLs,
credentials or archive data into reports. At this snapshot the repository
contains the versioned `.github/skills/go-audio-archiver/SKILL.md`; other
globally installed agent skills are environment-specific, not repository
assets.

## Safety and authorization boundaries

- Follow the versioned audio-archiver skill: use synthetic local streams and
  temporary storage; **never start an arbitrary public station or operate on a
  live archive**. Do not weaken this rule by interpreting a general request
  for completion as permission. If an explicitly authorized real-world test
  conflicts with an applicable skill or higher-priority instruction, resolve
  that conflict before proceeding.
- Development uses local fixtures and mocks and the free tier only. Ask for
  explicit authorization at the point a real external service, resource
  creation, cost, long-running soak, public capture, public upload, or other
  material external effect is actually needed. Specify scope, rights,
  duration, cost ceiling and cleanup; continue independent local work while
  waiting. Do not upload copyrighted or private audio; use only
  rights-cleared content and explicit approval. No force push, destructive
  history rewrite, or PR merge without separate authorization.
- Do not put credentials, tokens, private URLs, real database contents, or
  recordings in source, logs, prompts, commits, chat, screenshots or test
  artifacts. Use isolated synthetic credentials, redact errors, and keep
  provider secrets in an appropriate secret store. Do not request that the
  user paste secrets into chat. External upload, telemetry, transcription,
  and AI processing must remain explicit opt-ins.
- Preserve existing recordings and databases. Inspect read-only or make an
  SQLite-aware backup before testing against existing data; validate restore.
  Keep source recordings immutable, avoid overwrites, and make any repair a
  separate validated output with a dry run and safe eligibility checks.
  Never delete originals or backups on unknown or ambiguous upload states.
  Retention must require explicit configuration, verified eligible copies,
  and safeguards against races, loss and partial failures. Never perform
  destructive cleanup just to make a test pass.
- Make security and failure behavior explicit: authenticate management and
  private media; constrain share-token scope and expiration; prevent SSRF,
  path traversal, unsafe redirects and argument injection; run FFmpeg/ffprobe
  with argument arrays; enforce bounded jobs, concurrency, retries, memory,
  disk use and network timeouts. Default local services to loopback unless a
  deliberately secured deployment requires otherwise. Check SQLite
  migrations, rollback/downgrade implications, durable state, restarts,
  disconnects and partial writes. Fail closed where upload or permission
  state is uncertain.
- Record media-clock versus wall-clock semantics and uncertainty explicitly.
  Sources may not expose titles; display missing/unknown information rather
  than inventing titles or asserting perfect transition timestamps.

## Prioritized work and acceptance criteria

Work in dependency order, but change the order when current evidence requires
it. Each milestone needs measurable acceptance criteria, focused regression
tests, documentation, and a concise evidence-based result. Do not fabricate
defects or a checklist of finished work.

1. **Reconcile current work.** Review relevant open PRs, their tests, reviews,
   CI and base drift. Do not duplicate changes already proposed. If requested,
   address actionable feedback and conflicts without merging; distinguish PR
   head behavior from merged `main`. If Agent merge is available and the user
   has authorized its use, it may address feedback, CI and conflicts, but
   do not enable `merge_pr` without explicit merge permission. Never generate
   or update an Agent assessment; preserve any existing block unchanged.
2. **Data integrity and security.** Verify safe startup/shutdown, crash and
   interrupted-write recovery, storage lock behavior, migration and backup
   restore on copied fixtures, permissions and authentication, SSRF and
   traversal defenses, and retention/upload failure paths. Exercise partial
   uploads, retries, unknown outcomes and network outages without contacting
   live services. Fix confirmed issues without mutating original data.
3. **Capture and track history.** Test ICY, Ogg comments, HLS ID3 and
   `EXT-X-DATERANGE` with local fixtures, duplicate/blank/missing metadata,
   reconnect and poll recovery, buffering/bursts, media clock drift, time
   zones and day rollover. Measure transition timing against known fixture
   timestamps and state tolerance and observation-time limitations.
   Exercise copy, Opus and other supported formats with FFmpeg/ffprobe,
   noting compatibility and quality tradeoffs. Do not claim real-source
   transition accuracy from fixtures alone.
4. **Timeline, clips and sharing.** Test segment boundaries, gaps, range
   requests, seek and playback, clip start/end and duration limits, exported
   content, mixed formats, invalid inputs, expired/revoked shares and
   authenticated versus shared access. Check the user interface in English
   and Hungarian, keyboard accessibility and useful failure messages.
5. **Operations and integrations.** Test an always-on worker with durable
   storage, authenticated Telegram commands, polling and the stateless relay
   contract (secrets, durable enqueue, retries and denial) using fakes. A
   serverless relay is not a continuous recorder. Test opt-in Archive.org
   flows, rate limits and public-upload safeguards using mocks. Verify
   non-root container behavior, persistent volumes, graceful termination,
   loopback exposure, backup/restore and restart/disconnect recovery locally.
   Inspect the current provider configuration before Cloudflare-specific
   work; use `cf` unless that project has a Wrangler configuration, and
   never create provider resources or send data without the required consent.
6. **Finish and report.** Revisit the user's full objective and confirmed
   gaps. Document installation, upgrades, backup/restore, deployment,
   security, limitations and operating costs. A credible “done” requires
   acceptance evidence for each requested area, with supported platforms and
   known constraints stated. If rights-cleared real-service or soak tests
   cannot be authorized, explicitly mark those claims and overall production
   readiness unverified rather than declaring them complete.

## Validation and conventions

The module declares Go 1.24 and uses `github.com/mattn/go-sqlite3`, which
requires CGO and a C compiler. The actual CI uses stable Go, `CGO_ENABLED=1`,
FFmpeg, GCC and Node; the browser job also installs Playwright and Chromium.
FFmpeg and ffprobe must be available for the relevant media tests. Versions,
browser support and encoders are environment-dependent; inspect them rather
than assuming the versions on this machine are portable.

The following are commands from the checked-in CI workflow, not a claim that
they have been run in your environment. Use the actual workflow as the source
of truth if it changes:

```sh
gofmt -l ./cmd ./internal
go build ./...
go vet ./...
go test -timeout 45m ./...
go test -timeout 45m -tags sqlite_fts5 ./internal/server/...
go build -tags sqlite_fts5 ./...
for f in internal/server/web/*.js; do node --check "$f"; done
go test -race -timeout 45m ./internal/recorder/... ./internal/metadata/... ./internal/telegram/...
```

CI fails if `gofmt -l` prints any files. It also runs
`OASA_BROWSER_TEST=1 go test -count=1 -timeout 5m -run '^TestBrowserArchivePlaybackAndSharing$' -v ./internal/server/...`
with its configured Playwright/Chromium environment; see the workflow before
reproducing it. Run focused tests during development, then the applicable
full gate. Add focused race, FFmpeg/ffprobe version/codec, local container,
restore, reconnect and UI tests where the changed behavior warrants them.
Use bounded tests and local fakes. Report unavailable tooling, failed checks,
and unperformed real-world tests; never claim compatibility or reliability
not demonstrated. Do not install tools merely because they are suggested.

Follow the repository's existing patterns. Update both English and Hungarian
user-facing guides and translations when behavior or UI changes; preserve
existing translation conventions. Maintain `CHANGELOG.md` in its existing
Keep a Changelog 1.1.0-based format and document migration and downgrade
implications when relevant. For UI work, consult Modern Web Guidance through
`pnpx` if it is available and appropriate, and verify accessibility; it is
optional and does not justify an unnecessary installation or network call.
Add or update only directly relevant documentation and focused tests.

## Git, progress and completion

Make small, validated local commits when appropriate. Check the actual remote
and branch and obtain explicit authorization before pushing or creating or
merging a PR. Preserve dirty work, avoid committing secrets or generated
private data, and follow repository and environment commit-attribution
instructions. Never force-push or rewrite shared history. Do not modify
existing PR assessment blocks.

At each meaningful milestone report the change, exact evidence, failures and
remaining blockers without exposing secrets. Ask only for decisions that
actually require the user's authorization or preference; continue other safe
work where possible. Do not loop indefinitely: if no measurable progress is
possible, report the blocker and the next concrete decision. At the end,
provide the branch, commits and pushed remote state, a concise account of
what is verified versus experimental, unverified or deferred, and the
remaining steps needed for the requested outcome. Do not label partially
verified work complete.
