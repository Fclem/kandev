---
status: draft
system: agents
created: 2026-11-28
requirements:
  - REQ-AGENTS-BACKGROUND-WORK-012
---

# OMP background work

## Purpose and boundaries

Agents owns Oh My Pi (`omp-acp`) job identity and its ACP observations. This
design extends [shared background work](background-work.md) through its
existing workload observation event, task-store projection, and responsive
viewer. It adds no table, websocket event, frontend state slice, or React
provider branch.

Delivery of a user message during OMP's background wait is designed in
[OMP delivery during a background wait](background-work-omp-wait-delivery.md).
This design changes no steering, admission, or queueing behavior.

## Requirement mapping

Requirements: [OMP background work](../requirements/omp-background-work.md).

| Requirement | Design sections |
| --- | --- |
| REQ-AGENTS-BACKGROUND-WORK-012 | Verified provider behavior; Job tracker; Card routing; Identity, scope, and fencing; Liveness and settlement |

## Verified provider behavior

The evidence comes from `omp` 19.0.0 over stdio, recorded on 2026-11-28; see
[protocol evidence](../../../plans/omp-background-work/protocol-evidence.md).
Source references point to that release's `packages/coding-agent/src/`.

1. An async `bash` call returns at once. Its tool result is a
   `tool_call_update` with `status: completed` and
   `rawOutput.details.async = { state: "running", jobId, type: "bash" }`.
   - `eval` produces `type: "eval"` jobs only when
     `eval.autoBackground.enabled` is set; `eval` has no `async` input.
   - A `task` call can report `in_progress` frames with `async.state: running`
     before its own result.
   - A task batch can mix detached children with children of a custom
     `blocking: true` agent. The progress frames and the final tool result
     carry the same aggregate `details.async`.
2. The mapper (`modes/acp/acp-event-mapper.ts`) derives an update's `status`
   from `details.async.state`: `running` becomes `in_progress`, `completed`
   becomes `completed`, and `failed` or `cancelled` becomes `failed`. An
   async-progress frame and the tool result cannot always be told apart.
3. OMP keeps `session/prompt` open while any job owned by the session runs. It
   sends no frame when the agent yields. When a job ends, OMP sends updates for
   the launch `toolCallId` with the terminal `async.state`, wakes the agent
   inside the same prompt, and then returns `end_turn`.
4. During that wait, a second `session/prompt` blocks until the jobs end.
   `_session/steering` returns `{ outcome: "promptRequired" }`. It also
   returns that outcome whenever no run is active, including during an abort.
5. `session/cancel` is a notification. It resolves the in-flight prompt with
   `cancelled` and leaves the jobs running. A job that ends while no prompt is
   open produces no ACP frame, and OMP carries its result into the next
   prompt.
6. A `session/prompt` sent right after the cancel is answered at once and
   resumes the native wait. OMP queues it behind the cancelled prompt's
   cleanup. A later job update still carries the original launch `toolCallId`,
   and the agent's automatic response arrives in that prompt.
7. Job IDs restart at `bg_1` in every process. Tool call IDs come from the
   model provider. `session/load` replays history as `session/update`
   notifications.

## Job tracker

Add `omp_background.go` in `internal/agentctl/server/adapter/transport/acp/`.
It holds an `ompAgentID` constant and an adapter-owned tracker. The tracker
runs only for `omp-acp` when `features.agentBackgroundWork` is enabled.

The tracker does not use the `backgroundlaunch` recognizer registry,
`confirmBackgroundLaunch`, or payload background-work stamping. Those paths
feed detached-work accounting and handle subagents with Claude-specific
statuses. The tracker emits `streams.EventTypeBackgroundWorkUpdated` events.
The orchestrator records their `WorkloadRunObservation` through
`handleBackgroundWorkUpdatedEvent`, which persists and publishes the rows
without accounting or admission effects (AC-012.7).

