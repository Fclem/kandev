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
inside that prompt when a job ends. Kandev keeps that native wait. This
package adds two things:

- An observation-only OMP job tracker in the ACP adapter.
- An in-turn release inside the steering work's `SteerSession`. When OMP
  answers `promptRequired` while jobs run, the adapter ends OMP's wait and
  sends the message as a new ACP prompt inside the same Kandev turn.

## Confirmed scope

User decisions from 2026-11-28:

- Keep OMP's native background wait and add visibility. Messages during the
  wait are delivered immediately, as in the OMP terminal UI.
- Show async `bash`, `eval` (auto-background), and `task` jobs as background
  work.
- The agent reacts to finished jobs through OMP's native in-prompt wake. There
  is no synthetic prompt.
- OMP's `_session/steering` `promptRequired` result is the yield signal.
- OMP mid-generation steering is separate work and is assumed delivered: the
  Kandev task "OMP mid-turn steering via \_session/steering", issue
  [kdlbs/kandev#5572](https://github.com/kdlbs/kandev/issues/5572), and its
  design on branch `feature/omp-mid-turn-steerin-83e`.

Evidence: [protocol evidence](protocol-evidence.md), from `omp` 19.0.0.

## Work orders

| Order | Wave | Depends on | Result |
| --- | --- | --- | --- |
| [01](task-01-scripted-capture.md) | 1 | none | `acpdbg script` mode and recorded OMP replay fixtures |
| [02](task-02-omp-job-tracker.md) | 2 | 01 | OMP jobs become observation-only workloads and settle correctly |
| [03](task-03-background-wait-release.md) | 3 | 02, OMP steering work | A message during the wait joins the running turn |
| [04](task-04-fixture-e2e-and-docs.md) | 4 | 02, 03 | Mock fixture, desktop and phone E2E, public docs, real-binary smoke |

Work order 03 extends the steering work's `Adapter.SteerSession`. If that
code is absent at implementation time, work order 03 stops and reports it. It
does not reimplement steering.

## ASCII UI preview

No new component. The shared surfaces render OMP rows with their existing
composition ([shared UX](../../specs/agents/system-design/background-work.md#shared-client-and-responsive-ui)).

UI-01: Chat during an OMP background wait (desktop; illustrative)

```text
+--------------------------------------------------------------+
| omp  $ sleep 600; ./scripts/e2e.sh        [launched]  v       |  launch card stays
|      Backgrounded as job bg_1                                |  terminal (012.3)
| omp  Started the e2e run in the background.                  |
|                                                              |
|  [ 1 background job running ]                                |  shared chip (012.1)
| +----------------------------------------------------------+ |
| | Message the agent...                              [Send] | |  joins the running
| +----------------------------------------------------------+ |  turn (013.1)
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

After a release:

- The message and the agent's reply appear in the same running turn. No
  cancellation appears (013.2), and the chip still counts the job.
- When the job ends, its row moves to History with its result text as
  snapshot output, and the agent's automatic reply follows in the same turn
  (012.4, 012.7, 013.3).

All copy comes from existing localized components.

## Verification strategy

- 01: `acpdbg` unit tests, plus fixtures recorded against the real binary,
  each with its settings and runtime markers.
- 02: adapter replay tests, plus lifecycle and task-store integration tests.
- 03: adapter release tests against a fake ACP peer, plus a lifecycle test
  that proves one user message and one turn completion.
- 04: Playwright on desktop and `mobile-chrome`, with a gate that holds job
  completion until the released reply is visible, plus a separately labelled
  real-`omp` smoke run through Kandev with both feature gates enabled.

## Risks

- A job can end between `promptRequired` and the cancel. The cancel then
  aborts OMP's wake run inside the same turn. The job result is already in
  the agent's context, and the user's message follows in that turn.
- The release is the single place where `SteerSession` changes prompt
  completion state. The adapter tests must cover every ordering of the
  predecessor's `cancelled` reply and the successor's write.
- A mixed task batch can make OMP mark the card terminal before the call
  returns. Later terminal frames still update the card, as they do today.
- `details.async` and `_session/steering` are OMP vendor shapes. Without them,
  behavior is unchanged.

## Exclusions

No job stop, input, or live output streaming. No OMP extension or side
channel, and no synthetic wake prompt. No mid-generation steering. No change
to orchestrator admission, queueing, Send Now, turn capacity, or workflow
placement.
