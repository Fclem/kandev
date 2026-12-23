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

Ship observation-only Oh My Pi (`omp-acp`) background-job visibility first.
Kandev shows async `bash`, `eval`, and `task` jobs in the shared Background
Work viewer. OMP keeps the ACP prompt open and wakes the agent in that
prompt when jobs finish. User messages during the wait keep the existing
queue policy. This release requires neither Kandev mid-turn steering nor
an upstream OMP change.

Same-turn delivery of a new message during that wait is a separate release.
It uses the Kandev `_session/steering` path once OMP supports admission into
its paused run, as proposed in
[can1357/oh-my-pi#20967](https://github.com/can1357/oh-my-pi/issues/20967).
The steering release owns uncertain-outcome handling; the visibility
release sends no steering or synthetic wake requests.

## Confirmed scope

- Visibility first (`REQ-AGENTS-BACKGROUND-WORK-012`): keep OMP's native
  wait, show the jobs and their reported outcomes, and leave the queue
  unchanged. No cancel-and-reprompt release or synthetic prompt.
- Deferred (`REQ-AGENTS-BACKGROUND-WORK-013`): immediate message delivery
  during the wait. The upstream primitive remains the chosen approach:
  cancel-and-reprompt can pause OMP goals, lose a wake, and cannot
  acknowledge admission. The Kandev steering implementation is separate
  work ([kdlbs/kandev#5572](https://github.com/kdlbs/kandev/issues/5572)).

Evidence: [protocol evidence](protocol-evidence.md), from `omp` 19.0.0.

## Work orders

| Release | Order | Depends on | Result |
| --- | --- | --- | --- |
| Visibility | [01](task-01-scripted-capture.md) | none | `acpdbg script` mode and recorded OMP visibility replay fixtures |
| Visibility | [02](task-02-omp-job-tracker.md) | 01 visibility fixtures | OMP jobs become observation-only workloads and settle correctly |
| Visibility | [04](task-04-fixture-e2e-and-docs.md) | 02 | Steering-off fixture, desktop and phone E2E, public docs, real OMP smoke |
| Deferred steering | [05](task-05-non-admission-fence.md) | steering work | Runtime proof that an OMP `failed` without positive non-admission evidence is uncertain, never resent |
| Deferred steering | [03](task-03-background-wait-release.md) | 02, 04, 05, steering work, an OMP release with #20967 | Contract and browser tests for delivery during a wait |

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
| | Message the agent...                              [Send] | |  existing queue
| +----------------------------------------------------------+ |  policy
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

Sending text while the original prompt is open uses the existing queue.
When the job ends, its row moves to History with its reported result text
as snapshot output, and OMP's wake reply follows in the original turn
(012.4, 012.7). The queued message is eligible only under the existing
queue policy.
All copy comes from existing localized components.

## Verification strategy

- Visibility release gate: complete the visibility captures in 01, review
  and verify 02 on the release head, and complete 04. Record desktop and
  `mobile-chrome` Playwright outcomes and the separately labelled real OMP
  run. Keep fixture evidence, real-provider evidence and runtime-matrix
  limits distinct.
- Deferred release: 05 and 03 verify steering outcomes, including
  `injected` on a supporting OMP release and `promptRequired` on older OMP.
  Their status does not block the visibility release.

## Risks

- Real visibility captures and the real-binary smoke still require an
  isolated spend-limited provider credential. A synthetic fixture is not
  evidence for those gates.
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
