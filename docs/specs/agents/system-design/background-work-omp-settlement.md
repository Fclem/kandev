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
  connection closes. A single 5 s deadline bounds appending held slots and
  waiting for the ACK. It cannot bound uncancellable I/O: `AppendBatch`
  holds the journal read lock across `db.Update`, including commit, and
  `Journal.Close` needs the exclusive lock (`journal.go`). The drain is
  therefore an owned attempt. At the deadline it stops waiting for ACKs,
  but if an append or close is still in flight, teardown reports a
  retryable `closing` state. It releases the journal, and reports verified
  disposal, only after that I/O has returned.
  - **`closing` end to end:** the agentctl stop result carries `closing` as
    its own disposition. Lifecycle no longer reduces it to
    `AgentStopFailed` (`manager_interaction.go`). It keeps the exact owner's
    `draining` admission fence and the execution record. The executor does
    not take its failure path, so there is no container teardown and no
    forced SIGKILL (`executor_docker.go`). A retried or forced stop joins
    the same attempt instead of starting a destructive fallback.
  - **Attempt owner:** callers such as `scheduleStop` stop once and only log
    an error (`executor_interaction.go`), and the control DELETE runs under
    a detached 15 s request context (`control_server.go`). So neither a
    caller retry nor the request may own completion:
    - Inside agentctl, the instance manager owns the attempt, independent
      of any request context. A `closing` instance stays in inventory with
      that state until the I/O returns. It is then removed as usual.
    - In the backend, lifecycle starts one bounded waiter per exact owner
      when it receives `closing`. The waiter polls that instance's
      inventory state. When the attempt completes, it closes the client,
      clears `draining`, removes the owner, and calls `StopInstance`, as
      the stop would have.
  - **Hard limit:** if the in-flight I/O has not returned 60 s after the
    drain began, the waiter gives up:
    - Where the executor can dispose of the container, its existing
      destructive fallback runs.
    - Where it cannot, as with direct deletion on a shared helper, agentctl
      marks the instance `abandoned`. It drops the instance from inventory
      and keeps the journal handle until the agentctl process exits. The
      waiter then removes the owner as on completion.
    - Either way the abrupt-teardown loss limit applies.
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
    subprocess-only reap and projection, with no instance-wide cutoff.
    Two examples: a context-reset restart, and a plain Docker Stop, which
    keeps the container and agentctl for Resume (`executor_docker.go`).
  - **Retained-instance flush:** the next reader is not guaranteed. A stop
    that keeps the instance therefore runs an owner-scoped flush of the
    reaped incarnation's final projections while the client is still
    attached, under the same 5 s deadline, without freezing anything else in
    the instance.
  - **Replacement deletion:** some paths delete a previous same-session
    instance before opening a replacement: Docker reconnect
    (`executor_docker_reconnect_owner.go`), the broker-backed branch
    (`executor_docker.go`), and standalone reconnect
    (`executor_standalone_reconnect.go`). All three call
    `ControlClient.DeleteInstance`, the same endpoint as direct deletion
    (`control_server.go`, `instance/manager.go`).
    - **No drain:** these paths do not drain the old instance. A
      historical-owner drain would need backend admission for a non-current
      owner (`agent_delivery_owner.go`), transcript effects without the
      successor's foreground state, and a detached ACK path. None of those
      exists, and each would be a new delivery contract.
    - **Support and identity:** the authenticated inventory (`InstanceInfo`
      from `control.go`) gains the instance's producer ID and a
      `guarded_dispose` capability. Every new agentctl reports both, so an
      older peer is positively identified by a successful inventory
      response that lacks the capability field. The backend reads the
      expected producer from that same inventory.
    - **Guarded endpoint:** replacement deletion on a supporting peer uses
      a new guarded dispose endpoint. The legacy DELETE reads only the path
      ID and stops whichever instance it finds (`control_server.go`), and
      Docker reconnect explicitly permits older peers
      (`executor_docker_reconnect_owner.go`). So a moved ID could dispose of
      the wrong instance before the backend saw a mismatched result. The
      guarded request carries a `no-drain` intent and the expected producer
      ID. The server compares that producer with the instance it holds
      under its stop claim, and disposes of it only on a match. It returns
      a disposal result naming the producer. Ordinary direct deletion keeps
      the legacy endpoint and its drain.
    - **No fallback:** a guarded 404, mismatch, or transport failure never
      falls back to the legacy DELETE. The replacement reports the failure
      for retry, and records death only from verified absence: a supporting
      peer's inventory no longer lists that producer.
    - **Older peers:** on a positively identified older peer, replacement
      keeps today's legacy DELETE unchanged. Its reused-ID hazard predates
      this package and stays out of scope. No death is recorded from that
      response, and an older peer's inventory cannot show absence, so its
      rows wait for the shared settlement when agentctl ends.
    - **Death and settlement:** death of that producer is recorded only
      from that exact disposal result, or from verified absence. That
      installs the death fence and runs producer-scoped settlement, so the
      old instance's open rows become `ended` with an unknown outcome. The
      successor is untouched.
    - The Stop-time retained-instance flush is the only delivery attempt
      for the old instance's final projections.
    - **Loss limit:** a real outcome that was held and not flushed at Stop
      is lost when the instance is deleted, and its row ends as `ended`.
      Public docs record this limit.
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
  - **Session deletion:** `DeleteSession` holds the orchestrator's
    cancel-in-flight mutex across the synchronous force stop
    (`task_operations.go`, `executor_interaction.go`), and
    `handleAgentStreamEvent` takes that mutex before it handles a
    retirement (`event_handlers_streaming.go`). Waiting for the drain's ACK
    under the mutex would therefore always time out. Deletion takes an
    exclusive deletion token for the session, then classifies the owner at
    claim time:
    - It checks both tracked and retained owners: the tracked execution,
      the executor-running record, and the retained-helper inventory.
    - With no owner, the result is a token-bound, positively verified
      no-owner result, and deletion proceeds without a drain. Sessions that
      never started take this path (`task_operations.go`).
    - With an owner, it captures the exact stop target (execution ID,
      agentctl instance, producer ID) and the session incarnation. The
      connected drain needs a current, admitted stream: a current
      `AgentExecution` with its attached client (`durable_delivery_ack.go`).
      A healthy retained-only owner without one, such as a persisted
      standalone record stopped through `stopPersistedStandaloneRecord`
      (`manager_standalone_restart_cleanup.go`), takes the disconnected
      teardown path. It falls under the loss limit and still requires the
      exact token-bound disposal result.

    While the token stands, new prompts, steering, queue dispatch, context
    reset, resume, a second deletion, and every other stop entry point
    (task and execution stops in `task_operations.go`, the plain Docker
    stop) are refused. Only deletion's own forced stop may act on the
    captured target, and it returns a disposal result bound to the token.
    Deletion releases the mutex for the drain wait and reacquires it after.
    With a captured owner, it deletes only with that token-bound disposal
    result. `NotFound` without it aborts and leaves the session intact, as
    does a different execution or session incarnation. The token is cleared
    on success, on abort, and when the stop fails, so a retry starts clean.
  - **Idle suspension:** the idle path calls the reason-less
    `stopExecutionAgentctl` and then, independently, `stopAgentViaBackend`
    (`manager_idle_parking.go`), and standalone suspension ends in
    `DeleteInstance` (`executor_standalone.go`). Idle suspension uses the
    same protocol as the stops below: executor disposition, stop, terminal
    drain when disposing, then close. A retained helper keeps the
    nonterminal path.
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
    - When the stop result is not `closing`, it re-takes the exclusive lock,
      closes the client, clears `draining`, and calls `StopInstance`. On
      `closing`, it keeps the fence and the client and hands completion to
      the bounded waiter above. A retry joins the same attempt.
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
  - agentctl keeps an attach epoch per producer. It increments the epoch
    whenever the backend delivery stream detaches (`api/agent.go`), and
    returns the current epoch in the attach handshake. The tracker stamps
    each observation with the epoch current when the OMP frame arrived.
  - When the backend marks a row `unknown` on start or transport loss, it
    sets an additive `fresh_epoch` boundary on the row. The boundary stays
    unset, meaning every earlier epoch is stale, until the next attach for
    that producer supplies the epoch.
  - A nonterminal observation stamped below the boundary, including one
    the sweeper's start pass replays, advances `adapter_revision` but
    leaves the row `unknown`. A real outcome settles whatever its epoch.
    A `running` observation at or above the boundary returns the row to
    `running` and clears the boundary.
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
