---
id: "05-non-admission-fence"
title: "Runtime non-admission fence for OMP steering failures"
status: blocked
wave: 2
depends_on: []
plan: "plan.md"
requirements:
  - REQ-AGENTS-BACKGROUND-WORK-013
acceptance_criteria:
  - AC-AGENTS-BACKGROUND-WORK-013.8
system_design:
  - ../../specs/agents/system-design/background-work-omp-wait-delivery.md
---

# Task 05: Runtime non-admission fence for OMP steering failures

## Summary

Make sure a `failed` steering reply can never resend a message that OMP may
have admitted. For every `_session/steering` peer, `failed` is retry-safe only
on positive evidence: a well-formed `_meta.steering.failedIsNonAdmission:
true`. Otherwise it maps to uncertain. This fence does not wait for upstream.

## In scope

- The adapter rule is owned by the steering package (design `566d33458a`,
  AC-PLATFORM-ACP-SESSION-STEERING-002.3/.4, its work orders 01, 03, 04):
  `failed` requeues only with negotiated top-level boolean
  `failedIsNonAdmission: true`; absent, false, or malformed is uncertain.
  This work order does not reimplement it.
- Carry the evidence to lifecycle: agentctl's steer reply gains an
  additive `non_admission_proven: true`, set for a definite `-32601` or
  `-32602` rejection and for a `failed` from a peer that advertised
  `failedIsNonAdmission: true`. Lifecycle requeues a `failed` only with that
  field, so a bare `failed` from a retained helper built without this work
  order is uncertain.
- Cross-boundary verification only: once the steering implementation
  lands, confirm its outcome map, Platform contract, and migrated mock and
  browser scenarios match the rule above, and add the regressions below.
  If the steering work also carries the evidence across agentctl to
  lifecycle, the item above is satisfied and is not duplicated.

## Out of scope

Steering negotiation, any other outcome, queue routing, and UI changes.

## Acceptance

1. A fake peer records admission and then replies `failed`. Run it with
   `failedIsNonAdmission` absent, `false`, and malformed (for example, a
   string). Through agentctl, lifecycle, and the orchestrator, each case is
   reported uncertain, with no queue insert, exactly one provider submission,
   and exactly one transcript row.
2. With a well-formed `failedIsNonAdmission: true`, `failed` keeps the
   steering work's requeue behavior, with one submission per attempt.
3. Whatever `backgroundWait` says, including absent or malformed, the result
   follows items 1 and 2.
4. `-32601` and `-32602` rejections still requeue, and the updated Platform
   requirements, generic tests, and migrated browser scenarios pass.
5. Mixed versions: a new backend paired with a helper that replies a bare
   `steer_outcome: failed`, without `non_admission_proven`, after one
   admission reports uncertain, with no resend and no queue insert.

## Verification

From the Kandev root:

~~~bash
(cd apps/backend && go test -trimpath -race ./internal/agentctl/server/adapter/transport/acp -run 'Test(OMPSteeringNonAdmission|SessionSteer)' -count=1)
(cd apps/backend && go test -trimpath -race ./internal/agent/runtime/lifecycle ./internal/orchestrator -run 'Test(OMPSteeringNonAdmission|SessionSteer|SteerDeclined)' -count=1)
python3 scripts/lint-spec-files.py --all
pnpm --dir apps/web e2e:run --host --shards 1 --project chromium tests/chat/acp-session-steering.spec.ts
make -C apps/backend lint
git diff --check
~~~

## Files likely touched

- The steering work's `acp/session_steering.go` and its tests.
- `docs/specs/platform/requirements/acp-session-steering.md` and
  `docs/specs/platform/system-design/acp-session-steering.md`, unless the
  steering task already amended them.
- The steering work's mock-agent `failed` scenario and
  `apps/web/e2e/tests/chat/acp-session-steering.spec.ts`.
- A lifecycle or orchestrator regression test.

## Dependencies

The delivered OMP steering work. If it is absent, stop and report.

## Risks

The flag name is a proposal on can1357/oh-my-pi#20967. If upstream chooses a
different name, update this work order and the design together before
relying on it. Until then, every OMP `failed` is uncertain, which trades
automatic retry for no duplicates.

## Parallelism

sequential

## Results

Blocked on the OMP steering implementation (2026-11-29). This checkout has
no `_session/steering` client: there is no `acp/session_steering.go`, no
initialize parsing of `_meta.steering`, and no OMP steer reply mapping. The
steering work exists only as a design on `feature/omp-mid-turn-steerin-83e`
(`dfd9e676b3`, `012a7427e9`). Per this work order's dependency rule, nothing
was implemented.
