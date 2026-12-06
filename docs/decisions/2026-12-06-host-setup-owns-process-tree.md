# ADR-2026-12-06-host-setup-owns-process-tree: Host setup owns its process tree

**Status:** accepted
**Date:** 2026-12-06
**Area:** backend

## Context

The host setup or cleanup shell can exit while descendants continue writing to a task checkout. In particular, redirecting a background child's output lets it outlive the shell without blocking output collection. A workspace transfer cannot infer from shell exit that writers using source workspace context have stopped. The terminal workspace reaper is not a transfer fence: it acts only after cleanup removes a root.

## Decision

Treat Kandev-run host Git commands that mutate task roots, including their hooks, host repository setup and cleanup, and host executor preparation as foreground work on every task. Kandev owns their process session or job and stops its remaining members on normal exit, timeout or cancellation. A service meant to outlive the command belongs to a separately managed service or dev-script lifecycle. Do not treat independently detached programs or an unrelated process with the same working directory as members of the command tree.

## Consequences

Scripts and hooks that depended on an in-session background service surviving setup must move that service to its regular lifecycle. Existing preparation budgets and ordinary script failure behavior remain unchanged after the tree is proven closed. Unconfirmed termination is a distinct retryable preparation error: keep the root fenced and delay agent start or worktree removal until reconciliation verifies closure. Containment has a 30-second ceiling within the remaining launch-phase allowance where applicable. Remote scripts and the terminal workspace reaper are unchanged.

## Alternatives Considered

- Keep descendants alive and refuse transfers while any remain. This preserves current background scripts but can leave preparation ownership unresolved indefinitely, including across restart, with no lifecycle that can reliably retire those processes.
- Stop descendants only when a transfer is requested. This makes a placement edit implicitly terminate prior setup work, and cannot reliably recover the identity of children launched before tracking began.
