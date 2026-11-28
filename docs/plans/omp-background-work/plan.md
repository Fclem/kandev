---
created: 2026-11-28
status: planned
requirements:
  - REQ-AGENTS-BACKGROUND-WORK-012
  - REQ-AGENTS-BACKGROUND-WORK-013
system_design:
  - ../../specs/agents/system-design/background-work-omp.md
  - ../../specs/agents/system-design/background-work.md
legacy_specs: []
---

# Implementation plan: OMP background work

## Overview

Show Oh My Pi (`omp-acp`) async jobs in Kandev's shared Background Work
surfaces. Let a user message reach an OMP agent that waits only on those jobs,
as the OMP terminal UI does.

OMP already keeps the ACP prompt open while its jobs run and wakes the agent
inside that prompt when a job ends. Kandev keeps that native wait. The package
adds job identity and settlement. It also adds one release path: when OMP
reports that no run is active, the message is delivered as a new prompt
instead of being queued until the jobs finish.

## Confirmed scope

User decisions from 2026-11-28:

- Keep OMP's native background wait and add visibility. Messages during the
  wait are delivered immediately, as in the OMP terminal UI, instead of queued.
- Show async `bash`, `eval`, and `task` jobs as background work.
- The agent reacts to finished jobs without a user action. OMP's native
  in-prompt wake provides this, so no synthetic prompt is added.
- Detect the yield with OMP's `_session/steering` probe (`promptRequired`).
- OMP mid-generation steering is separate work: the Kandev task
  "OMP mid-turn steering via \_session/steering" and maintainer-approval issue
  [kdlbs/kandev#5572](https://github.com/kdlbs/kandev/issues/5572).

Evidence: [protocol evidence](protocol-evidence.md), recorded against `omp`
19.0.0.

## Work orders

| Order | Wave | Depends on | Result |
| --- | --- | --- | --- |
| [01](task-01-omp-job-recognition.md) | 1 | none | OMP jobs become shared workloads and settle from OMP job updates |
| [02](task-02-background-wait-release.md) | 2 | 01, external OMP steering work | A message during the wait releases the wait and becomes a new prompt |
| [03](task-03-fixture-e2e-and-docs.md) | 3 | 01, 02 | Mock fixture, desktop and phone E2E, public docs, real-binary smoke |

Work order 02 cannot start until the separate steering work exposes a typed
`promptRequired` outcome from `_session/steering`. Work order 01 is independent
and delivers visibility alone.

## ASCII UI preview

No new component. The shared surfaces render OMP rows with their existing
composition ([shared UX](../../specs/agents/system-design/background-work.md#shared-client-and-responsive-ui)).

UI-01: Chat during an OMP background wait (desktop; illustrative)

```text
+--------------------------------------------------------------+
| omp  $ sleep 600; ./scripts/e2e.sh        [launched]  v       |  launch card stays
|      Backgrounded as job bg_1                                |  completed (012.3)
| omp  Started the e2e run in the background.                  |
|                                                              |
|  [ 1 background job running ]                                |  shared chip (012.1)
| +----------------------------------------------------------+ |
| | Message the agent...                              [Send] | |  send is delivered,
| +----------------------------------------------------------+ |  not queued (013.1)
+--------------------------------------------------------------+
```

UI-02: Same state on phone

```text
+----------------------------+
| omp  $ sleep 600; ./scr... |
|      Backgrounded as job.. |
| omp  Started the e2e run.. |
| [ 1 job running ]          |  chip opens the existing drawer
| +------------------------+ |
| | Message...      [Send] | |
| +------------------------+ |
+----------------------------+
```

After a release, the earlier turn shows no "Cancelled" badge (013.2). When the
job ends, its row moves to History and the agent's reply appears in the new
turn (013.3). Copy, spacing, and labels come from the existing localized
components.

## Verification strategy

- Work order 01: Go adapter tests replay recorded `omp` 19.0.0 frames.
- Work order 02: Go adapter tests with a fake steering outcome and fake ACP
  peer, which cover ordering, completion suppression, fallback, and errors.
- Work order 03: mock-agent fixture with Playwright desktop and phone specs,
  plus a separately labelled real `omp` smoke run.

## Risks

- A job can finish between `promptRequired` and the cancel. The cancel then
  aborts OMP's wake run. The result is already in the agent's context, and the
  user's prompt follows immediately. Accepted and documented in the design.
- `_session/steering` and `details.async` are OMP vendor shapes. Recognition
  depends on the result shape, and release depends on the steering
  advertisement, so older or changed runtimes fall back to today's behavior.
- The coarse session stays `RUNNING` during the native wait, because OMP sends
  no yield frame. An upstream OMP yield notification could later allow a
  "waiting on background work" display. That is out of scope here.

## Exclusions

No job stop, input, or live output streaming. No OMP extension or side
channel. No synthetic wake prompt. No mid-generation steering. No change to
other agents' recognizers, admission, or workflow placement.
