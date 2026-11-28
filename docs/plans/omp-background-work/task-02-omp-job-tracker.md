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
  `features.agentBackgroundWork`. The ACP client callback stamps each
  notification at ingress as `live` or `load-replay`, with mode transitions in
  the same FIFO and applied before replay suppression or any tool-state
  mutation. `load-replay` frames cannot create, mutate, or rebind anything.
  For `omp-acp`, a same-handle restore starts only after the previous
  prompt's `session/prompt` response was observed, and it holds `promptGate`
  from before the restore RPC until after the mode flip. If that response was
  never observed, for example after an unacknowledged cancel, the restore is
  rejected until the transport is replaced. A load returns to `live` only on
  its own response watermark or on transport replacement. A local timeout or
  error leaves the handle in `load-replay` for the life of the transport.
- Bindings and observations, keyed by the launch triple (type, launching tool
  call ID, `jobId`):
  - Create a binding only when an unseen triple first arrives as `running`
    and ownership is unambiguous: one live-started invocation on that raw call
    ID in the scope. An unseen triple that first arrives terminal creates
    nothing, and a `running` frame for a retired triple is dropped.
  - Live `running` evidence for an `unknown` binding returns it to
    `running`.
  - On a terminal state, emit one terminal observation, mapping cancelled to
    interrupted. Include the exit code only when it is an integer. Take
    snapshot output from the job result in `rawOutput` for `bash` only, and
    for `eval` only if the fixture proves it. For `task`, output is
    unavailable. Set `OutputTruncated` from OMP's structured truncation detail
    or from the UTF-8-safe 64 KiB cap.
  - Increase the revision on every observation, and set the additive flags
    `InspectionOnly` and `RequiresCurrentNativeSession` with the emitting
    native session ID. Carry the binding's immutable launch association on
    every observation: the source call ID, `LaunchSubmissionID` (stamped by
    agentctl from `deliveryPromptByGeneration` at creation), and
    `LaunchPromptGeneration` with `LaunchCounterEpoch`. Lifecycle creates a
    random epoch with each `AgentExecution` object and passes it with each
    prompt. `AgentEvent.PromptGeneration` stays 0.
  - Coalesce: one pending slot per binding, newest revision wins, emitted by
    a drainer outside the tracker mutex.
  - Keep the scope's seen triples with no eviction, and keep retired scopes'
    final projections for the adapter's life.
  - Implement `BackgroundWorkProvider.BackgroundWorkSnapshot`: the latest
    observation of every held binding, retired scopes included.
- Lifecycle fence: `handleAgentEventState` drops flagged
  `BackgroundWorkUpdated` events whose native session ID is not the
  execution's current one. A `ResetRetirement` projection in a terminal or
  `unknown` state is accepted from the execution's own stream whatever the
  current native session is, including during and after a later reset; a
  flagged `running` projection is rejected.
- Stream dispatch: `BackgroundWorkUpdated` events stop cancelling
  clarification watchdogs and recording foreground progress in
  `event_handlers_streaming.go`. This change is generic.
- Inspection transport: `InspectionOnly` events use the ordinary sequenced
  event path and the delivery journal. They have no submission owner, like
  `EventTypeMCPStartupWarning` in `deliverySubmissionIDForEvent`. The ordered
  writer never calls `waitForDeliveryCapacity` for them: it admits one only
  while the stream and journal stay within half of their logical limits
  after the append, and otherwise, or on `ErrStreamFull` or `ErrJournalFull`,
  hands it back to the binding's pending slot and continues. Held slots are
  re-offered when `applyDeliveryCapacityLocked` reports freed capacity.
- Task store: for observations with a positive adapter revision, apply a
  conditional write before reconciliation. A greater revision applies, an
  equal one is a no-op except that it may fill an unset origin, and a lower
  one is dropped. Workload and run are updated in one transaction. The
  orchestrator publishes only the committed projection.
- Snapshot reconcile: wire the pull path (agentctl route, client method,
  lifecycle `GetBackgroundWorkSnapshot`). The orchestrator applies snapshot
  entries through the conditional write when a durable stream attaches to a
  retained process, after a reset commits, with bounded backoff after a
  task-store refusal, and when a submission settles while a row of that
  execution has an unresolved origin. No in-memory retry set.
- Settlement serialization: OMP observation writes, snapshot entries
  included, and process-end settlement hold the per-session lock that
  `settleBackgroundWorkLocked` runs under. After settlement ended an
  execution, a later write for it records `ended` with an unknown outcome,
  never `running` or `unknown`.
- Serialize validation, state, and revision under one tracker mutex: frames,
  prompt open and close, token-checked grace expiry, and scope changes.
