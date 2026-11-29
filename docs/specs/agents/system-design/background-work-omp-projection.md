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
- durable hand-off and the task-store projection,
- liveness, reset retirement, and process-end settlement.

It extends [shared background work](background-work.md). It adds no table,
websocket event, or frontend state slice. The workload table gains two
additive columns, and the delivery effect table gains one effect type.

## Requirement mapping

Requirements: [OMP background work](../requirements/omp-background-work.md).

| Requirement | Design sections |
| --- | --- |
| REQ-AGENTS-BACKGROUND-WORK-012 | Inspection observations; Liveness and settlement |

## Inspection observations

The tracker's events are workload-only inspection observations. They carry an
additive `InspectionOnly` flag and never take part in foreground ownership.

### Transport

- They use the ordinary sequenced agent-event path and the delivery journal,
  like every other adapter's `BackgroundWorkUpdated` event, so the negotiated
  durable stream accepts them (`durableAgentEventIdentity` in
  `lifecycle/streams_events.go`). No side channel or transient frame is
  added.
- `deliverySubmissionIDForEvent` treats them like
  `EventTypeMCPStartupWarning`: no submission owner, so they never cancel a
  specific prompt. A journal write failure is agentctl storage failure, and
  the existing global storage-failure state applies to every event.
- The tracker holds at most one pending observation per binding, newest
  revision wins, and a drainer emits slots outside the tracker mutex.
- **Capacity:** an inspection append never waits for journal capacity
  (`waitForDeliveryCapacity` in `delivery_pressure.go`). The ordered writer
  appends each inspection event in its own `AppendBatch`, never combined
  with foreground events (`delivery_batch.go`), so a refused inspection
  append cannot roll back or delay a foreground member. It admits the event
  only while two checks pass:
  - **Logical:** inspection bytes never count toward foreground delivery
    pressure. The pressure guard (`journal/pressure.go`) and its refresh
    for a submission (`refreshDeliveryPressure` in `delivery_pressure.go`)
    measure foreground-owned bytes only, so inspection occupancy can never
    cancel or refuse a foreground prompt. When a logical limit is set,
    inspection occupancy is capped at the gap between the effective
    nonterminal ceiling after the reserve (`journal.go`) and the pressure
    guard's threshold, for the stream and the journal. Foreground writes can
    therefore always reach their own guard, for the whole prompt and not
    just at admission, before inspection bytes matter. Inspection bytes are
    further capped at half of each logical limit. With no logical limit, as
    in the production journal (`process/manager.go`), the cap is a fixed
    4 MiB and only the physical check below protects foreground writes.
  - **Physical:** after the event's estimated bytes are reserved
    (`journal/disk_capacity.go`), the journal still has the headroom that
    the existing foreground guard requires for a maximum-sized foreground
    event. That guard is the one `AdmitDeliverySubmission` and
    `DispatchDeliverySubmission` refresh, so an inspection append never
    causes the next foreground admission to be refused.

  Otherwise, or on `ErrStreamFull` or `ErrJournalFull`, the writer hands the
  observation back to its binding's pending slot and moves on. Foreground
  text and completion therefore never wait behind it in agentctl.
- A capacity generation counter increments on each successful
  `Journal.Acknowledge` in the delivery ACK handler and whenever
  `applyDeliveryCapacityLocked` frees capacity. Each increment re-offers held
  slots. The writer reads the generation before an attempt and re-offers
  once more after parking if it changed, so an ACK that lands between
  refusal and parking is not lost. Disk pressure is not released by an ACK,
  so while any slot is held for the physical check, the writer also
  re-checks disk capacity every 5 s without needing an ACK or new traffic.
- **Size:** output is capped at 64 KiB, UTF-8 safe. The title carries the
  full command, as the shared details view requires. One effective size
  ceiling, computed at zero occupancy, governs both trimming and admission,
  so an event that passes sizing can always be appended once older records
  are acknowledged. It is the smallest of:
  - `MaxEventBytes` (`types/deliverylimits`, 2 MiB) for the inner payload;
  - the logical admission room above, for the outer `journal.Event` record,
    whose payload is base64-encoded, with its assigned sequence;
  - the replay page limit for a single-item replay response carrying that
    record, envelope and per-record overhead included (`journal.go`).

  The writer measures with the journal's own encoders. An event over the
  ceiling is re-encoded without output, with `OutputTruncated` set. If it
  still fails, the title is cut UTF-8-safely until it fits and ends with a
  visible truncation marker, which the details view shows (AC-012.8). A
  finite configuration whose ceiling cannot hold even the immutable fields
  with a marker-only title is unsupported. agentctl logs it at startup and
  disables inspection appends for that journal, so no observation waits
  forever.

