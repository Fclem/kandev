---
status: draft
system: agents
created: 2026-11-28
requirements:
  - REQ-AGENTS-BACKGROUND-WORK-012
  - REQ-AGENTS-BACKGROUND-WORK-013
---

# OMP background work

## Purpose and boundaries

Agents owns Oh My Pi (`omp-acp`) job identity and its ACP observations. This
design extends [shared background work](background-work.md) through its
existing workload observation event, task-store projection, and responsive
viewer. It adds no table, websocket event, frontend state slice, or React
provider branch.

Ownership of the other parts:

- [Explicit turn steering](../../platform/requirements/explicit-turn-steering.md)
  owns same-turn delivery. The separate OMP steering work owns OMP steering
  negotiation and the `injected` outcome. This design consumes one typed
  outcome from that work.
- [Send Now](../../ui/system-design/message-queue-send-now.md) owns
  replacement turns: the captured-turn cancellation fence, silent cancellation,
  durable submission, and restore. The release reuses it and adds no second
  replacement mechanism.
- [Session activity](../../platform/requirements/background-work-liveness.md),
  prompt admission, workflow placement, and goal completion keep their owners.

## Requirement mapping

Requirements: [OMP background work](../requirements/omp-background-work.md).

| Requirement | Design sections |
| --- | --- |
| REQ-AGENTS-BACKGROUND-WORK-012 | Verified provider behavior; Job tracker; Card routing; Identity and fencing; Liveness and settlement |
| REQ-AGENTS-BACKGROUND-WORK-013 | Verified provider behavior; Releasable wait signal; Release through Send Now; Gating and compatibility |

## Verified provider behavior

The evidence comes from `omp` 19.0.0 over stdio, recorded on 2026-11-28; see
[protocol evidence](../../../plans/omp-background-work/protocol-evidence.md).
Source references point to that release's
`packages/coding-agent/src/modes/acp/` and `src/session/` modules.

1. An async `bash` call returns at once. Its tool result is a `tool_call_update`
   with `status: completed` and
   `rawOutput.details.async = { state: "running", jobId, type: "bash" }`.
   `eval` produces `type: "eval"` jobs only when `eval.autoBackground.enabled`
   is set; `eval` has no `async` input. A `task` call can report
   `in_progress` frames with `async.state: running` before its own result. A
   task batch can mix detached and inline children.
2. The mapper (`acp-event-mapper.ts`) derives an update's `status` from
   `details.async.state` (`running` → `in_progress`, `completed` →
   `completed`, `failed`/`cancelled` → `failed`). An async-progress frame and
   the tool result therefore cannot always be told apart by status alone.
3. OMP keeps `session/prompt` open while any job owned by the session runs. It
   sends no frame when the agent yields. When a job ends, it sends updates for
   the launch `toolCallId` with the terminal `async.state`, wakes the agent
   inside the same prompt, and then returns `end_turn`.
4. During that wait, a second `session/prompt` blocks until the jobs end.
   `_session/steering` returns `{ outcome: "promptRequired" }`. The same
   outcome is returned whenever no run is active, including during an abort.
5. `session/cancel` is a notification. It resolves the in-flight prompt with
   `cancelled` and leaves jobs running. A job that ends while no prompt is open
   produces no ACP frame. OMP carries its result into the next prompt.
6. A `session/prompt` sent right after the cancel is answered at once and
   resumes the native wait. A later job update still carries the original
   launch `toolCallId`. The agent's automatic response arrives in that prompt.
7. Job IDs restart at `bg_1` in every process. Tool call IDs come from the
   model provider and are not guaranteed unique across processes or native
   sessions.

## Job tracker

Add `omp_background.go` in `internal/agentctl/server/adapter/transport/acp/`
with an `ompAgentID` constant and an adapter-owned OMP job tracker. It is
active only for `omp-acp` with `features.agentBackgroundWork` enabled.

The tracker does not use the `backgroundlaunch` recognizer registry,
`confirmBackgroundLaunch`, or payload background-work stamping. Those paths
feed detached-work accounting and treat subagents through Claude-specific
statuses. OMP jobs are observation-only. The tracker emits
`streams.EventTypeBackgroundWorkUpdated` events whose
`WorkloadRunObservation` the orchestrator records through
`handleBackgroundWorkUpdatedEvent`. That path persists and publishes rows
without accounting or admission effects (AC-012.7).

For each `tool_call_update` from `omp-acp`, a pure reader extracts
`details.async` from `rawOutput`, accepting the `{rawOutput: ...}` envelope.
The value is valid only when `state` is one of `running`, `completed`,
`failed`, or `cancelled`, `jobId` is a nonempty string, and `type` is `bash`,
`eval`, or `task`. Anything else is ignored. Never parse human-readable
"Backgrounded as job" text.

