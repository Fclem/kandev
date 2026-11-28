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
- **AC-AGENTS-BACKGROUND-WORK-012.2:** When OMP reports an async task job as running, the system shall show one subagent workload for that launch call, including when the call spawns several child agents.
- **AC-AGENTS-BACKGROUND-WORK-012.3:** When the launch tool returns while its job keeps running, the launch card shall show a completed launch. Later progress for that job shall not reopen the card or count as foreground tool activity.
- **AC-AGENTS-BACKGROUND-WORK-012.4:** When OMP reports a job as completed, failed, or cancelled, the system shall settle that workload once with the reported state, including when the report arrives during a later prompt.
- **AC-AGENTS-BACKGROUND-WORK-012.5:** When a prompt ends while a job is still running and no successor prompt takes over the wait, the workload shall become unknown. Later actual outcome evidence for the same launch can settle it.
- **AC-AGENTS-BACKGROUND-WORK-012.6:** When the OMP process ends or restarts, its earlier job identities shall not match jobs that the new process reports, even when OMP reuses a job ID.
- **AC-AGENTS-BACKGROUND-WORK-012.7:** OMP workloads shall offer no stop, interrupt, or input control, and shall not stream live output into the shared viewer. The launch tool card shall retain the reported result text.

### REQ-AGENTS-BACKGROUND-WORK-013: OMP input during a background wait

**Intent:** Let users message an OMP agent that waits only on its jobs.

- **AC-AGENTS-BACKGROUND-WORK-013.1:** When OMP reports that no run is active and the current prompt has at least one running OMP workload, a user message shall be delivered as a new prompt without waiting for the jobs to finish.
- **AC-AGENTS-BACKGROUND-WORK-013.2:** When a message is delivered this way, the earlier turn shall not appear as a user cancellation and shall not trigger turn-completion workflow actions. The jobs shall remain running workloads under their original launch calls.
- **AC-AGENTS-BACKGROUND-WORK-013.3:** When a released job finishes after the new prompt starts, the agent's automatic response shall appear in the new prompt's turn without a second user action.
- **AC-AGENTS-BACKGROUND-WORK-013.4:** When OMP reports that no run is active but the current prompt has no running OMP workload, the message shall follow the existing queue behavior.
- **AC-AGENTS-BACKGROUND-WORK-013.5:** When the agent has not negotiated OMP steering, or the shared background-work feature is disabled, input during an OMP turn shall keep the existing queue behavior.
- **AC-AGENTS-BACKGROUND-WORK-013.6:** When the user explicitly cancels a turn that waits on jobs, the system shall not start an automatic turn. Completed job results shall reach the agent with the user's next message.

## Exclusions

No job stop, input, or live output streaming. No Kandev-supplied OMP extension
or side channel, and no synthetic wake prompt. Same-turn steering while the
agent is generating belongs to the steering contract. A background wait does
not change workflow placement or declare the user's goal complete.

- [Design](../system-design/background-work-omp.md)
- [Shared background work](background-work.md)