### Durable hand-off

Stream acknowledgement follows the lifecycle callback, not a workload commit
(`stream_event_processor.go`). Kandev already records durable projection
effects in the transaction that marks an inbox event projected
(`ProjectAgentDeliveryEvent`, `agent_delivery_effects` with `pending` and
`completed` states). This design uses that mechanism, so a received
observation survives an ACK followed by teardown, a refusal, or a cleared
reset buffer:

- **Disposition at admission:** one inspection projector decides once,
  inside the delivery-write transaction that projects the inbox event,
  whether an `InspectionOnly` `BackgroundWorkUpdated` event may apply. Live
  ingress (`prepareDurableAgentDeliveryEvent`) and received-prefix recovery
  (`delivery_stream_preflight.go`, `received_delivery_projection.go`) both
  call it, so no path projects an inspection event without a disposition.
  - A `ScopeRetirement` projection in a non-running state is authorized. A
    flagged `running` projection, an event from a stale stream owner, and an
    unflagged event whose native session is not the execution's current one
    are rejected.
  - An authorized event gets a `pending` effect of the new type
    `background_work.observation`, keyed by stream and sequence. A rejected
    event gets the same effect already `completed`, as a no-op. The
    projector reads the stream-settled fence (see Liveness and settlement)
    in the same transaction.
  - Only `pending` effects are runnable, so the live path, the sweeper, and
    settlement never apply an event the fences reject.
- **Ordering:** for these events the inbox projection, with its effect,
  commits before the lifecycle callback runs. The current noncanonical path
  calls back first (`stream_event_processor.go`); this order applies to
  inspection events only. The effect is durable before the ACK.
- **Arming:** committing a `pending` effect also arms the sweeper, whether
  or not a callback follows. A suppressed callback for a retired startup
  attempt (`manager_events.go`) or a failed bus publish (`events.go`) cannot
  leave a pending effect without an applicator. The callback payload
  carries the effect's stream and sequence as additive fields, so the live
  path completes exactly that effect. Whichever applicator commits first
  wins; the other finds the effect `completed` and does nothing.
- **Retention:** the generic `agent_delivery.event` receipt is kept beside
  the observation effect. Normal and direct retention
  (`agent_delivery_retention_candidates.go`,
  `agent_delivery_retention_events.go`) recognize a `background_work_updated`
  inbox event whose observation effect is `completed`, and retire that
  effect with its inbox row. A `pending` effect keeps its payload and holds
  the prefix until it completes.
- **Live path:** the orchestrator's handler applies a runnable observation
  synchronously, as for every adapter today, and completes the effect in the
  same transaction. On a task-store refusal it returns without blocking the
  stream, and the effect stays pending.
- **Sweeper:** a backend worker applies `pending` observation effects from
  their retained payloads, in stream-sequence order, and runs the origin
  fill below. It runs at backend start, after startup settlement; when a
  pending effect commits; after every context reset ends, whether it
  succeeded or failed; and after any refused write, with exponential
  backoff capped at 30 s. A refused write can come from the live path, an
  origin fill, or a sweep pass. A trigger that arrives during a pass causes
  another pass. It needs no live execution or agentctl. Like the live path,
  it honors the durable death fence at mutation time (see Liveness and
  settlement).
- Applying is order-independent. The store's revision rules make the
  highest adapter revision win, and a binding's retirement outranks every
  earlier observation of that binding. An old-scope observation authorized
  before a reset and applied late can show `running` only until its
  retirement, which is itself durable, is applied.

### Store writes

- A row keeps two revisions. `revision` stays the public projection revision
  and increases on every committed change, including settlement and origin
  enrichment. A new additive `adapter_revision` column keeps the last
  applied adapter revision.
- Each write is one bounded transaction in the store's per-session
  background-work transaction (`beginBackgroundWorkTx`): one workload row,
  its run, and the effect completion. An observation with a positive adapter
  revision applies only when it exceeds `adapter_revision`. An equal one may
  only fill an unset origin, and a lower one is dropped.
- Terminal precedence: a nonterminal observation never replaces a terminal
  row. A real outcome (`completed`, `failed`, `interrupted`) may replace
  `ended`, as the shared design allows for late terminal evidence; nothing
  replaces a real outcome. When an observation sets `OutputTruncated` and
  carries no output, because the size fallback omitted it, the write stores
  the flag as set; the current reducer (`task/service/background_work.go`)
  records the flag only with nonempty output. Observations without an
  adapter revision keep today's `background_work.go` behavior.
