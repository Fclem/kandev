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

**Intent:** Bound the lifetime of processes owned by host setup, cleanup and
prepare commands without treating persistent services as setup work.

#### Acceptance criteria

- **AC-TASKS-HOST-SETUP-PROCESS-LIFETIME-001.1:** For any task, including one
  that never moves, when a Kandev-managed host repository setup or cleanup
  command or host executor prepare command exits, times out, or is canceled,
  Kandev shall stop the remaining processes in that command's owned session
  or job before treating the operation as settled.
- **AC-TASKS-HOST-SETUP-PROCESS-LIFETIME-001.2:** Kandev shall not stop
  unrelated processes or services running under a separate dev-script or
  service lifecycle as part of host command settlement. A service that must
  outlive setup uses that separate lifecycle.

## Out of scope

- Remote executor script lifetimes, timeout configuration, and whether a script
  error is fatal.
- Terminal cleanup of other processes left in deleted task workspaces.
