---
status: draft
system: tasks
created: 2026-10-12
owners:
  - kandev
---

# Primary Session Ownership Requirements

## Overview

A task with eligible sessions normally has one primary session. Status
projections, task-level prompts, and the default conversation use it.
The task system owns this contract because it
stores task sessions and their primary flag. Workflow steps choose their
recipients under [workflow session lifecycle](workflow-profile-session-lifecycle.md);
this document covers how the flag itself changes and how Kandev replaces a
primary session that stopped or was deleted.

## Terminology

- **Promotion:** Making one session primary and demoting every other session of
  the task in one operation.
- **Automatic promotion:** A promotion that Kandev starts when the primary
  session stops or is deleted.
- **Parked session:** A nonterminal session stopped by a workflow profile switch.

## Requirements

### REQ-TASKS-PRIMARY-SESSION-OWNERSHIP-001: One primary session that the workflow can use

**Intent:** The primary flag changes only through a promotion, and an automatic
promotion prefers a non-parked session and never picks a finished session.

**User story:** As a workflow user, I want the task's primary conversation to
stay the one the workflow selected, so that task prompts and status do not
return to an earlier conversation.

#### Acceptance criteria

- **AC-TASKS-PRIMARY-SESSION-OWNERSHIP-001.1:** When a session update does not
  request a promotion, an ordinary full-row write shall preserve the stored
  primary flag. A snapshot-guarded rollback may release only its still-owned
  selection. A session copy read before a promotion shall not restore the
  earlier primary. A task shall never have more than one primary, including
  while automatic fallback is deferred.
- **AC-TASKS-PRIMARY-SESSION-OWNERSHIP-001.2:** When the primary session stops
  or is deleted, an automatic promotion shall prefer a nonterminal session that
  uses the current step's effective profile and shall rank a parked session
  below other healthy candidates. A session with an open recovery block for
  its current incarnation and generation, an unreadable recovery block, or an
  action-required dynamic route shall not inherit the role after a stop. If
  no other active candidate exists, the stopped primary keeps the role unless
  an eligible deferred Park fallback resolves under `001.5`.
  After a deletion, a nonterminal session awaiting recovery shall remain the
  last fallback. Within a rank, running, then other active, then idle sessions
  win. A terminal resume rollback while a live, unaccepted attempt still
  owns startup shall not trigger automatic promotion. Registration of a
  successor alone shall not cancel the recheck. Recheck after the owning
  attempt can no longer accept, or hand it to an admitted revival. Once
  accepted, ordinary terminal-session promotion applies.
- **AC-TASKS-PRIMARY-SESSION-OWNERSHIP-001.3:** An automatic promotion shall
  never select a terminal session. After a stop, it shall still require an
  active session. After a deletion, it may select any nonterminal session. When
  only eligible sessions without a matching profile remain, one of them
  shall still become primary.
- **AC-TASKS-PRIMARY-SESSION-OWNERSHIP-001.4:** An automatic promotion shall
  not move queued messages between sessions or change an explicit session
  selection.
- **AC-TASKS-PRIMARY-SESSION-OWNERSHIP-001.5:** Ordinary automatic promotion
  shall exclude a source with an unfinished workflow end policy. On
  primary deletion, removal may take over an otherwise eligible source
  before policy commit. If only stop-pending candidates remain, the task
  may temporarily have no primary; the deletion shall persist fallback
  until the recorded stop settles. On a primary stop, retain the stopped
  primary while an otherwise eligible Park source finishes, then re-rank
  only if that exact stopped session is still primary and still stopped.
  A deferred promotion shall survive restart and never replace a resumed
  or newer primary. A pending Complete source is not a stop fallback.

## Out of scope

- Moving queued messages to the new primary session. Ordinary Send keeps its
  session target under the
  [plan comment decision](../../../decisions/2026-09-02-task-owned-plan-comments.md).
- Workflow recipient selection, which
  [workflow session lifecycle](workflow-profile-session-lifecycle.md) owns.
- A database uniqueness constraint on the primary flag.

## System design

- [Primary session ownership](../system-design/primary-session-ownership.md)
