---
status: draft
system: tasks
created: 2026-12-06
owners:
  - kandev
---

# Host setup process lifetime

## Overview

Host preparation commands finish before a task uses its workspace. A
background child that survives its setup shell can keep changing that
workspace after preparation or after a workspace move.

## Requirements

### REQ-TASKS-HOST-SETUP-PROCESS-LIFETIME-001: Foreground host preparation

**Intent:** Bound the lifetime of processes owned by host workspace writers
without treating persistent services as setup work.

#### Acceptance criteria

- **AC-TASKS-HOST-SETUP-PROCESS-LIFETIME-001.1:** For any task, including one
  that never moves, when a backend-owned host command for creating,
  preparing, restoring, relocating, adopting, or cleaning up a workspace
  exits, times out, or is canceled, Kandev shall stop the remaining
  processes in that command's owned session or job before treating the
  operation as settled. This includes Git commands in those operations
  and their hooks and filters.
- **AC-TASKS-HOST-SETUP-PROCESS-LIFETIME-001.2:** Kandev shall not stop
  unrelated processes or services running under a separate dev-script or
  service lifecycle as part of host command settlement. A service that must
  outlive setup uses that separate lifecycle.
- **AC-TASKS-HOST-SETUP-PROCESS-LIFETIME-001.3:** When Kandev cannot
  confirm the owned tree stopped within 30 seconds of command exit,
  timeout or cancellation, it shall return a retryable preparation error.
  Agent start and worktree removal shall remain blocked until
  reconciliation, including after restart, verifies the tree has stopped.
  Until then, another launch using the same affected workspace shall
  receive the same retryable error without waiting for ordinary preparation.
  Containment runs separately from script and runtime-phase timers;
  end-to-end caller deadlines still include it.

## Out of scope

- Remote executor script lifetimes, timeout configuration, and whether a script
  error is fatal once its process tree is proven closed.
- Terminal cleanup of other processes left in deleted task workspaces.
- Git actions inside live runtimes, including Changes-panel Git actions,
  turn checkpoints and live branch renames.
