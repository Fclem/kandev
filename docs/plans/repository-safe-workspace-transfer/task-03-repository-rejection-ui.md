---
id: 03-repository-rejection-ui
title: Explain and verify repository-backed transfers
status: pending
wave: 3
depends_on: [01-repository-transfer-guard, 02-repository-write-fence]
plan: plan.md
spec: ../../specs/tasks/requirements/cross-workspace-task-transfer.md
requirements:
  - REQ-TASKS-CROSS-WORKSPACE-TRANSFER-001
  - REQ-TASKS-CROSS-WORKSPACE-TRANSFER-005
  - REQ-TASKS-HOST-SETUP-PROCESS-LIFETIME-001
acceptance_criteria:
  - AC-TASKS-CROSS-WORKSPACE-TRANSFER-001.7
  - AC-TASKS-CROSS-WORKSPACE-TRANSFER-001.9
  - AC-TASKS-HOST-SETUP-PROCESS-LIFETIME-001.1
  - AC-TASKS-HOST-SETUP-PROCESS-LIFETIME-001.2
  - AC-TASKS-HOST-SETUP-PROCESS-LIFETIME-001.3
  - AC-TASKS-CROSS-WORKSPACE-TRANSFER-005.2
system_design:
  - ../../specs/tasks/system-design/cross-workspace-task-transfer.md
  - ../../specs/tasks/system-design/cross-workspace-task-transfer-provider-dispatch.md
  - ../../specs/tasks/system-design/cross-workspace-task-transfer-root-handoff.md
  - ../../specs/tasks/system-design/cross-workspace-task-transfer-root-writers.md
  - ../../specs/tasks/system-design/task-launch-initial-brief.md
---

# Task 03: Explain and verify repository-backed transfers

