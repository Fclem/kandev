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
state. The [shared Background Work requirements](background-work.md) own the
viewer, and [explicit turn steering](../../platform/requirements/explicit-turn-steering.md)
owns same-turn delivery.

## Terms

- **Job:** one OMP async tool run, identified in the launch result by
  `details.async.jobId`.
- **Background wait:** the period in which the agent has yielded its reply
  while its turn stays open only because its jobs are still running.

## Requirements

### REQ-AGENTS-BACKGROUND-WORK-012: OMP background job visibility

**Intent:** Show the jobs that an OMP agent runs while its turn waits for them.

- **AC-AGENTS-BACKGROUND-WORK-012.1:** When OMP reports an async bash or eval job as running, the system shall show one shell workload for it in the session's original conversation and launch call.
- **AC-AGENTS-BACKGROUND-WORK-012.2:** When OMP reports the async part of a task call as running, the system shall show one subagent workload for that launch call, including when the call spawns several child agents. Children that the call runs inline shall not become workloads.
- **AC-AGENTS-BACKGROUND-WORK-012.3:** Job progress that OMP reports before the launch tool's own result shall count as that tool's activity. After the launch card reaches a terminal status, later non-terminal updates for its job shall not reopen the card or count as foreground tool activity.
- **AC-AGENTS-BACKGROUND-WORK-012.4:** When OMP reports a job as completed, failed, or cancelled, the system shall settle that workload once as completed, failed, or interrupted, including when the report arrives during a later prompt. Duplicate or later updates shall not change a settled workload.
- **AC-AGENTS-BACKGROUND-WORK-012.5:** When a job is still running and no prompt has been open on the session for longer than a short grace period, the workload shall become unknown. Later actual outcome evidence for the same launch in the same OMP process and native session can settle it.
- **AC-AGENTS-BACKGROUND-WORK-012.6:** When the OMP process ends or restarts, or the session's native OMP session is reset, reloaded, or replaced, earlier job identities shall not match jobs or updates from the new process or native session, even when OMP reuses a tool call ID or job ID. History replayed by a session load shall not create or change workloads.
- **AC-AGENTS-BACKGROUND-WORK-012.7:** OMP workloads shall offer no stop, interrupt, or input control, shall not stream live output, and shall not add background-work accounting or prompt-admission effects. A settled workload shall show the final result text OMP reported, as snapshot output when available.

### REQ-AGENTS-BACKGROUND-WORK-013: OMP input during a background wait

**Intent:** Let users message an OMP agent that waits only on its jobs.

- **AC-AGENTS-BACKGROUND-WORK-013.1:** When OMP answers a message's steering attempt with "no run is active" while the session's running turn has at least one running OMP workload, the message shall be delivered into that running turn without waiting for the jobs to finish.
- **AC-AGENTS-BACKGROUND-WORK-013.2:** When a message is delivered this way, the turn shall continue: no cancellation shall be shown, and the turn shall complete once, with its usual workflow actions, when OMP ends it. The jobs shall remain running workloads under their original launch calls.
- **AC-AGENTS-BACKGROUND-WORK-013.3:** When a job finishes after such a delivery, the agent's automatic response shall appear in the same turn without a second user action.
- **AC-AGENTS-BACKGROUND-WORK-013.4:** When OMP answers "no run is active" but the running turn has no running OMP workload, the message shall follow the steering contract's declined behavior.
- **AC-AGENTS-BACKGROUND-WORK-013.5:** When OMP steering is not negotiated or not enabled, or the shared background-work feature is disabled, input during an OMP turn shall keep the existing behavior.
- **AC-AGENTS-BACKGROUND-WORK-013.6:** When the user explicitly cancels a turn that waits on jobs, the system shall not start an automatic turn. Completed job results shall reach the agent with the user's next message.
- **AC-AGENTS-BACKGROUND-WORK-013.7:** A delivery during a background wait shall affect only the turn that the steering attempt targeted. A turn that ended, was cancelled, or was replaced before the delivery started shall not be resumed, and no other turn shall be cancelled.
- **AC-AGENTS-BACKGROUND-WORK-013.8:** Each message shall reach the agent at most once. When delivery fails before the message is written to OMP, the message shall follow the steering contract's declined behavior. When the write outcome is uncertain, the message shall be reported as uncertain and not resent.

## Exclusions

No job stop, input, or live output streaming. No Kandev-supplied OMP extension
or side channel, and no synthetic wake prompt. Same-turn steering while the
agent is generating belongs to the steering contract. A background wait does
not change workflow placement or declare the user's goal complete.

- [Design](../system-design/background-work-omp.md)
- [Shared background work](background-work.md)
- OMP session steering: `docs/specs/platform/requirements/acp-session-steering.md`
  (REQ-PLATFORM-ACP-SESSION-STEERING-*). This is separate work, assumed delivered;
  its design is on branch `feature/omp-mid-turn-steerin-83e`.