These events are workload-only inspection observations. They carry an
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
    completion therefore never wait behind it. Held slots are re-offered
    after each successful `Journal.Acknowledge` in the delivery ACK handler
    and when `applyDeliveryCapacityLocked` reports freed capacity.
- **Store writes:** a row keeps two revisions. `revision` stays the public
  projection revision and increases on every committed change, including
  settlement and origin enrichment. A new additive `adapter_revision` column
  keeps the last applied adapter revision. Inside the store's per-session
  background-work transaction (`beginBackgroundWorkTx`), an observation with
  a positive adapter revision applies only when it exceeds `adapter_revision`.
  An equal one may only fill an unset origin, and a lower one is dropped.
  Workload and run update together. Terminal precedence: a nonterminal
  observation never replaces a terminal row. A real outcome (`completed`,
  `failed`, `interrupted`) may replace `ended`, as the shared design allows
  for late terminal evidence; nothing replaces a real outcome. Observations
  without an adapter revision keep today's `background_work.go` behavior.
  The orchestrator publishes the committed projection only.
- **Snapshot reconcile:** stream acknowledgement follows the lifecycle
  callback, not the workload commit (`stream_event_processor.go`). A reset
  buffer or a task-store refusal can therefore leave an acknowledged
  observation uncommitted. While agentctl lives, it is the authority.
  - The tracker implements the existing optional
    `BackgroundWorkProvider.BackgroundWorkSnapshot`: the latest observation
    of every binding it holds, including retired scopes' final projections.
    The process manager keeps earlier subprocess incarnations' final
    projections until agentctl exits; memory is bounded by the jobs launched.
    Work order 02 wires the missing pull path: an agentctl route, a client
    method, and lifecycle `GetBackgroundWorkSnapshot`.
  - One single-flight reconcile worker per live execution pulls and applies
    each entry through the conditional write. It runs when a durable stream
    attaches to a retained process, after a reset commits, after a
    task-store refusal, and when a submission settles while a row of that
    execution has an unresolved origin. A failed pull and a refused write
    both retry with exponential backoff capped at 30 s, until one pass
    commits or the execution ends.
- **Prompt generation:** `AgentEvent.PromptGeneration` is 0 on these events,
  so the orchestrator's stream-generation and cancellation-ownership fences
  (`event_handlers_streaming.go`, `task_operations.go`) cannot drop them. The
  launch reference travels in separate observation fields (see Workload
  identity). The execution and native-session fences still apply.
- **Foreground activity:** `event_handlers_streaming.go` neither cancels
  clarification watchdogs (`cancelClarificationWatchdogsForSession`) nor
  records foreground progress for a `BackgroundWorkUpdated` event. This rule
  applies to every adapter, because workload observations never prove that
  the foreground consumed a clarification answer.

The tracker reads frames after the adapter has normalized them, as a tap. It
depends on which restore RPC produced each frame, not on `isLoadingSession`.
That flag is set before Kandev chooses between resume and load. A successful
load clears it at `installNativeBindingBarrier`. A mode read later on the
notification worker can therefore misclassify frames that are still queued.

Each notification is classified at ingress instead. The ACP client callback
stamps it with the current restore mode under the same lock that switches the
mode. Mode transitions are ordered in the same FIFO as the notifications. The
stamp is applied before legacy replay suppression and before any tool-state
mutation, and the tracker and card routing use only the stamp.

- **`live` (normal prompts and `session/resume`):** OMP 19.0.0 reuses the
  managed session without replay, so frames are observed normally.
- **`load-replay` (`session/load`):** replayed history is not evidence. These
  frames cannot create, mutate, or rebind any binding or invocation, and they
  never reach the tool path for a tracked job.