- Card routing: read raw `details.async` before the normalizer mutates call
  state. A `tool_call` makes a new invocation current for its raw call ID.
  - Frames whose triple is bound to an earlier invocation are job evidence
    only and are never forwarded, including before the current invocation's
    first async frame.
  - For the current invocation, forward bound frames until the card is
    terminal. After that, every frame for a bound or retired job, including
    the terminal frame, is job-only and never forwarded.
  - Unbound frames on an unambiguous invocation follow the ordinary tool path
    before the card is terminal, so the tool's own result is preserved. After
    the card is terminal, they are dropped. On an ambiguous raw call ID,
    unbound frames follow today's path unchanged and create no row.
  - No card content is promised, and transcript identity is unchanged.
- Scope: (adapter incarnation ID, native ACP session ID). IDs are `omp:` plus
  a hash of (incarnation, native session ID, type, call ID, `jobId`). A
  same-handle resume keeps the scope. Lifecycle fills a missing origin from
  the submission record for `LaunchSubmissionID`, using a validated
  `TerminalTurnID` as positive evidence. It uses `LaunchPromptGeneration`
  only when the current counter epoch equals `LaunchCounterEpoch`.
  Otherwise the origin stays unset, with no card fallback, and the
  orchestrator remembers the submission ID so the reconcile that follows its
  settlement fills the origin.
- Liveness:
  - Run `ompJobPromptGrace` after the prompt's notification barrier. Only a
    prompt opening, a native session change, or close invalidates the timer's
    token. At expiry, move only the bindings still `running` to `unknown`.
  - On a context reset or replacement, reproject the final state of every
    old-scope binding at a new revision, stamped with the committed
    replacement session, following Cursor's pattern in
    `opencode_plugin_claims.go`. Retired bindings re-emit their terminal
    observation, and all others are emitted as `unknown`. These projections
    carry a `ResetRetirement` flag. `isContextResetRetiredWorkProjection`
    admits flagged projections in any state and of any kind. Unflagged
    old-session events stay rejected.
  - Exclude OMP bindings from the generic prompt-end sweep and from the
    OpenCode settle.
  - A backend-only restart with retained processes leaves rows and tracker
    scope intact. Verified process death settles rows as `ended`.
- Titles from structured input with fallbacks.

## Out of scope

Delivery during a wait (task 03), `backgroundlaunch` registration, payload
stamping, and any new card-mutation path.

## Acceptance

1. Replaying the fixtures, with each emission drained before the next frame,
   yields exactly one running and one terminal observation per job, with the
   mapped state, snapshot output, and strictly increasing revisions. With the
   drainer blocked while `running` and terminal coalesce, one final row
   persists with the original launch association. After the card is terminal,
   no frame for its job is forwarded as a tool update. A real terminal job
   frame, arriving while a later prompt's clarification watchdog is armed,
   settles the workload, emits no tool update, and leaves the watchdog armed.
2. Fencing holds:
   - A terminal-first frame creates nothing.
   - Late `running` and terminal frames after retirement change nothing.
   - Within one scope, a task launch that reuses a retired bash `jobId` gets
     its own row.
   - Launch A, then a `tool_call` B on the same raw call ID, then a late
     terminal A before B's first async frame, then B's launch and terminal B:
     A settles without any tool update being forwarded. B's tool events and
     its persisted transcript are the same as with no late A.
   - Ambiguity variants:
     - A's launch was missed during a load, B starts on A's raw call ID, and
       A sends a `running` or terminal frame before B's first async frame. No
       binding or row forms, B's origin is untouched, and the frames follow
       today's tool path.
     - A zero-registration mixed batch: the blocking child's result reaches
       the card, and no row is created.

     All of these are driven through lifecycle and the persisted transcript.
   - `load-replay` frames create, mutate, and rebind nothing, including replay
     of an already-bound triple. In a resume-to-load fallback with a delayed
     worker, queued live resume frames are still observed. In a load-to-live
     transition, a delayed replay frame changes nothing. After a same-handle
     load times out locally, replay that the peer sends after the caller
     returned changes nothing, including when an unrelated RPC is answered
     between two replay frames. A prompt requested during a restore waits for
     the gate, and its first live update after the flip is observed as live.
     A restore requested while a prompt is open waits for its response. After
     a withheld cancel acknowledgement, a same-handle restore is rejected,
     and a terminal job frame from the still-open remote prompt is still
     observed live.
   - Cancel, then grace to `unknown`, then a later prompt with a fresh
     `running` frame returns the same row to `running`, and a terminal frame
     then settles it.
   - Truncation is flagged both from OMP's structured detail and from the
     local cap, each independently.
   - The same `jobId` after a restart creates a distinct row.
   - Grace expiry yields `unknown` and allows later settlement, and a prompt
     inside the grace keeps jobs `running`. With two jobs, A settling at the
     prompt-close boundary does not stop B from becoming `unknown` on
     schedule.
   - The task terminal status text, and inline-child text in a mixed batch,
     are never stored as task output.
   - A delayed pre-expiry HTTP snapshot does not bring back the running chip.
     This is tested in `use-background-work-race.test.ts` with the revisions
     the tracker produces. If that test fails, the fix belongs in the existing
     revision guard, not in an OMP branch.
