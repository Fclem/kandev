---
id: "02-background-wait-release"
title: "Release an OMP background wait for a user message"
status: blocked
wave: 2
depends_on:
  - "01-omp-job-recognition"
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
system_design:
  - ../../specs/agents/system-design/background-work-omp.md
---

# Task 02: Release an OMP background wait for a user message

## Summary

When OMP steering reports `promptRequired` and the in-flight prompt owns a
running OMP workload, end the wait with `session/cancel` and send the message
as the successor prompt through the existing handoff ownership.

## In scope

- In the steering send path, on the typed `promptRequired` outcome, check the
  three preconditions under the adapter lock: OMP agent with the feature on and
  steering negotiated, an in-flight human-handoff-capable turn, and at least one
  running OMP workload owned by that turn.
- Run the release: `beginSteerHandoff`, `session/cancel` for the predecessor,
  transferred turn acquisition, then `session/prompt` with the user message.
  The predecessor's `cancelled` return must not claim completion, sweep tools,
  consume usage, or emit a cancellation.
- Keep released workloads running and bound to their original launch calls.
  Their later terminal updates settle them during the successor prompt.
- On a cancel RPC error, undo the handoff and keep the message in the existing
  queue. On a successor failure, use the existing prompt-failure path without
  automatic replay.
- Leave an explicit user cancel unchanged: no release and no synthetic prompt.

## Out of scope

`_session/steering` negotiation and the `injected` path (separate steering
work), UI changes, and any OMP extension or upstream change.

## Acceptance

1. With a running OMP workload and `promptRequired`, the fake peer receives
   `session/cancel`, then `session/prompt` with the message. Only the successor
   emits turn completion. The workload is still `running` afterward.
2. A terminal job update during the successor settles the original workload,
   and the agent text that follows belongs to the successor turn.
3. Each fallback keeps today's queue behavior with no extra RPC:
   `promptRequired` without a running workload, steering not negotiated, the
   feature disabled, or a cancel error. An explicit user cancel triggers no
   automatic prompt.

## Verification

From the Kandev root:

~~~bash
(cd apps/backend && go test -trimpath -race ./internal/agentctl/server/adapter/transport/acp -run 'Test(OMPBackgroundWaitRelease|OMPReleaseFallback|PromptHandoff|PromptSteer)' -count=1)
(cd apps/backend && go test -trimpath -race ./internal/agent/runtime/lifecycle ./internal/orchestrator -run 'Test(Steer|PromptHandoff|BackgroundWork)' -count=1)
make -C apps/backend lint
git diff --check
~~~

Use TDD. Write `TestOMPBackgroundWaitReleaseOrdersCancelBeforePrompt`,
`TestOMPBackgroundWaitReleaseSuppressesPredecessorCompletion`, and
`TestOMPReleaseFallbackQueues` against the adapter's fake ACP connection.

## Files likely touched

- `adapter_prompt.go` (`sendPrompt` release branch) and
  `adapter_prompt_cancel.go` (cancel-release variant of the steer handoff).
- `omp_background.go` (running-workload query for the current turn).
- The steering work's typed outcome surface, consumed only.
- `prompt_handoff_test.go` and a new `omp_release_test.go`.

## Dependencies

Task 01, and the separate OMP steering work: Kandev task "OMP mid-turn steering
via \_session/steering", gated by maintainer approval in
[kdlbs/kandev#5572](https://github.com/kdlbs/kandev/issues/5572). Status stays
`blocked` until that work exposes a typed `promptRequired` result.

## Risks

- `waitForPromptRPCAfterUserCancel` assumes a user-initiated cancel. Use a
  distinct path so the predecessor is not reported as user-cancelled.
- If a job finishes between the probe and the cancel, OMP's wake run is
  aborted. Test that the successor still runs and that the predecessor's
  partial text does not leak into the successor turn.

## Parallelism

sequential

## Inputs

- [Design: Background-wait release](../../specs/agents/system-design/background-work-omp.md#background-wait-release)
- [Evidence: runs C to E](protocol-evidence.md)
- ADR [explicit same-turn steering](../../decisions/2026-09-27-explicit-same-turn-steering.md)
  and [ADR 0049](../../decisions/0049-fine-grained-foreground-idle-busy-signal.md).

## Results

Not started.