- **No live job frames during a restore:** OMP 19.0.0 reuses the live record
  on a same-handle load. It sends live and replay updates with the same
  `session/update` method and handle, so frames cannot be told apart by
  content. Live job frames are excluded instead. OMP sends job evidence only
  while a prompt is open (facts 3 and 5). For `omp-acp`, Kandev therefore
  starts a same-handle restore (`session/resume` or `session/load`) only when
  the previous prompt on that handle has a peer terminal boundary: its
  `session/prompt` response was observed. The adapter holds `promptGate` from
  before the restore request until after the mode flip.
  - The gate alone is not proof. Kandev releases it after an unacknowledged
    cancel (`adapter_prompt_cancel.go`), and OMP handles `session/load`
    independently of its prompt queue. If the previous prompt's response was
    never observed, the same-handle restore is rejected until the transport
    is replaced, rather than overlapping a possibly open remote prompt.
- **Ending a load:** the mode returns to `live` only on proof that this
  load's replay ended, which is the load's own response observed through the
  SDK's notification watermark, or on transport replacement. The flip happens
  while the prompt gate is still held, so the first live job frame can come
  only from a prompt admitted after the flip. OMP dispatches requests
  concurrently and awaits each replay notification separately, so a later
  RPC's response proves nothing about the replay.
- **Load without proof:** a load that ends by local timeout or error has no
  proof. Its handle stays in `load-replay` for the rest of that transport's
  life. New launches on it are not tracked (fail closed), and a running row
  goes `unknown` through grace (AC-012.5, AC-012.6).

A pure reader extracts `details.async` from `rawOutput`. It accepts the
`{rawOutput: ...}` envelope. The value is valid only when all of these hold:

- `state` is `running`, `completed`, `failed`, or `cancelled`.
- `jobId` is a nonempty string.
- `type` is `bash`, `eval`, or `task`.

Anything else is ignored. The reader never parses human-readable text.

A launch identity is the triple (type, launching tool call ID, `jobId`) within
the current scope (see Identity, scope, and fencing). Neither `jobId` nor a
raw tool call ID is unique alone. A task launch requests a preferred ID
derived from its agent name, and OMP checks that ID only against live jobs
(`async/job-manager.ts`), so a task can reuse a retired bash `bg_1`. The
provider can also reuse raw call IDs. Bindings and tombstones are keyed by the
full triple. Each binding holds the title, the launch prompt generation, a
revision counter, and the last emitted state.

- **Create:** a valid frame whose triple has not been seen in this scope
  creates a binding only if its state is `running` and its ownership is
  unambiguous (see Card routing). The tracker emits one `running`
  observation at revision 1. Pre-return task progress therefore creates the
  workload (fact 1). An unambiguous new launch that shares a component with
  an earlier launch still has a distinct triple, so it gets its own binding.
- **Terminal first:** OMP starts a job before it returns the launch result
  (`tools/bash.ts`), and an async `tool_result` extension hook can hold that
  result, so a terminal frame can precede the launch's `running` frame. An
  unseen triple whose first frame is terminal therefore creates nothing yet.
  On a uniquely owned live invocation, the tracker holds that terminal as
  pending evidence for its triple. When the matching `running` launch
  arrives, it creates the binding and settles it at once with the held
  terminal. The held evidence is dropped, with no row, when the invocation's
  own launch result carries no matching `running`, when the raw call ID
  becomes ambiguous, or when the scope ends. Without an unambiguous live
  invocation, a terminal-first frame creates nothing (fail closed).
- **Indistinguishable repeat:** a `running` frame for a retired triple is
  dropped and logged, never merged into the old row.
- **Fresh liveness:** live `running` evidence for a binding that is `unknown`
  in the same scope returns it to `running` at a new revision. It does not
  reopen the card. OMP emits such frames on fresh job output
  (`tools/bash.ts`), for example during a later prompt after cancel and grace.
- **Settle:** a terminal state emits one terminal observation:
  - `completed`, `failed`, or `interrupted` (for `cancelled`).
  - `FinishedAt` set to the observation time.
  - The exit code when `details.exitCode` is an integer; otherwise it stays
    unavailable and is never set to zero.
  - Snapshot output only where the job's own result is known (AC-012.7). The
    text comes from the job result inside `rawOutput`, never from the outer
    ACP `content`, which can prepend launch text. For `bash`, it is the
    command output in the terminal async update. `OutputTruncated` is set when
    OMP's structured result records truncation, or when Kandev applies its
    UTF-8-safe 64 KiB cap. For `task`, OMP's terminal aggregate carries a status
    line ("Background task … complete") or inline-child text, not the async
    result, so output stays unavailable. For `eval`, output stays unavailable
    unless the work order 01 fixture proves that the terminal frame carries
    only the cell result. Capabilities declare `Output: "snapshot"` only for
    kinds that produce one.

  The binding is then retired. A retired triple never emits again.

