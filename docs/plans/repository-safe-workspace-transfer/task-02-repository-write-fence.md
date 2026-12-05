---
id: 02-repository-write-fence
title: Verify checkout reuse and fence runtime writes
status: pending
wave: 2
depends_on: [01-repository-transfer-guard]
plan: plan.md
spec: ../../specs/tasks/requirements/cross-workspace-task-transfer.md
requirements:
  - REQ-TASKS-CROSS-WORKSPACE-TRANSFER-001
acceptance_criteria:
  - AC-TASKS-CROSS-WORKSPACE-TRANSFER-001.7
  - AC-TASKS-CROSS-WORKSPACE-TRANSFER-001.8
  - AC-TASKS-CROSS-WORKSPACE-TRANSFER-001.9
system_design:
  - ../../specs/tasks/system-design/cross-workspace-task-transfer.md
  - ../../specs/tasks/system-design/cross-workspace-task-transfer-repository-bindings.md
  - ../../specs/tasks/system-design/cross-workspace-task-transfer-provider-dispatch.md
---

# Task 02: Verify checkout reuse and fence runtime writes

**Inputs:** requirements 001.7–001.9, Repository binding transfer design, and the [managed clone relocation design](../../specs/tasks/system-design/managed-clone-relocation.md). **Dependencies:** 01. **Parallelism:** sequential.

## Acceptance

1. A stopped repository-backed session transfers only when every worktree can be retained in place under destination ownership. Preserve checkout/branch, indexed and local changes, historic diff readability, and worktree, environment and session identity. A real pair of managed clones generated under distinct workspace paths for one provider repository is rejected with `repository_context_unsupported`, even for a clean checkout. Neither clone, checkout, nor durable association is touched.
2. Both orderings cover stale attachment, the old-key worktree upsert, delivery sweep, PR/MR observation writes, launch/resume and passive reconstruction on SQLite and PostgreSQL. Pause after a source snapshot and prove a late writer cannot recreate the old binding or move a destination row back. Prior active admission blocks until teardown. Test restart reconciliation without treating timeout or cache absence as quiescence.
3. Keep the stopped host row, predecessor ID and native token through restart; `session/load` on fresh destination compute retains `resumesSession()`, history-update tolerance and initial-prompt suppression. The shared standalone server is not a live session. Unknown claimed-process liveness or a reconstructed workspace instance blocks pending cleanup. Source secrets, MCP/proxy, old per-session process and lease handles never enter the new execution; replay cannot scrub a successor.
4. Transfer, open destination Files, resume via `session/load`, then restart the backend while the shared server stays online. Adopt the live destination instance. The predecessor marker survives a failed registration, is consumed by the first durably registered destination successor, and never enters that successor's runtime metadata.
5. On SQLite and PostgreSQL, a provider claim held across the send defers transfer; a returned response, including transport failure with unknown delivery, settles existing automation state and releases the fence atomically. GitHub manual retry and GitLab next-pass retry still work on tasks that never move. Simulate a result-write failure and crashes before send and after acceptance, including orphaned fork-CI claims. Recover only the exact attempt without resending; a still-live owner is not displaced.
   Exercise shared settlement on both dialects: inject a result-write or claim-transition failure and prove the claim, result, and GitHub options version roll back together. Run successful offline settlement with DDL denied (SQLite authorizer or PostgreSQL DML-only role) and refuse a mismatched schema without changing it.
6. On both databases, reacquiring the same lock target with a new boot ID settles the orphan without resending, including a recreated container with the same home volume. Changing only the mount device number does not break identity. Replacing the lock file or copying its `.id` record does not prove ownership. Legacy ownerless and foreign-home claims require offline settlement. Exercise read-only listing, missing shutdown confirmation, a held lock, a stale claim reference, a schema/version mismatch with no migration, and settlement followed by normal provider evaluation and a same-key transfer retry.
   Offline settlement of `reserved` releases without a failed result, version bump, or fork-CI suppression; the next eligible attempt proceeds. An armed or legacy fork-CI claim lacking a definitive result settles as unknown delivery and retains suppression. Reject missing SQLite paths without creating directories or a database file; report committed outcome in the structured CLI response, not in a retained claim or new audit table.
   Both dialects atomically commit auto-fix and lifecycle queue admission, provider attempt/checkpoint, and claim settlement. Crash before commit and after commit/before drain. GitHub retains and binds its queued turn; GitLab does not requeue a confirmed signature or lifecycle event. Exercise direct capacity fallback for both providers: an insert charges exactly one round total; a replacement adds zero rounds to the direct booking, if any. Assert specifically that the GitLab fallback insert increments by one and the replacement by zero.
   Inject failure after agentctl ACK but before GitLab direct acceptance commits. With the same feedback, startup/offline settlement and the next automation pass neither resend nor charge a round. A definitive pre-send rejection clears only that marker; committed acceptance and a repeated callback charge exactly one. Keep GitHub retryable re-arm as a fresh admission with its existing round semantics.