**Inputs:** [plan UI-01](plan.md#ascii-ui-preview), requirements 001.7, 001.9 and 005.2, and design Safe conflict diagnostics, [root handoff](../../specs/tasks/system-design/cross-workspace-task-transfer-root-handoff.md) and [root-writer supervision](../../specs/tasks/system-design/cross-workspace-task-transfer-root-writers.md). **Dependencies:** 01–02. **Parallelism:** sequential.

## Acceptance

1. The desktop dialog and existing phone drawer distinguish `repository_mapping_required`, `repository_runtime_busy`, and `repository_context_unsupported` with localized next actions. Preserve focus and alert rendering. Mapping and runtime conflicts stay retryable on an exact result check; neither is evidence of terminal failure. A confirmed terminal rejection requires a new key. Public docs describe the same eligibility and actions.
2. The real move flow on both layouts gives actionable rejection with unchanged source placement after reload. Desktop also moves an eligible repository-backed task with a stopped session, then sends a new prompt to that same session and observes an agent reply in the destination with the original transcript and worktree contents intact. Keep existing repo-free, running-session success coverage.
3. Repository-free root verification failures use `workspace_relation_unmapped`; pending root mutation/handoff uses retryable `cleanup_active`. Both layouts show the corresponding next action without repository-specific advice or filesystem paths.
4. On desktop and phone, `workspace_preparation_required` says to start or resume a session in the task's current workspace to finish setup, then stop it, close workspace tools and retry. Show this guidance on original rejection and an unresolved result check, not the cleanup wait message. Dismissing and reopening the move preserves the unresolved key throughout preparation.
5. A start/resume refusal for an inherited workspace with suspended preparation gives localized owner-task guidance, not a timed-wait, reset or restore message. Verify the recoverable launch conflict on Web without showing a task reference the caller cannot reach.
6. Office run details on desktop and phone show the localized preparation badge and owner-task guidance while the run is parked. The status shows no retry action or internal reference. After the specific block clears, the notice disappears.
7. When a host command has not stopped, start/resume and Office run details show localized cleanup-pending guidance on desktop and phone, without paths, PIDs, or internal block references. Verify the run notice clears after exact settlement, not on a generic routing release.
8. The existing reset dialog on desktop and phone presents localized 409 guidance: wait for active cleanup, or contact the operator if process closure cannot be verified. No paths, PIDs, or internal references; do not advise another reset while blocked.
9. Launch recovery on desktop and phone shows localized wait, operator or finish-setup guidance for the three typed refusals. Preserve the source error and suppress the generic repeat-reset prompt. Show an owner reference only when authorized.
10. Show localized guidance on a blocked first-message delivery on desktop and phone, without adding an agent error message or implying delivery. For an undelivered first brief on a CREATED session, tell the user to send a new message once the blocker clears; the blocked message is not resent.
11. A terminal uncertain brief is shown as delivery unconfirmed, not as proved undelivered or retryable as the same message. Followers show that they were not sent. Verify no queue chip for the reserved winner and no automatic resend on desktop and phone.

## ASCII UI preview

**UI-01: Existing workspace-move form, repository rejection**

```text
[Existing destination choices]
No unique match for every repository in the destination.
Register the missing repositories or resolve duplicate registrations.
[Existing footer actions]
```

Same alert in the scroll body of the inset phone drawer and desktop dialog. Keep the phone's visible task-menu opener and existing safe-area/footer treatment.

**UI-02: Existing Office run header, preparation block**

```text
[Queued] [Workspace setup required]
Start or resume a session on the task that owns this workspace to finish setup.
```

Keep the guidance visible on desktop and phone without hover. The
run's status does not carry an authorized link to the owning task.

**UI-03: Existing reset and launch recovery surfaces, blocked cleanup**

```text
[Existing reset dialog or launch error]
Workspace cleanup is still running. Wait for it to finish.
```

For unconfirmed termination, offer operator guidance rather than another
reset prompt. Keep the message visible without hover on both viewports.

## Files likely touched

- Add the `workspace_preparation_required` branch to `RoutingBlockBadge` in `apps/web/app/office/agents/[id]/runs/components/run-header.tsx`. Localize the badge and guidance in the shipped Office locales and regenerate `pseudo`. Use separate desktop `apps/web/e2e/tests/office/workspace-preparation-required.spec.ts` and phone `apps/web/e2e/tests/office/mobile-workspace-preparation-required.spec.ts` specs. Both verify visible guidance without a link or retry control and that a refreshed unblocked run no longer shows the notice. Follow `mobile-session-recovery-required.spec.ts` for phone containment and `assertNoDocumentHorizontalOverflow`.
- Update `apps/web/hooks/domains/session/use-task-environment.ts` and the existing reset dialog, shipped locales and pseudo-locale. Test both 409 reason mappings at the hook and verify the guidance in the actual desktop and phone reset surfaces using their matching Playwright projects.
- Update `apps/web/components/task/simple/components/task-launch-error-entry.tsx` to consume the WebSocket details reason. Test all three recovery reasons and the fallback for unrelated failures. In both conflict specs below cover direct reset and refusals on task-scoped and session-owned recovery relaunch; verify transfer's generic cleanup guidance includes operator escalation if still blocked.
- Extend the existing blocked message presentation in `apps/web/components/task/chat/messages/chat-message.tsx` and its test to use the safe reason. Add first-message start/resume cases to both conflict specs below.
- Extend the same message component and conflict specs for uncertain settlement and its blocked followers.

- `apps/web/lib/kanban/task-workspace-move-operation.ts` and `task-workspace-move-operation.test.ts`: classify new domain 409s without settling a same-key check unless the backend confirms commit or terminal rejection. `apps/web/components/task/task-workspace-move-form-sections.tsx` maps each reason to `task.json` in shipped locales; regenerate `pseudo`. No layout or menu changes.
- Update `workspaceMoveErrorRelationUnmapped` and the existing cleanup message in shipped `task.json` locales and regenerate `pseudo`. Exercise same-key recovery after root handoff and unchanged placement after an unverified root refusal.
- Add `workspaceMoveErrorPreparationRequired` in shipped locales and regenerate `pseudo`. In `CheckOutcome`, show the reason-specific next action for this conflict while retaining the check button and bound request. The browser test induces an outstanding preparation step, checks the guidance on desktop and phone, then completes preparation through an explicit session launch and verifies same-key success after quiescence.
- `apps/web/e2e/tests/kanban/task-workspace-move.spec.ts`, `mobile-task-workspace-move.spec.ts`, and `apps/web/e2e/helpers/workspace-move.ts` if shared setup is necessary. For desktop success register the same GitHub-origin host checkout in both workspaces with distinct IDs and matching provider configuration. Run real delivery evaluation and watch reconciliation with only provider network reads supplied by fixtures; assert the ledger/watch actually exist before clicking move, using a deterministic trigger or observable completion instead of sleeping for a sweep interval. Quiesce a resumable session through existing controls, prove the stopped row retained a token, then assert destination placement, same-session reply and unchanged checkout. Go integration verifies `session/load` and new runtime credentials. Do not stub the transfer response; use `WorkspaceMovePage` and `.tap()` on mobile.
- In the resume fixture, leave the session workspace route and close passive workspace consumers before moving from the board. Wait for the existing idle-reclaim path to preserve the stopped handle and remove the instance; expressly verify the stopped row rather than waiting a fixed time or assuming Stop also closed Files/Changes. Exercise the busy explanation until the workspace-only instance is released.
- After the retained-checkout move, add a branch to that same task root through the existing UI. Verify the destination owns the new slot and the original checkout and its changes are still present.
- `docs/public/tasks-and-workflows.md` and `docs/public/automation-and-mcp.md`: document verified rebind for unmaterialized attachments or a reusable local checkout. State that workspace-scoped managed clones are separate checkouts even for the same provider remote, so a task with a materialized checkout there cannot use this move. Existing mismatches are not repaired. Explain that missing/ambiguous mappings, unlike different backing, can be resolved before another attempt. Retain the same-owner, permission and replay guarantees.
- `docs/public/cli.md` and `docs/public/operations.md`: document `kandev maintenance provider-dispatch`, its read-only preview, exact selection, version check and the requirement to stop all backends and legacy mutation subprocesses against the store before settlement. Cross-link from the integration troubleshooting instructions. Distinguish an active operation from an unresolved dispatch that needs offline settlement; no new Web recovery control.
- Document root verification, handoff retry and offline `kandev maintenance root-handoff` in the transfer and CLI troubleshooting docs. Explain exact selection, stopping backend and detached root writers, what declaring a root lost does not recover, and how to request verification after manually resolving a preserved artifact and its Git registration. The command does not move or remove files.
- Add `#### Upgrading host workspace scripts` to `docs/public/executors.md`, linked from `docs/public/git-operations.md` and the pre-update guidance in `docs/public/operations.md`. Cover backend-admitted writers (for example post-checkout during worktree creation) and host setup/cleanup/prepare; Changes-panel Git actions are unchanged. Move persistent services to the dev-script or service lifecycle. Distinguish ordinary script failure from unconfirmed tree termination, which holds agent start and removal until reconciliation.
- Explain that interrupted preparation resumes only never-started steps and first-preparation artifacts require maintenance rather than normal adoption.
- Use a conventional squash PR title naming both transfer and the host lifetime change so generated release notes expose it, e.g. `fix(tasks)!: rebind repositories on workspace moves and stop host setup and Git hook children`.
- Document that an idle task with never-started preparation steps needs an explicit session start or resume in the current workspace; simply waiting or checking the move does not complete setup. For an unresolved move, reopen it afterward and use **Check result** instead of creating a replacement request.
- Document the `workspace_preparation_required` launch conflict in `docs/public/tasks-and-workflows.md` and `docs/public/automation-and-mcp.md`: complete preparation on the owning task before retrying an inherited launch. Office waits for verified readiness instead of consuming retries.
- Explain the maintenance outcomes in the CLI docs: confirm a recorded local admission, release a proven never-sent reservation, or record unknown delivery when a send may have occurred. The structured response reports committed settlement, not a retained audit entry. None of the outcomes resends or requeues work.

## Verification

Bootstrap dependencies once for a fresh worktree: `cd apps && pnpm install --frozen-lockfile`. Run the new browser alerts and operation-classification assertions red before adding the UI mapping, then rerun green. The managed E2E command rebuilds production assets and backend; verify desktop and phone discovery and use isolated build/output paths on the cache drive.

```sh
(cd apps/web && pnpm run i18n:pseudo && pnpm run i18n:check)
(cd apps/web && pnpm run test lib/kanban/task-workspace-move-operation.test.ts)
(cd apps/web && pnpm e2e:run --host --retries=0 tests/kanban/task-workspace-move.spec.ts)
(cd apps/web && pnpm e2e:run --host --no-build --project mobile-chrome --retries=0 tests/kanban/mobile-task-workspace-move.spec.ts)
(cd apps/web && pnpm e2e:run --host --no-build --project chromium --retries=0 tests/office/workspace-preparation-required.spec.ts)
(cd apps/web && pnpm e2e:run --host --no-build --project mobile-chrome --retries=0 tests/office/mobile-workspace-preparation-required.spec.ts)
(cd apps/web && pnpm run test components/task/simple/components/task-launch-error-entry.test.tsx hooks/domains/session/use-task-environment.test.ts)
(cd apps/web && pnpm e2e:run --host --no-build --project chromium --retries=0 tests/kanban/task-reset-conflicts.spec.ts)
(cd apps/web && pnpm e2e:run --host --no-build --project mobile-chrome --retries=0 tests/kanban/mobile-task-reset-conflicts.spec.ts)
```

Reuse `--no-build` for the phone command only after a successful fresh desktop build of the same tree. Record actual rendered evidence, cleanup and results here and in the plan.

## Results

Pending.
