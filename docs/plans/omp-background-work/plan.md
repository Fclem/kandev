---
created: 2026-11-28
status: planned
requirements:
  - REQ-AGENTS-BACKGROUND-WORK-012
  - REQ-AGENTS-BACKGROUND-WORK-013
system_design:
  - ../../specs/agents/system-design/background-work-omp.md
  - ../../specs/agents/system-design/background-work-omp-projection.md
  - ../../specs/agents/system-design/background-work-omp-settlement.md
  - ../../specs/agents/system-design/background-work-omp-teardown.md
  - ../../specs/agents/system-design/background-work-omp-wait-delivery.md
  - ../../specs/agents/system-design/background-work.md
legacy_specs: []
---

# Implementation plan: OMP background work

## Overview

Show Oh My Pi (`omp-acp`) async jobs in Kandev's shared Background Work
surfaces, and let a user message reach an OMP agent that waits only on those
jobs, as the OMP terminal UI does.

OMP already keeps the ACP prompt open while its jobs run and wakes the agent
inside that prompt when a job ends. Kandev keeps that native wait. This
package:

- Adds an observation-only OMP job tracker in the ACP adapter.
- Relies on an upstream OMP primitive for delivering a message during the
  wait. `_session/steering` admits the message into the run that is paused
  for async work, resumes that same run at the wait boundary, and returns
  `injected`. The primitive is proposed in
  [can1357/oh-my-pi#20967](https://github.com/can1357/oh-my-pi/issues/20967).
- Adds a runtime fence: an OMP steering `failed` without positive
  non-admission evidence is never resent.

With that primitive, the steering work's existing `injected` path delivers the
message, and Kandev adds no release code. Without it, the message queues as it
does today.

## Confirmed scope

User decisions from 2026-11-28:

- Keep OMP's native background wait and add visibility. Messages during the
  wait are delivered immediately, as in the OMP terminal UI.
- Show async `bash`, `eval` (auto-background), and `task` jobs as background
  work.
- The agent reacts to finished jobs through OMP's native in-prompt wake.
  There is no synthetic prompt.
- After plan review round 3, the user chose an upstream OMP primitive for
  delivery during a wait over a Kandev cancel-and-reprompt release. That
  release would pause OMP goals, could lose a wake, and could not acknowledge
  a write. An upstream issue with a precise proposal was filed.
- OMP mid-generation steering is separate work and is assumed delivered: the
  Kandev task "OMP mid-turn steering via \_session/steering",
  [kdlbs/kandev#5572](https://github.com/kdlbs/kandev/issues/5572), and its
  design on branch `feature/omp-mid-turn-steerin-83e`.

Evidence: [protocol evidence](protocol-evidence.md), from `omp` 19.0.0.

## Work orders

| Order | Wave | Depends on | Result |
| --- | --- | --- | --- |
| [01](task-01-scripted-capture.md) | 1 | none | `acpdbg script` mode and recorded OMP replay fixtures |
| [02](task-02-omp-job-tracker.md) | 2 | 01 | OMP jobs become observation-only workloads and settle correctly |
| [05](task-05-non-admission-fence.md) | 2 | steering work | Runtime fence: an OMP `failed` without positive non-admission evidence is uncertain, never resent |
| [03](task-03-background-wait-release.md) | 3 | 02, 05, steering work, an OMP release with #20967 | Contract tests for delivery during a wait; blocked upstream |
| [04](task-04-fixture-e2e-and-docs.md) | 3 | 02, steering work | Mock fixture in both wait modes, desktop and phone E2E, docs, smoke |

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
| | Message the agent...                              [Send] | |  steered into the
| +----------------------------------------------------------+ |  running turn (013.1)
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

With a supporting OMP release, the message and the agent's reply appear in the
same running turn, the chip still counts the job, and no cancellation is shown
(013.2). Without one, the message shows in the existing queue (013.4). When
the job ends, its row moves to History with its result text as snapshot
output, and the wake reply follows in the same turn (012.4, 012.7, 013.3).
All copy comes from existing localized components.

## Verification strategy

- 01: `acpdbg` unit tests, plus fixtures recorded against the real binary,
  each with its settings and runtime markers.
- 02: adapter replay tests, plus lifecycle and task-store integration tests.
- 03: contract tests on the `injected`-during-wait fixture, once a supporting
  OMP release exists, and on the 19.0.0 `promptRequired` fixture.
- 04: Playwright on desktop and `mobile-chrome` in both fixture modes, plus a
  separately labelled real-`omp` smoke run through Kandev.

## Risks

- Upstream may decline #20967 or choose a different wire shape. Delivery
  during a wait then stays queued, and work order 03 stays blocked until the
  design is revisited.
- A mixed task batch can make OMP mark the card terminal before the call
  returns. The workload still settles correctly, but the card can lose the
  batch's final inline-child result, which OMP sends after the card is
  already terminal. Work order 04's public docs record this.
- `details.async` is an OMP vendor shape. Without it, no workload appears.

## Exclusions

No job stop, input, or live output streaming. No OMP extension or side
channel, and no synthetic wake prompt. No Kandev-side cancel-and-reprompt
release. No mid-generation steering. No change to orchestrator admission,
queueing, Send Now, turn capacity, or workflow placement.
