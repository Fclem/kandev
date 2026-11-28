---
status: draft
system: agents
created: 2026-11-28
requirements:
  - REQ-AGENTS-BACKGROUND-WORK-012
---

# OMP background work projection and settlement

## Purpose and boundaries

[OMP background work](background-work-omp.md) defines the Oh My Pi
(`omp-acp`) job tracker: provider facts, bindings, card routing, identity,
and fencing. This design covers what happens after the tracker emits an
observation:
- transport through agentctl's delivery journal,
- the task-store projection,
- repair from tracker snapshots,
- liveness, reset retirement, and process-end settlement.

It extends [shared background work](background-work.md) and adds no table,
websocket event, or frontend state slice. The task store gains one additive
column.

## Requirement mapping

Requirements: [OMP background work](../requirements/omp-background-work.md).

| Requirement | Design sections |
| --- | --- |
| REQ-AGENTS-BACKGROUND-WORK-012 | Inspection observations; Liveness and settlement |

## Inspection observations

The tracker's events are workload-only inspection observations. They carry an
additive `InspectionOnly` flag and never take part in foreground ownership:

- **Transport:** they use the ordinary sequenced agent-event path and the
  delivery journal, like every other adapter's `BackgroundWorkUpdated` event,
  so the negotiated durable stream accepts them (`durableAgentEventIdentity`
  in `lifecycle/streams_events.go`). No side channel or transient frame is
  added.
  - `deliverySubmissionIDForEvent` treats them like
    `EventTypeMCPStartupWarning`: no submission owner, so they never cancel a
    specific prompt. A journal write failure is agentctl storage failure, and
    the existing global storage-failure state applies to every event.
  - The tracker holds at most one pending observation per binding, newest
    revision wins, and a drainer emits slots outside the tracker mutex.
  - **Capacity:** an inspection append never waits for journal capacity
    (`waitForDeliveryCapacity` in `delivery_pressure.go`). The ordered writer
    admits it only while the stream's and the journal's unacknowledged bytes,
    plus the event, stay within the inspection budget: half of each logical
    limit when one is set, otherwise a fixed 4 MiB. The production journal
    sets no logical limit (`process/manager.go`). Otherwise, or on
    `ErrStreamFull` or `ErrJournalFull`, the writer hands the observation
    back to its binding's pending slot and moves on. Foreground text and
    completion therefore never wait behind it.
  - A capacity generation counter increments on each successful
    `Journal.Acknowledge` in the delivery ACK handler and whenever
    `applyDeliveryCapacityLocked` frees capacity; each increment re-offers
    held slots. The writer reads the generation before an attempt and
    re-offers once more after parking if it changed, so an ACK that lands
    between refusal and parking is not lost.
  - The encoded event is bounded: title at most 1 KiB, output at most
    64 KiB, both UTF-8 safe. An event that exceeds the budget at zero
    occupancy is sent without output, with `OutputTruncated` set, so a
    terminal state is never stuck behind its own size.
- **Store writes:** a row keeps two revisions. `revision` stays the public
  projection revision and increases on every committed change, including
  settlement and origin enrichment. A new additive `adapter_revision` column
  keeps the last applied adapter revision; its migration is idempotent on
  SQLite and PostgreSQL. Inside the store's per-session background-work
  transaction (`beginBackgroundWorkTx`), an observation with a positive
  adapter revision applies only when it exceeds `adapter_revision`. An equal
  one may only fill an unset origin, and a lower one is dropped. Workload and
  run update together. Terminal precedence: a nonterminal observation never
  replaces a terminal row. A real outcome (`completed`, `failed`,
  `interrupted`) may replace `ended`, as the shared design allows for late
  terminal evidence; nothing replaces a real outcome. Observations without
  an adapter revision keep today's `background_work.go` behavior. The
  orchestrator publishes the committed projection only.
- **Projection worker:** stream acknowledgement follows the lifecycle
  callback, not the workload commit (`stream_event_processor.go`), and the
  callback runs before the stream processor takes the next event. OMP
  inspection writes therefore never run on that callback.
  - The orchestrator's `BackgroundWorkUpdated` handler hands an OMP
    observation to a per-execution projection worker and returns at once.
    The worker keeps a coalesced map (the highest adapter revision per work
    ID) and a dirty bit for snapshot requests. A stalled store transaction
    delays only that worker, never text or completion on the stream.
  - The tracker implements the existing optional
    `BackgroundWorkProvider.BackgroundWorkSnapshot`: the latest observation
    of every binding it holds, including retired scopes' final projections.
    The process manager keeps earlier subprocess incarnations' final
    projections until agentctl exits; memory is bounded by the jobs launched.
    Work order 02 wires the missing pull path: an agentctl route, a client
    method, and lifecycle `GetBackgroundWorkSnapshot`.
  - The dirty bit is set when a durable stream attaches to a retained
    process (the attach pass), after a reset commits or fails after native
    replacement, after a task-store refusal, and when a submission settles
    while a row of that execution has an unresolved origin. Setting it wakes
    the worker. The worker clears it before each pull, merges the snapshot
    into the map, and writes the map. It exits only when the map is empty
    and the bit is clear, so a trigger that lands during a pass always
    causes another pass. A failed pull or a refused write sets the bit again
    and retries with exponential backoff capped at 30 s, until the execution
    ends.
- **Prompt generation:** `AgentEvent.PromptGeneration` is 0 on these events,
  so the orchestrator's stream-generation and cancellation-ownership fences
  (`event_handlers_streaming.go`, `task_operations.go`) cannot drop them. The
  launch reference travels in separate observation fields. The execution and
  native-session fences still apply.
