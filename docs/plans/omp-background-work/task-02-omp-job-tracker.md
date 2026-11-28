---
id: "02-omp-job-tracker"
title: "Observation-only OMP job tracker"
status: pending
wave: 2
depends_on:
  - "01-scripted-capture"
plan: "plan.md"
requirements:
  - REQ-AGENTS-BACKGROUND-WORK-012
acceptance_criteria:
  - AC-AGENTS-BACKGROUND-WORK-012.1
  - AC-AGENTS-BACKGROUND-WORK-012.2
  - AC-AGENTS-BACKGROUND-WORK-012.3
  - AC-AGENTS-BACKGROUND-WORK-012.4
  - AC-AGENTS-BACKGROUND-WORK-012.5
  - AC-AGENTS-BACKGROUND-WORK-012.6
  - AC-AGENTS-BACKGROUND-WORK-012.7
system_design:
  - ../../specs/agents/system-design/background-work-omp.md
  - ../../specs/agents/system-design/background-work.md
---

# Task 02: Observation-only OMP job tracker

## Summary

Turn OMP `details.async` evidence into shared workloads through direct
workload observations, with card routing, identity fencing, and grace-based
liveness as the design specifies.

## In scope

- `omp_background.go`: the `ompAgentID` constant, a pure `details.async`
  reader, and the tracker. Gate it on `omp-acp` and
  `features.agentBackgroundWork`.
- Bindings created from the first valid `running` observation, including
  pre-return task progress. Validate `jobId` and type, emit terminal settlement
  with cancelled mapped to interrupted, treat an exit code as unavailable
  unless it is an integer, settle a first-seen terminal immediately, and keep a
  retired fence of 256 entries per native session.
- Card routing: ordinary tool events until the card is terminal. After that,
  emit only job observations. On the job's terminal frame, emit one
  output-only card enrichment with the status unchanged and no card creation.
- Scoped identity: `omp:` plus a hash of (execution ID, native session ID,
  tool call ID). The source call is the raw tool call ID.
- Retire bindings on a native session change and on close. Run the
  `ompJobPromptGrace` timer after the prompt's notification barrier. Exclude
  OMP bindings from the generic prompt-end sweep and from the OpenCode settle.
- Titles from structured input, as the design specifies, with fallbacks.

## Out of scope

The `background_wait` flag and release (task 03). No `backgroundlaunch`
registration and no payload background-work stamping.

## Acceptance

1. Replaying the fixtures yields exactly one running and one terminal
   observation per job with the mapped state. Cards change no status after
   they are terminal and receive the result text once.
2. Fencing holds: a retired job, a mismatched `jobId`, the same tool call ID on
   a new execution or native session, grace expiry to `unknown` followed by
   late settlement, and a prompt started inside the grace that keeps jobs
   `running`.
3. Integration: adapter events through the orchestrator into the SQLite task
   store produce one subagent row for a task batch and one shell row for bash,
   with the correct origin turn and card link. Accounting and session state are
   unchanged, and the persisted card text is correct after reload.

## Verification

From the Kandev root:

~~~bash
(cd apps/backend && go test -trimpath -race ./internal/agentctl/server/adapter/transport/acp -run 'TestOMP' -count=1)
(cd apps/backend && go test -trimpath -race ./internal/orchestrator ./internal/task/service ./internal/task/repository/sqlite -run 'Test(OMPBackground|BackgroundWork)' -count=1)
make -C apps/backend lint
git diff --check
~~~

Use TDD with `TestOMPJobTrackerReplay`, `TestOMPJobCardRoutingAfterTerminal`,
`TestOMPJobIdentityScopes`, `TestOMPJobPromptGrace`, and
`TestOMPBackgroundTaskRowEndToEnd`.

## Files likely touched

- New `acp/omp_background.go` and `acp/omp_background_test.go`.
- `acp/adapter_tools.go` (tracker hook and post-terminal suppression),
  `acp/adapter_prompt.go` (prompt-open, close, and barrier hooks; sweep
  exclusion), and `acp/adapter.go` (tracker lifecycle on session change and
  close).
- An orchestrator or task-service integration test file.

## Dependencies

Task 01 fixtures.

## Risks

- The recorder must resolve the origin turn from `source_call_id`. If it
  cannot, extend the recorder generically rather than adding an OMP branch.
- An output-only enrichment through the tool-update path must not mark the
  session running. Assert this in the integration test.

## Parallelism

sequential

## Results

Not started.
