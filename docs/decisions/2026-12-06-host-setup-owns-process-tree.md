# ADR-2026-12-06-host-setup-owns-process-tree: Host setup owns its process tree

**Status:** accepted
**Date:** 2026-12-06
**Area:** backend

## Context

The host setup or cleanup shell can exit while descendants continue writing to a task checkout. In particular, redirecting a background child's output lets it outlive the shell without blocking output collection. A workspace transfer cannot infer from shell exit that writers using source workspace context have stopped. The terminal workspace reaper is not a transfer fence: it acts only after cleanup removes a root.

## Decision

Treat host commands run by backend task-root admission as foreground work, including scratch and worktree Git writers, their hooks and filters, repository setup and cleanup, and host preparation. Kandev stops the command's owned session or job on exit, timeout or cancellation. Persistent services use a separate service or dev-script lifecycle. Agent-runtime Git actions, including Changes-panel Git, keep their current process handling.

## Consequences

Scripts and hooks that relied on an in-session background service must move it to that separate lifecycle. Containment has its own 30-second ceiling after exit, timeout or cancellation. It does not consume the script or runtime-phase timer, but remains inside existing end-to-end caller deadlines. Ordinary script failure behavior remains unchanged after verified closure. Unconfirmed termination is retryable and delays agent start or worktree removal until reconciliation verifies closure. Remote scripts and the terminal workspace reaper are unchanged.

## Alternatives Considered

- Keep descendants alive and refuse transfers while any remain. This preserves current background scripts but can leave preparation ownership unresolved indefinitely, including across restart, with no lifecycle that can reliably retire those processes.
- Stop descendants only when a transfer is requested. This makes a placement edit implicitly terminate prior setup work, and cannot reliably recover the identity of children launched before tracking began.
