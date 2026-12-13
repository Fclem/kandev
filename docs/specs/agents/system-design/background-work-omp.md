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
Transport and task-store projection are designed in
[OMP background work projection](background-work-omp-projection.md),
liveness and settlement in
[OMP background work liveness and settlement](background-work-omp-settlement.md),
and teardown in [OMP background work teardown](background-work-omp-teardown.md).

## Requirement mapping

Requirements: [OMP background work](../requirements/omp-background-work.md).

| Requirement | Design sections |
| --- | --- |
| REQ-AGENTS-BACKGROUND-WORK-012 | Verified provider behavior; Job tracker; Card routing; Identity, scope, and fencing |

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
   sends no frame when the agent yields. When a job ends, OMP usually sends
   updates for the launch `toolCallId` with the terminal `async.state`, wakes
   the agent inside the same prompt, and then returns `end_turn`. Not always:
   a registered task child aborted before it obtains its permit settles the
   aggregate without publishing progress (`task/index.ts`), and the job
   manager skips delivery for a job already marked cancelled
   (`async/job-manager.ts`). Such a job gets no terminal frame and no wake
   even with the prompt open; its row goes `unknown` through grace.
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

These events are workload-only inspection observations (`InspectionOnly`).
Their transport, durable hand-off, and task-store projection are designed in
[OMP background work projection](background-work-omp-projection.md); their
liveness and settlement in
[OMP background work liveness and settlement](background-work-omp-settlement.md).

The tracker has one tap: after SDK decoding and ingress stamping, before
Kandev's tool-state normalization (`adapter_tools.go`). It reads the raw ACP
input and output, so classification and the full command never depend on
transcript normalization. It depends on which restore RPC produced each
frame, not on `isLoadingSession`.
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
  never reach the tool path for a tracked job. They only add their raw call
  IDs to the scope's possibly-owned set: OMP replays tool calls with their
  original IDs (`acp-agent.ts`), so such an ID may have an unseen live owner.
- **No live job frames during a restore:** OMP 19.0.0 reuses the live record
  on a same-handle load. It sends live and replay updates with the same
  `session/update` method and handle, so frames cannot be told apart by
  content. Live job frames are excluded instead. OMP sends job evidence only
  while a prompt is open (facts 3 and 5). When the tracker runs (`omp-acp`
  with `features.agentBackgroundWork` on), Kandev therefore starts a
  same-handle restore (`session/resume` or `session/load`) only when
  the last prompt on that handle has a peer terminal boundary: the exact
  `session/prompt` response was validated at ingress and joined through
  the SDK's notification watermark. A typed success needs a nonempty
  `stopReason`; a remote error needs a valid error envelope. The
  prompt-boundary claim is taken in the agentctl WS handlers before
  `mcpBackendClient.Reset()` cancels pending MCP requests
  (`api/agent.go`, `mcp/server/backend_client.go`), and before the
  attachment attempt. The adapter's `promptGate` carries that claim across
  the restore request until after the mode flip. A refused restore
  therefore leaves pending MCP requests intact.
  - The gate alone is not proof. Kandev releases it after an unacknowledged
    cancel (`adapter_prompt_cancel.go`), and OMP handles `session/load`
    independently of its prompt queue. Without a joined response the
    same-handle restore is refused until a subsequent prompt on that handle
    establishes a joined boundary or the transport is replaced. A late
    response alone can recover foreground attribution, not restore safety.
    With the flag off, restores keep today's behavior (`adapter_session.go`).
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

A task call can report a provisional job ID before its registered one. OMP
starts the task body before `register` returns, sets the call's
`primaryJobId` to the requested agent name until then, and suffixes an
occupied preferred ID (`task/index.ts`, `async/job-manager.ts`). An adopted
speculative child's progress can therefore arrive as `running/bg_1`, then
`running/bg_1-2`, then a terminal for `bg_1-2` only. A task call carries one
aggregate `details.async` (fact 1), so a task binding belongs to its
invocation, not to one job ID:

