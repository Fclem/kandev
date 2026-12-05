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
---

# Task 02: Verify checkout reuse and fence runtime writes

**Inputs:** requirements 001.7–001.9, Repository binding transfer design, and the [managed clone relocation design](../../specs/tasks/system-design/managed-clone-relocation.md). **Dependencies:** 01. **Parallelism:** sequential.

## Acceptance

1. A stopped repository-backed session transfers only when every worktree can be retained in place under destination ownership. Preserve checkout/branch, indexed and local changes, historic diff readability, and worktree, environment and session identity. A real pair of managed clones generated under distinct workspace paths for one provider repository is rejected with `repository_context_unsupported`, even for a clean checkout. Neither clone, checkout, nor durable association is touched.
2. Both orderings cover stale attachment, the old-key worktree upsert, delivery sweep, PR/MR observation writes, launch/resume and passive reconstruction on SQLite and PostgreSQL. Pause after a source snapshot and prove a late writer cannot recreate the old binding or move a destination row back. Prior active admission blocks until teardown. Test restart reconciliation without treating timeout or cache absence as quiescence.
3. Keep the stopped host row, predecessor ID and native token through restart; `session/load` on fresh destination compute retains `resumesSession()`, history-update tolerance and initial-prompt suppression. The shared standalone server is not a live session. Unknown claimed-process liveness or a reconstructed workspace instance blocks pending cleanup. Source secrets, MCP/proxy, old per-session process and lease handles never enter the new execution; replay cannot scrub a successor.

## Files likely touched

- `apps/backend/internal/worktree/managed_clone_relocation.go`, `recovery_admission.go`, and `apps/backend/internal/task/service/service_transfer.go`: reuse read-only verification of registered branch/HEAD, actual Git common dir, ownership and managed cleanup scope. Prove destination backing remains valid independent of source registration/removal. Keep filesystem checks outside SQL locks and bind the result to canonical DB identity; no calls to the destructive or publishing paths of recovery, adoption or relocation.
- `apps/backend/internal/task/repository/sqlite/{workspace_folder,task_repository,task_repository_replacement,session,task_environment,task_environment_adoption,environment_dedup_preservation,detached_worktrees,workspace_inventory_recovery}.go`, `apps/backend/internal/task/inventoryrepair`, and `apps/backend/internal/worktree/{store,store_identity}.go`: enforce shared in-transaction task/workspace/registration ownership on association insert, update, reparent, and environment slot upsert. For `CreateWorktree`, test that the previous `(environment, repository, branch)` key cannot silently create a second active slot.
- `apps/backend/internal/orchestrator/session_launch.go`, `executor/executor_interaction.go`, and `apps/backend/internal/agent/runtime/lifecycle/{manager_execution,manager_workspace_admission,task_environment_execution,persistence}.go`: fence explicit and passive workspace reconstruction before resolving repository environment or spawning/reusing a runtime. Prove durable admission is visible until an `executors_running` row takes ownership or teardown settles; extend only the missing workspace-only admission if no existing claim can represent it.
- `apps/backend/internal/delivery/{observe,sweep,upsert}.go`, `apps/backend/internal/github/{poller,service_pr_watch,store,store_fork_ci_approval}.go`, `apps/backend/internal/gitlab/{service_watches,store,store_mr_automation}.go`: fence poller snapshots and task-bound integration writes with the shared task-row and scoped association predicates. Recheck durable provider action admission before irreversible dispatch. Test the real sweep and watch-reconcile paths with network fixtures only for external reads, then run deterministic commit-order races.
- `apps/backend/internal/task/repository/sqlite/{base_schema,task_transfer_relations}.go` and `apps/backend/internal/orchestrator/event_handlers_{github_ci_automation,gitlab_mr_ci_automation,gitlab_mr_automation_eval}.go`: implement the provider dispatch admission contract, extending the existing fork-CI claim path and reserving the additive `task_repository_action_claims` for uncovered final dispatch seams. Cover SQLite/PostgreSQL schema replay and locking, definitive vs ambiguous send, restart reconciliation, and fork-CI suppression in both workspaces under destination key collisions. Do not retry unknown external mutations.
- `apps/backend/internal/orchestrator/executor/{executor_resume,executor_environment_reuse,executor_interaction}.go` and `apps/backend/internal/task/models/resume_safety.go`: cover every merge from the stopped row, preserve the native conversation handle and profile provenance, and prove a new process loads it without stale runtime handles or source config. Preserve existing explicit stop/relaunch eligibility rules rather than giving new resume rights via transfer.
- `apps/backend/internal/agent/runtime/lifecycle/{executor_standalone_reconnect,manager_launch,manager_startup}.go` and `apps/backend/internal/orchestrator/{idle_session_reaper,reconcile_liveness}.go`: separate previous execution identity from old-instance reuse, preserve resume-specific behavior, and use existing token-preserving idle cleanup for workspace-only instances. Test actual runtime admission after backend restart with the shared server online.
- `apps/backend/internal/backendapp/git_credentials.go`, `apps/backend/internal/orchestrator/executor/executor_credentials.go` and the nearest existing broker tests: exercise the normal source-scope denial and destination issue/redemption after remap, with distinct credentials and repository environment inputs. Keep broker authorization strict. Test real SQLite/PostgreSQL revalidation races and physical host worktree reuse in transfer/recovery suites; use a test provider only for external credential resolution.

## Verification

Run the preservation, source-scope and ordering tests red before changing admission. Use a disposable PostgreSQL DSN; do not count skipped PostgreSQL tests as passing coverage.

```sh
cd apps/backend
go test -race -tags fts5 ./internal/task/repository/sqlite ./internal/task/service ./internal/task/handlers ./internal/worktree -run 'Transfer|WorkspaceSourceBatch|AttachWorkspaceSources|AddBranchToTask|ReplaceTaskRepositories|ManagedCloneRelocation' -count=1
go test -race -tags fts5 ./internal/task/repository/sqlite -run 'Postgres.*(Transfer|WorkspaceSource|RepositoryReplacement)' -count=1
go test -race -tags fts5 ./internal/backendapp ./internal/gitcredentials ./internal/orchestrator ./internal/orchestrator/executor ./internal/agent/runtime/lifecycle ./internal/delivery ./internal/github ./internal/gitlab -run 'Transfer|GitCredential|CredentialScope|Workspace.*Admission|Sweep|ReconcileWatches' -count=1
```

**Output contract:** record exact commands/outcomes, files, writer orderings, teardown, schema replay and startup reconciliation results, and task/plan status. No global lock-namespace changes.

## Results

Pending.