Every observation increments the binding's revision, and the tracker sets
`WorkloadRunObservation.Revision`. One tracker mutex serializes validation,
the state change, the revision increment, and placement into the binding's
single pending slot. A drainer emits pending slots through the ordinary event
path outside the mutex, in revision order per binding. That covers frames,
prompt open and close, timer
expiry, and scope changes. A grace timer carries the scope token of the
prompt-close that armed it. Only a prompt opening, a scope change, or adapter
close invalidates that token. A terminal frame for one job does not. When the
timer fires with a valid token, it checks each binding under the lock and
moves only those still `running` to `unknown`. Because revisions only
increase, a delayed HTTP snapshot of `running` cannot overwrite a later
`unknown` or terminal row in the client store.

Workload kinds: `bash` and `eval` map to shell, and `task` to subagent. A task
workload is the call's async part. Blocking children remain ordinary
transcript content (AC-012.2).

Titles come from structured launch input:

- `bash`: the command.
- `eval`: the cell title, or else the language and the first code line.
- `task`: the agent name when all items share one, plus the item count;
  otherwise "N subagents".
- Fallback: the tool title.

Capabilities are inspection-only, with `Discovery: "events_only"` and no
actions. `Output` is `"snapshot"` for kinds that produce result output and
`"none"` otherwise.

## Card routing

The launch card is the ordinary tool message. Card routing is independent of
workload settlement. The workload's snapshot output, where available, is the
authoritative display of a job's result.

The tracker reads the raw `details.async` evidence before the normalizer
touches the tool-call state for that ID. A `tool_call` notification starts a
new invocation for its raw call ID, and that invocation becomes current. The
wire gives no invocation marker on later frames, so ownership of a frame
whose triple is not yet bound is decided as follows:

- **Unambiguous:** the raw call ID has exactly one invocation in the scope,
  the current one, and that invocation was started in `live` mode. Such a
  frame belongs to it. A `running` state binds the triple. A terminal state
  binds nothing and creates no row, but before the card is terminal the frame
  follows the ordinary tool path. That preserves the invocation's own result,
  for example a mixed batch whose async registrations all failed and whose
  blocking child still returned a result (`task/index.ts`).
- **Ambiguous:** the raw call ID has an earlier invocation in the scope, or
  the current invocation was started while launch evidence could have been
  missed (`load-replay`). The tracker creates no binding and no row. The frame
  follows today's tool path unchanged. This falls under the scoped-out
  transcript limitation for reused raw IDs, and public docs record it.

Routing for frames whose triple is bound:

- Before the card reaches a terminal status, frames for the current
  invocation follow the ordinary tool path, as today. Pre-return task
  progress is tool activity (AC-012.3).
- After the card is terminal, every frame for a bound or retired job is
  job-only, including the job's terminal frame. It updates only the tracker
  and is never forwarded as a tool update. This rule takes precedence over
  pre-result progress (AC-012.3). Forwarding the frame would make
  `event_handlers_streaming.go` treat a background completion as
  prompt-attempt evidence and cancel a later prompt's clarification
  watchdog. The cost is that a mixed task batch whose card OMP marked
  terminal early does not receive its final invocation result on the card.
  Public docs record this limitation.
- A frame whose triple is bound to an earlier invocation is job evidence only.
  It settles that earlier workload when terminal and is never forwarded as a
  tool update.
- After the card is terminal, an unbound frame on that invocation is dropped
  from the tool path, and the tracker creates nothing from it.
