---
status: draft
system: agents
created: 2026-11-29
requirements:
  - REQ-AGENTS-BACKGROUND-WORK-012
---

# OMP background work teardown

## Purpose and boundaries

This design covers how Oh My Pi (`omp-acp`) job evidence leaves an agentctl
instance when it stops or is deleted: the teardown drain, the `closing`
continuation, replacement and session deletion, idle suspension, and every
stop entry point. Aging, reap, death decisions, and settlement are designed
in [OMP background work liveness and settlement](background-work-omp-settlement.md).
Transport and the durable hand-off are designed in
[OMP background work projection](background-work-omp-projection.md).

## Requirement mapping

Requirements: [OMP background work](../requirements/omp-background-work.md).

| Requirement | Design sections |
| --- | --- |
| REQ-AGENTS-BACKGROUND-WORK-012 | Teardown |

## Teardown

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
  - **Attempt identity:** every stop, reap, drain, dispose, and seal
    request carries a backend-generated attempt ID and the captured
    producer ID, both persisted with the exact owner before the RPC is
    sent. A request that acts only on the OMP subprocess also carries the
    child generation it targets: the producer outlives child generations
    (`managed_startup_evidence.go`), so a stop for an old child can never
    reach a newer one.
    - **Guarded route:** today's `/api/v1/stop` ignores its body and calls
      `procMgr.Stop` at once (`api/server.go`). Standalone clients can share
      a helper credential (`executor_standalone_reconnect.go`), and a port
      lease is released for reuse (`instance/manager.go`), so a delayed
      request for A could reach an older listener now serving B. Guarded
      stop, reap, drain, and seal therefore use new routes that an older
      listener cannot execute; it answers 404 with no side effect. The
      server compares the request's producer, and child generation where
      given, with what it holds, before any side effect. The check is a
      generation-qualified process-manager operation that takes `startMu`,
      the lock `startWithGeneration` holds to replace a child
      (`process/manager.go`). It holds that claim from the check until the
      exact child is captured and fenced, before repair retirement or any
      teardown step. `ProcessGeneration()` alone, under
      `startupEvidenceMu`, is not enough. A mismatch is refused with nothing
      stopped, reaped, drained,
      or sealed. The backend sends the legacy `/api/v1/stop` only to a
      positively identified older peer, as today.
    - agentctl records the attempt under its ID and reports its state in
      inventory with the producer ID: `running`, `closing`, `retained`,
      `disposed`, `abandoned`, or `sealed`.
    - **Backend restart:** lifecycle reloads every persisted unresolved
      attempt at startup, before any recovery path may admit work for that
      owner: Docker requested-ID reconnect, adoption, and Resume
      (`executor_docker.go`), and standalone recovery. It restores
      `draining` for the exact owner and resolves the same attempt by
      reading its state or sealing it, then continues as below.
    - An uncertain response is not a failure: a transport or context error
      (`agentctl/client.go`), or the stop caller's 5 s deadline
      (`manager_interaction.go`). Lifecycle keeps the `draining` fence and
      resolves the attempt.
    - **Admission seal:** the stop and an inventory read are separate
      requests (`agentctl/client.go`, `agentctl/control.go`), so a lookup
      that finds no attempt is not proof that the stop never started.
      Lifecycle therefore sends a seal for the attempt ID. agentctl
      atomically either returns the attempt's state, or records the ID as
      `sealed`, which refuses a later-arriving request with that ID before
      any side effect. Only `sealed` proves the attempt never started.
    - It reports `AgentStopFailed` to the executor only when the peer stays
      unreachable, or cannot report attempts, for the whole 60 s hard
      limit, or on an attempt that failed before its drain with the peer
      unhealthy. Only then may the executor leave the retained path or
      force removal (`executor_docker.go`), and only for the exact target.
    - **Remote Docker retained stop:** authenticated control inventory can
      report the exact guarded attempt even when its instance forward fails.
      Persist positive attempt state and an identity refusal separately from
      transport unavailability, under the exact runtime row, queue
      incarnation, producer, and saved container and SSH target claim. A
      subsequent 404, unavailable inventory, or backend restart cannot
      turn either observation into fallback authority. Only qualified
      successor evidence, such as the same attempt's verified retained reap,
      resolves it.
    - Startup restores tracked retains and their waiter even without a
      per-instance forward or a pending recovery claim. The waiter uses the
      persisted attempt ID, child qualification, and absolute deadline.
      Authenticated 404 plus empty inventory is availability evidence only.
      An exact Engine `exited` readback proves a stop-only disposition,
      including after a crash between Engine stop and SQL completion. The
      stopped row must commit before releasing the retain claim. Exited is
      neither container absence nor a producer death fence, and does not
      authorize session-directory cleanup.
    - **Sealed is not reaped:** `sealed` proves the first stop never began,
      so the child is still alive and its reap projections do not exist.
      For a still-healthy exact owner, lifecycle issues a fresh guarded
      terminal stop that reaps and drains before closing. Drain-only is
      reserved for a verified reap with an auxiliary cleanup error, and the
      destructive fallback for the documented loss path.
  - **Attempt owner:** callers such as `scheduleStop` stop once and only log
    an error (`executor_interaction.go`), and the control DELETE runs under
    a detached 15 s request context (`control_server.go`). So neither a
    caller retry nor the request may own completion:
    - Inside agentctl, the instance manager owns the attempt, independent
      of any request context. It records the attempt's intent: a
      retained-instance flush or a terminal disposal. It enforces the hard
      limit below itself, so a direct DELETE with no backend waiter still
      ends.
    - A `closing` instance stays in inventory with that state until the
      I/O returns. A completed retained flush then leaves the helper, the
      instance, and its journal in place for Resume. A completed terminal
      disposal removes the instance as usual.
    - In the backend, lifecycle persists the same intent with the exact
      owner and starts one bounded waiter that polls the instance's
      inventory state.
    - **Retained completion:** the waiter finishes the stop as a plain
      Docker Stop does today (`executor_docker.go`), keeping the container
      and agentctl for Resume.
    - **Terminal completion:** the waiter resumes the normal stop
      continuation under the fence. It closes the client and disposes of
      the exact target through exact disposal below. It clears `draining`
      and releases the owner only after that cleanup succeeds. A
      runtime-stop error keeps ownership, as today
      (`manager_interaction.go`), so a retry repeats the cleanup and no
      successor is admitted early.
  - **Hard limit:** agentctl gives up on an attempt whose I/O has not
    returned 60 s after the drain began:
    - A retained flush stops waiting. agentctl moves the attempt to
      `retained` and sets `journal_io_stalled` while the stuck journal I/O
      is still in flight. The instance and its journal stay. The backend
      waiter finishes the retained stop as a plain Docker Stop does and
      clears `draining`. That restores admission, not readiness:
      - **Unsafe I/O:** a bbolt append blocked at remap can hold
        `mmaplock`, which a read transaction also takes before it checks
        the context. Status reads reach bbolt too: `/api/v1/status` calls
        `DeliveryHealth`, which reads `Journal.Capacity` through `db.View`
        (`api/server.go`, `process/delivery_pressure.go`,
        `journal/pressure.go`), and Resume's preflight calls
        `GetDeliveryStatus` (`delivery_stream_preflight.go`).
      - **Gate at selection:** so while `journal_io_stalled` is set,
        lifecycle refuses a retained Resume or adoption as soon as it
        selects a candidate from authenticated inventory. That covers the
        requested-ID and predecessor paths (`executor_docker.go`,
        `executor_docker_reconnect_owner.go`) and autonomous Remote Docker
        recovery, whose `authenticateRemoteDockerInstance` calls
        `GetStatus`, including after a credential refresh
        (`executor_remote_docker_recovery.go`). The check runs on the
        selected and on any refreshed inventory entry, before any status
        probe, broker preflight, replacement, launch registration, or child
        start. Resume returns a typed retryable `retained storage busy`
        outcome through the launch and rollback path, with no bbolt read
        and no disposal. Recovery keeps the exact candidate and retries it
        later, rather than reporting it absent.
      - **Pending flush is not a gate:** agentctl clears
        `journal_io_stalled` when the I/O returns. Held slots may still be
        parked, because a finite journal can refuse them until an ACK
        frees retained records (`journal/journal.go`). A Resume that
        attaches the same producer does so normally with the slots parked;
        replay and its ACKs advance the capacity generation, and the
        arbiter appends the slots. A path that replaces the producer
        instead, the broker branch or a stopped predecessor, deletes it with
        `no-drain`, and its parked slots fall under the replacement-deletion
        loss limit below.
      - The deadline is persisted as an absolute time with the attempt, so
        a waiter restarted after a backend restart keeps it.
    - A terminal disposal where the executor can dispose of the container:
      the waiter runs the executor's existing destructive fallback, and
      releases ownership only after it succeeds.
    - A terminal disposal where it cannot, as with direct deletion on a
      shared helper: agentctl marks the instance `abandoned`. In inventory,
      the instance is replaced by a queryable tombstone naming the exact
      producer and journal path, kept until the journal handle is
      released. A tombstone is not disposal.
    - **Recovery:** when the I/O returns, agentctl closes the journal and
      removes the tombstone, which completes the disposal. If the shared
      helper restarts, its exit releases the journal and drops the
      tombstone.
    - **Reconnect:** standalone reconnect (`executor_standalone.go`,
      `executor_standalone_reconnect.go`) reads the tombstone. While the
      tombstone holds the journal, reconnect does not call Create on that
      journal, which would fail on the bbolt lock (`instance/manager.go`).
      It reports a retryable `journal held` error instead.
    - **Settlement:** a tombstone is verified death of its producer,
      because the cutoff froze its trackers, the native subprocess was
      reaped, and its stream is closed. It is not journal release.
    - Every case falls under the abrupt-teardown loss limit.
  - **Cutoff:** the drain first freezes every tracker of the instance, so no
    observation is produced after it. The flush target is the journal
    high-water after the frozen trackers' held slots and final projections
    are appended. Only a terminal, fenced disposal drain is exempt from the
    inspection budget, never from journal capacity or the disk reservation.
    A capacity refusal waits for ACKs to free space, on the capacity
    generation counter, within the same deadline.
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
    the instance. It keeps the inspection occupancy cap: projections over
    the cap stay parked, so a same-producer Resume never replays more than
    the bounded inspection prefix ahead of foreground events.
  - **Exact disposal:** the standalone continuation calls
    `ControlClient.DeleteInstance` with only an instance ID
    (`executor_standalone.go`). The legacy DELETE reads only the path ID and
    stops whichever instance it finds (`control_server.go`), and the client
    treats 404 as success (`control.go`). After ID reuse, or once A has
    finished on its own, that can report success for nothing or dispose of
    B. Every backend-owned disposal therefore follows one rule.
    - **Entry points:** terminal stop continuations, idle suspension,
      session deletion (retained-only owners included), replacement
      deletion, standalone startup duplicate and orphan recovery, standalone
      joint-failure cleanup (`executor_standalone.go`), and the task-owned
      Kubernetes normal stop and attach rollback
      (`executor_kubernetes_shared_cleanup.go`,
      `executor_kubernetes_shared_control.go`). Each threads the expected
      producer from its candidate inventory entry or from the create
      result, never from a later lookup by instance ID alone.
    - **Support and identity:** the authenticated inventory (`InstanceInfo`
      from `control.go`) gains the instance's producer ID and a
      `guarded_dispose` capability. Every new agentctl reports both, so an
      older peer is positively identified by a successful inventory
      response that lacks the capability field. The backend reads the
      expected producer from that same inventory.
    - **Guarded endpoint:** on a supporting peer, every entry point above
      uses a new guarded dispose endpoint. The request carries the
      expected producer, the attempt ID, and an intent: `drain`, or
      `no-drain` for replacement deletion. The server compares that producer
      with the instance it holds under its stop claim, and disposes of it
      only on a match.
    - **Receipt:** agentctl keeps a completion receipt (attempt ID,
      producer, outcome) in inventory until the backend acknowledges it or
      the helper exits. A lost reply is resolved from the receipt, or from
      verified exact absence: the inventory lists neither that producer nor
      a tombstone or receipt for it, and its journal is released.
    - **No fallback:** a guarded 404, mismatch, or transport failure never
      falls back to the legacy DELETE. A bare 404 is never proof, and never
      satisfies a deletion token.
    - **Older peers:** a positively identified older peer keeps today's
      legacy DELETE unchanged. Its reused-ID hazard predates this package and
      stays out of scope. No death is recorded from that response, and an
      older peer's inventory cannot show absence, so its rows wait for the
      shared settlement when agentctl ends.
  - **Replacement deletion:** some paths delete a previous same-session
    instance before opening a replacement: Docker reconnect
    (`executor_docker_reconnect_owner.go`), the broker-backed branch
    (`executor_docker.go`), and standalone reconnect
    (`executor_standalone_reconnect.go`). All three call
    `ControlClient.DeleteInstance` today; under exact disposal above they
    use the guarded endpoint on a supporting peer.
    - **No drain:** these paths send the `no-drain` intent and do not drain
      the old instance. A historical-owner drain would need backend
      admission for a non-current owner (`agent_delivery_owner.go`),
      transcript effects without the successor's foreground state, and a
      detached ACK path. None of those exists, and each would be a new
      delivery contract.
    - **Death and settlement:** death of that producer is recorded only
      from that exact disposal result, from verified absence, or from an
      `abandoned` tombstone naming it. That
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
    under the mutex would therefore always time out.
    - **Authorized identity:** today the request authorizes the textual ID,
      then takes the guard and reads the row (`task_operations.go`), and
      access is checked through the task of the row found
      (`service_access.go`). Deletion therefore captures the task and
      session incarnation it authorized, and revalidates that exact
      identity under the deletion claim before any owner lookup or stop. A
      different incarnation aborts with nothing stopped.

    Deletion takes an exclusive deletion token for the session, then
    classifies the owner at claim time:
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
    - **`closing` during deletion:** deletion returns a retryable
      incomplete result and releases its token. Lifecycle keeps `draining`
      for the exact owner and its bounded waiter finishes the exact cleanup.
      A fresh `DeleteSession` claims a new token and deletes only with the
      waiter's exact disposal receipt, or with verified no-owner evidence,
      for the same session incarnation. No token is left stranded when the
      caller exits.
  - **Agentctl idle reaper:** the helper's own reaper snapshots bare IDs and
    later calls `StopInstance(id)` (`instance/idle_reaper.go`,
    `instance/manager.go`). It now captures the instance and its producer
    with each candidate. Today request activity increments without the
    teardown claim (`instance/idle_reaper.go`), and the instance-map lock is
    released before `CloseAdmission` (`instance/manager.go`). So the final
    idle decision and the admission fence take one admission boundary: the
    same lock under which a request registers its activity. If the request
    wins, the reap is skipped; if the reap wins, the request is rejected
    before its handler starts. A reused ID is skipped too.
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
      closes the client, and disposes of the exact target through exact
      disposal above. It clears `draining` only after that cleanup
      succeeds. A failed runtime stop keeps the fence and the tracked
      execution (`manager_interaction.go`), so no prompt or replacement
      enters before a retry succeeds. On `closing`, it keeps the fence and
      the client and hands completion to the bounded waiter above. A retry
      joins the same attempt.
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

## Validation

Work order 02 owns the tests for every rule here.
