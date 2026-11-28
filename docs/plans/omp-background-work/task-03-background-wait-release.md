---
id: "03-background-wait-release"
title: "Release an OMP background wait inside the running turn"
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
---

# Task 03: Release an OMP background wait inside the running turn

## Summary

In the steering work's `Adapter.SteerSession`, handle a `promptRequired`
reply while running OMP jobs exist. End OMP's wait with `session/cancel`, then
write the message as a new `session/prompt` owned by the same prompt turn.
Report the result as `injected` with `Via: "background_release"`.

## In scope

- The release branch, with every precondition re-checked under `a.mu` and
  `promptTurnMu` against the turn `T` captured before the extension call:
  - same turn, not finishing or cancel-requested, and gate owned
  - same native session and scope epoch
  - at least one running tracker binding
  - `features.agentBackgroundWork` enabled
- The prompt-turn state:
  - a releasing mark and a superseded physical RPC
  - the successor RPC finalizes `T`
  - the superseded `cancelled` reply adds its usage and does nothing else
- Failure handling:
  - a session change, a user cancel, or a definite write failure before the
    write returns `prompt_required` and sends no successor
  - an uncertain write returns an uncertain error with no resend
- `Cancel` during a release: before the write, it stops the successor; after
  the write, it cancels the successor.
- The additive `Via` diagnostic on `types.SteerResult`, logged and carried
  through the agentctl response. Lifecycle handles it exactly like `injected`.

## Out of scope

Steering negotiation, the `features.acpSessionSteering` flag, queue routing,
orchestrator changes, UI changes, and any change to the steering work's other
outcomes.

## Acceptance

1. Against a fake ACP peer:
   - The order is extension reply `promptRequired`, then `session/cancel`,
     then `session/prompt` with the message.
   - `T` completes once with summed usage, with the predecessor's `cancelled`
     arriving either before or after the successor write.
   - Jobs stay `running` and later settle inside `T`.
2. Fallbacks:
   - With no running job, a finishing turn, a changed session or epoch, or the
     feature disabled, the branch returns `prompt_required` and sends no
     cancel.
   - A user cancel or session change after the release cancel but before the
     write sends no successor and returns `prompt_required`.
   - A write failure is definite or uncertain as specified.
   - A wake just before the cancel aborts only work inside `T`.
3. A lifecycle test with the delivered steering code:
   - A released steer records one user message in the running turn.
   - It returns `PromptStopReasonDispatched`.
   - The turn completes once, and workflow completion runs once at its end.
   - `SteerEligible` stays true during an OMP background wait, because
     foreground activity stays `Generating`.

## Verification

From the Kandev root:

~~~bash
(cd apps/backend && go test -trimpath -race ./internal/agentctl/server/adapter/transport/acp -run 'TestOMP(BackgroundWaitRelease|Release)' -count=1)
(cd apps/backend && go test -trimpath -race ./internal/agent/runtime/lifecycle ./internal/agentctl/server/api -run 'Test(OMPRelease|SessionSteer)' -count=1)
(cd apps/backend && go test -trimpath -race ./internal/orchestrator -run 'Test(SteerEligible|OMPRelease)' -count=1)
make -C apps/backend lint
git diff --check
~~~

## Files likely touched

- The steering work's `acp/session_steering.go` (release branch) and
  `internal/agentctl/types/steer.go` (`Via`).
- `acp/adapter_prompt.go` and `acp/adapter_prompt_cancel.go` (releasing mark,
  superseded RPC, successor finalization, cancel interplay).
- `acp/omp_background.go` (running-binding query).
- New `acp/omp_release_test.go` and lifecycle test.

## Dependencies

Task 02, and the delivered OMP steering work (`SessionSteerer`,
`SteerSession`, `types.SteerResult`). If that work is absent, stop and report.

## Risks

- The release is the single exception to "`SteerSession` never changes
  completion state". Keep it isolated in one function with exhaustive
  ordering tests.
- The successor write must happen within the steering work's 4 s
  `sessionSteeringTimeout`. Reply as soon as the write completes, and never
  wait for the successor's result.

## Parallelism

sequential

## Results

Not started.
