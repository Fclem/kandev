---
created: 2026-11-28
status: planned
requirements:
  - REQ-AGENTS-BACKGROUND-WORK-012
  - REQ-AGENTS-BACKGROUND-WORK-013
system_design:
  - ../../specs/agents/system-design/background-work-omp.md
  - ../../specs/agents/system-design/background-work.md
  - ../../specs/ui/system-design/message-queue-send-now.md
legacy_specs: []
---

# Implementation plan: OMP background work

## Overview

Show Oh My Pi (`omp-acp`) async jobs in Kandev's shared Background Work
surfaces, and let a user message reach an OMP agent that waits only on those
jobs, as the OMP terminal UI does.

OMP already keeps the ACP prompt open while its jobs run, and it wakes the
agent inside that prompt when a job ends. Kandev keeps that native wait.

This package adds:

- An observation-only OMP job tracker in the ACP adapter.
- One release path. When OMP answers a message's steering attempt with
  `promptRequired` while jobs run, the message becomes a replacement turn
  through the existing Send Now machinery.

## Confirmed scope

User decisions from 2026-11-28:

- Keep OMP's native background wait and add visibility. Messages during the
  wait are delivered immediately, as in the OMP terminal UI.
- Async `bash`, `eval` (auto-background), and `task` jobs appear as background
  work.
- The agent reacts to finished jobs through OMP's native in-prompt wake. No
  synthetic prompt is added.
- OMP's `_session/steering` `promptRequired` result is the yield signal.
- OMP mid-generation steering is separate work and is assumed delivered: the
  Kandev task "OMP mid-turn steering via \_session/steering" and issue
  [kdlbs/kandev#5572](https://github.com/kdlbs/kandev/issues/5572).

Evidence: [protocol evidence](protocol-evidence.md), from `omp` 19.0.0.

## Work orders

| Order | Wave | Depends on | Result |
| --- | --- | --- | --- |
| [01](task-01-scripted-capture.md) | 1 | none | `acpdbg script` mode and recorded OMP replay fixtures |
| [02](task-02-omp-job-tracker.md) | 2 | 01 | OMP jobs become observation-only workloads and settle correctly |
| [03](task-03-background-wait-release.md) | 3 | 02, OMP steering work | A message during the wait becomes a Send Now replacement turn |
| [04](task-04-fixture-e2e-and-docs.md) | 4 | 02, 03 | Mock fixture, desktop and phone E2E, public docs, real-binary smoke |

Work order 03 consumes the steering work's typed `promptRequired`
not-dispatched result. Under the user's assumption, that work is delivered.
If it is absent at implementation time, work order 03 stops and reports it
instead of inventing the steering path.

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
| | Message the agent...                              [Send] | |  becomes a replacement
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

After a release, the replaced turn has no cancellation message, as with Send
Now (013.2). The chip still counts the job. When the job ends, its row moves to
History, the launch card shows the result text, and the agent's reply appears
in the replacement turn (012.4, 013.3). All copy comes from existing localized
components.

## Verification strategy

- 01: `acpdbg` unit tests, plus fixtures recorded against the real binary,
  each with its settings and markers.
- 02: adapter replay tests, plus an adapter → orchestrator → task-store
  integration test.
- 03: orchestrator tests with a fake steering result and a fake agent, which
  prove turn identity, workflow silence, fences, and replay.
- 04: Playwright on desktop and `mobile-chrome`, with a gate that holds job
  completion until the replacement reply is visible, plus a separately
  labelled real-`omp` smoke run through Kandev.

## Risks

- A job can end between `promptRequired` and Send Now's cancel. OMP's wake run
  inside the same captured turn is then aborted. Its result is already in the
  agent's context, and the replacement prompt follows. Send Now's fence keeps
  the cancel on that turn only.
- A mixed task batch can make OMP mark the card terminal before the call
  returns, because of the provider's status mapping. The workload still
  settles correctly.
- `details.async` and `_session/steering` are OMP vendor shapes. Without them,
  Kandev keeps today's behavior.
- The session stays `RUNNING` during the native wait, because OMP sends no
  yield frame.

## Exclusions

No job stop, input, or live output streaming. No OMP extension or side
channel. No synthetic wake prompt. No mid-generation steering. No change to
other agents' recognizers, accounting, admission, or workflow placement.