The tracker keeps one binding per launch, keyed by the scope below. A binding
holds the tool call ID, `jobId`, type, title, workload ID, the last emitted
state, and whether the card is terminal.

- First valid observation with `state: running`: create the binding and emit
  one `running` observation. This happens whether or not the frame is the tool
  result, so pre-return task progress creates the workload (fact 1).
- A later frame for a bound launch must match the binding's `jobId` and type.
  A mismatch is not evidence for that job. It is handled as an ordinary tool
  frame and logged.
- Terminal `async.state`: emit one terminal observation with `completed`,
  `failed`, or `interrupted` (for `cancelled`). Set `FinishedAt` to the
  observation time. Use the exit code when `details.exitCode` is an integer;
  otherwise leave it unavailable, never zero. Then retire the binding.
- An observation whose first valid state is already terminal creates the
  workload and settles it at once. The settled row remains in History.

Workload kind: `bash` and `eval` map to shell, and `task` to subagent. A task
workload represents only the call's async part. Inline children remain
ordinary transcript content (AC-012.2).

Titles come from structured launch input only. For `bash`, use the command.
For `eval`, use the cell title, or else the language plus the first code line.
For `task`, use the agent name when every item names the same agent, plus the
item count from the structured task list; otherwise use "N subagents".
Missing fields fall back to the tool title. Compact views truncate.

Capabilities are `streams.InspectionOnlyWorkloadCapabilities()`. OMP exposes
no ACP job stop, input, or output stream.

## Card routing

The launch card is the ordinary tool message, and it keeps ordinary semantics
until it reaches a terminal status. Frames before that, including pre-return
task progress, are tool activity (AC-012.3).

After the card is terminal, frames for its bound job are job-only. The
adapter emits the workload observation and no `EventTypeToolUpdate`. There is
no status change, finalizer arming, foreground activity, or session-running
transition. On the job's terminal frame, the adapter emits one output-only
enrichment for the existing card. It appends the reported result text through
the existing tool-update path with the card's terminal status unchanged, and it
never creates a card.

Limitation from fact 2: when a mixed task batch reports a terminal async state
before its own result, the mapper sends `completed`, and the card can become
terminal early. The workload still settles correctly. Later frames for that
call are job-only, and the invocation's final result text is still appended.
This follows the provider's mapping and is recorded in public docs. No fixture
asserts otherwise.

## Identity and fencing

Scope is the tuple (agentctl execution ID, native ACP session ID, tool call
ID).

- `work_id` and `run_id` are `omp:` plus a stable hash of that tuple. They are
  unique within `task_session_background_work`, whose key is
  `(session_id, id)`, across process restarts and native session resets
  (AC-012.6).
- `source_call_id` is the raw tool call ID, so the existing row-to-card link
  resolves within the session. The recorder derives the origin turn from that
  card as it does for other adapters. Card enrichment uses the same emitted
  tool call ID the card was created with, within the same execution.
- Retired bindings stay in a bounded fence (last 256 per native session). A
  later frame that matches a retired (scope, `jobId`) produces nothing: no
  workload change and no tool update. A frame that matches a retired call ID
  but carries a different `jobId` is an ordinary tool frame.
- On native session change (reset, `session/load`, replacement) or adapter
  close, the tracker retires every binding of the old native session. Running
  rows become `unknown` and the fence keeps their scope. Frames still queued
  from the old native session are fenced by the existing native-generation
  checks before they reach the tracker.

## Liveness and settlement

OMP reports job evidence only while a prompt is open (facts 3 and 5).

- While a prompt is open on the native session, bound jobs stay `running`.
- When no prompt is open, the tracker starts a grace timer, `ompJobPromptGrace`
  (10 s, shortened in tests). If a prompt starts before it fires, nothing
  changes; this covers the cancel-then-prompt gap of a release (fact 6). If it
  fires, every running binding emits `unknown` and stays retained, so a later
  terminal frame in any later prompt of the same scope settles the row
  (AC-012.5).
- The timer is ordered after the prompt's notification barrier, so frames that
  precede the prompt response are applied first.
- Process end, idle reclaim, and backend restart use the shared process-end
  settlement. A browser reconnect is not process evidence and changes nothing.
- The generic prompt-end sweep in `adapter_prompt.go` and
  `settleUnverifiedOpenCodeBackgroundWork` do not touch OMP bindings. The
  tracker owns the OMP lifecycle.

## Releasable wait signal

When the OMP steering attempt for a message returns `promptRequired`, the
adapter attaches `background_wait: true` to the typed outcome only if both
hold at that moment:

- The adapter has an open prompt on the current native session.
- The tracker holds at least one `running` binding in that native session.

The flag is computed under the adapter lock from in-memory, scope-fenced state.
It is not computed from stored rows, which can lag or belong to an earlier
execution. `promptRequired` without the flag is ordinary non-acceptance
(AC-013.4).

Contract with the steering work: `promptRequired` is a definite non-acceptance
with no provider write. It reaches the orchestrator as a typed not-dispatched
result, carrying `background_wait` additively through the existing
agentctl → lifecycle → executor result. Older peers omit the field, which
means false. This design does not specify `injected`, `failed`, or uncertain
outcomes.

## Release through Send Now

The orchestrator's steer path (`internal/orchestrator/steer.go`) handles a
not-dispatched result whose `background_wait` is true:

1. Within `WithSessionAdmission`, queue the message with the existing queue
   service. This keeps the message's identity, recorded-message provenance,
   attachments, model, and plan mode. The entry goes to the queue tail, so
   order rules are unchanged.
2. Still under admission, start the Send Now exact-entry path for that entry.
   The expected turn is the turn captured when the steer was admitted. Use a
   release option that does not turn Auto-run on (AC-013.2).
3. Send Now's existing guarantees carry the rest:
   - The captured-turn check means only that turn is cancelled. A newer turn
     makes the release fail closed, and the entry stays queued (AC-013.7).
   - The cancellation is silent, with no turn-completion workflow effects.
     A late completion from the cancelled turn cannot settle the replacement
     (AC-UI-MESSAGE-QUEUE-SEND-NOW-001.10).
   - The replacement turn gets its own durable submission, generation, and
     completion owner.
   - Delivery is at most once. An undelivered claim follows the existing
     restore and not-delivered rules (AC-013.8).
4. If the queue already holds earlier entries, the steer path keeps its
   queue-first behavior. Release applies only when the new message is the sole
   pending entry, so the release never reorders queued work.

The agent-level cancel reaches OMP as `session/cancel`, which ends only the
wait (fact 5). The replacement `session/prompt` follows from Send Now's
dispatch. OMP answers it and resumes the wait (fact 6). The tracker keeps the
jobs `running` across the gap, inside `ompJobPromptGrace`. Later frames settle
the original rows (AC-013.3).

Race: a job can end between `promptRequired` and the cancel. OMP then starts
a wake run inside the same captured turn, and Send Now's cancel aborts it. The
job's result is already in the agent's context, and the replacement prompt
follows, so the agent sees both. Partial wake text stays in the replaced
turn. The fence never lets this cancel a different turn.

An explicit user cancel is unchanged. There is no release and no automatic
prompt. Running rows become `unknown` after the grace period (AC-013.6).

## Activity and UI

No UI component changes. The shared chip, tabs, desktop detail tabs, and
phone drawer render OMP rows. The coarse session stays `RUNNING` during the
native wait, because the ACP prompt is open and OMP gives no yield evidence.
Kandev never labels the session idle or waiting from silence. The replaced
turn shows Send Now's existing presentation: no cancellation message.

## Gating and compatibility

- `features.agentBackgroundWork` gates the tracker and the `background_wait`
  flag. When it is off, OMP tool events and steering are unchanged.
- Release also requires OMP steering, negotiated from the top-level
  `_meta.steering.supported` on the initialize result. Without it, there is no
  steering attempt and no release (AC-013.5).
- An OMP version without `details.async` produces no workload.
- Recognition relies on result shapes and the steering advertisement, never on
  a version string or agent display name.

## Validation

- Fixtures are recorded with the scripted capture mode added to `acpdbg`
  (work order 01). Each fixture states its OMP settings and causal barriers.
- Adapter replay tests cover:
  - bash launch and in-prompt completion
  - failed and cancelled jobs
  - auto-background eval
  - task pre-return progress and a mixed batch
  - a retired job and a mismatched `jobId`
  - a reused tool call ID on a new execution and on a new native session
  - grace expiry, and a prompt started inside the grace
  - late settlement after `unknown`
- An adapter → orchestrator → task-store integration test proves one task row,
  its origin turn and card link, no accounting change, and the card text after
  reload.
- Orchestrator tests with a fake steer result and fake agent cover the
  release. They prove two transcript turns, one replacement completion, and no
  workflow effects from the replaced turn after journal replay. They also cover
  a stale captured turn, a non-empty queue, Auto-run off staying off, and a
  wake just before cancel.
- Browser tests use the mock-agent fixture with a gate that holds job
  completion until the replacement reply is visible, on desktop and the
  `mobile-chrome` project.
- One real-binary smoke run through Kandev is labelled separately from
  fixture results.
