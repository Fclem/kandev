---
status: draft
system: agents
created: 2026-11-28
requirements:
  - REQ-AGENTS-BACKGROUND-WORK-013
---

# OMP delivery during a background wait

## Purpose and boundaries

This design covers how a user message reaches an Oh My Pi (`omp-acp`) agent
while its prompt is held open by background jobs. Job tracking is in
[OMP background work](background-work-omp.md), whose verified provider
behavior (facts 1 to 7) this design cites.

The separate OMP session steering work owns `_session/steering`, the
`features.acpSessionSteering` gate, `SteerEligible`, outcome routing, and
declined-steer requeue. Its documents are
`docs/specs/platform/{requirements,system-design}/acp-session-steering.md`,
designed on branch `feature/omp-mid-turn-steerin-83e`; this design assumes
that work is delivered. Delivery during a wait depends on an upstream OMP
primitive. Kandev adds no release code. Orchestrator admission, queueing,
Send Now, turn capacity, and workflow placement do not change.

## Requirement mapping

Requirements: [OMP background work](../requirements/omp-background-work.md).

| Requirement | Design sections |
| --- | --- |
| REQ-AGENTS-BACKGROUND-WORK-013 | Why Kandev does not release the wait itself; Proposed OMP primitive; Non-admission contract; Kandev behavior; Gating |

## Why Kandev does not release the wait itself

A Kandev-side release would send `session/cancel` and then a new
`session/prompt` (facts 5 and 6). Plan review round 3 checked this against the
`omp` 19.0.0 source and showed it cannot be made correct over ACP:

- OMP's cancel calls `AgentSession.abort` as a user interrupt. That pauses an
  active OMP goal (`goals/runtime.ts`, `onTaskAborted`), so the user's goal
  would stop while the Kandev turn looked uninterrupted.
- The cancelled prompt unsubscribes at once. The new prompt subscribes only
  after the predecessor's cleanup finishes. A job that ends in that gap folds
  into context with no wake and no live frame.
- The pinned ACP SDK cannot acknowledge a bounded write separately from the
  full RPC response. The steering reply could therefore not report the
  successor's delivery definitely.

The user chose an upstream primitive instead.

## Proposed OMP primitive

In OMP 19.0.0, the native agent run stays open while it is paused for async
work, and OMP tracks that pause explicitly (`awaitingAsyncWork` in
`session/agent-session.ts`). Model idleness (`ctx.isIdle()`) is a different
thing: it is only the negation of `isStreaming`. The primitive therefore
targets the explicit async-wait pause, not idleness:

- When `_session/steering` arrives while the ACP prompt turn is open,
  unsettled, and not cancel-requested, and its run is paused at the
  async-work wait, OMP admits the message into that paused run. It resumes
  the run at the wait boundary, as a job delivery does. It does not open a
  second logical run. It returns `{ outcome: "injected", queue }`.
- The run continues to wait for the remaining jobs afterward. The prompt ends
  with `end_turn` as usual.
- Admission happens on OMP's event loop. A job that completes at the moment
  of admission is delivered exactly once, either together with the message or
  as a wake in the same prompt.
- OMP advertises the behavior as `_meta.steering.backgroundWait: true` beside
  `supported`. Outside an async-wait pause, the existing `promptRequired`
  meaning is unchanged.

The proposal, evidence, and acceptance tests are filed upstream; the plan
links the issue.

## Non-admission contract

Kandev resends a declined OMP steer only on positive proof of non-admission.
The rule applies at runtime to every peer that uses `_session/steering`,
whatever its `backgroundWait` advertisement says. The upstream discussion
notes that older catch-all `failed` replies do not prove non-admission.
Delivery of `injected` does not depend on the flag, so a peer with a missing
or malformed advertisement could still admit a message and then reply
`failed`.

- `promptRequired` is retry-safe, because OMP returns it before any
  admission.
- `failed` is retry-safe only when the initialize result carries a
  well-formed `steering.failedIsNonAdmission: true`, which is requested
  upstream. Otherwise, including for OMP 19.0.0 and for any absent or
  malformed metadata, `failed` maps to uncertain: no resend, no queue insert,
  and the existing uncertain feedback.
- This changes the steering contract's AC-PLATFORM-ACP-SESSION-STEERING-002.3,
  which requeues every `failed`. The change is requested from the steering
  task. Work order 05 implements the fence at the adapter's steering outcome
  mapping if the steering code lacks it. It is not blocked on upstream.
- **Mixed versions:** the fence cannot live only in agentctl. A retained
  helper built with the steering work but without work order 05 replies
  with a bare `steer_outcome: failed`, shared by vendor `failed` and
  definite JSON-RPC rejections (steering design at `dfd9e676b3`). So
  agentctl carries the evidence to lifecycle as an additive
  `non_admission_proven: true` on the steer reply. It sets the field for a
  definite `-32601` or `-32602` rejection and for a `failed` from a peer
  that advertised `failedIsNonAdmission: true`. Lifecycle requeues a
  `failed` only with that field. A bare `failed`, as an older helper sends,
  is uncertain.
- The work order 05 regression uses a fake peer that records admission
  before replying `failed`. It covers absent, malformed, and `false` metadata.
  It counts provider submissions as well as transcript rows, because
  `wsAddMessage` records the row before dispatch: exactly one submission, one
  row, and no queue insert.
- Work order 03 additionally stays blocked until upstream confirms both
  guarantees for the release it verifies.

## Kandev behavior

- **With the primitive:** the steering work's `injected` path already
  delivers the message into the running Kandev turn. It records one user
  message, returns a dispatched result, and completes the turn once. Jobs
  keep their bindings, and the automatic reply arrives in the same turn
  (AC-013.1 to AC-013.3, AC-013.7). Kandev adds no adapter, lifecycle, or
  orchestrator code for the delivery itself. It reads `steering.backgroundWait`
  only for diagnostics.
- **Without the primitive** (OMP 19.0.0 and earlier): OMP returns
  `promptRequired`, and the steering work inserts the message at the queue
  head. From there, the existing auto-run, cancel, and workflow queue policy
  decides when it is sent (AC-013.4). This design adds no rule of its own.
  That includes the race between an explicit cancel and the declined insert:
  the steering and queue contracts own it.
- **Explicit cancel:** the ordinary cancel path applies. This design starts
  no job-triggered or synthetic wake. Queued messages keep the configured
  queue behavior (AC-013.6).
- **Delivery guarantees:** at most once and uncertain-outcome handling follow
  the steering work's contract (AC-013.8).

Steering eligibility requires the steering work's `Generating` foreground
activity. OMP sends no yield frame, so activity stays `Generating` during the
wait. Work order 03 tests this through the real event path. A message
delivered during the wait appears in the running turn through the steering
work's injected-message presentation; no UI component changes.

## Gating

- `features.acpSessionSteering` and the initialize result's top-level
  `_meta.steering.supported` gate every steering attempt (steering work). This
  design never enables that flag implicitly. E2E and smoke runs enable it
  explicitly.
- Delivery during a wait depends only on OMP's reply. An OMP without the
  primitive queues the message, which is today's behavior.

## Validation

Work order 03 owns delivery-during-wait verification against the first OMP
release with the primitive, work order 05 owns the non-admission fence, and
work order 04 owns the browser tests. Fixtures come from the `acpdbg script`
mode (work order 01).
