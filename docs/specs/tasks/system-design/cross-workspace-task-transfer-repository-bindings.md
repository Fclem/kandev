---
status: draft
system: tasks
requirements:
  - REQ-TASKS-CROSS-WORKSPACE-TRANSFER-001
  - REQ-TASKS-CROSS-WORKSPACE-TRANSFER-005
---

# Repository bindings during cross-workspace task transfer

This design implements AC-TASKS-CROSS-WORKSPACE-TRANSFER-001.7–001.9. The [transfer design](cross-workspace-task-transfer.md) owns authorization, transaction ordering, receipts, and replay. The [workspace system](../../workspaces/README.md) remains the owner of repository registrations and physical checkouts.

## Destination resolution

Reuse new-task repository identity normalization and destination validation, not the task initializer, default-branch calculation, or `FindOrCreate` path. `GetRepositoryByProviderIdentity` chooses the oldest duplicate for task setup; transfer instead needs the full cardinality of active, authorized matches. Match by canonical provider/scope and immutable provider repository ID where known, otherwise by verified origin and full namespace/name for a legacy provider that supports that identity. Never fall back from a mismatched or incomplete authoritative identity. For local registrations use verified physical Git identity, not display name or textual path equality. Require a one-to-one mapping for all distinct source registrations. Resolve existing destination registrations only; do not copy source policies or config.

Preflight in the task service after access and committed-outcome checks. Require every live registration referenced by the task to be active and owned by the expected **source** workspace before resolving any destination. Enforce the same predicate again under reservation, including if the destination happens to own an already-mismatched reference. Transfer is not a repair for historical ownership drift.

## Repository reference catalog

The repository shares one explicit reference catalog between inventory, reservation, and remap. For each present relation, use the paths below to identify rows that actually belong to the moving task. A blank optional repository ID is not a registered repository. A required ID that is blank, missing, or foreign rejects; do not hide it with an inner join to `repositories`.

| Relation and task reachability | Treatment |
| --- | --- |
| `task_repositories` and `task_sessions` by `task_id`; `task_environment_repos` via task-owned environments and sessions' `task_environment_id` | Rebind the live `repository_id` in place. Reject borrowed environments or environments referenced by sessions of another task. A nonempty `task_repositories.branch_policy_id` or live remote-contribution credential binding blocks transfer: neither is destination-owned. Do not clear the ID, relabel the frozen snapshot, or recompute branch selection from destination defaults. |
| `task_environment_recovery_claims`, `task_environment_recovery_operations`, `task_environment_recovery_artifacts` via `task_environment_id`, `owner_task_id` or `session_id` | Active claims/operations block as busy. Do not rewrite operation IDs, `selected_repository_ids_json`, or artifact ownership. An ended operation without a claim or registered artifacts is historical status only and remains unchanged. A remaining artifact registration blocks even without an active claim; later recovery/cleanup can still consume its source identity. |
| `turn_repository_changes` via `turn_change_sets.task_id` through `change_set_id`; `turn_history_cleanup_intents` by `change_set_id` | Unsettled turn capture/resumable preservation that still needs a source execution blocks as busy. Settled rows retain snapshot provenance; `task/changes.ContentService` and the history compactor use the recorded checkout, source Git directory or archive key, not destination repository registration. Keep `repository_id`, checkpoint IDs, and archive keys unchanged. Independent cleanup intents can outlive their parent change set; leave their already-owned archive/physical cleanup identity alone. Test that settled history is still readable after transfer. |
| `task_review_findings` by `task_id` | Rebind nonempty `repository_id` for diff anchoring and supersession only when the reviewed checkout is preserved. An active review capture blocks until it settles; preserve run IDs and diff anchors. |
| `github_pr_watches`, `github_task_prs`, `github_task_pr_automation_options`, `github_task_ci_pr_state`, `github_fork_ci_approval_claims`; `gitlab_task_mrs`, `gitlab_mr_watches`, `gitlab_task_mr_automation_options`, `gitlab_task_mr_state`, by task/session | A nonempty registration ID blocks: provider automation, delivery and credential ownership are not mapped by this operation. Existing behavior for unbound projections is unchanged. |
| `task_delivery_ledger`, `plugin_instances`, `workspace_inventory_recovery_receipts`, by task/session or environment | Reject repository-bound rows rather than rewrite automation delivery identity, plugin grants, or inventory recovery receipts. Existing workspace-owned relation guards still apply. |

Extend discovery to flag a row with an unclassified nonempty `repository_id` (including an actual FK to `repositories.id` under another name) reachable by `task_id`, `owner_task_id`, `task_environment_id`, `session_id`, or `change_set_id`. Use fixed join predicates, not arbitrary graph traversal or guessed JSON keys. Declare known operational references embedded in JSON in the catalog; do not scan immutable transcripts or history blobs for ID strings. Register other task ownership paths explicitly when introducing them. Include present candidate relations and the required join tables in the same reservation set before validating or mutating; do not treat an unclassified table as safe because it was not in the old task-keyed census. Check a synthetic task-keyed and an indirect environment-keyed relation with another task's row as a negative control.

