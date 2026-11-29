---
status: draft
system: agents
created: 2026-11-28
requirements:
  - REQ-AGENTS-BACKGROUND-WORK-012
---

# OMP background work liveness and settlement

## Purpose and boundaries

This design covers how Oh My Pi (`omp-acp`) workloads age, retire, and settle:
grace expiry, context-reset retirement, subprocess reap, agentctl teardown,
process-end settlement, and legacy delivery. The tracker is designed in
[OMP background work](background-work-omp.md). Transport, the durable
hand-off, the sweeper, and store writes are designed in
[OMP background work projection](background-work-omp-projection.md).

## Requirement mapping

Requirements: [OMP background work](../requirements/omp-background-work.md).

| Requirement | Design sections |
| --- | --- |
| REQ-AGENTS-BACKGROUND-WORK-012 | Liveness and settlement |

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
  - These projections are placed in tracker-owned slots inside `newSession`,
    before `ResetSession` returns. Slot creation is the invariant, not
    delivery: the writer may defer the slots behind foreground work or
    capacity. The sweeper may apply a retirement effect as soon as it is
    admitted, so the in-flight reset buffer is not authoritative: an early
    delivery lands in the buffer or is applied by the sweeper, whichever
    runs first, and the revision rules make either order safe. A late one,
    after `finishContextReset` has cleared `contextResetInFlight`
    (`execution_context_reset.go`), applies through ordinary ingress under
    the retirement rule below. The durable effect covers a buffer that a
    failed reset clears. Each one sets an additive `ScopeRetirement` flag.
  - Retirement authority belongs to the retired scope, not to the receiver's
    current handle. A retirement can only end a row, so admission authorizes
    a flagged projection from the execution's own stream, whatever its
    current native session is, when its state is in the shared allowlist
    (`unknown`, `ended`, `completed`, `failed`, `interrupted`). The reset
    buffer (`isContextResetRetiredWorkProjection`), both drains of any later
    reset, legacy ingress, and normal ingress use the same allowlist. Any
    other flagged state, including `running`, `waiting`, and an empty or
    unrecognized value, is rejected everywhere. A retirement delayed past a second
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
  - **Ingress cutoff:** ACP notifications are queued by
    `enqueueACPUpdate`, and one FIFO worker handles them through
    `handleACPUpdate`. That worker can block in `sendUpdate` behind a full
    `updatesCh` and an uncancellable journal append, and it exits on
    lifetime cancellation with an accepted prefix unprocessed
    (`adapter_updates.go`, `adapter.go`, `process/manager.go`). So the
    worker cannot be relied on to drain:
    - **One claim per item:** the worker dequeues the head and reduces its
      inspection evidence into the tracker under one short claim, then
      releases the claim before any foreground work. An item blocked in
      `sendUpdate` is therefore already reduced, and no dequeued item is
      ever unreduced outside the claim.
    - At teardown the adapter first closes intake. A teardown reducer then
      takes the same claim, so it never runs while a dequeued head is
      unreduced, and takes the remaining accepted items from the queue. It
      reduces only their inspection evidence, in FIFO order, exactly once,
      without any foreground send, before the freeze and within the
      teardown deadline. The worker then finds the queue empty. The
      foreground parts of those items follow today's teardown behavior.
    - A `completed` that was already accepted is therefore not lost to a
      reap that writes `ended`.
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
- **Teardown:** the drain before a connection closes, the `closing`
  continuation, replacement and session deletion, idle suspension, and
  every stop entry point are designed in
  [OMP background work teardown](background-work-omp-teardown.md).
