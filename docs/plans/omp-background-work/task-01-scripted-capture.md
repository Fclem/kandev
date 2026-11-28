---
id: "01-scripted-capture"
title: "Scripted ACP capture and OMP replay fixtures"
status: pending
wave: 1
depends_on: []
plan: "plan.md"
requirements:
  - REQ-AGENTS-BACKGROUND-WORK-012
  - REQ-AGENTS-BACKGROUND-WORK-013
acceptance_criteria:
  - AC-AGENTS-BACKGROUND-WORK-012.1
  - AC-AGENTS-BACKGROUND-WORK-012.2
  - AC-AGENTS-BACKGROUND-WORK-012.4
  - AC-AGENTS-BACKGROUND-WORK-013.3
system_design:
  - ../../specs/agents/system-design/background-work-omp.md
---

# Task 01: Scripted ACP capture and OMP replay fixtures

## Summary

Add the `acpdbg script` sub-command and record the OMP fixtures listed in the
protocol evidence, so later work orders replay reproducible frames.

## In scope

- `acpdbg script --steps <file.json> [shared flags] <agent>` with the actions
  `prompt` (optionally non-blocking and named), `ext`, `cancel`, `await_frame`
  (JSON path equality plus timeout), `await_result`, and `sleep`. Permission
  requests are answered `allow_always`. Every frame is written to the existing
  JSONL recorder.
- Record each fixture in the
  [capture table](protocol-evidence.md#reproducible-capture-procedure) with an
  isolated `PI_CODING_AGENT_DIR` under `~/.cache/tmp` and unique job markers.
  Store the steps file and the JSONL under
  `apps/backend/internal/agentctl/server/adapter/transport/acp/testdata/omp/`.
  Each JSONL header records the `omp` version, settings, and steps.
- If a shape cannot be produced, record why in the evidence and the work order
  Results rather than fabricating it. The mixed task batch is the likely case.
- Update the `acpdbg` README.

## Out of scope

Adapter behavior, Kandev runtime changes, and Kandev-level smoke runs.

## Acceptance

1. `acpdbg script` unit tests cover step ordering, `await_frame` matching and
   timeout, non-blocking prompts, ext calls, and cancel.
2. Every fixture that can be produced is committed with its steps file, and its
   marker appears where the evidence table says it must.
3. The `cancel-wait` fixture shows the marker answered by the follow-up
   prompt, so it proves that results reach the next prompt's context.

## Verification

From the Kandev root:

~~~bash
(cd apps/backend && go test -trimpath ./cmd/acpdbg ./internal/agent/acpdbg -count=1)
make -C apps/backend build-acpdbg
(cd apps/backend && go vet ./cmd/acpdbg ./internal/agent/acpdbg)
git diff --check
~~~

## Files likely touched

- `apps/backend/cmd/acpdbg/main.go`, `README.md`, and tests.
- `apps/backend/internal/agent/acpdbg/` (new `script.go`, recorder reuse).
- New `apps/backend/internal/agentctl/server/adapter/transport/acp/testdata/omp/*`.
- `docs/plans/omp-background-work/protocol-evidence.md` (fixture results).

## Dependencies

None. Recording needs real provider credentials in the environment.

## Risks

Model behavior is nondeterministic. Use barriers instead of timing, and retry
a capture rather than editing frames by hand.

## Parallelism

sequential

## Results

Not started.
