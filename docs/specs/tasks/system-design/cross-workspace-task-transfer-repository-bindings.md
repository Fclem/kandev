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

Preflight in the task service after access and committed-outcome checks. Inventory task links, all session repository IDs, all environment repository slots owned or referenced by the task, and operational repository consumers such as PR/MR links and watches. Rebind the live foreign keys or reject if a consumer has no safe rebind contract; leave immutable history alone. A borrowed environment or an environment used by another task cannot be moved atomically as part of a one-task transfer. Branch/config references that require repository ownership must be mapped and revalidated or rejected; never recompute the task's existing branch selection from destination defaults.

## Checkout and runtime admission

For retained checkouts, reuse the read-only worktree identity checks described in [managed clone relocation](managed-clone-relocation.md). Verify the repository, branch registration, actual common directory, and ownership and cleanup scope. The worktree must be usable from the destination in place and survive removal of the source registration. Repo-backed sessions must have quiesced, including retained agentctl/executors, prompt/launch reservations, workspace mutations, and cleanup or recovery claims. A completed state label alone is insufficient. The relocation writer creates and publishes a replacement checkout; it cannot preserve the move contract's existing physical identity or publish atomically with multi-repository placement. Reject a different backing clone, even if clean, instead of calling that writer or copying files.

## Commit and replay

Bind the preflight proof to the ordered inventory, exact registrations and their revisions, environment ownership generation, worktree handles, and runtime admission state. Under the existing transfer reservation, revalidate these predicates and reserve `task_environment_repos` and `repositories` explicitly on PostgreSQL. SQLite uses its existing writer reservation. Atomically rewrite the mapped live IDs and task placement while retaining row identities. Keep Git/provider I/O outside the database transaction. Repository-source and runtime writers must share the durable task fence and recheck placement and enumerated registration ownership before committing prepared work.

A preflight refusal is not itself a settled Web response. Keep receipt precedence and serialize its revalidated decision through the existing terminal-rejection path. Missing or ambiguous mapping requires a new reviewed request; a busy runtime uses the existing non-barrier retry path.

On resume, use destination repository environment and credential selection, not the previous runtime config. Existing broker `Issue`, `Redeem`, and `Reissue` authorization must reject source scope after the switch; no token or source secret is carried forward. Exact receipt replay does not reexecute preflight, revoke a later session's credentials, or mutate bindings. Do not implicitly repair historically mismatched ownership.