- A task binding records every job ID it has reported. A frame matches the
  binding whose set holds its `jobId`.
- On the current unambiguous invocation, a task frame with a new `jobId`
  rekeys that invocation's open task binding (provisional to registered)
  instead of creating a second binding. A terminal frame with a new `jobId`
  settles it.
- The work ID keeps the first-seen job ID, so the row is stable. Bash and
  eval bindings keep the full triple.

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
  terminal. If a task already has an open aggregate, adopting a qualified
  alias instead consumes that alias's exact held terminal before refreshing
  or applying a later outcome. The wire does not mark its own result apart from
  progress (`acp-event-mapper.ts` emits both as the same
  `tool_call_update`), so no update clears held evidence. It is dropped,
  with no row, when the raw call ID becomes ambiguous or the scope ends.
  Some never match: a zero-registration mixed batch sends `async.failed`
  with the requested `jobId` and never starts a job (`task/index.ts`).
  Held payloads therefore follow the shared early-evidence cap of 256 per
  connection (`background-work.md`). On overflow the oldest held payload is
  discarded and its triple is marked as needing reconciliation, with no
  guess. OMP discovery is events-only, so reconciliation is the later
  evidence itself: a matching `running` launch creates a `running` row, and
  without a later terminal that row goes `unknown` through grace. Without an
  unambiguous live invocation, a terminal-first frame creates nothing (fail
  closed).
- **Indistinguishable repeat:** a `running` frame for a retired triple is
  dropped and logged, never merged into the old row.
- **Fresh liveness:** live `running` evidence for a binding that is `unknown`
  in the same scope returns it to `running` at a new revision. It does not
  reopen the card. OMP emits such frames on fresh job output
  (`tools/bash.ts`), for example during a later prompt after cancel and grace.
  After a stream detach, the first `running` frame of a binding in the new
  attach epoch is emitted as a refresh even when the binding is still
  locally `running` ([freshness boundary](background-work-omp-settlement.md)).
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
    result, so output stays unavailable. For `eval`, OMP puts the final cell
    text, or the failure text, in the terminal async update's own `content`
    (`tools/eval.ts`), and the mapper passes the whole partial result as
    `rawOutput` (`acp-event-mapper.ts`). The tracker extracts that text from
    `rawOutput` as snapshot output when present. Capabilities declare
    `Output: "snapshot"` for `bash` and `eval`, and `"none"` for `task`.

  The binding is then retired. A retired triple never emits again.

Every observation increments the binding's revision, and the tracker sets
`WorkloadRunObservation.Revision`. One tracker mutex serializes validation,
the state change, the revision increment, and placement into the binding's
single pending slot. A drainer emits pending slots through the ordinary event
path outside the mutex, in revision order per binding. That covers frames,
prompt open and close, deadline expiry, and scope changes. Grace is per
binding (see the projection design): each running binding has its own
deadline, and the authoritative condition is that deadline, checked under
the tracker mutex. A scope token, invalidated only by a prompt opening, a
scope change, or adapter close, fences stale timer callbacks; it never
proves that any binding is due. Because revisions only increase, a delayed
HTTP snapshot of `running` cannot overwrite a later `unknown` or terminal
row in the client store.

Workload kinds: `bash` and `eval` map to shell, and `task` to subagent. A task
workload is the call's async part. Blocking children remain ordinary
transcript content (AC-012.2).

Titles come from structured launch input:

- `bash`: the full command (see the projection design for transport size).
- `eval`: the cell title, or else the language and the first code line.
- `task`: the agent name when every launch item names the same agent,
  otherwise the tool title, with no count. The launch input cannot show
  which items run detached: the effective agent policy picks inline or
  detached, and registration can fail per item (`task/index.ts`). A count
  could therefore describe children the row does not represent.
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
  the current one, that invocation was started in `live` mode, and the ID is
  not in the possibly-owned set. Such a frame belongs to it. A `running`
  state binds the triple. A terminal state binds nothing by itself (see
  Terminal first).
