---
id: "01-omp-job-recognition"
title: "Recognize and settle OMP async jobs"
status: pending
wave: 1
depends_on: []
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

# Task 01: Recognize and settle OMP async jobs

## Summary

Turn OMP `details.async` launch results into shared workloads. Settle them from
later OMP job updates. Leave the launch card as a completed launch.

## In scope

- Record replay fixtures from fresh `omp` 19.x runs with the `acp-debug`
  tooling: launch, in-prompt completion, failure, cancelled job, cancel during
  the wait, a late terminal update in a later prompt, `task` batch, and `eval`.
  Store them under the ACP package `testdata/`.
- Add `omp_background.go` with `ompAgentID`, a pure `details.async` reader, and
  an OMP `ResultRecognizer` registered through `backgroundlaunch`.
- Extend the result-phase recognizer contract to return the workload kind.
  Make `confirmBackgroundLaunch` stamp that kind without a provider branch.
  Keep the Claude and OpenCode results unchanged.
- Use the launch `toolCallId` as work and run identity, the unverified identity
  stamp, and inspection-only capabilities. Derive titles as the design
  specifies.
- Route later updates for a retained OMP binding to workload observations only.
  Do not change the launch card's status, arm the async-turn finalizer, or
  count them as foreground tools. A terminal update emits one terminal
  observation and appends the result text to the card's output.
- At prompt end without a release handoff, mark running OMP workloads unknown
  through a generalized per-agent prompt-end policy. Reuse the OpenCode settle
  function instead of copying it. Keep the binding so a later terminal update
  settles the run.

## Out of scope

Release on `promptRequired` (task 02), mock fixture, E2E, docs (task 03), and
job controls or output streaming.

## Acceptance

1. Replayed launch and completion frames produce one running shell workload and
   then exactly one completed observation for the same work ID. The launch card
   stays completed and receives the result text.
2. A cancel-during-wait fixture produces `unknown`. A later in-prompt terminal
   update for the same launch settles it with the reported state. A reused
   `bg_1` from a new execution creates a separate workload.
3. A `task` batch produces one subagent workload. Malformed or missing
   `details.async`, other agents, and a disabled `features.agentBackgroundWork`
   produce no workload and keep the current tool events.

## Verification

From the Kandev root:

~~~bash
(cd apps/backend && go test -trimpath -race ./internal/agentctl/server/adapter/transport/acp ./internal/agentctl/server/adapter/transport/acp/backgroundlaunch -run 'Test(OMPBackground|OMPJob|BackgroundLaunch|OpenCodeBackground|OpenCodeLegacyBackground|StampBackgroundShellWork)' -count=1)
(cd apps/backend && go test -trimpath -race ./internal/task/service ./internal/orchestrator -run 'TestBackgroundWork' -count=1)
make -C apps/backend lint
git diff --check
~~~

Use TDD. Write `TestOMPBackgroundLaunchIdentity`,
`TestOMPJobUpdateDoesNotReopenLaunch`, `TestOMPJobLateTerminalSettlesUnknown`,
and `TestOMPJobIdentityIsExecutionScoped` against the adapter-to-observation
boundary.

## Files likely touched

- New `internal/agentctl/server/adapter/transport/acp/omp_background.go` and
  `omp_background_test.go`, plus `testdata/omp/*.jsonl`.
- `backgroundlaunch/registry.go` and `registry_test.go` (kind in the result
  phase).
- `opencode_background.go` (`confirmBackgroundLaunch`, generalized prompt-end
  settle), `adapter_tools.go` (retained-binding routing), and
  `adapter_async_complete.go` (exclude OMP job updates from the finalizer).
- `background_launch_extensibility_test.go` for the extended contract.

## Dependencies

None.

## Risks

- `protectActiveBackgroundWorkForHandoff` and `IsActiveBackgroundWork` may
  treat unverified work differently. Check both before relying on retention.
- The orchestrator may reject a tool update that changes a completed card's
  output. Prefer an output-only enrichment on the existing message path over a
  status change.
- `eval` launches may normalize to a shell payload with no command. Title
  derivation must not panic on a missing command.

## Parallelism

sequential

## Inputs

- [Design](../../specs/agents/system-design/background-work-omp.md)
- [Evidence](protocol-evidence.md)
- Existing `opencode_background.go`, `normalize_background_test.go`, and
  `background_launch_extensibility_test.go`.

## Results

Not started.