- Verified agentctl death and idle reclaim use the shared process-end
  settlement. Rows become `ended` with an unknown outcome, never `unknown`.
  - Death decisions are producer-qualified. `backgroundWorkProcessGone`
    today probes the session's current execution (`manager_interaction.go`),
    which says nothing about an earlier producer. At attach, lifecycle
    persists owner evidence for each producer: its process-manager ID and
    the agentctl instance identity that reported it. A producer is dead
    only when that instance is verified gone, or reports a different
    producer ID. A live successor B neither keeps dead A open nor lifts A's
    gate. Startup settlement, every fence retry, and every settlement retry
    probe the exact producer, never the session. A retained helper whose
    child stopped is a live producer: its own reap projections settle those
    rows, not this path. A failed or unprobed producer is not settled.
  - Settlement is scoped to the dead owner, not the whole session or
    stream. The owner is the producer incarnation, agentctl's UUID
    process-manager ID, which every journaled observation and OMP row
    carries (`owner_producer_id`, projection design). A resumed or replaced
    successor can share the same delivery stream and harness generation, so
    the stream alone never identifies the owner. Settlement applies the
    dead producer's pending `background_work.observation` effects and
    settles the open OMP rows whose `owner_producer_id` matches. It works in
    bounded pages of at most 200, each its own `beginBackgroundWorkTx`
    committed before the next. A successor's pending or committed work is
    never selected, even on the same stream and even when a failed or
    interrupted pass retries after the successor starts. Rows without OMP
    provenance keep the shared session-wide `SettleBackgroundWorkloads`. The
    death fence below already blocks `running` for the dead producer, so an
    interrupted pass resumes on retry without losing progress. A
    nonterminal observation is stored as `ended` with an unknown outcome,
    and a real outcome is kept.
  - **Death fence:** a verified-death decision first writes a durable
    `background_work.owner_settled` effect for the dead producer, keyed by
    its process-manager ID on each of its delivery streams at sequence 0,
    before settlement runs. The fence write is
    one transaction. It begins, takes the delivery-write locks on that
    transaction in their established order (`lockAgentDeliveryWrites`,
    `agent_delivery_locks.go`), takes the background-work advisory lock on
    the same transaction, writes, and commits. A new
    acquire-on-existing-transaction helper takes the advisory lock;
    `beginBackgroundWorkTx` opens its own transaction and cannot be nested
    on SQLite's single-writer pool (`db/sqlite.go`). Every applicator reads
    the fence inside its own `beginBackgroundWorkTx`: the live callback, the
    sweeper, and a sweep already in flight. Those transactions serialize
    with the fence write through the SQLite single writer or the same
    PostgreSQL advisory lock, so the fence commits either before an
    applicator's read or after its commit. Admission reads it under the
    delivery-write lock.
  - While the fence stands, a nonterminal observation is stored as `ended`
    with an unknown outcome, and a real outcome is kept, as settlement
    would store it. Nothing can write `running` for a fenced producer, and
    a successor producer on the same stream is unaffected.
  - **Fail closed until installed:** the fence write itself can be refused,
    because `beginBackgroundWorkTx` starts an immediate SQLite writer or
    takes a PostgreSQL advisory lock before anything exists. From the
    verified-death decision until the fence commits, an in-memory gate for
    the exact producer makes every applicator leave that producer's
    pending effects untouched. A write already past the gate commits before
    the fence, and settlement then ends its row. The fence write retries
    with exponential backoff capped at 30 s, re-checking ownership and
    liveness each time. At backend start the sweeper stays gated for every
    producer that startup settlement has not yet fenced or revalidated as
    live. Startup classifies every producer that has pending effects or
    open rows separately, even when the session's current execution is a
    live successor; `settleOrphanedBackgroundWorkOnStartup` must not skip
    the session for that reason. Producers with pending remote recovery or
    an inconclusive probe are re-probed with the same backoff, and recovery
    resolution (`remote_recovery.go`) revalidates the exact producer.
    Positive liveness lifts the gate; verified loss installs the fence.
  - **Death is final:** a settlement transaction that fails is retried the
    same way. Verified death of a producer UUID is irreversible: nothing
    removes its fence or cancels its settlement. Exact producer identity
    tells A from B, but not an older observation of A from a newer one, so
    a held positive probe released after A's disposal must not revive A.
    A positive probe may only lift an unresolved startup gate, and only
    for the same decision generation it was issued under. The fence is
    durable, so it survives a backend restart.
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
- A backend-only restart is not process-death evidence. OMP rows follow the
  shared contract for event-only providers (`background-work.md`,
  AC-AGENTS-BACKGROUND-WORK-002.3). On backend start or transport loss they
  become `unknown` until fresh evidence arrives, because a live helper probe
  does not prove the same OMP subprocess and binding survived. Startup
  reconciliation does not settle them while the process is live or a probe
  fails (`event_handlers_background_work.go`). Verified producer death
  settles rows as `ended`.
