# ADR-2026-12-06-host-setup-owns-process-tree: Host setup owns its process tree

**Status:** accepted
**Date:** 2026-12-06
**Area:** backend

## Context

The host setup or cleanup shell can exit while descendants continue writing to a task checkout. In particular, redirecting a background child's output lets it outlive the shell without blocking output collection. A workspace transfer cannot infer from shell exit that writers using source workspace context have stopped. The terminal workspace reaper is not a transfer fence: it acts only after cleanup removes a root.

## Decision

Treat Kandev-managed host repository setup and cleanup, and host executor preparation, as foreground commands on every task. Kandev owns their process session or job and stops its remaining members on normal exit, timeout or cancellation. A service meant to outlive preparation belongs to a separately managed service or dev-script lifecycle. Do not treat independently detached programs or an unrelated process with the same working directory as members of the command tree.

## Consequences

Scripts that depended on an in-session background service surviving setup must move that service to its regular lifecycle. Existing preparation budgets and whether a setup failure is fatal do not change. This decision does not change remote executor script lifetimes or the terminal workspace reaper. Failure to prove the owned tree stopped must not be reported as a settled root mutation.

## Alternatives Considered

- Keep descendants alive and refuse transfers while any remain. This preserves current background scripts but can leave preparation ownership unresolved indefinitely, including across restart, with no lifecycle that can reliably retire those processes.
- Stop descendants only when a transfer is requested. This makes a placement edit implicitly terminate prior setup work, and cannot reliably recover the identity of children launched before tracking began.