7. With a legacy GH CLI login and stub `gh` that would block on a mutation, show that only credential lookup runs out of process. Kill the backend at dispatch and restart; there must be no surviving mutation subprocess and no replayed send. Verify that the HTTP mutation preserves the resolved host/principal, capability, expected head and exact fork-CI run.
   Change the GitHub operation fence after rate admission but before the final HTTP helper check. The helper sends nothing and the exact still-reserved fork-CI claim is released without suppression. A lost arming CAS sends nothing and cannot delete a successor.

## Files likely touched

- `apps/backend/internal/worktree/managed_clone_relocation.go`, `recovery_admission.go`, and `apps/backend/internal/task/service/service_transfer.go`: reuse read-only verification of registered branch/HEAD, actual Git common dir, ownership and managed cleanup scope. Prove destination backing remains valid independent of source registration/removal. Keep filesystem checks outside SQL locks and bind the result to canonical DB identity; no calls to the destructive or publishing paths of recovery, adoption or relocation.
- `apps/backend/internal/task/repository/sqlite/{workspace_folder,task_repository,task_repository_replacement,session,task_environment,task_environment_adoption,environment_dedup_preservation,detached_worktrees,workspace_inventory_recovery}.go`, `apps/backend/internal/task/inventoryrepair`, and `apps/backend/internal/worktree/{store,store_identity}.go`: enforce shared in-transaction task/workspace/registration ownership on association insert, update, reparent, and environment slot upsert. For `CreateWorktree`, test that the previous `(environment, repository, branch)` key cannot silently create a second active slot.
- `apps/backend/internal/orchestrator/session_launch.go`, `executor/executor_interaction.go`, and `apps/backend/internal/agent/runtime/lifecycle/{manager_execution,manager_workspace_admission,task_environment_execution,persistence}.go`: fence explicit and passive workspace reconstruction before resolving repository environment or spawning/reusing a runtime. Prove durable admission is visible until an `executors_running` row takes ownership or teardown settles; extend only the missing workspace-only admission if no existing claim can represent it.
- `apps/backend/internal/delivery/{observe,sweep,upsert}.go`, `apps/backend/internal/github/{poller,service_pr_watch,store,store_fork_ci_approval}.go`, `apps/backend/internal/gitlab/{service_watches,store,store_mr_automation}.go`: fence poller snapshots and task-bound integration writes with the shared task-row and scoped association predicates. Recheck durable provider action admission before irreversible dispatch. Test the real sweep and watch-reconcile paths with network fixtures only for external reads, then run deterministic commit-order races.
- `apps/backend/internal/task/repository/sqlite/{base_schema,task_transfer_relations}.go` and `apps/backend/internal/orchestrator/event_handlers_{github_ci_automation,gitlab_mr_ci_automation,gitlab_mr_automation_eval}.go`: implement the send-window fence with `task_repository_action_claims` for uncovered final dispatch seams. Reuse fork-CI's workspace run-attempt key. Cover SQLite/PostgreSQL migration and locking, atomic result settlement, exact-owner recovery, existing retries and sibling-task suppression. Never replay an orphan's send.
- Add nullable `dispatch_phase`, exact attempt, owner and host provenance to `github_fork_ci_approval_claims` without changing the workspace run-attempt key. In `github/token_client.go`, arm inside the mutation send primitive after its final `requireGitHubOperationCurrent` check and immediately before `Do`. Cover pre-arm refusal, lost CAS, crash after arming and ownerless rows.
- Extract transaction-taking result helpers from GitHub `mutateTaskCIPRState` / `CompleteForkCIApproval` and the GitLab MR result writers. Live dispatch, restart and maintenance all call `settleProviderDispatchTx` under the task/writer fence. Keep the claim CAS, provider result and GitHub options version in one transaction; do not use the migrating store constructors or repeat their SQL in the CLI.
- `apps/backend/internal/github/{auth_resolver,service_automation_auth,service_fork_ci_approval,pat_client}.go` and the GitLab automation merge path: use the existing scoped HTTP clients for fenced mutations. Resolve the legacy GitHub CLI account to the same host and login before arming a claim. Use `orchestrator/ci_automation_dispatch.go` and lifecycle prompt paths for the queue/direct-turn boundary; no child-process provider mutation.
- `apps/backend/internal/orchestrator/messagequeue/{service,repository_sqlite}.go`, `ci_automation_dispatch.go`, `ci_automation_attempt.go` and `event_handlers_lifecycle_dispatch.go`: use actual queue insert/replacement plus a distinct direct-round flag, and commit the provider result/checkpoint and exact claim in the queue transaction. Preserve GitHub's running turn protocol; reconcile claims before the legacy orphan sweep.
  Bind GitLab direct arming and the `promptTask` `onAccepted` settlement in `task_operations.go` to the exact turn and claim. Store the provisional/unknown signature marker in GitLab MR automation state and check it before re-admission, without changing the last confirmed feedback checkpoint.
