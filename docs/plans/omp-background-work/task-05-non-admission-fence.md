---
id: "05-non-admission-fence"
title: "Runtime non-admission fence for OMP steering failures"
status: pending
wave: 2
depends_on: []
plan: "plan.md"
requirements:
  - REQ-AGENTS-BACKGROUND-WORK-013
acceptance_criteria:
  - AC-AGENTS-BACKGROUND-WORK-013.8
system_design:
  - ../../specs/agents/system-design/background-work-omp.md
---

# Task 05: Runtime non-admission fence for OMP steering failures

## Summary

Make sure a `failed` steering reply can never resend a message that a
supporting OMP release already admitted. A peer that advertises
`_meta.steering.backgroundWait` without `_meta.steering.failedIsNonAdmission`
gets `failed` mapped to uncertain. This fence does not wait for upstream.

## In scope

- Read both advertisement flags at initialize, next to `steering.supported`,
  using fail-closed JSON-boolean parsing.
- In the delivered steering work's outcome mapping (`acp/session_steering.go`),
  map `failed` from such a peer to an uncertain error instead of
  `SteerResult{Failed}`. `promptRequired`, `injected`, and peers without
  `backgroundWait` keep their current mapping.
- If the steering work already ships an equivalent rule, do not duplicate it.
  Add only the regression test below.

## Out of scope

Steering negotiation, any other outcome, queue routing, and UI changes.

## Acceptance

1. A fake peer advertising `backgroundWait` without `failedIsNonAdmission`
   returns `failed`. Through agentctl, lifecycle, and the orchestrator, the
   steer is reported uncertain, nothing is inserted in the queue, and the user
   message appears once.
2. With `failedIsNonAdmission: true`, or without `backgroundWait`, `failed`
   keeps the steering work's requeue behavior.
3. Malformed flags fail closed: `failed` maps to uncertain whenever
   `backgroundWait` is true.

## Verification

From the Kandev root:

~~~bash
(cd apps/backend && go test -trimpath -race ./internal/agentctl/server/adapter/transport/acp -run 'TestOMPSteeringNonAdmission' -count=1)
(cd apps/backend && go test -trimpath -race ./internal/agent/runtime/lifecycle ./internal/orchestrator -run 'TestOMPSteeringNonAdmission' -count=1)
make -C apps/backend lint
git diff --check
~~~

## Files likely touched

- The steering work's `acp/session_steering.go` and its tests.
- A lifecycle or orchestrator regression test.

## Dependencies

The delivered OMP steering work. If it is absent, stop and report.

## Risks

The flag names are a proposal on can1357/oh-my-pi#20967. If upstream chooses
different names, update this work order and the design together before
supporting that release.

## Parallelism

sequential

## Results

Not started.
