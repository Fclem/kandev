---
created: 2026-12-05
status: draft
spec: ../../specs/tasks/requirements/cross-workspace-task-transfer.md
requirements:
  - REQ-TASKS-CROSS-WORKSPACE-TRANSFER-001
  - REQ-TASKS-CROSS-WORKSPACE-TRANSFER-005
  - REQ-TASKS-HOST-SETUP-PROCESS-LIFETIME-001
  - REQ-TASKS-PRIMARY-SESSION-OWNERSHIP-001
system_design:
  - ../../specs/tasks/system-design/cross-workspace-task-transfer.md
  - ../../specs/tasks/system-design/cross-workspace-task-transfer-repository-bindings.md
  - ../../specs/tasks/system-design/cross-workspace-task-transfer-provider-dispatch.md
  - ../../specs/tasks/system-design/cross-workspace-task-transfer-root-handoff.md
  - ../../specs/tasks/system-design/cross-workspace-task-transfer-root-writers.md
  - ../../specs/tasks/system-design/task-launch-initial-brief.md
  - ../../specs/tasks/system-design/task-launch-first-turn-ownership.md
  - ../../specs/tasks/system-design/primary-session-ownership.md
  - ../../specs/tasks/system-design/cross-workspace-task-transfer-web-recovery.md
legacy_specs: []
---

# Fix plan: Repository-safe workspace transfers

## Root cause and evidence

