---
name: oasa-feature-queue
description: Turn a burst of short OASA feature requests ("add: …") into binding written specs and implement them in order with green commits, without losing requests that arrive while work is running. Use when the user sends one or more "add: …" requests for OASA, or asks to continue the dev tasks.
---

# OASA feature queue

1. **Capture each request immediately** in a spec file outside the repo (for
   example a `specs/_addendum.md`).
   - Each request gets a section headed with its feature name and its place in
     the order.
   - Quote the user's words.
   - Write concrete decisions: schema (side tables and `migrateAddedColumns`,
     never edits to legacy tables), API, UI placement, Telegram commands
     following the colon-argument convention, settings (registry entry plus
     Hungarian label and help), safety, and tests.
   - When a feature that is already running or queued owns the area, add the
     request to that feature's section rather than a new feature.
2. **Settle facts cheaply before writing the spec.** Use one curl or grep: the
   site's robots.txt, its API shape, the existing code path. Record what you
   checked, and its date, in the spec. Mark anything unverified as unverified.
3. **Implement one feature per agent, in a fixed order, in the shared
   checkout.**
   - Each agent reads its spec, the shared decisions and the common rules.
   - It adapts to what earlier features actually committed, runs the
     `oasa-gate` skill, and commits.
   - Stop the chain if a feature cannot be made green, so later features do not
     build on a broken base.
4. **Requests that arrive while a run is going:**
   - A feature that has not started yet: edit its section. Agents read the spec
     when they start.
   - A feature that has already started or finished: queue a follow-up feature
     after the run.
   - Check progress with `git log --oneline -5`. Never edit files the running
     agents are changing.
5. **After the run**, review adversarially, with reviewers per dimension who try
   to refute each finding. Fix what survives. Do a live smoke test with the
   `oasa-live-test` skill. Then report what changed, what was verified and what
   remains untested, and push only when the user asks.

Safety rules that every spec repeats:
- Uploads to Archive.org are public and need a stored per-station rights
  confirmation.
- Secrets are write-only and are never logged.
- Management stays admin-only and on loopback.
- Tests use fakes, never real services.
- The legal risk of recording third-party streams is the user's.