- On SQLite these transactions share the single writer with transcript
  writes (`BEGIN IMMEDIATE` in `internal/db/sqlite.go`), so a stalled store
  delays both, as it does for every adapter today. A refusal never blocks
  the stream.
- Both new columns ship with idempotent SQLite and PostgreSQL migrations.
  The orchestrator publishes the committed projection only.

### Origin

- A second additive column, `origin_submission_id`, stores the binding's
  `LaunchSubmissionID`. When the origin is unresolved at write time, the
  write re-reads the submission record inside its transaction.
- When a submission settles with a `TerminalTurnID`, a following
  `beginBackgroundWorkTx` fills `origin_turn_id` on the session's rows with
  that `origin_submission_id` and no origin, advancing their public
  revision. The two transactions serialize, so a settlement that lands
  before or after the row write is never missed. A refused fill re-arms the
  sweeper, and every sweeper pass also fills unresolved origins whose
  submission has settled, so a fill is never left to the next restart.

### Ordering and activity

- **Prompt generation:** `AgentEvent.PromptGeneration` is 0 on these events,
  so the orchestrator's stream-generation and cancellation-ownership fences
  (`event_handlers_streaming.go`, `task_operations.go`) cannot drop them. The
  launch reference travels in separate observation fields. The execution
  and native-session fences still apply on the live path.
- **Foreground activity:** `event_handlers_streaming.go` neither cancels
  clarification watchdogs (`cancelClarificationWatchdogsForSession`) nor
  records foreground progress for a `BackgroundWorkUpdated` event. This rule
  applies to every adapter, because workload observations never prove that
  the foreground consumed a clarification answer.

## Liveness and settlement

OMP reports job evidence only while a prompt is open (facts 3 and 5 of the
tracker design).

- While a prompt is open in the current scope, bound jobs stay `running`.
- Grace is per binding. When the last prompt in the scope closes, every
  running binding gets a deadline of `ompJobPromptGrace` (10 s, shortened in
  tests) after that prompt's notification barrier. Live `running` evidence
  that arrives while no prompt is locally open moves only that binding's
  deadline. That covers a first `running` frame or a revival from a prompt
  Kandev abandoned after its cancel join timeout
  (`adapter_prompt_cancel.go`), whose response the SDK drops.
  - One timer serves the earliest deadline. Each deadline is validated under
    the tracker mutex when the timer fires, so an old callback that reaches
    the mutex after fresh evidence does not age that binding.
  - A prompt that opens in the same scope clears the deadlines. A scope
    change or adapter close cancels the timer.
  - A binding past its deadline emits `unknown` and stays bound, so a later
    terminal frame in a later prompt of the same scope settles the row
    (AC-012.5). One binding's repeated late evidence never postpones a silent
    sibling.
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
    current handle. A retirement can only end a row, so admission authorizes
    a flagged terminal, `unknown`, or `ended` projection from the
    execution's own stream whatever its current native session is. The reset
    buffer (`isContextResetRetiredWorkProjection`), both drains of any later
    reset, and normal ingress follow the same rule. A flagged `running`
    projection is rejected everywhere. A retirement delayed past a second
    reset (A to B, then B to C) therefore still ends A's rows. Unflagged
    old-session frames are still rejected, as `execution_context_test.go`
    asserts.
  - A reset that fails after its retirements were buffered clears the buffer
    (`failContextReset`). This includes a lost reset reply after the adapter
    already committed, and a runtime-config failure after `ACPSessionID` was
    written. The retirements' effects stay pending, and the sweeper's
    post-reset pass applies them. Prompt admission is not reopened.
