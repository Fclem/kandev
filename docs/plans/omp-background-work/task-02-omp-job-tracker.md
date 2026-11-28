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
workload observations. Include card routing, scope fencing, and grace-based
liveness as the design specifies.

## In scope

- `omp_background.go`: the `ompAgentID` constant, a pure `details.async`
  reader, and the tracker, gated on `omp-acp` and
  `features.agentBackgroundWork`. The tracker ignores frames while
  `isLoadingSession` is set.
- Bindings and observations:
  - Create a binding only from a `running` first frame. A terminal first frame
    creates nothing.
  - Drop job evidence whose `jobId` or type does not match the binding.
  - On a terminal state, emit one terminal observation, mapping cancelled to
    interrupted. Include the exit code only when it is an integer, and the
    frame's text as snapshot output, capped at 64 KiB.
  - Keep a seen-and-retired set per scope with no eviction.
- Card routing: forward everything until the card is terminal. After that,
  suppress `in_progress` frames for bound or retired jobs. Terminal-status
  frames keep today's ordinary path.
- Scope: an adapter incarnation ID plus a native session epoch, bumped on
  `session/new`, `session/load`, reset, and replacement. IDs are `omp:` plus a
  hash of (incarnation, epoch, tool call ID). The creating observation carries
  the launch prompt generation; later observations carry no origin.
- Liveness:
  - Run `ompJobPromptGrace` after the prompt's notification barrier. A prompt
    opening, a scope change, or close cancels the timer.
  - On a scope change, emit `unknown` for the old scope's running jobs, and
    extend `isContextResetRetiredWorkProjection` to cover shell.
  - Exclude OMP bindings from the generic prompt-end sweep and from the
    OpenCode settle.
- Titles from structured input with fallbacks.

## Out of scope

The release branch (task 03), `backgroundlaunch` registration, payload
stamping, and any new card-mutation path.

## Acceptance

1. Replaying the fixtures yields exactly one running and one terminal
   observation per job with the mapped state and snapshot output. Cards are
   never reopened after they are terminal, and terminal card content matches
   today's ordinary path, including the mixed batch.
2. Fencing holds:
   - A terminal-first frame creates nothing.
   - A mismatched `jobId` is dropped.
   - Late `running` and terminal frames after retirement change nothing.
   - Session-load replay changes nothing.
   - The same raw tool call ID across a restart and across a same-ID reload
     produces distinct rows.
   - Grace expiry yields `unknown` and allows later settlement; a prompt
     inside the grace keeps jobs `running`.
3. Integration through lifecycle into the SQLite task store:
   - The origin turn comes from the launch generation.
   - A context reset settles shell and subagent rows as `unknown`, and
     existing Claude, Cursor, and OpenCode reset results are unchanged.
   - Process end yields `ended`.
   - Accounting and session state are unchanged.
   - Card content after reload is correct.

## Verification

From the Kandev root:

~~~bash
(cd apps/backend && go test -trimpath -race ./internal/agentctl/server/adapter/transport/acp -run 'TestOMP' -count=1)
(cd apps/backend && go test -trimpath -race ./internal/agent/runtime/lifecycle -run 'Test(OMPBackground|ContextReset)' -count=1)
(cd apps/backend && go test -trimpath -race ./internal/orchestrator ./internal/task/service ./internal/task/repository/sqlite -run 'Test(OMPBackground|BackgroundWork)' -count=1)
make -C apps/backend lint
git diff --check
~~~

Use TDD with `TestOMPJobTrackerReplay`, `TestOMPJobCardRouting`,
`TestOMPJobScopeFencing`, `TestOMPJobPromptGrace`,
`TestOMPBackgroundContextReset`, and `TestOMPBackgroundTaskRowEndToEnd`.

## Files likely touched

- New `acp/omp_background.go` and `acp/omp_background_test.go`.
- `acp/adapter_tools.go` (tracker tap and post-terminal `in_progress`
  suppression).
- `acp/adapter_prompt.go` (prompt open and close hooks, barrier, sweep
  exclusion).
- `acp/adapter.go` and `acp/adapter_updates.go` (incarnation, epoch, and the
  load guard).
- `internal/agent/runtime/lifecycle/execution_context_reset.go` and its tests.
- An orchestrator or task-service integration test.

## Dependencies

Task 01 fixtures.

## Risks

- The recorder must keep the stored origin when a later observation carries
  none. Assert this; do not add an OMP branch.
- Widening the context-reset filter to shell must not change other adapters'
  results. The integration test asserts their existing outcomes.

## Parallelism

sequential

## Results

Not started.