- **Ambiguous:** the raw call ID has an earlier invocation in the scope, is
  in the possibly-owned set, or the current invocation was started while
  launch evidence could have been missed (`load-replay`). The tracker creates
  no binding and no row. The frame follows today's tool path unchanged. This
  falls under the scoped-out transcript limitation for reused raw IDs, and
  public docs record it.

The tracker evaluates every frame independently of card status. Card routing
only decides whether a frame is also forwarded as a tool update.

Routing for frames whose triple is bound:

- Before the card reaches a terminal status, frames for the current
  invocation follow the ordinary tool path, as today, but only inside the
  proven window of the prompt that launched the invocation. Pre-return task
  progress is tool activity (AC-012.3). Kandev's cancel sweep keeps a
  recognized Task card open (`adapter_prompt.go`), and ingress stamps a
  frame with the prompt open when it arrives (`adapter_updates.go`). A
  bound frame arriving after its launch prompt closed would otherwise
  count as the next prompt's attempt evidence and cancel its watchdog
  (`event_handlers_streaming.go`). After the launch prompt closes, bound
  frames are inspection-only.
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
  tool update. A reused raw call ID is the exception. OMP's task
  session-name allocator and job manager use separate namespaces
  (`task/output-manager.ts`, `async/job-manager.ts`), and a task can switch
  from a provisional to a registered job ID (`task/index.ts`). A later task B
  can therefore get the same job ID as an evicted task A, and no frame can
  prove B's ID differs. Once a new `tool_call` starts on a raw call ID that
  has a bound or retired binding, that binding is ambiguous for provider
  transitions. Later frames matching its triple neither revive nor settle A,
  and B creates no binding. Ambiguity does not block A's per-binding grace to
  `unknown`, scope retirement, or reap.
- An unbound frame on the current invocation follows the ordinary tool path
  inside its launch prompt until the card closes. A zero-registration
  mixed batch can report `async.failed` both before its inline child runs
  and when it returns. After an earlier failure for the exact triple, only a
  failure frame with a structured inline child result in `details.results`
  can reach the closed card, once per invocation. Text changes and repeated
  failure states alone do not prove an inline result. If OMP supplies no
  distinguishable inline result, the card stays closed. This routing never
  replaces the workload's first terminal outcome.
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

A scope belongs to one accepted native binding within an adapter incarnation.

- **Adapter incarnation:** a random ID generated when the ACP adapter starts
  its agent process. A restarted process gets a new incarnation, so a reused
  `bg_1` cannot match an earlier row.
- **ACP session handle:** a Kandev-observed context reset or replacement
  installs a new binding and retires the previous scope. Returning to a
  retired handle opens a fresh scope; old workloads keep their retirement
  and reap evidence. Earlier and replayed raw call IDs stay ambiguous on the
  reused handle. An extension can switch the underlying OMP session via
  `newSession` or `switchSession` without changing the ACP handle. Kandev
  cannot observe that switch, so jobs keep their scope (AC-012.6).
- **Same-handle resume:** `session/resume` of the currently bound handle
  returns the existing managed session without changing its scope. Live
  frames are observed normally. Replayed frames cannot create, mutate, or
  rebind workloads (see Job tracker).

Workload identity:

- `work_id` and `run_id` are `omp:` plus a stable hash of (incarnation,
  accepted binding ordinal, type, launching tool call ID, `jobId`). They are
  unique in `task_session_background_work`, keyed by `(session_id, id)`
  (AC-012.6).