- `apps/backend/internal/backendapp/{main.go,ownershiplock}` and `apps/backend/internal/system/info`: share the boot ID with `RuntimeOwner`, persist the held lock's file identity/nonce separately from the owner record, and retain the lock through dispatcher drain.
- `apps/backend/internal/launcher/maintenance_database.go`, `apps/backend/internal/maintenance`, `apps/backend/internal/db` and `apps/backend/internal/persistence/meta.go`: add `maintenance provider-dispatch` with read-only preview and the same ownership gate for exact settlement. Check SQLite by reader before taking file locks, then open a non-creating `mode=rw` writer. Open PostgreSQL directly. Recheck build version/schema before the raw settlement transaction. No PostgreSQL global lock or Web/MCP override.
- `apps/backend/internal/orchestrator/executor/{executor_resume,executor_environment_reuse,executor_interaction}.go`, `apps/backend/internal/task/models/resume_safety.go`, `apps/backend/internal/task/repository/sqlite/executor.go`, and lifecycle `persistence.go`: pass a typed predecessor handoff to both launch paths, consume it only on exact successor registration, and keep it out of metadata inheritance. Preserve native token/profile provenance and existing stop/relaunch eligibility.
- `apps/backend/internal/agent/runtime/lifecycle/{executor_standalone_reconnect,manager_launch,manager_startup}.go` and `apps/backend/internal/orchestrator/{idle_session_reaper,reconcile_liveness}.go`: separate previous execution identity from old-instance reuse, preserve resume-specific behavior, and use existing token-preserving idle cleanup for workspace-only instances. Test actual runtime admission after backend restart with the shared server online.
- `apps/backend/internal/backendapp/git_credentials.go`, `apps/backend/internal/orchestrator/executor/executor_credentials.go` and the nearest existing broker tests: exercise the normal source-scope denial and destination issue/redemption after remap, with distinct credentials and repository environment inputs. Keep broker authorization strict. Test real SQLite/PostgreSQL revalidation races and physical host worktree reuse in transfer/recovery suites; use a test provider only for external credential resolution.

## Verification

Run the preservation, source-scope and ordering tests red before changing admission. Use a disposable PostgreSQL DSN; do not count skipped PostgreSQL tests as passing coverage.

```sh
cd apps/backend
go test -race -tags fts5 ./internal/task/repository/sqlite ./internal/task/service ./internal/task/handlers ./internal/worktree -run 'Transfer|WorkspaceSourceBatch|AttachWorkspaceSources|AddBranchToTask|ReplaceTaskRepositories|ManagedCloneRelocation' -count=1
go test -race -tags fts5 ./internal/task/repository/sqlite -run 'Postgres.*(Transfer|WorkspaceSource|RepositoryReplacement)' -count=1
go test -race -tags fts5 ./internal/backendapp/... ./internal/launcher ./internal/maintenance ./internal/gitcredentials ./internal/orchestrator ./internal/orchestrator/executor ./internal/agent/runtime/lifecycle ./internal/delivery ./internal/github ./internal/gitlab -run 'Transfer|GitCredential|CredentialScope|Workspace.*Admission|Sweep|ReconcileWatches|Handoff|ProviderDispatch|ForkCIApproval|OwnershipTarget' -count=1
```

**Output contract:** record exact commands/outcomes, files, writer orderings, teardown, schema replay and startup reconciliation results, and task/plan status. No global lock-namespace changes.

## Results

Pending.
