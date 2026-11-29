---
status: draft
system: agents
created: 2026-11-28
owners:
  - kandev
---

# OMP Background Work Requirements

An Oh My Pi (`omp-acp`) agent can start async `bash`, `eval`, and `task` jobs.
OMP keeps its turn open while those jobs run and wakes the agent when they
finish. Users need to see those jobs and to message the agent during that wait,
as the OMP terminal UI allows. The agents system owns OMP job identity and
state, and the [shared Background Work requirements](background-work.md) own
the viewer. Delivery during a turn follows the
[opportunistic mid-turn steering contract](../../platform/requirements/mid-turn-steering.md)
as extended by the OMP session steering work, not the explicit same-turn
contract. The immediate path applies only to a message whose steer was
admitted; messages that are already queued keep FIFO order.

## Terms

- **Job:** one OMP async tool run, identified in the launch result by
  `details.async.jobId`.
- **Background wait:** the period in which the agent has yielded its reply
  while its turn stays open only because its jobs are still running.

## Requirements

### REQ-AGENTS-BACKGROUND-WORK-012: OMP background job visibility

**Intent:** Show the jobs that an OMP agent runs while its turn waits for them.

- **AC-AGENTS-BACKGROUND-WORK-012.1:** When OMP reports an async bash or eval job as running and its launch call can be identified unambiguously, the system shall show one shell workload for it in the session's shared Background Work viewer. The workload shall retain its originating launch call, and its originating turn whenever that turn can be resolved. An ambiguous launch, such as one on a raw tool call ID reused in the same session or one whose launch evidence arrived during a session load, shall create no workload rather than a misattributed one.
- **AC-AGENTS-BACKGROUND-WORK-012.2:** When OMP reports the async part of a task call as running and the launch call is unambiguous, the system shall show one subagent workload for that launch call, including when the call spawns several child agents. Children that the call runs inline shall not become workloads.
- **AC-AGENTS-BACKGROUND-WORK-012.3:** Job progress that OMP reports before the launch tool's own result shall count as that tool's activity while the launch card is not terminal. After the launch card reaches a terminal status, later updates for its job, including its terminal update, shall update only the workload, even if OMP reports them before the tool's own result. They shall not change the card or count as foreground tool or prompt activity.
- **AC-AGENTS-BACKGROUND-WORK-012.4:** When OMP reports a job as completed, failed, or cancelled, the system shall settle that workload once as completed, failed, or interrupted, including when the report arrives during a later prompt. Duplicate or later updates shall not change a settled workload. Once a later launch reuses the job's raw tool call ID, reports for it are ambiguous and shall not settle it. The workload then becomes unknown after the grace period and ends when its OMP process ends.
- **AC-AGENTS-BACKGROUND-WORK-012.5:** When a job is still running and no prompt has been open on the session for longer than a short grace period, the workload shall become unknown. Later live evidence for the same launch in the same OMP process and native session can return it to running or settle it.
- **AC-AGENTS-BACKGROUND-WORK-012.6:** When the OMP process ends or restarts, or a Kandev-observed context reset or replacement gives the session a new ACP session handle, earlier job identities shall not match jobs or updates from the new process or handle, even when OMP reuses a tool call ID or job ID. Resuming the same handle in the same process shall keep its existing workloads, and history replayed by a session load shall not create or change workloads. A conversation switch made inside OMP under an unchanged ACP handle, such as by an extension, is not observable to Kandev and is out of scope.
- **AC-AGENTS-BACKGROUND-WORK-012.7:** OMP workloads shall offer no stop, interrupt, or input control, shall not stream live output, and shall not add background-work accounting or prompt-admission effects. A settled workload shall show the final result text OMP reported, as snapshot output when available.
- **AC-AGENTS-BACKGROUND-WORK-012.8:** An OMP bash workload's details shall show the full command, as AC-AGENTS-BACKGROUND-WORK-005.7 requires. The only exception is a command too long to deliver as a workload update even without its output. That command shall be shown shortened, with a visible truncation marker, on desktop and phone, and its output shall be marked as truncated. An eval workload's details shall show the cell title, or else its language and first code line, not the full cell source.

### REQ-AGENTS-BACKGROUND-WORK-013: OMP input during a background wait

**Intent:** Let users message an OMP agent that waits only on its jobs.

- **AC-AGENTS-BACKGROUND-WORK-013.1:** When OMP accepts a message's steering attempt during a background wait, the message shall be delivered into the running turn without waiting for the jobs to finish. This requires an OMP version that supports steering during a background wait.
- **AC-AGENTS-BACKGROUND-WORK-013.2:** When a message is delivered this way, the turn shall continue: no cancellation shall be shown, no OMP goal or job shall be interrupted, and the turn shall complete once, with its usual workflow actions, when OMP ends it. The jobs shall remain running workloads under their original launch calls.
- **AC-AGENTS-BACKGROUND-WORK-013.3:** When a job finishes after such a delivery, the agent's automatic response shall appear in the same turn without a second user action.
- **AC-AGENTS-BACKGROUND-WORK-013.4:** When OMP answers "no run is active" during a background wait, as OMP versions without that support do, the message shall follow the steering contract's declined behavior. The existing queue policy then decides its delivery.
- **AC-AGENTS-BACKGROUND-WORK-013.5:** When OMP steering is not negotiated or not enabled, input during an OMP turn shall keep the existing queue behavior.
- **AC-AGENTS-BACKGROUND-WORK-013.6:** When the user explicitly cancels a turn that waits on jobs, the system shall not start a job-triggered or synthetic agent turn. Queued messages shall keep the configured queue behavior.
- **AC-AGENTS-BACKGROUND-WORK-013.7:** Kandev shall not cancel, re-prompt, or otherwise interrupt OMP to deliver a message during a background wait.
- **AC-AGENTS-BACKGROUND-WORK-013.8:** Each message shall reach the agent at most once, following the steering contract's uncertain-outcome rules.

## Exclusions

No job stop, input, or live output streaming. No Kandev-supplied OMP extension
or side channel, and no synthetic wake prompt. Same-turn steering while the
agent is generating belongs to the steering contract. A background wait does
not change workflow placement or declare the user's goal complete.

- [Design: job tracking](../system-design/background-work-omp.md)
- [Design: projection](../system-design/background-work-omp-projection.md)
- [Design: liveness and settlement](../system-design/background-work-omp-settlement.md)
- [Design: teardown](../system-design/background-work-omp-teardown.md)
- [Design: delivery during a background wait](../system-design/background-work-omp-wait-delivery.md)
- [Shared background work](background-work.md)
- OMP session steering: `docs/specs/platform/requirements/acp-session-steering.md`
  (REQ-PLATFORM-ACP-SESSION-STEERING-*). This is separate work, assumed delivered;
  its design is on branch `feature/omp-mid-turn-steerin-83e`.