- **Foreground activity:** `event_handlers_streaming.go` neither cancels
  clarification watchdogs (`cancelClarificationWatchdogsForSession`) nor
  records foreground progress for a `BackgroundWorkUpdated` event. This rule
  applies to every adapter, because workload observations never prove that
  the foreground consumed a clarification answer.

## Liveness and settlement

OMP reports job evidence only while a prompt is open (facts 3 and 5 of the
tracker design).

- While a prompt is open in the current scope, bound jobs stay `running`.
- When the last prompt in the scope closes, the tracker starts
  `ompJobPromptGrace` (10 s, shortened in tests). The timer starts after that
  prompt's notification barrier.
  - A prompt that opens in the same scope cancels the timer.
  - A scope change or adapter close cancels it.
  - If the timer fires, every running binding emits `unknown` and stays
    bound, so a later terminal frame in a later prompt of the same scope
    settles the row (AC-012.5).
- On a context reset or replacement inside a live process, the tracker
  retires the old scope after the replacement native session is committed. It
  follows Cursor's pattern in `opencode_plugin_claims.go`: it keeps the old
  workload identity and stamps the observations with the committed session.
  - It reprojects the final state of every old-scope binding at a new
    revision. Retired bindings re-emit their recorded terminal observation.
    All others are emitted as `unknown`, including bindings already `unknown`
    inside the tracker. Either kind of observation emitted under the old ID
    during the reset window, or dropped by the native-session fence after
    commit, can be lost, and this pass repairs that. A re-emitted terminal is
    idempotent for an already-terminal row.
  - These projections are sent from `newSession` before `ResetSession`
    returns, and lifecycle writes `ACPSessionID` only after it returns, so
    they land in the in-flight reset buffer. Each one sets an additive
    `ScopeRetirement` flag.
  - Retirement authority belongs to the retired scope, not to the receiver's
    current handle. A retirement can only end a row, so lifecycle accepts a
    flagged terminal, `unknown`, or `ended` projection from the execution's
    own stream whatever its current native session is. The same rule holds at
    the reset buffer (`isContextResetRetiredWorkProjection`), in both drains
    of any later reset, and at normal ingress. A flagged `running`
    projection is rejected everywhere. A retirement delayed past a second
    reset (A to B, then B to C) therefore still ends A's rows. Unflagged
    old-session frames are still rejected, as `execution_context_test.go`
    asserts. Snapshot entries for retired scopes carry the same flag.
  - A reset that fails after the native replacement was installed
    (`failContextReset` after `ACPSessionID` is written, for example when
    runtime-config restoration fails) still projects its buffered
    retirements and sets the projection worker's dirty bit. Fenced ingress
    after that failure applies the retirement rule before dropping, so a
    late retirement still lands. Prompt admission is not reopened.
- **Subprocess end inside a live agentctl:** a context-reset fallback stops
  and restarts the OMP subprocess within the same `AgentExecution` and
  agentctl (`stopAgentProcessForRestart` in `manager_interaction.go`), and
  the shared settler never runs for it. Agentctl therefore owns this
  settlement.
  - `Stop` does not prove exit: it closes the adapter and can return with
    the reap pending (`process/manager.go`). At `Stop`, the process manager
    freezes the old tracker: it accepts no more frames and keeps its
    evidence.
  - Only verified exit (reap) turns every nonterminal binding into `ended`
    with an unknown outcome at a new revision, flagged `ScopeRetirement`.
    These final projections never use the stopped adapter's forwarder,
    whose ordered writer closes on exit. The manager sends them through the
    execution's current stream writer, or the next one it opens, and keeps
    them for snapshots.
  - The incarnation is part of every work ID, so successor rows are never
    touched. A delayed predecessor snapshot entry loses to the higher
    retirement revision. If the reap never verifies, the rows stay until
    agentctl ends and the shared settlement runs.
- Verified agentctl death and idle reclaim use the shared process-end
  settlement. Rows become `ended` with an unknown outcome, never `unknown`.
  - Settlement and OMP observation writes, snapshot entries included, are
    serialized by `beginBackgroundWorkTx`. That lock is a leaf: it is never
    held across lifecycle or event-bus calls, and publication follows
    commit. The orchestrator's session lifecycle lock, which
    `ResetAgentContext` holds while it synchronously projects buffered
    retirements, is never taken by a projection.
  - Inside the transaction, a write re-reads the executor-running record
    that `backgroundWorkProcessGone` uses. When that record no longer shows
    the observation's execution as live, a nonterminal entry is stored as
    `ended` with an unknown outcome, never `running` or `unknown`.
- A backend-only restart is not process-death evidence. When the agentctl
  process and OMP process are retained, startup reconciliation leaves the rows
  as they are (`event_handlers_background_work.go` skips live processes and
  failed probes). The attach pass then restores any observation that was
  acknowledged but not committed. The tracker keeps its scope, so later
  terminal evidence settles the rows. When the process is verified dead, rows
  settle as `ended`.
- `Adapter.Close` itself emits nothing, because sends are rejected after
  close; the process manager emits subprocess-end projections as above. A
  browser reconnect changes nothing.
- The generic prompt-end sweep in `adapter_prompt.go` and
  `settleUnverifiedOpenCodeBackgroundWork` do not touch OMP bindings.

## Validation

Work order 02 owns the tests for every rule here, including SQLite and
PostgreSQL migration and serialization coverage. Work order 04 owns browser
and smoke runs.