- Frames with no valid `details.async` keep their ordinary handling.

The design adds no card mutation path and no new card promise.

Transcript identity stays out of scope. When a model provider reuses a raw
tool call ID within one Kandev session, transcript lookup by
`(session, tool_call_id)` returns the oldest row for every agent today
(`task/repository/sqlite/message.go`). This package does not change that. It
guarantees only that OMP workload identity and settlement are correct, and
that it never forwards an earlier invocation's frame as a tool update.
Per-invocation transcript identity is a cross-agent transcript change with its
own owner.

## Identity, scope, and fencing

A scope is the tuple (adapter incarnation, native ACP session ID).

- **Adapter incarnation:** a random ID generated when the ACP adapter starts
  its agent process. A restarted process gets a new incarnation, so a reused
  `bg_1` cannot match an earlier row.
- **ACP session handle:** a Kandev-observed context reset or replacement
  creates a new handle, and therefore a new scope. The ACP `sessionId` is a
  stable handle. It is not always OMP's conversation identity: OMP keeps the
  handle when an extension switches the underlying session (`newSession` or
  `switchSession`) and stamps live updates with the handle. Kandev cannot
  observe such an internal switch. Jobs keep their scope across it, and that
  case is out of scope (AC-012.6).
- **Same-handle resume:** `session/resume` of a handle that is already loaded
  in the same OMP process returns the existing managed session, and its jobs
  survive. The scope does not change, and frames are observed normally. A
  `session/load` cannot create, mutate, or rebind bindings (see Job tracker).

Workload identity:

- `work_id` and `run_id` are `omp:` plus a stable hash of (incarnation, native
  session ID, type, launching tool call ID, `jobId`). They are unique in
  `task_session_background_work`, which is keyed by `(session_id, id)`
  (AC-012.6).
- `source_call_id` is the launching tool call ID. Each binding keeps its
  launch association immutably, and every tracker observation carries it,
  including `unknown` and terminal observations from grace expiry or reset
  repair. That way a repaired row keeps its origin even when its first
  `running` observation was dropped.
  - The association is the source call ID plus a launch reference:
    - `LaunchSubmissionID`: the delivery submission ID of the prompt that was
      active when the launch was observed. Agentctl stamps it when the binding
      is created, from its generation-to-submission map
      (`deliveryPromptByGeneration` in `process/manager.go`), and the tracker
      retains it. It is stable across backend recovery and is carried for
      inspection only, never for foreground attribution.
    - `LaunchPromptGeneration`, qualified by `LaunchCounterEpoch`. That is a
      random ID created with each lifecycle `AgentExecution` object, which
      owns the generation counter. A rebuilt object gets a new epoch, even
      when retained remote recovery reuses the same `AgentExecutionID`
      (`remote_recovery.go`). Lifecycle passes the epoch additively with each
      prompt request, and the adapter records it next to the generation.
    - Work order 02 verifies that a durable submission-to-turn record exists.
      A settled submission's validated `TerminalTurnID`
      (`task/models/agent_delivery.go`) is positive evidence. If no such
      record exists, only the same-epoch generation path resolves origins,
      and the origin otherwise stays unset.

    None of these travels in `AgentEvent.PromptGeneration`.
  - Lifecycle resolves `OriginTurnID` only while the row has none. It tries
    the submission record for `LaunchSubmissionID` first. It falls back to
    `promptTurnIDForGeneration` only when the current object's counter epoch
    equals `LaunchCounterEpoch`. A rebuilt object can reuse generation
    numbers, so a generation from an earlier epoch is never resolved. The
    recorder keeps a stored origin.
  - When neither reference resolves yet, the origin stays unset and the
    orchestrator remembers the row's `LaunchSubmissionID`. When that
    submission settles, a snapshot reconcile fills the origin from the
    settled record through an equal-adapter-revision write, which advances
    the public revision, with no new OMP frame.
    The attach reconcile rebuilds that memory after a backend restart. A
    reference that never resolves leaves the origin unset. There is no
    fallback to a card found by raw call ID, because that lookup can return
    an older invocation's card.