- **Subprocess end inside a live agentctl:** the OMP subprocess can end while
  agentctl lives on: a context-reset fallback stops and restarts it within
  the same `AgentExecution` (`stopAgentProcessForRestart` in
  `manager_interaction.go`), and a spontaneous exit is reaped and then
  replaced by `finishPreviousLifecycle` (`process/manager.go`). The shared
  settler never runs for either. Agentctl therefore owns this settlement,
  bound to each verified process-generation reap, whatever caused it.
  - `Stop` does not prove exit: it closes the adapter and can return with
    the reap pending. At `Stop`, or at a spontaneous exit, the process
    manager freezes the old tracker: it accepts no more frames and keeps its
    evidence, including observations still held in pending slots.
  - Only verified exit (reap) produces the final projections, before any
    replacement adapter starts. Reap ownership covers the whole process
    incarnation, not only its current scope: the tracker keeps the
    nonterminal (`unknown`) bindings of scopes retired by an earlier handle
    reset in the same process until that process is reaped. Every binding
    of every scope of the incarnation gets a final projection, at a new
    revision and flagged `ScopeRetirement`. A nonterminal binding becomes
    `ended` with an unknown outcome. A terminal binding is re-emitted with
    its real outcome, finish time, output, and exit code.
  - These projections never use the stopped adapter's forwarder, whose
    ordered writer closes on exit and reopens only for a running or
    starting subprocess. The process manager appends them through its own
    journal writer for the execution's stream. That writer lives as long as
    agentctl, works while no subprocess runs, and follows the inspection
    capacity rule, retrying held projections on the capacity generation
    counter. A replacement that fails before starting therefore still
    delivers them. In legacy delivery the manager emits them instead as
    unsequenced events through the agent stream's legacy forwarding path,
    which also works while no subprocess runs.
  - The incarnation is part of every work ID, so successor rows are never
    touched. A delayed predecessor observation loses to the higher
    retirement revision. If the reap never verifies, the rows stay until
    agentctl ends and the shared settlement runs.
- **Teardown drain:** both stop paths run one drain step before any
  connection closes. A single 5 s deadline covers append, delivery, and ACK.
  - **Cutoff:** the drain first freezes every tracker of the instance, so no
    observation is produced after it. The flush target is the journal
    high-water after the frozen trackers' held slots and final projections
    are appended. Drain appends are exempt from the inspection budget, not
    from journal capacity or the disk reservation. A capacity refusal waits
    for ACKs to free space, on the capacity generation counter, within the
    same deadline.
  - **Drain intent:** the drain is terminal only when the executor will
    dispose of the agentctl instance. Lifecycle derives the terminal flag
    from the executor's disposal decision, not from the caller or from
    whether it closes its client. A retained instance keeps
    subprocess-only reap and projection, with no instance-wide cutoff. Its
    stream outlives the stop, so its final projections are delivered when
    the backend next reads it. Two examples: a context-reset restart, and a
    plain Docker Stop, which keeps the container and agentctl for Resume
    (`executor_docker.go`).
  - Disposal can be decided only after the first stop RPC: Docker keeps the
    helper only when that stop did not fail (`AgentStopFailed`). The stop
    result therefore separates a verified native reap from an auxiliary
    cleanup error (`process/manager.go`). Lifecycle keeps the delivery client
    open through that result. When the executor then chooses disposal, it
    runs a terminal drain-only request, under the same deadline and lock
    phases, before it closes the client.
  - **Force stop:** a force stop skips `client.Stop` but still closes the
    client (session deletion passes `force=true`, `task_operations.go`).
    When the peer is healthy and the instance will be disposed of, a force
    stop issues the terminal stop itself: reap the subprocess, then drain,
    all under the same deadline and lock phases below. It closes the client
    only after that. The drain state is recorded on the instance, so the
    executor's later `DeleteInstance` (`executor_standalone.go`) finds the
    drain complete and opens no second window. An unhealthy peer falls
    under the loss limit.
  - **Backend-initiated stop:** `StopAgentWithReason` calls
    `stopExecutionAgentctl`, which today holds `agentctlLifecycleMu`
    exclusively across `client.Stop` and the close
    (`manager_interaction.go`). The ACK worker takes the same mutex for
    reading (`AcquireAgentCtlClient` in `types.go`,
    `durable_delivery_ack.go`), so waiting inside that critical section could
    never ACK. The stop is therefore split into two phases:
    - Under the exclusive lock, lifecycle marks the client `draining`, which
      refuses replacement and new prompt admission, and releases the lock.
    - Without the exclusive lock, it issues the stop RPC. Status and ACK
      calls keep taking the read lock, so an ACK that frees capacity can run
      before the RPC returns. The agentctl stop response returns after
      verified reap and the drain's append step, carrying the flush target.
      Lifecycle then waits until its stream processor has acknowledged that
      target or the deadline passes.
    - It re-takes the exclusive lock to close the client, clears `draining`,
      and calls `StopInstance`.
  - **Direct instance deletion:** today `CloseAdmission`
    (`instance/manager.go`) cancels owned work and the hijacked stream
    websocket through one manager lifetime (`process/manager.go`,
    `api/agent.go`), and the native stop and reap happen later, inside
    `StopForTeardown`. Deletion is reordered:
    - `CloseAdmission` refuses new work, fences already-admitted starts, and
      cancels ordinary owned work. It no longer cancels the delivery HTTP
      routes or the stream websocket.
    - The native subprocess is stopped and reaped next, so its final
      projections exist before the cutoff.
    - The drain flushes and waits for the ACK.
    - The stream websocket and the journal are then closed explicitly, so
      `WaitForAdmission` does not wait on them, and HTTP quiesce and the rest
      of `StopForTeardown` follow.
  - **Loss limit:** what is not acknowledged at the deadline, or while the
    backend is disconnected, and unjournaled evidence lost to an abrupt
    agentctl death, is not recovered. Shared settlement then marks existing
    rows `ended` with an unknown outcome, and a job that never produced a
    row stays absent. Public docs record this limit.