[Issue #5729](https://github.com/kdlbs/kandev/issues/5729): the task was in the destination workspace while its repository links and session repository still belonged to the source. The reporter did not identify which transfer entry point produced that incident.

The supported transfer path has the same defect. `sqlite.Repository.applyTaskTransfer` checks lane and workspace ownership, updates placement and selected workspace projections, and compares a before/after preservation census. That census hashes association row IDs and session identity, not ownership of the repository IDs they reference. `task_repositories` and `task_sessions` have no direct workspace column, and `task_environment_repos` is keyed by `task_environment_id`, not `task_id`. The transaction therefore misses the workspace mismatch. Runtime Git credential authorization (`githubBrokerScopeAuthorizer.authorizeRepositoryIdentity`) and repository environment resolution (`Manager.repositoryEnvironmentDefinitions`) correctly reject the retained source registration.

Smallest RED: move an otherwise eligible task with one source registration to an equivalent same-owner lane and assert the live task link uses the destination registration. The multi-repository positive case uses verified shared local backing and resumes the same session. Separately reproduce the provider layout with two workspace-scoped managed clones of one remote: a task with a materialized checkout there must be rejected before ownership changes, even when the checkout is clean. This prevents a repeat of the reported broken move; it does not migrate that checkout or repair the already-moved task.

The task checkout was fast-forwarded from a pre-transfer base to `846befa760` (#5574), with no local edits to carry forward. The corresponding transfer implementation and error vocabulary were also inspected in the reported release `v0.106.0` and current upstream source. No partial production or permanent test implementation exists.

## Approach

- **Reuse identity resolution, not initialization.** Extract the side-effect-free identity and scope rules shared with new task setup. Enumerate existing active destination candidates; require a unique one-to-one mapping. Never run `CreateTask`, auto-import, rerun setup scripts, recalculate branches, or copy secrets/policies. Preserve ordinary create-time behavior on its existing entry points.
- **Atomic placement and binding.** Use the [repository reference catalog](../../specs/tasks/system-design/cross-workspace-task-transfer-repository-bindings.md#repository-reference-catalog) for live references, historical provenance, and explicit refusals. Reserve indirect recovery/checkout/integration relations in PostgreSQL workspace-first order; detect unclassified repository-bearing rows. Reject existing source-ownership drift and bound branch policies; do not silently repair them. Stable association IDs, worktree handles, conversation and plan history stay unchanged.
- **Only retain checkouts proven reusable.** Reuse the read-only worktree checks from managed clone relocation. The current relocation writer publishes a new ID/path before the task transfer and is not composable here. A different backing clone, a shared environment, or a checkout that depends on the source workspace's cleanup ownership is not transferable. A stopped task with proven identical backing keeps its uncommitted changes untouched.
- **Fence workspace reconstruction, launch, resume and stale repository writes.** Repository environment, credential, and process setup begin only after durable admission. Race normal attachments, the physical worktree upsert and both explicit and passive runtime starts against transfer. The destination session uses the normal credential broker and destination environment resolution; test that stale source scope cannot authorize after commit.
- **Reuse the UI.** Keep the existing desktop dialog, phone drawer, and step-only compatibility read. Missing/ambiguous registration and active runtime are both retryable on the exact key. Distinguish unsupported context and verified different backing from transient I/O failure. No new public route or feature flag.
- **Treat background projections and stopped sessions as normal production data.** Rebind evaluated delivery rows and compatible watch/PR/MR state under the same reservation, fence stale producers, and do not carry provider mutation authority. Preserve the stopped host conversation handle, not source execution metadata; next resume loads the token on fresh compute. Retained remote compute is a refusal.
- **Own host workspace writer lifetimes.** Apply the [foreground command contract](../../decisions/2026-12-06-host-setup-owns-process-tree.md) to backend-admitted root writers and their hooks, even without transfer. Live runtime Git is unchanged. Unconfirmed termination blocks start or removal pending reconciliation.

## ASCII UI preview

**UI-01: Existing workspace-move form, repository rejection**

```text
[Existing destination workspace / workflow / step choices]

No unique match for every repository in the destination.
Register the missing repositories or resolve duplicate registrations.

[Existing footer actions]
```

The existing dialog and drawer render the same localized alert. The phone entry remains the visible task menu; the drawer retains its scrolling body and fixed, safe-area-aware footer. No new controls or layout change. Verify the alert and source task continuity on desktop and phone (AC-001.7, AC-005.2).

## Tests

- **Resolution and transaction:** real SQLite, env-gated PostgreSQL and HTTP→service→repository tests. Cover exact/missing/ambiguous matches, stale destination candidates, invalid source ownership (including when destination owns the old ID), branch policy rejection, unknown direct/indirect references and concurrent recovery claims. Prove non-barrier recovery for missing mapping and busy runtime, rejection without mutation, and receipt precedence.
- **Checkout and runtime boundary:** real host Git fixture with a dirty file and the same verified backing; separate workspace-scoped managed clone paths for the same provider identity. Race attachment, the `CreateWorktree` upsert, delivery and watch writes, workspace reconstruction and launch. Prove stopped host token preservation, source credential denial and destination `session/load`, plus busy/unsupported controls for live/unknown/remote compute.
- **E2E:** move from the real Web dialog/drawer. Show actionable rejection and unchanged source on failure. Desktop success includes observed delivery and watch rows before transfer, preserves transcript and checkout, then resumes the same stopped session in the destination. Preserve repo-free running-session behavior. Use existing recovery UI semantics for same-key checks.

Exact check commands are in each work order. After implementation of all work orders, run the requested `make fmt` first, then `make typecheck test lint`. Use cache-drive locations for Go scratch/cache, pnpm store, and E2E build/output. Compare the implementation to current upstream before making code changes; do not treat the reported release or a pre-existing generated bundle as the test checkout.

## Work orders (sequential)

- [ ] [01 — Resolve and atomically remap repository bindings](task-01-repository-transfer-guard.md)
- [ ] [02 — Prove checkout reuse and fence runtime writes](task-02-repository-write-fence.md), after 01
- [ ] [03 — Explain and verify repository-backed transfers](task-03-repository-rejection-ui.md), after 01–02

## Opus design review

The user requested the `@50-luna-review-fix` loop for **this design**, using
**Opus** rather than Luna. Review published immutable design revisions against
the upstream base. Each round starts one related child with `parent_id: "self"`
and a verified Opus profile, in a separate workspace. It reviews read-only,
messages the parent with the reviewed SHA and findings (or explicit clean
verdict), then archives only itself. End the parent turn after dispatch. Address
valid findings against the cited source and publish a new revision before
dispatching again. Reset the clean streak on findings. Stop at three consecutive
clean rounds or 100 rounds total (the user extended the initial 50-round cap). Missing, stale, or wrong-model reports do not
count as clean.

Round 1 reviewed `87603fc7c9`: seven findings. The next revision adds a
closed-world reference catalog, physical writer and passive-runtime fencing,
explicit managed-clone rejection coverage, source ownership and branch-policy
checks, an outcome/barrier matrix, and corrected heading placement.

Round 2 reviewed `68e3134821`: two findings. The next revision maps ordinary
delivery and provider observation rows, fences background writers, and treats
a proven-stopped host row as a conversation-only handle rather than live
compute. It keeps provider mutation authority and source runtime config out
of the destination.

Round 3 reviewed `7442d01c6f`: four findings. The next revision preserves
predecessor-based resume behavior without reattaching source compute,
defines stopped standalone eligibility and passive workspace release, and
preserves fork-CI deduplication in both workspaces. It specifies durable,
restart-safe admission for provider dispatch paths that lack it.

Round 4 reviewed `1dc6e88134`: three findings. The next revision scopes
the runtime handoff to the predecessor and consumes it on exact successor
registration. Provider sends settle through existing automation outcomes
without changing retry behavior; recovery settles orphaned attempts
without replaying them. Fork-CI suppression follows the verified PR and
run attempt even if a sibling task claimed it.

Round 5 reviewed `29a2ea3fed`: one finding. The next revision ties orphan
recovery to the backend boot ID and the existing SQLite/home ownership
lock, not container hostname or PID. Foreign-home claims surface an
integration error and can be settled by the deployment operator after
stopping all dispatchers. Recovery never resends the original mutation.

Round 6 reviewed `1ec91e277c`: four findings. Provider mutations run
in-process so a subprocess cannot outlive ownership. A separate lock
identity record survives normal remounts without trusting a copied path.
The existing maintenance CLI previews and settles exact claims without
migrating the store; legacy ownerless claims require that offline path.

Round 7 reviewed `952bca5186`: two findings. Live dispatch, restart
recovery and maintenance share one transaction-scoped settlement path
that does not run schema initialization. Offline recovery releases
never-sent reservations without marking them failed; only attempts that
may have sent are recorded as unknown delivery.

Round 8 reviewed `474ee25066`: four findings. Startup and offline
settlement share durable local admission evidence, including after queue
drain. New fork-CI claims have an explicit pre-send phase. The CLI reports
the committed outcome without retaining released claims, and refuses
missing SQLite paths without creating them.

Round 9 reviewed `74a0d197f5`: two findings. Auto-fix queue admission
commits with the provider's existing attempt/result rather than a second
receipt. GitHub direct-turn reconciliation and its fresh retryable re-arm
remain intact. Fork-CI arms after the final local HTTP fence so a deferred
pre-send check does not suppress approval.

Round 10 reviewed `0850501c58`: two findings. Capacity fallback preserves
the actual queue result and tracks any prior direct round charge separately.
GitLab books a confirmed direct round through the prompt ACK callback;
an unknown send retains deduplication for the same feedback without
claiming acceptance. Lifecycle prompts commit their checkpoint with enqueue.

Round 11 reviewed `cf7f8d1b6d`: two findings. Direct prompt returns
settle the exact claim without waiting for restart, distinguishing
capacity fallback, proven no-send and ambiguous delivery. GitLab's
re-enable reset clears settled suppression but not in-flight ownership.

Round 12 reviewed `a9f4f85c0a`: two findings. `promptTask` reports whether
delivery was possible across all send paths, preserving retries for early
refusals. The orchestrator retries retained settlement outcomes on the next
association pass or a background timer, without resending the prompt.

Round 13 reviewed `4a2a779d88`: two findings. Executor and passthrough
refusals preserve no-send evidence. Provider settlement hooks run before
options gating, with timer coverage for archived and deleted tasks.

Round 14 reviewed `fa3c08f727`: two findings. Lifecycle Manager
refusals now carry no-send evidence. After task deletion, task-keyed
claims vanish and fork-CI settles only workspace-owned suppression.

Round 15 reviewed `98d47e58f6`: one finding. The no-send contract now
distinguishes Legacy and V1 Manager dispatch without adding new V1 guards.

Round 16 was clean. Round 17 reviewed the same `9d7a834793` and found
one missing filesystem binding: task-root and scratch ownership markers.
Persist the handoff with the transfer, reconcile it without moving files,
and retain the scratch locator across relaunch.

Round 18 reviewed `5be0abd6ad`: three findings. Root handoff uses
restart-stable identity, releases a proven lost root without touching
disk, and performs marker I/O outside SQL transactions. Canonically
owned legacy roots can install a destination marker without replacement.

Round 19 reviewed `feda073b25`: six findings. The design defines anchor
identity, durable mutation recovery, and offline settlement. Lost roots
invalidate launch locators. Verified workspace-less restore markers and
repository-free root conflicts use explicit paths.

Round 20 reviewed `58e739a454`: two findings. A lost root invalidates
launch paths without losing the original CWD needed by restore policy.
Same-task root writers serialize, and ordinary interrupted creation
settles through verified reuse, safe compensation, or retained artifacts.

Round 21 reviewed `3514a075b8`: four findings. Register host subprocess
ownership before permitting writes. Wait on durable task attempts without
holding locks; publish exact checkouts before setup so verified dirty
results are reusable. Define explicit artifact settlement and keep
lost-root restore provenance on the session through passive reconstruction.

Round 22 reviewed `60e4966382`: six findings. Settle the whole command
tree on return or crash, distinguish provable Linux PID reuse from
ambiguity, and exempt side-effect-free adoption inspection from write
permits. Only resume never-started setup steps, keep first-preparation
artifact recovery offline, and propagate the lost-original state through
runtime reconstruction and generation commit.

Round 23 reviewed `f2ebc95a7b`: three findings. Keep a live Unix
session anchor through cleanup and bind Linux PID evidence to the exact
namespace incarnation. Give outstanding preparation its own retryable
Web reason so the user knows that an explicit start or resume, not a
wait, finishes setup.

Round 24 reviewed `11ee6766b1`: four findings. Validate Linux procfs
without opening init's namespace link. Confirm Unix cleanup through a
private status handshake while the session anchor stays live. Wire
explicit resume around the preparation skips without rematerializing
the workspace, and publish verified slots with only terminal steps as
ready during recovery.

Round 25 reviewed `874be25b04`: two findings. Retain the verified
preparing environment and elect its successor materializer by exact
claim rather than the empty-inventory re-election. A live launch still
finalizes its own environment; only orphan settlement publishes ready
without a launch.

Round 26 reviewed `57987b6774`: two findings. Fence generic environment
writers and sibling resumes against protected preparation. Wait for the
exact launch's ready publication or relinquishment separately from root
settlement, without polling or holding database locks.

Round 27 reviewed `78e8848a94`: one finding. Register the launch signal
at issuance, including first admission. Wake waiters on every committed
end of token ownership and switch legacy waiters when a ledger appears.

Round 28 reviewed `8e513d2ff9`: two findings. Only a session of the
environment's owning task can elect suspended preparation. Ambiguous
claim commits keep their signals until exact settlement or proof of
absence, with same-boot recovery if read-back is unavailable.

Round 29 reviewed `48efb45c94`: four findings. Key shared root writers
by their canonical environment owner, retain only existing shared-group
materializer authority, and define the borrower launch conflict. Link
the root-writer design directly and reconcile ambiguous terminal commits
before waking waiters.

Round 30 reviewed `bd693c0050`: three findings. Keep MCP task creation
asynchronous and sanitize the preparation refusal. Release parked
Office runs when their dependency becomes ready or is invalidated.
Link both root designs directly from the UI work order.

Round 31 reviewed `f4d347cafc`: two findings. Keep async auto-start
diagnostics on authorized task reads without a new Web badge. Give Office
preparation parks a distinct persisted status and protect them from
generic routing releases.

Round 32 reviewed `6e33dbdc47`: one finding. Show a localized Office
run notice on desktop and phone so a preparation park tells the
operator to finish setup on the owning task.

Round 33 reviewed `e3e7d31381`: one finding. Split the Office browser
specs so each Playwright project discovers its own test file.

Round 35 reviewed `cfca0d2a38`: one finding. The Web recovery rule
explicitly keeps unfinished preparation retryable under the same key.

Round 37 reviewed `7115d0a61b`: one finding. Work order 02 now selects
all owning packages and spells out dual-dialect and native platform checks.

Round 38 reviewed `6715a64312`: two findings. Include the missing Go
packages and use CI's repository cohorts and test timeouts.

Round 39 reviewed `3c752af58b`: one finding. Run DSN-gated tests in
changed packages and previous-stable schema upgrades on both dialects.

Round 40 reviewed `0f843e5cba`: two findings. Gate the required
PostgreSQL packages in CI and replay upgrades against populated legacy
fork-CI claims as well as previous-stable fixtures.

Round 42 reviewed `9ba0c3684d`: one finding. Record the host setup
process lifetime as an explicit requirement, link the ADR, and require
release guidance for services formerly started in the background.

Round 43 reviewed `cc121e4a7d`: three findings. Cover mutating Git hooks
as well as scripts, specify the bounded containment failure outcome, and
give the host lifetime change a concrete upgrade-documentation location.

Round 44 reviewed `f3fdcc8b9d`: four findings. Separate backend root
writers from live runtime Git, keep containment outside launch deadlines,
specify caller and cleanup outcomes, and require a release-note title.

Round 45 reviewed `c42f3deb88`: four findings. Wake waiters and reject
new admissions on exact pending containment, cover Git writers by
effect, persist cleanup-script progress through restart, and distinguish
runtime-phase timers from end-to-end caller deadlines.

Round 46 reviewed `03c1a4cde7`: four findings. Harden unpermitted Git
inspection, isolate checkpoints from snapshot writes, preserve the
pre-script audit, and give non-job removals durable ownership.

Round 47 reviewed `8c9c2d12c8`: four findings. Preserve submodule
dirtiness, cover all status launchers and delete inspection, account for
partial-clone Git compatibility, and persist competing removal waiters.

Round 48 reviewed `5f0f4fe4f2`: two findings. Check whether configured
filters apply to inspected paths, and distinguish durable removal
continuations from synchronous callers that already returned busy.

Round 49 reviewed `03072234c8`: two findings. Verify indexed attribute
blobs before trusting `check-attr`, and retire abandoned synchronous
checkpoints without losing independent durable waiters.

Round 50 reviewed `b321fe98db`: one finding. Only durable operations
reuse removal checkpoints; synchronous requests have unique caller
tokens and cannot close or inherit another request's checkpoint.
The 50-round cap was reached without three consecutive clean reviews.
The next review starts the user-authorized extension.

Round 51 reviewed `83ab0ab1ec`: one finding. Reserve reset's root and
cleanup claims together, and contain the pre-teardown push.

Round 52 reviewed `a7e56c3035`: three findings. Validate reset's inventory
epoch, atomically release its cleanup claim after containment, and surface
safe reset conflicts on desktop and phone.

Round 53 reviewed `2a7e218c8b`: two findings. Reject already-active
writers in the initial inventory snapshot, and deliver reset conflicts
through launch recovery without prompting another reset.

Round 54 reviewed `dd1b1a3f21`: three findings. Map gate refusals at
both recovery stages, defer pre-effect refusals without failing the task,
and define containment-versus-cleanup reason precedence at capture.

Round 55 reviewed `e93baa06c9`: two findings. Intercept pre-effect
deferral before executor failure writes, and roll back only the losing
launch's provisional scheduling state.

Round 56 reviewed `a2de6a4ed6`: two findings. Remove the unowned HTTP
create-and-start scheduling write and fence rollback against queued
and concurrent scheduling owners.

Round 57 reviewed `f0df4b2ca4`: two findings. Keep the synchronous
create-and-start indicator with an owned handoff, and fence all
scheduling claims and full-row writes by exact token ownership.

Round 58 reviewed `b2d7714530`: three findings. Preserve scheduling
ownership through start-owned profile switches, avoid eager
`IN_PROGRESS` on first messages, and keep non-claim starts admissible.

Round 59 reviewed `f3d6ae849d`: four findings. Recover first-brief
selection without replay, let running admission project `IN_PROGRESS`,
preserve workflow binding versions, and fence blocked delivery and peer
rollback.

Round 60 reviewed `ef9473cecc`: two findings. Settle queued brief
followers before releasing the marker, and use committed selection
identity rather than prompt index to dispatch each takeover once.

Round 61 reviewed `f5f775ae0b`: one finding. Give atomic feedback the
same selected-brief ownership and follower settlement, without routing
its reserved receipt through the sweep.

Round 62 reviewed `e43b68575c`: two findings. Keep capacity and workflow
admission for atomic brief winners, and enforce their exact durable
reservation against Send Now and other queue dispatchers.

Round 63 reviewed `545a94fdf0`: one finding. Separate brief ownership
from the expiring plan-comment lease and reconcile its exact delivery
evidence before release.

Round 64 reviewed `d2d27b2530`: two findings. Settle every brief-owner
exit without wedging the FIFO, and exclude reserved briefs from pending
queue projections.

Round 65 reviewed `15d2b2a7a3`: four findings. Route every queued
brief exit through exact settlement, keep a live retrier, guard admission
before startup recovery, and compare-delete the marker under the same fence.

Round 66 reviewed `3442e90da0`: three findings. Fence direct starts
with the persisted brief owner, retry recovery in the same boot, and
distinguish identity read failure from a superseded incarnation.

Round 67 reviewed `01fe4c6ffe`: two findings. Keep startup brief retries
off the activation path, and publish direct-start ownership before
releasing session admission.

Round 68 reviewed `543d9d731b`: two findings. Refuse fresh messages
while a direct or deferred owner holds the first turn, without burning
the brief slot; fence recovery activation and retries against Stop.

Round 69 reviewed `ecb89dbc77`: two findings. Probe first-turn ownership
before message side effects and keep ordinary FIFO available behind a
durable workflow or ceiling deferral.

Round 70 reviewed `a098482ad2`: two findings. A provisional message
claim cannot consume a direct start, and deferred followers must not
take on first-turn composition or title ownership.

Round 71 reviewed `89b165a134`: four findings. Let exact queue owners
dispatch passive briefs, keep the shared sweep nonblocking, settle
unsent predecessor followers without replay, and preserve scheduling
across a proved first-turn handoff.

Round 72 reviewed `17e2fce835`: three findings. Startup cannot wake a
passive first brief via an atomic follower, WIP and ceiling followers
cannot bypass their predecessor, and first-turn acceptance clears the
matching retry diagnostic.

Round 73 reviewed `c3dd321e88`: two findings. Clear Queue must settle
the exact predecessor or leave the queue untouched; retry diagnostic
writes and clears share the first-turn acceptance fence.

Round 74 reviewed `270f1f2efc`: two findings. Fence whole-session
restores against stale first-turn state and unify lock order and
durable evidence across acceptance writers.

Round 75 reviewed `a727dd7d1d`: three findings. Bring reconstruction
into the common lock order, persist acceptance outside mutable session
metadata, and prevent queue transfer from moving protected first turns.

Round 76 reviewed `98df278628`: three findings. Let a workflow promotion
rebind its own first turn before parking the source, preflight MCP
rollback before writes, and let legacy no-send removal settle without
reopening brief selection.

Round 77 reviewed `21e1b936fe`: three findings. Apply the WIP cutover
to every workflow switch branch, commit queue/route/primary together,
and reserve all affected sessions before MCP rollback writes.

Round 78 reviewed `4ead61c935`: three findings. Cover terminalized
promotion destinations, preserve route and dispatch across source
teardown failure, and exercise rollback on a pre-captured reused session.

Round 79 reviewed `df5a9785eb`: three findings. Persist source end
obligations outside the route slot, distinguish unavailable route proof
from supersession, and stage attachments without nested admission locks.

Round 80 reviewed `7a2588ab52`: three findings. Retire stale source
obligations on takeover, commit Complete before stopping its exact
execution, and join recovery before stopping its dispatch dependencies.

Round 81 reviewed `a43f8de918`: five findings. Classify source state
without changing activity identity, protect committed stops against
takeover, run Park stops synchronously, fence worker activation and
shutdown, and refuse rollback across changed primary ownership.

Round 82 reviewed `f420fd3c79`: four findings. Persist primary
fallback across an exact stop, commit Park and its stop intent
atomically, retain Park's projection after idle release, and CAS the
primary with rollback snapshots.

Round 83 reviewed `525270c225`: three findings. Persist stop and
removal fallbacks under the primary task lock, share transactional
candidate ranking, and preserve accepted-transition effects after
atomic Park and Complete.

Round 84 reviewed `263dc2785d`: three findings. Preserve all accepted
state effects, cancel stop fallback on an in-place resume, and re-rank
current candidates after Park settlement.

Round 85 reviewed `77b2236bf9`: two findings. Fence lifecycle prompt
revival against stop promotion and refresh workflow inputs before
re-ranking.

Round 86 reviewed `ab9ac9c17f`: one finding. Re-rank after a terminal
rollback in `restoreLifecycleClaimForIdentity` and `restoreLifecycleClaim`,
or after the unaccepted resume attempt finishes.

Round 87 reviewed `5eaae96032`: two findings and a persistence gap.
Cover quiet redispatch rollback and every suppressed terminal resume,
with exact durable stop rechecks.

Round 88 reviewed `5a4aa22806`: two findings. Tie redispatch rechecks
to the queued entry's actual owner and preserve resume rechecks across
unadmitted supersession.

Round 89 reviewed `45b0f48781`: one finding. Publish the quiet recheck
with the actual requeued or coalesced entry, before any competing
queue mutation can observe it.

Round 90 reviewed `6d79672bd9`: one finding. Only turn-start requeue
creates a restore recheck, and quiet and non-quiet restores both
settle it.

Round 91 reviewed `b4b1e8939c`: one finding. Resolve the turn-start
marker even when rollback loses or is skipped, then wake the actual
recipient without ranking from a superseded claim.

Round 92 reviewed `bc9b344bab`: two findings. Recovery cannot settle a
live original dispatch, and recipient wakes follow source guard and
reservation release.

Round 93 reviewed `17f7fe38a4`: two findings. Retained turn-start
failures do not self-redrain. Exact recovery remains armed across a
live-owner skip and is signaled by reservation release.

Round 94 reviewed `e978d00738`: one finding. Only an admitted prompt
claim can create a turn-start restore marker. Pre-claim model-switch
admission requeues without one.

Round 95 reviewed `358f2a0405`: one finding. Capture the locked terminal
identity before the queued claim clears `completed_at`, then carry it
through prompt claim rollback and the turn-start callback.

Round 96 reviewed `a6067e4f04`: one finding. Return the pre-revival
identity from the locked writer transaction, so an intervening resume
and rollback cannot bind the queued claim to a stale terminal event.

Round 98 reviewed `3c5c60bb88`: one finding, after a clean round 97.
Keep the validated expected state as a revival CAS predicate while
using the locked row for the matched terminal event.

Round 99 reviewed `3c6efebcf2`: preserve known-unsent entries on
queued-claim refusal and settle their exact reservations. Current code
already returns the guarded previous state to the rollback caller;
carry the locked terminal event and exact authority with it.

Round 100 reviewed `5cd9087328`: one finding. Keep known-unsent entries
on the same incarnation even when it becomes CANCELLED or FAILED.
The review cap was reached without three consecutive clean rounds.
The final amendment was not independently reviewed.

## Verification results

The SQLite diagnostic probe used `seedTaskTransferFixture` and the real
`Repository.TransferTask` durable Web transaction:

```sh
go test -tags fts5 -overlay "$overlay" ./internal/task/repository/sqlite -run '^TestProbe5729TransferLeavesRepositoryBindingsBehind$' -count=1 -v
```

One probe passed, reproducing the defect: the transfer committed in
`ws-destination`, but both task links, the session registration, and the
worktree slot registration still resolved to `ws-source`. The temporary
overlay and test were removed. The probe did not exercise the reporter's
original transfer, a live resume, or a real GitHub lease.

`make lint-specs`: passed. Implementation and browser checks are pending.