Fencing:

- The tracker keeps every launch triple seen in a scope, bound or retired,
  until the scope ends, with no eviction. A late frame for a retired triple
  therefore cannot create a phantom row or settle twice. Memory is bounded by
  the scope's job count.
- Each frame is attributed to the native session ID it names, read when the
  adapter accepts the notification. Frames from an earlier native session go
  to that session's retired scope and change nothing.
- Observations already emitted under an old handle can reach lifecycle after
  the reset drain. To fence them, every tracker observation sets an additive
  `RequiresCurrentNativeSession` flag and carries the native session ID it was
  emitted for. At the lifecycle boundary (`handleAgentEventState`), a flagged
  `BackgroundWorkUpdated` event is dropped unless that ID equals the
  execution's current native session. `ScopeRetirement` projections follow
  their own rule (see Liveness and settlement). The flag is generic, with no
  provider branch, and adapters that do not set it keep today's behavior. The
  regression test injects an observation created under the old handle after
  the final drain and asserts that it changes nothing.

## Liveness and settlement

OMP reports job evidence only while a prompt is open (facts 3 and 5).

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

- **Subprocess end inside a live agentctl:** a context-reset fallback stops
  and restarts the OMP subprocess within the same `AgentExecution` and
  agentctl (`stopAgentProcessForRestart` in `manager_interaction.go`), and
  the shared settler never runs for it. Agentctl therefore owns this
  settlement. On `Stop` or a verified subprocess exit, before the adapter is
  discarded, the process manager takes the tracker's final projections:
  every nonterminal binding becomes `ended` with an unknown outcome at a new
  revision, flagged `ScopeRetirement`. It appends them to the journal and
  keeps them for snapshots. The incarnation is part of every work ID, so
  successor rows are never touched. A delayed predecessor snapshot entry
  loses to the higher retirement revision.
- Verified agentctl death and idle reclaim use the shared process-end
  settlement. Rows become `ended` with an unknown outcome, never `unknown`.
  Settlement and OMP observation writes, snapshot entries included, are
  serialized by `beginBackgroundWorkTx`. That lock is a leaf: it is never held
  across lifecycle or event-bus calls, and publication follows commit. The
  orchestrator's session lifecycle lock, which `ResetAgentContext` holds
  while it synchronously projects buffered retirements, is never taken by a
  projection. Inside the transaction, a write re-reads the executor-running
  record that `backgroundWorkProcessGone` uses. When that record no longer
  shows the observation's execution as live, a nonterminal entry is stored
  as `ended` with an unknown outcome, never `running` or `unknown`.
- A backend-only restart is not process-death evidence. When the agentctl
  process and OMP process are retained, startup reconciliation leaves the rows
  as they are (`event_handlers_background_work.go` skips live processes and
  failed probes). The attach reconcile then restores any observation that was
  acknowledged but not committed. The tracker keeps its scope, so later
  terminal evidence settles the rows. When the process is verified dead, rows
  settle as `ended`.
- `Adapter.Close` itself emits nothing, because sends are rejected after
  close; the process manager emits subprocess-end projections as above. A
  browser reconnect changes nothing.
- The generic prompt-end sweep in `adapter_prompt.go` and
  `settleUnverifiedOpenCodeBackgroundWork` do not touch OMP bindings.

## Activity and UI

No UI component changes. The shared chip, tabs, desktop detail tabs, and
phone drawer render OMP rows. The coarse session stays `RUNNING` during the
native wait.

## Gating and compatibility

- `features.agentBackgroundWork` gates the tracker.
- Without `details.async`, no workload appears. Recognition never depends on
  a version string or display name.

## Validation

The work orders own the tests. Every rule in this design has a named
regression in work order 02 (tracker, routing, identity, restore, reset,
inspection transport, reconcile) or 04 (browser and smoke). Fixtures come
from the `acpdbg script` mode (work order 01). Real-binary results are
labelled separately from fixture results.
