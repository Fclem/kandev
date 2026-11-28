---
id: "03-background-wait-release"
title: "Verify delivery during an OMP background wait"
status: blocked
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
---

# Task 03: Verify delivery during an OMP background wait

## Summary

Prove that a message sent during an OMP background wait reaches the agent
through the steering work's existing `injected` path. This holds once OMP
ships the primitive proposed in
[can1357/oh-my-pi#20967](https://github.com/can1357/oh-my-pi/issues/20967).
Also prove that OMP versions without the primitive keep today's queue
behavior. Kandev adds no release code.

## In scope

- Diagnostics: record the initialize result's
  `_meta.steering.backgroundWait` in the capability span and the adapter
  initialized log only. No behavior branches on it.
- Record a `steering-during-wait` fixture with the `acpdbg script` mode
  against the first OMP release that ships the primitive. Also record a
  19.0.0 fixture of `promptRequired` during a wait.
- Contract tests through adapter and lifecycle with the delivered steering
  code:
  - With `injected` during a wait: one user message in the running turn, a
    dispatched result, jobs still `running`, a wake in the same turn, one turn
    completion, and workflow completion once.
  - With `promptRequired` during a wait: the steering work's declined path, so
    the message reaches the queue head and is delivered after the turn.
  - `SteerEligible` stays true during an OMP background wait, because
    foreground activity stays `Generating`.
  - No `session/cancel` and no second `session/prompt` is sent in either case.

## Out of scope

Any Kandev-side cancel-and-reprompt release, steering negotiation, queue
routing, and UI changes.

## Acceptance

1. The `injected` fixture passes the contract test, and no extra RPC is sent.
2. The `promptRequired` fixture shows queue-head delivery after the wait,
   with no message lost or duplicated.
3. Eligibility during the wait is proven through the real event path.

## Verification

From the Kandev root:

~~~bash
(cd apps/backend && go test -trimpath -race ./internal/agentctl/server/adapter/transport/acp -run 'TestOMPSteeringDuringWait' -count=1)
(cd apps/backend && go test -trimpath -race ./internal/agent/runtime/lifecycle ./internal/orchestrator -run 'Test(OMPSteeringDuringWait|SteerEligible)' -count=1)
make -C apps/backend lint
git diff --check
~~~

## Files likely touched

- `acp/session_steering.go` from the steering work (diagnostic only).
- New `acp/testdata/omp/steering-during-wait*` fixtures and
  `acp/omp_steering_wait_test.go`.
- A lifecycle or orchestrator contract test.

## Dependencies

- Task 02.
- The delivered OMP steering work, task "OMP mid-turn steering via
  \_session/steering".
- An OMP release that ships the behavior proposed in
  [can1357/oh-my-pi#20967](https://github.com/can1357/oh-my-pi/issues/20967).

Status stays `blocked` until that release exists. The 19.0.0 queueing
contract can be tested before then.

## Risks

Upstream may choose a different wire shape. If so, update the design,
requirements, and this work order before implementation. Do not adapt
silently.

## Parallelism

sequential

## Results

Not started.