- Verified agentctl death and idle reclaim use the shared process-end
  settlement. Rows become `ended` with an unknown outcome, never `unknown`.
  - Settlement runs only after its negative runtime probe
    (`backgroundWorkProcessGone`). A failed execution whose process is live
    or unprobed is not settled, and its rows keep their states.
  - Settlement applies every pending `background_work.observation` effect
    of the session and completes it, in bounded pages of at most 200
    effects, each its own `beginBackgroundWorkTx` committed before the next.
    The death fence below already blocks `running`, so a pass interrupted
    between pages resumes on retry without losing progress. A nonterminal
    observation is stored as `ended` with an unknown outcome, and a real
    outcome is kept.
  - **Death fence:** a verified-death decision first writes a durable
    `background_work.stream_settled` effect for each delivery stream of the
    execution, at sequence 0, before settlement runs. The fence write holds
    that stream's delivery-write lock (`lockAgentDeliveryWrites`), then
    `beginBackgroundWorkTx`. Every applicator reads the fence inside its own
    `beginBackgroundWorkTx`: the live callback, the sweeper, and a sweep
    already in flight. That transaction serializes with the fence write
    through the SQLite single writer or the PostgreSQL session advisory
    lock, so the fence commits either before an applicator's read or after
    its commit. Admission reads it under the delivery-write lock.
  - While the fence stands, a nonterminal observation is stored as `ended`
    with an unknown outcome, and a real outcome is kept, as settlement
    would store it. Nothing can write `running` for a fenced stream.
  - **Fail closed until installed:** the fence write itself can be refused,
    because `beginBackgroundWorkTx` starts an immediate SQLite writer or
    takes a PostgreSQL advisory lock before anything exists. From the
    verified-death decision until the fence commits, an in-memory gate for
    the exact stream owner makes every applicator leave that owner's
    pending effects untouched. A write already past the gate commits before
    the fence, and settlement then ends its row. The fence write retries
    with exponential backoff capped at 30 s, re-checking ownership and
    liveness each time. At backend start the sweeper stays gated for every
    stream that startup settlement has not yet fenced or revalidated as
    live. Startup skips owners with pending remote recovery or an
    inconclusive probe (`event_handlers_background_work.go`). Their probes
    retry with the same backoff, and recovery resolution
    (`remote_recovery.go`) revalidates the exact owner. Positive liveness
    lifts the gate; verified loss installs the fence.
  - A settlement transaction that fails is retried the same way. A live
    probe cancels either retry, lifts the gate, and removes the fence under
    the same locks. The fence is durable, so it survives a backend restart.
  - Startup orphan settlement (`settleOrphanedBackgroundWorkOnStartup`) also
    discovers sessions that have only pending observation effects, not just
    sessions with open rows (`ListSessionIDsWithOpenBackgroundWork`). It
    decides their liveness before the sweeper's start pass runs.
  - `beginBackgroundWorkTx` is a leaf lock. It is never held across lifecycle
    or event-bus calls, and publication follows commit. The orchestrator's
    session lifecycle lock, which `ResetAgentContext` holds while it
    synchronously projects buffered retirements, is never taken by a
    projection.
- **Legacy delivery:** with no durable journal (`DurableJournalPath` empty,
  as the Kubernetes `emptyDir` executor sets in `executor_kubernetes.go`),
  events are unsequenced and lifecycle uses its legacy callback
  (`streams_events.go`). There the same inspection projector evaluates the
  disposition at the callback, and an authorized observation is applied
  directly through the conditional store write. No effect, sweeper, or
  stream fence exists in this mode. An observation lost to a refusal, a
  disconnect, or a backend restart is not recovered, and process-end
  settlement marks existing rows `ended`. Public docs record this limit.
- A backend-only restart is not process-death evidence. When the agentctl
  process and OMP process are retained, startup reconciliation leaves the rows
  as they are (`event_handlers_background_work.go` skips live processes and
  failed probes). The sweeper's start pass applies any observation that was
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
and smoke runs, including a command longer than 1 KiB in the desktop and
phone details views.
