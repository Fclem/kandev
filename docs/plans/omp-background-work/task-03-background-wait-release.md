---
id: "03-background-wait-release"
title: "Release an OMP background wait through Send Now"
status: pending
wave: 3
depends_on:
  - "02-omp-job-tracker"
plan: "plan.md"
requirements:
  - REQ-AGENTS-BACKGROUND-WORK-013
acceptance_criteria:
  - AC-AGENTS-BACKGROUND-WORK-013.1
  - AC-AGENTS-BACKGROUND-WORK-013.2
  - AC-AGENTS-BACKGROUND-WORK-013.3
  - AC-AGENTS-BACKGROUND-WORK-013.4
  - AC-AGENTS-BACKGROUND-WORK-013.5
  - AC-AGENTS-BACKGROUND-WORK-013.6
  - AC-AGENTS-BACKGROUND-WORK-013.7
  - AC-AGENTS-BACKGROUND-WORK-013.8
system_design:
  - ../../specs/agents/system-design/background-work-omp.md
  - ../../specs/ui/system-design/message-queue-send-now.md
---

# Task 03: Release an OMP background wait through Send Now

## Summary

Set `background_wait` on OMP's `promptRequired` steering result. In the
orchestrator steer path, turn such a result into a queued entry, then send it
with the Send Now exact-entry path against the captured turn, keeping Auto-run
unchanged.

## In scope

- Adapter: compute `background_wait` under the lock: an open prompt on the
  current native session and at least one running tracker binding. Carry it
  additively through the steering work's typed not-dispatched result, the
  agentctl response, the lifecycle, and the executor. Older peers omit it,
  which means false.
- Orchestrator `steer.go`: on a not-dispatched result with `background_wait`,
  queue the message within `WithSessionAdmission`, preserving recorded-message
  metadata, attachments, model, and plan mode. Then start the Send Now
  exact-entry path with the turn captured at steer admission and a
  release option that leaves Auto-run untouched. This happens only when the
  queue held no other entry.
- Without `background_wait`, keep the steering work's existing not-dispatched
  behavior.

## Out of scope

Steering negotiation, the `injected`, `failed`, and uncertain paths, UI
changes, and any change to Send Now's other semantics.

## Acceptance

1. Orchestrator integration with a fake agent covers the release: two
   transcript turns, one replacement completion, no workflow or
   `on_turn_complete` effects from the replaced turn, and an unchanged result
   after journal replay. Tracker rows stay `running` and later settle in the
   replacement turn.
2. Fences hold: a stale captured turn leaves the entry queued with no cancel,
   other queued entries keep their order, Auto-run stays off when it was off,
   and an undelivered replacement follows the restore and not-delivered paths
   with the message delivered at most once.
3. Fallbacks hold: without the flag (no running job, feature off, steering not
   negotiated) the existing behavior applies. An explicit user cancel starts no
   automatic prompt. A wake immediately before the cancel aborts only the
   captured turn.

## Verification

From the Kandev root:

~~~bash
(cd apps/backend && go test -trimpath -race ./internal/agentctl/server/adapter/transport/acp -run 'TestOMP(BackgroundWait|Release)' -count=1)
(cd apps/backend && go test -trimpath -race ./internal/orchestrator -run 'Test(OMPBackgroundWaitRelease|Steer|SendQueuedNow)' -count=1)
(cd apps/backend && go test -trimpath -race ./internal/agent/runtime/lifecycle ./internal/agentctl/server/api -run 'Test(Steer|Prompt)' -count=1)
make -C apps/backend lint
git diff --check
~~~

## Files likely touched

- `acp/omp_background.go` (flag computation) and the steering work's outcome
  type.
- `internal/agentctl/server/api/agent.go`, `internal/agent/runtime/agentctl/`,
  `internal/agent/runtime/lifecycle/`, and `internal/orchestrator/executor/`
  (additive field).
- `internal/orchestrator/steer.go`, `queue_send_now*.go` (release option), and
  a new `omp_release_test.go`.

## Dependencies

Task 02, and the OMP steering work's typed `promptRequired` not-dispatched
result, which the user's instruction assumes is delivered. If it is absent,
stop and report; do not implement steering here.

## Risks

- Send Now takes its own guards. Starting it from inside admission must not
  deadlock, so follow how existing callers hand off the guard.
- Send Now enables Auto-run by default. The release option must be explicit
  and covered by a test.

## Parallelism

sequential

## Results

Not started.