- `source_call_id` is the launching tool call ID. Each binding keeps its
  launch association immutably, and every tracker observation carries it,
  including `unknown` and terminal observations from grace expiry or reset
  repair. That way a repaired row keeps its origin even when its first
  `running` observation was dropped.
  - The association is the source call ID plus a launch reference:
    - `LaunchSubmissionID`: the delivery submission ID of the prompt that
      started the invocation. The adapter captures the launch reference when
      it observes the live `tool_call`: the submission from
      `deliveryPromptByGeneration` in `process/manager.go`, the generation,
      and the epoch. A later binding copies it unchanged. A job's first
      `running` frame can arrive during a later prompt after a cancel, and
      Kandev stamps notifications with the receiving prompt's generation
      (`adapter_updates.go`), so the reference is never taken at binding
      time. It is stable across backend recovery and is carried for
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
    - Origin is captured only inside a proven prompt-ownership window. After
      a cancel whose `session/prompt` response was not observed, the adapter
      releases its prompt gate (`adapter_prompt_cancel.go`) and installs the
      next prompt as current before that prompt's RPC is sent. A
      `tool_call` from the cancelled prompt can still arrive then, stamped
      with the new prompt's generation (`adapter_updates.go`). From that
      cancel on, a live `tool_call` records no launch reference: the
      invocation may still bind, and its origin stays unset.
    - The window reopens only on proof that no cancelled-prompt frame can
      still arrive. The cancelled prompt's own response cannot provide it:
      the pinned SDK drops a response whose request was locally abandoned
      (`acp-go-sdk` `connection.go`). OMP 19.0.0 serializes prompts
      (`acp-agent.ts`), so the proof is the `session/prompt` response of a
      later prompt that was sent after the cancel, observed through the
      SDK's notification watermark. Every earlier notification has then
      been delivered. Launches during that later prompt keep an unset
      origin; the next prompt's launches get theirs. Known bindings and
      prompt admission do not change. The same-handle restore rule keeps
      its own stricter proof.

    None of these travels in `AgentEvent.PromptGeneration`.
  - Lifecycle resolves `OriginTurnID` only while the row has none. It tries
    the submission record for `LaunchSubmissionID` first. It falls back to
    `promptTurnIDForGeneration` only when the current object's counter epoch
    equals `LaunchCounterEpoch`. A rebuilt object can reuse generation
    numbers, so a generation from an earlier epoch is never resolved. The
    recorder keeps a stored origin.
  - When neither reference resolves yet, the origin stays unset and the row
    stores the `LaunchSubmissionID`. When that submission settles, the
    projection design's origin fill sets the origin and advances the public
    revision, with no new OMP frame. A
    reference that never resolves leaves the origin unset. There is no
    fallback to a card found by raw call ID, because that lookup can return
    an older invocation's card.

Fencing:

- The tracker keeps every launch triple seen in a scope, bound or retired,
  until the scope ends, with no eviction. A late frame for a retired triple
  therefore cannot create a phantom row or settle twice. Memory is bounded by
  the scope's job count. A scope retired by a handle reset keeps more until
  the process incarnation is reaped: its nonterminal bindings, and every
  pending slot, terminal ones included, whose append has not committed. A
  slot holding a terminal is released only once its retirement is durably
  journaled. Reap can therefore end the nonterminal bindings and still emit
  an unjournaled terminal with its real outcome.
- Each frame is attributed to the native session ID it names, read when the
  adapter accepts the notification. Frames from an earlier native session go
  to that session's retired scope and change nothing.
- Observations already emitted under an old handle can reach lifecycle after
  the reset drain. To fence them, every tracker observation sets an additive
  `RequiresCurrentNativeSession` flag and carries the native session ID it was
  emitted for. The fence is decided once, at durable admission
  (`prepareDurableAgentDeliveryEvent`), and recorded as the event's effect
  disposition: a flagged `BackgroundWorkUpdated` event is rejected unless
  that ID equals the execution's current native session. `ScopeRetirement`
  projections follow their own rule
  ([liveness and settlement](background-work-omp-settlement.md#liveness-and-settlement)).
  The flag is generic, with no provider branch, and adapters that do not set
  it keep today's behavior. The regression test injects an observation
  created under the old handle after the final drain and asserts that it
  changes nothing.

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
regression in work order 02 (tracker, routing, identity, restore) or 04
(browser and smoke). Fixtures come from the `acpdbg script` mode (work order
01). Real-binary results are labelled separately from fixture results.