3. Integration through lifecycle into the SQLite task store:
   - The origin turn comes from `LaunchSubmissionID`, or from
     `LaunchPromptGeneration` within the same counter epoch. A reset that
     withheld the launch observation still yields a repaired row with the
     right call and turn. Repair after the generation was evicted, with a
     reused raw ID, leaves the origin unset. Retained remote recovery with the
     same `AgentExecutionID`, a missing launch origin, and a reused generation
     resolves through the submission or stays unset, and never takes the
     later turn. On a rebuilt execution, launch and terminal observations that
     arrive before the originating submission settles leave the origin unset;
     after settlement the origin appears with no further OMP frame.
   - Launch and settlement observations travel on the real negotiated durable
     stream, and ordinary text and completion that arrive after them still
     deliver.
   - Store ordering: with `unknown@2` committed, a stalled older write and an
     out-of-order delivery of `running@1` leave both SQLite and the browser on
     `unknown@2`.
   - Acknowledged but uncommitted: the backend dies after stream projection
     and before the workload commits, once on the reset-buffer path and once
     on a task-store refusal. After restart, the attach reconcile against the
     retained process restores the latest row.
   - A terminal-only task-store refusal, then storage recovery: the backoff
     reconcile commits the terminal row, and a fresh viewer read shows it
     without a reset or a second provider terminal.
   - Refused `running@1`, then verified process death and settlement, then
     the delayed reconcile write: the row is `ended`, never `running`.
   - A disconnect after the reset reply and before the retirement observation
     is delivered: after reconnect, journal replay settles the old row with no
     further provider frame.
   - Reset A to B with A's retirement held, then B to C: the retirement
     released during the second reset's drains, and separately after it,
     ends A's rows. An unflagged A frame and a flagged `running` are rejected.
   - The real journal held at its logical capacity boundary with the backend
     detached, plus pending inspection updates and a reset that reprojects
     every historical binding: foreground text and completion still journal,
     inspection updates are held rather than awaited, and reconnect delivers
     the held updates.
   - A terminal observation for a job launched in prompt A, delivered while
     cancellation of prompt B is in progress, settles the row.
   - On the real different-ID reset path, OMP rows become `unknown`, including
     when grace fires while `session/new` is blocked.
   - The replacement-stamped retirement projection itself is delivered before
     lifecycle commits, and it persists in both terminal and `unknown` states.
   - An old terminal observation held until the reset starts, and separately
     until after the final drain, still leaves the row terminal. In both, no
     old row stays `running` and no successor row changes.
   - A late old-session delivery after the final drain is rejected, and an
     observation created under the old handle and injected after the final
     drain changes nothing.
   - The existing stale-monitor test and the Claude, Cursor, and OpenCode
     reset results are unchanged.
   - Verified process death yields `ended`. A backend-only restart with
     retained processes keeps rows, and later evidence settles them.
   - A workload-only observation through the real stream dispatcher, with an
     armed clarification watchdog, updates the row and leaves the fallback
     armed.
   - Accounting and session state are unchanged.
   - Persisted transcript rows match today's behavior for the same frames,
     except that post-launch job frames no longer reach the card.

## Verification

From the Kandev root:

~~~bash
(cd apps/backend && go test -trimpath -race ./internal/agentctl/server/adapter/transport/acp -run 'Test(OMP|CursorShellWatchNativeResetRetiresRunningBinding|OpenCodePluginClaimsAreClearedOnSessionTransition)' -count=1)
(cd apps/backend && go test -trimpath -race ./internal/agent/runtime/lifecycle -run 'Test(OMPBackground|ContextReset|FinishContextResetReturnsEventsBufferedDuringFinalization|Manager_ResetAgentContext_ReappliesSessionRuntimeConfig|Manager_ResetAgentContext_DelayedProviderSessionIsFenced)' -count=1)
(cd apps/backend && go test -trimpath -race ./internal/orchestrator ./internal/task/service ./internal/task/repository/sqlite ./internal/agentctl/server/process ./internal/agentctl/server/api ./internal/agent/runtime/agentctl -run 'Test(OMPBackground|BackgroundWork|ClarificationWatchdog|HandleAgentStreamEvent_CancelsClarificationWatchdogs|DeliverySubmission|InspectionOnly)' -count=1)
(cd apps/web && pnpm exec vitest run hooks/domains/session/use-background-work-race.test.ts)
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
- `acp/adapter.go` and `acp/adapter_updates.go` (incarnation, native session
  attribution, and the load guard).
- `internal/agent/runtime/lifecycle/execution_context_reset.go` and its tests.
- An orchestrator or task-service integration test.

## Dependencies

Task 01 fixtures.

## Risks

- The recorder must keep the stored origin when a later observation carries
  none. Assert this; do not add an OMP branch.
- If the context-reset filter is widened to shell, it must not change other
  adapters' results. The integration test asserts their existing outcomes.

## Parallelism

sequential

## Results

Not started.