- **Freshness boundary:** freshness is decided at provider observation, not
  at journal append, because an old slot can be appended or applied later.
  - **Epoch:** agentctl allocates a new attach epoch per producer at the
    authoritative attach handoff, when a new attachment takes stream
    ownership and before replay (`process/attachment.go`, `api/agent.go`).
    The attach handshake returns it. Overlapping reconnect is supported,
    and an old handler's detach is deferred until its goroutines finish, so
    a detach never changes the epoch. A late detach is fenced by attachment
    identity and cannot touch the new attachment. The tracker stamps each
    observation with the epoch current when the OMP frame arrived.
  - **Boundary per producer:** the boundary is an additive `fresh_epoch`
    field on the producer's persisted owner evidence, not on a row, so it
    also covers a job with no row yet. On backend start, and on transport
    loss for that producer, the boundary becomes pending and records the
    last attach epoch K the backend knew for that producer. The next attach
    for that producer sets it to the epoch the handshake returned.
  - **Attach barrier:** agentctl starts replay as soon as the stream is
    upgraded (`api/agent.go`), and the backend routes received events
    independently of repository writes (`agentctl/agent.go`). So the
    backend reads the handshake's epoch E and commits the boundary, which
    also makes E the durable last-known epoch K, before it receives any
    event of that attach into SQL. Until then the attach's events wait in
    the connection buffer and in agentctl's journal, unacknowledged; a
    buffer overflow takes today's queue-overflow reconnect.
    - A refused boundary write is retried with backoff under the same,
      still-current attachment, so E stays the attach's epoch. Only if the
      attachment itself is lost does a new attach allocate E+1, and then
      E's frames are below the new boundary and stale.
    - A superseded attach's late commit is ignored.
    - **HTTP recovery:** startup and remote recovery call
      `ReplayRecoveredDelivery` before they reconnect
      (`manager_lifecycle.go`, `remote_recovery.go`), and its pages go
      through the normal SQL receipt and projection
      (`durable_delivery_stream.go`). A frame stamped E can be journaled
      while durable K is still E-1. Every journal-to-SQL route therefore
      admits inspection events with the producer's authenticated identity
      and marks how they arrived. An event received by HTTP replay, without
      a live execution, or by resumed-bootstrap HTTP receipt is historical.
      A historical nonterminal observation is stale whatever its epoch, so
      historical replay never establishes live freshness; a real outcome
      still settles.
    - So the only nonterminal effects in SQL that are not stale are those
      received live, under an attach whose boundary has committed. Every
      cumulative ACK route acknowledges only the SQL projected cursor: the
      ACK `streams.go` queues before dialing, the recovered-replay ACK
      (`durable_delivery_stream.go`), and the live ACK. No route
      acknowledges a live event of an uncommitted epoch, and SQL retention
      (`agent_delivery_retention_candidates.go`) never pins on one.
    - While the boundary is pending, every nonterminal effect in SQL is
      therefore at or below K or historical, and stale. It applies at once
      as below, with no attach needed. A retained helper that is never
      reattached, as after a plain Docker Stop with lazy recovery
      (`executor_docker.go`), does not strand acknowledged history or pin
      the retention prefix.
  - **Backend transition before recovery:** lifecycle runs
    `initialDeliveryReplayCursor` before it dials or installs the new
    attachment (`streams.go`), and that preflight can project received
    inbox entries and run callbacks (`delivery_stream_preflight.go`,
    `received_delivery_projection.go`). The old disconnect handling can
    still be blocked draining workers (`agentctl/agent.go`). So when
    lifecycle begins a reconnect for a producer, before preflight, it runs
    the transport-loss transition itself: it sets the boundary pending and
    ages that producer's `running` rows to `unknown`.
  - Boundary changes and row aging run inside `beginBackgroundWorkTx`, so
    they serialize with every applicator. A disconnect callback carries its
    attachment generation. Once a newer reconnect has begun, an older one
    is a no-op for the boundary and the rows.
  - A nonterminal observation stamped below an installed boundary, or at or
    below K while the boundary is pending, is stale. On an existing row it
    advances `adapter_revision` and leaves
    the row `unknown`. With no row yet, it inserts the row as `unknown`,
    with its identity, origin, and adapter revision. A real outcome settles
    whatever its epoch, even while the boundary is pending. A nonterminal
    observation at or above the boundary applies normally.
  - The tracker emits a refresh observation, at a new adapter revision, for
    the first `running` frame of a binding in a new epoch, even when its
    local state is still `running`.
- `Adapter.Close` itself emits nothing, because sends are rejected after
  close; the process manager emits subprocess-end projections as above. A
  browser reconnect changes nothing.
- The generic prompt-end sweep in `adapter_prompt.go` and
  `settleUnverifiedOpenCodeBackgroundWork` do not touch OMP bindings.

## Validation

Work order 02 owns the tests for every rule here, including SQLite and
PostgreSQL settlement coverage.