## Checkout and runtime admission

For retained checkouts, reuse the read-only worktree identity checks from [managed clone relocation](managed-clone-relocation.md). Verify the repository, branch registration, actual common directory, and ownership and cleanup scope. The worktree must be usable from the destination in place and survive removal of the source registration. A same-remote workspace-managed checkout does not meet that test: `WorkspaceProviderRepositoryPath` includes the workspace ID. Unmaterialized attachments can map, as can local checkouts with independently verified, stable shared backing. Do not treat legacy managed paths as shareable based only on equal paths. The relocation writer creates and publishes a replacement checkout; do not call it or copy files to make a task eligible.

Repo-backed sessions must have quiesced, including retained agentctl/executors, prompt/launch reservations, workspace mutations, and cleanup or recovery claims. A terminal session label or empty in-memory execution store does not establish quiescence. Evaluate persisted runtime identity and any unfinished runtime admission, including session-, environment-, and task-keyed workspace-only reconstruction (`GetOrEnsureExecution*`, `EnsureWorkspaceExecutionForSession`). Files, Changes, shells and other passive access must use the same boundary as launch/resume because they can reconstruct a retained executor.

## Commit and replay

Bind preflight to the exact source/destination placement, ordered repository inventory, registration identity and revision, environment ownership generation, worktree handles, and runtime admission. Revalidate under the existing workspace-first transfer reservation. `repositories`, `task_environment_repos`, `executors_running`, recovery claim/operation/artifact relations, and all repository catalog query targets enter the existing PostgreSQL `NOWAIT` set, even when they have no direct `task_id`. Use SQLite's existing writer reservation. Atomically update the mapped IDs and placement; retain row identities. Keep Git/provider I/O outside the database transaction.

Use the shared task-row/writer fence on both sides. A writer inserting, upserting, changing or reparenting a live repository binding must re-read the captured task/workspace and check the active registration's workspace in its own transaction before it can persist. For environment slots, lock and check through `task_environments.task_id` and the expected owner generation. In `worktree.SQLiteStore.CreateWorktree`, checking slot uniqueness is insufficient: after remap, the old ID can insert a different `(environment, repository, branch)` key. Apply the same fence to adoption/dedup/repair and pending repository-backed integration writes rather than trusting a previously prepared payload. Reads and historical cleanup that do not grant, create, or change bindings are not writers of this contract.

Runtime admission persists its task/workspace ownership fence **before** resolving source environment values, obtaining credentials, or starting/reusing an executor. Keep that admission visible to transfer until the attempt either owns a durable `executors_running` row or has proved launch/reconstruction ended and all pre-commit resources were torn down. No gap between the claim and the runtime record. When an existing durable launch claim already proves this contract, reuse it; if workspace-only reconstruction has none, add a narrow durable task-scoped claim keyed by the exact attempt and expected workspace. Release on exact completion/cleanup or startup reconciliation of that attempt, never on a timeout or missing in-memory state alone. An old request losing the race must fail before resolving the old environment; a new request rereads destination state. Do not hold database locks across external execution.

A preflight refusal is not a settled Web response. Preserve receipt precedence and the established denial rules; revalidate before a serialized rejection. An out-of-transaction proof that became stale must be repeated by a new attempt, not silently used or promoted to an unsupported-context decision.

| Observed cause | Web outcome | Durable barrier |
| --- | --- | --- |
| No unique active identity match in the destination (missing, deleted, wrong identity, duplicate, or changed candidate set) | `repository_mapping_required`; re-resolve all candidates on an exact retry | No |
| Admitted launch or reconstruction, live/retained runtime, queued/in-flight work, pending binding mutation, active review or unfinished capture | `repository_runtime_busy` | No |
| Cleanup, recovery or relocation claim still active | `cleanup_active` | No |
| Already-invalid source ownership, incomplete source identity, a nonempty branch-policy or unsupported binding, shared/foreign environment, verified different backing, or slot collision | `repository_context_unsupported` | Yes |
| Task placement or caller generation changed | Existing `source_changed` path | Yes |
| Reservation contention | Existing `relations_busy` path | No |
| Operational Git/filesystem/provider/DB error, cancellation, or proof invalidated without a classified domain refusal | Existing infrastructure/cancellation path; uncertainty, not a 409 claiming a verified mismatch | No |

The request binds a destination, not a previewed registration ID, so a corrected destination mapping can complete the same request. `repository_mapping_required` and `repository_runtime_busy` are explicit additions to the non-terminal switch. A direct, definitive Web rejection may ask for a new reviewed submission; **Check result** retains the old exact key and treats neither retryable reason as proof of terminal failure.

On resume, use destination repository environment and credential selection, not the previous runtime config. Existing broker `Issue`, `Redeem`, and `Reissue` authorization must reject source scope after the switch; no token or source secret is carried forward. Exact receipt replay does not reexecute preflight, revoke a later session's credentials, or mutate bindings. Do not implicitly repair historically mismatched ownership.
