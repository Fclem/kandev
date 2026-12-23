---
id: "03-background-wait-release"
title: "Verify delivery during an OMP background wait"
status: blocked
wave: 3
depends_on:
  - "02-omp-job-tracker"
  - "05-non-admission-fence"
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
  - ../../specs/agents/system-design/background-work-omp-wait-delivery.md
---

# Task 03: Verify delivery during an OMP background wait

## Summary

Prove that a message sent during an OMP background wait reaches the agent
through the steering work's existing `injected` path. This holds once OMP
ships the primitive proposed in
[can1357/oh-my-pi#20967](https://github.com/can1357/oh-my-pi/issues/20967).
Also prove that OMP versions without the primitive keep today's queue
behavior. Kandev adds no release code.

This is part of the deferred steering release, not a gate on the independent
visibility release (01, 02, 04).

## In scope

- Diagnostics: record `_meta.steering.backgroundWait` and
  `_meta.steering.failedIsNonAdmission` from the initialize result in the
  capability span and the adapter initialized log. Delivery itself does not
  branch on them. Work order 05 owns the runtime non-admission fence.
- Record a `steering-during-wait` fixture with the `acpdbg script` mode
  against the first OMP release that ships the primitive. Use the pause
  extension, the job gate, and the runtime marker from the
  [evidence procedure](protocol-evidence.md#reproducible-capture-procedure),
  and name the release's pause hook. The fixture records the admission path
  and the model-context deliveries. For the before-admission and
  after-admission race orderings, cite OMP's deterministic upstream test, or
  use barrier hooks if the release exposes them. A concurrent-gate run with
  the real binary is smoke only. Goal preservation (AC-013.2) needs evidence:
  either the supporting release's own regression for #20967 acceptance test
  2, or a goal-enabled probe in the capture extension that records goal state
  before and after paused-run admission and finds no `goal_paused` entry.
  Also record a 19.0.0 fixture of `promptRequired` during a wait.
- Wait-specific contract tests through adapter and lifecycle. These reuse the
  steering work's generic outcome tests instead of duplicating its matrix.
  - `injected` during a held wait: one user message in the running turn, a
    dispatched result, jobs still `running`, a wake in the same turn, one turn
    completion, and workflow completion once. Before the old turn ends, no
    client-initiated release RPC is sent: no `session/cancel` and no second
    `session/prompt`.
  - `promptRequired` during a held wait: the declined path puts the message
    at the queue head, and the existing queue policy then delivers it,
    checked with a next-message marker. No client-initiated release RPC is
    sent before the old turn ends.
  - Steering off or not advertised during a held wait: no steering request,
    the message queues, and no release RPC is sent.
  - Explicit cancel during a held wait: the one user-authorized
    `session/cancel` is sent. With the queue held, the job then completes, and
    no job-triggered or synthetic agent turn starts. Both orderings of the
    cancel against a declined insert assert only what the queue and steering
    contracts already define.
  - A lost steering reply after admission: the outcome is uncertain, there is
    no retry, and the message appears once.
  - `SteerEligible` stays true during an OMP background wait, because
    foreground activity stays `Generating`.

- Extend task 04's desktop and phone fixture coverage with steering enabled.
  An `injected` turn replies before the held job finishes, without cancellation
  or a second prompt; the same prompt then carries the job wake, the unsent
  draft survives, and the turn completes once. A `promptRequired` response
  keeps the message queued until the original turn ends. Record a separately
  labelled real-binary steering smoke on the supporting OMP release and update
  the public docs to identify when same-turn delivery is available.

## Out of scope

Any Kandev-side cancel-and-reprompt release, steering negotiation, the
non-admission rule's implementation, queue routing, and UI changes.

## Acceptance

1. The `injected` fixture passes the contract test, and no release RPC is
   sent.
2. The `promptRequired`, steering-off, explicit-cancel, and lost-reply cases
   pass as specified, with no message lost or duplicated.
3. Eligibility is proven through the real event path. Desktop and phone
   steering E2E and the real-binary steering smoke pass.

## Verification

From the Kandev root:

~~~bash
(cd apps/backend && go test -trimpath -race ./internal/agentctl/server/adapter/transport/acp -run 'TestOMPSteeringDuringWait' -count=1)
(cd apps/backend && go test -trimpath -race ./internal/agent/runtime/lifecycle ./internal/orchestrator -run 'Test(OMPSteeringDuringWait|SteerEligible)' -count=1)
pnpm --dir apps/web e2e:run --host --shards 1 --project chromium tests/task/omp-background-wait-steering.spec.ts
pnpm --dir apps/web e2e:run --host --shards 1 --project mobile-chrome tests/task/mobile-omp-background-wait-steering.spec.ts
make -C apps/backend lint
git diff --check
~~~

## Files likely touched

- `acp/session_steering.go` from the steering work (diagnostic only).
- New `acp/testdata/omp/steering-during-wait*` fixtures and
  `acp/omp_steering_wait_test.go`.
- A lifecycle or orchestrator contract test.
- `apps/web/e2e/tests/task/omp-background-wait-steering.spec.ts`,
  `mobile-omp-background-wait-steering.spec.ts`, and `docs/public/agents-and-profiles.md`.

## Dependencies

- Tasks 02, 04 and 05.
- The delivered OMP steering work, task "OMP mid-turn steering via
  \_session/steering".
- An OMP release that ships the behavior proposed in
  [can1357/oh-my-pi#20967](https://github.com/can1357/oh-my-pi/issues/20967).

Status stays `blocked` until that release exists and upstream confirms that
`failed` and `promptRequired` mean non-admission, and that failures after
admission stay with the open prompt (design: rollout precondition). The 19.0.0
queueing contract can be tested before then.

## Risks

Upstream may choose a different wire shape. If so, update the design,
requirements, and this work order before implementation. Do not adapt
silently.

## Parallelism

sequential

## Results

Blocked (2026-11-29) on three dependencies, none of which is present: the OMP
steering implementation (only its design exists, on
`feature/omp-mid-turn-steerin-83e` at `dfd9e676b3`/`012a7427e9`; this
checkout has no `_session/steering` client), work order 05 (blocked on the
same), and an OMP release with can1357/oh-my-pi#20967. Work order 02 is only
partly done. Nothing was implemented.
