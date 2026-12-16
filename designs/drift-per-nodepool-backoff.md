# Per-NodePool Exponential Back-off for Drift Disruption

## Summary

Karpenter's drift disruption loop can **indefinitely starve** some NodePools when a
different NodePool's replacements keep failing (most commonly `InsufficientCapacity`
/ ICE, but also un-evictable pods or otherwise-blocked scheduling). Because drift
candidates are sorted strictly by drift age (oldest first) and a failed replacement
is returned to the candidate set with its *original* drift timestamp, the same
doomed candidate is selected first on every reconcile pass. This both blocks younger
NodePools from making any progress and burns a continuous stream of wasted
`CreateFleet`/launch attempts against the cloud provider.

This RFC proposes a **per-NodePool exponential back-off** on unrecoverable drift
replacement failures, gated by the `NodePoolDriftBackoff` feature gate (disabled by
default). While a NodePool is backed off, its candidates are skipped
during drift candidate selection. Once the back-off window elapses the pool becomes
eligible again: a successful replacement resets the back-off, and a failure grows it
exponentially (capped, with jitter). Repeated failures from attempts started before the
last effective failure do not compound, even if they complete after its back-off window
expires, so escalation tracks retry cycles rather than individual launch attempts. The change is entirely
in-memory, requires no API/CRD changes, and preserves the existing selection contract:
`Drift.ComputeCommands` still returns at most one command per pass and still stops at
the first schedulable candidate. Operators can enable the behavior with
`--feature-gates NodePoolDriftBackoff=true` (or `FEATURE_GATES=NodePoolDriftBackoff=true`);
leaving it disabled preserves pre-RFC drift selection.

## Background

During a batched drift rollout, such as changing a shared AMI selector so that many
NodePools drift at once, the drift controller repeatedly picks the globally oldest
drifted candidate. After a command is dispatched, the disruption controller requeues
immediately.

Replacement orchestration is asynchronous, in the drift/disruption `Queue`. When a
replacement fails unrecoverably (e.g. the replacement NodeClaim was deleted after an
ICE, or the command timed out), the queue tears the command down and unmarks the
candidate for deletion, returning it to the candidate pool unchanged — crucially,
**with its original drift timestamp**.

**Why it starves.** Nothing about the failed candidate's candidacy changes: it is
still the oldest, still within its NodePool's budget, and no longer in the queue. On
the next (immediate) pass it is rebuilt, re-sorted oldest-first, and re-selected. A
NodePool whose oldest candidates keep failing fast therefore monopolizes the single
per-pass command forever, and younger NodePools are never serviced.

## Goals

- Stop a NodePool with persistently failing drift replacements from monopolizing the
  single per-pass drift command.
- Guarantee periodic retries so a backed-off NodePool recovers automatically (within
  one back-off cycle) once capacity returns.
- Preserve the existing `Drift.ComputeCommands` contract: ≤ 1 command per pass, stop
  at the first schedulable candidate.
- No API/CRD changes; no persisted state.
- Make the behavior optional via a `NodePoolDriftBackoff` feature gate so operators
  can opt in (or back out) without a rebuild.

## Invariants

These are the assumptions this design relies on. If any of them stops holding, the corresponding part of the
design below must be revisited.

- **A drift command targets exactly one NodePool.** Today `Drift.ComputeCommands`
  emits a command with a single candidate, and every candidate belongs to exactly one
  NodePool, so a command maps unambiguously to one NodePool
  (`cmd.Candidates[0].NodePool`). Back-off keys and `Fail`/`Reset` calls depend on
  this.
- **A drift command's terminal outcome is observed exactly once**, either in
  `Queue.Reconcile` for an enqueued command or in `StartCommand` when replacement launch
  fails before enqueue, and is unambiguously success or unrecoverable failure. The queue records the terminal outcome. Before selection, the disruption controller also checks
  recently completed same-pool replacements for drift. Candidate selection reads the resulting back-off state.
- **A command's `CreationTimestamp` is assigned before `StartCommand`.** The queue passes
  this timestamp to `Fail` so failures from attempts that predate the last effective
  failure can be ignored even when their asynchronous completion occurs later.
- **`Drift.ComputeCommands` emits ≤ 1 command per pass and stops at the first
  schedulable candidate.** Back-off is layered as an additional per-candidate skip; it
  never walks past the first schedulable candidate nor batches commands. (This is the
  contract preserved in [Goals](#goals), restated here as a dependency of the
  enforcement logic.)
- **The `Drift` method instance and the shared `NodePoolBackoff` persist for the
  controller's lifetime.** Karpenter runs a single active disruption reconciler
  (singleton), so there is exactly one reader and no cross-replica coordination. In-
  memory state is therefore sufficient and authoritative for the running process. This is a performance/fairness
  optimization, not correctness-critical; discarding it (e.g. on restart) at worst
  re-attempts a failing pool once before backing off again.

## Proposal

Introduce a **per-NodePool drift back-off tracker**. Three interaction points:

1. **Observe outcomes (async, in the `Queue`).** When a drift command completes,
   record success or unrecoverable failure for the command's NodePool.
2. **Enforce back-off (sync, in `Drift.ComputeCommands`).** Skip candidates whose
   NodePool is currently backed off (`level > 0` and the window has not yet elapsed).
   Once the window elapses the pool is eligible again like any other.
3. **Reset on replacement success.** A successful drift command clears the NodePool's
   back-off state only when it created replacement capacity. A delete-only command can
   succeed by placing pods on existing nodes and therefore does not prove replacement
   capacity has recovered.

All three interaction points are no-ops when `NodePoolDriftBackoff=false`.

### Feature gate

`NodePoolDriftBackoff` is **disabled by default** so existing drift selection for
clusters is unchanged. Enable with:

```
--feature-gates NodePoolDriftBackoff=true
FEATURE_GATES=NodePoolDriftBackoff=true
```

When the gate is off:

- `Drift.ComputeCommands` and `StaticDrift.ComputeCommands` do not skip candidates for
  back-off (and do not seed the back-off counter).
- `Queue.observeDriftOutcome` does not `Fail`/`Reset` tracker state.

The in-memory tracker is still constructed; the gate only controls whether it is
consulted or updated. Turning the gate back on after a disable starts from a clean
tracker (or leftover in-memory state from before the disable, which is inert while
the gate is off).

### Back-off state

```go
// State tracks per-NodePool drift replacement back-off.
type State struct {
	sync.Mutex
	clock clock.Clock
	rand  *rand.Rand // injectable so jitter is deterministic in tests
	state map[string]*backoffEntry // keyed by NodePool name
}

type backoffEntry struct {
	uid         types.UID // immutable NodePool UID
	level       int       // number of failed back-off windows (0 == healthy)
	until       time.Time // pool is skipped during selection before this time
	lastFailure time.Time // completion time of the last failure that escalated back-off
}
```

- State is keyed by the NodePool's name and records its immutable UID on each entry.
  Deleting a NodePool prunes its entry via `Reset`, and even before the delete event is
  reconciled, recreating a NodePool with the same name creates a healthy pool (new UID)
  instead of inheriting stale back-off from the deleted object.
- `level == 0` means the NodePool is healthy: normal drift selection applies.
- `until` is the earliest time the pool may be selected again.
- While `level > 0` and `now < until`, the pool is **backed off** and all its
  candidates are skipped during selection.
- Once `until` elapses the pool is eligible again with no special handling: normal
  oldest-first selection resumes, bounded by the pool's existing disruption budget. If
  those attempts fail again, the *first* failure of the new cycle arms the next window
  and failures from older attempts are no-ops regardless of when they complete (see
  [Where failures/successes are observed](#where-failuressuccesses-are-observed)). This
  is what keeps `level` counting failed retry cycles rather than individual attempts, and
  it means the tracker never needs to inspect queue state.

### Back-off formula

On each unrecoverable failure, grow the window exponentially, clamp it to a single
absolute ceiling (`maxDelay`), and apply randomized **jitter**:

```
level  := level + 1
window := min(baseDelay * 2^(level-1), maxDelay)
window := window/2 + rand[0, window/2)   // equal jitter: keeps a floor of window/2
until  := now + window
```

Proposed defaults (mirroring the existing retry-duration bounds in `queue.go`, which
already use `10m`–`1h`):

| Parameter        | Default | Rationale |
| ---------------- | ------- | --------- |
| `baseDelay`      | `1m`    | First retry after a short delay; fast enough to recover quickly if ICE clears, slow enough to stop the storm. |
| `maxDelay` (cap) | `10m`   | Absolute ceiling on the back-off window. Reached after ~4 consecutive failures (`1m → 2m → 4m → 8m → 10m`). |

These are proposed as **package constants** initially (consistent with
`minRetryDuration`/`maxRetryDuration` in `queue.go`), with the option to promote them
to controller flags later if operators need to tune them. No NodePool API field is
proposed.

### Where failures/successes are observed

The `Queue.Reconcile` unrecoverable/success branches are the single authoritative
place where a drift command's fate is known. We hook there, gated on the command's
reason so only drift is affected:

- **Replacement success** (`cmd.Succeeded == true` and `len(cmd.Replacements) > 0`):
  `backoff.Reset(nodePool.Name)` — returns the pool to healthy because newly created capacity
  initialized successfully. For same-pool replacements, the queue also records the initialized
  NodeClaim UIDs and the prior level for ten minutes (two drift reconciliation intervals).
- **All same-pool replacements drifted:** before selecting the next command, inspect the live
  drifted claims in cluster state. If all UIDs for one recent command are present together,
  compare the current NodePool UID and generation with the candidate snapshot. Discard the
  observation if either changed, including requirements edits that the NodePool hash excludes.
  If the pool lookup fails, skip back-off and retry on a later pass until expiry. When both
  match, consume the observation and apply the existing failure window and attempt deduplication.
  Provider-side changes such as AMI updates may still cause drift within the window.
  This also catches drift published after queue completion. An effective transition increments
  the back-off counter and emits a warning on each replacement. Mixed-pool commands, partial
  drift and expired observations do not trigger this path. A controller restart drops the
  observations. This limits repeated disruption even when the provider-specific cause is unknown.
- **Delete-only success** (`cmd.Succeeded == true` and `len(cmd.Replacements) == 0`):
  leave back-off unchanged. The command may have placed pods on existing nodes, so it
  provides no evidence that replacement capacity recovered.
- **Unrecoverable failure**: `backoff.Fail(nodePool, cmd.CreationTimestamp)` — **no-op
  if the pool is already backed off** (`level > 0` and `now < until`) or if the command
  started at or before the last effective failure. Otherwise increment `level`, record
  the current completion time as `lastFailure`, and arm the next window. Comparing the
  command's start time prevents a slow failure from an older burst from escalating
  back-off after the window expires.
- **Failed to launch** (`StartCommand` errors, so the command never enters the queue
  and no success/failure will be observed): also
  `backoff.Fail(nodePool, cmd.CreationTimestamp)` for a drift
  command, so a launch failure arms back-off the same as a post-launch failure. Because
  `Fail` deduplicates by attempt start time, no queue bookkeeping is needed.

Per the single-NodePool-per-command [invariant](#invariants), the NodePool is
`cmd.Candidates[0].NodePool`, and the tracker keys its state by that object's UID. We guard with
`cmd.Reason() == v1.DisruptionReasonDrifted` so consolidation/emptiness commands do
not touch drift back-off state.

Recoverable failures (which already `RequeueAfter: queueBaseDelay` and retry the same
command) do **not** change back-off state — the command is still in flight.

### Where back-off is enforced

In `Drift.ComputeCommands`, extend the per-candidate skip logic. Today it skips a
candidate only when the NodePool's disruption budget is exhausted; the back-off gate
slots in immediately after as a single read-only check:

```go
if disruptionBudgetMapping[candidate.NodePool.Name] == 0 {
	continue
}
// NEW back-off gate: skip candidates whose NodePool is currently backed off. Healthy
// pools and pools whose window has elapsed fall through to the unchanged logic below.
// backoffEnabled is false when NodePoolDriftBackoff is disabled.
if backoffEnabled {
	if level, until, backedOff := d.backoff.GetBackoff(candidate.NodePool); backedOff {
		d.recorder.Publish(disruptionevents.NodePoolDriftBackoff(candidate.NodePool, until, level))
		continue
	}
}
// ... existing SimulateScheduling + schedulability checks, unchanged ...
```

`StaticDrift.ComputeCommands` applies the same check once per NodePool group, after the
disruption-budget check and before reserving node counts or generating replacement
commands. A backed-off static NodePool produces no commands during the window, while
other static NodePools remain eligible.

`GetBackoff(nodePool)` returns `level`, `until`, and whether the pool is backed off
(`level > 0` and `now < until`) from a single locked read, so the skip decision and the
event's contents cannot disagree. It is purely a read — selection never
mutates back-off state, so there is no cleanup obligation on the abandon paths
(`errCandidateDeleting`, unschedulable pods, simulation errors). The
number of attempts a just-eligible pool makes before its next failure re-arms the
window is naturally bounded by the pool's disruption budget.

## Detailed design

The tracker exposes two mutating operations plus a read, over the `backoffEntry`
defined in [Back-off state](#back-off-state).

- **`Fail(nodePool, attemptStartedAt) → bool`** — on an unrecoverable drift failure.
  **No-op if the pool is already backed off** (`level > 0` and `now < until`) or
  `attemptStartedAt <= lastFailure`. Otherwise increment `level`, set
  `lastFailure = now`, and recompute `until` per the [back-off formula](#back-off-formula)
  (exponential, clamped to `maxDelay`, then equal-jittered). Returns whether the state
  changed so the queue can increment the back-off counter only for effective failures.
  `level` stops growing once the window saturates at `maxDelay`, so the exponent cannot
  overflow.
- **`Reset(nodePoolName)`** — on a successful drift command that created replacement
  capacity or when the NodePool is deleted: delete the entry, returning the pool to
  healthy (`level == 0`, no window).
- **`ResetUndrifted(driftedNodePools)`** — on each disruption reconcile pass: delete
  entries for any NodePool that no longer has any non-deleted drifted `NodeClaim`s in
  cluster state, clearing both the window and escalated `level` if the pool becomes
  un-drifted.
- **`GetBackoff(nodePool) → (level, until, backedOff)`** — read-only, called during
  selection: `backedOff` is `true` iff `level > 0` and `now < until`.
- **`IsBackedOff(nodePool) → bool`** — read-only convenience over `GetBackoff`.
- **`Remaining(nodePool) → duration`** — read-only, called by the NodePool metrics
  controller to publish the current back-off duration.

`Fail` and `Reset` are the only state transitions; `GetBackoff` and `IsBackedOff` never mutate.

Sequence for a persistently failing pool (`spark`) alongside a healthy younger pool
(`ingress`), with defaults `baseDelay = 1m`:

1. Pass N: `spark` oldest candidate selected → replacement launched.
2. Queue: ICE → unrecoverable → `Fail("spark")` → `level=1`, `until=now+~1m`.
3. Passes N+1..: `spark` skipped (backing off). `ingress` candidates are now reached
   and serviced normally.
4. At `until`: `spark` is eligible again. Over the next few passes it may launch up to
   its disruption budget worth of replacements before the first one fails. The **first**
   failure of this cycle → `Fail` → `level=2`, `until=now+~2m`; any command started
   before that failure is ignored if it later fails, even after the new window expires. If any
   replacement succeeds → `Reset("spark")`, pool healthy again. A successful delete-only
   drift command leaves the existing back-off state unchanged.
5. The window grows `1m, 2m, 4m, 8m, 10m, 10m…` (clamped at `maxDelay`)
   until capacity returns; each actual window is equal-jittered to `[½w, w)`, so the
   values above are centers, not exact times.

This removes both symptoms: `spark` no longer holds the head of line every pass (it is
skipped for the whole window, so younger pools are serviced), and launch attempts drop
from "every pass" to "at most one disruption-budget's worth per back-off window."

### Interaction with budgets and the existing timeout

- **Disruption budgets** are unchanged and still evaluated first; back-off is an
  additional skip condition layered on top. The budget also bounds the wasted work per
  window: once a pool becomes eligible again, at most a disruption-budget's worth of
  doomed replacements can be in flight before the first failure re-arms the back-off.
- **Command timeout** in `waitOrTerminate` (`GetMaxRetryDuration`, `10m`–`1h`) already
  wraps a timed-out command as unrecoverable. Such timeouts will also trigger
  back-off, which is desirable: a pool whose replacements never initialize is exactly
  a pool we want to back off. If we want to distinguish ICE from timeouts later, the
  `Fail` call site can branch on error type; this RFC treats all unrecoverable drift
  failures uniformly for simplicity.

## Observability

- **Metric (counter):** `karpenter_voluntary_disruption_drift_backoffs_total`,
  labeled by NodePool — incremented each time a pool *enters or escalates* back-off (an
  effective `Fail`, excluding within-window and stale-attempt no-ops). Lets operators see which pools
  are backing off and how often.
- **Metric (gauge):** `karpenter_nodepools_drift_backoff_seconds` — seconds remaining
  in the current back-off window per NodePool. The existing NodePool metrics controller
  reads the shared state while reconciling each NodePool and removes the series when the
  pool is healthy or deleted.
- **Event:** emit a NodePool/NodeClaim event when a candidate is skipped due to
  back-off (rate-limited), so `kubectl describe` surfaces "drift back-off until T
  (level N)" rather than silent no-ops. This mirrors the existing `disruptionevents.Blocked`
  pattern already used in `Drift.ComputeCommands`.
- **Logs:** a `V(1)` log line when a pool enters back-off and when it is reset,
  analogous to the single-node-consolidation "prioritizing nodepools" log.

## Backward compatibility & failure modes

- **No API/CRD changes.** Behavior for clusters that never hit unrecoverable drift
  failures is unchanged (`level` stays `0`, `IsBackedOff` always returns `false`).
  The `NodePoolDriftBackoff` feature gate (default `false`) is an opt-in: leaving
  it disabled preserves pre-RFC drift selection exactly.
- **Controller restart.** State is in-memory; a restart clears it. Worst case, the
  loop briefly re-attempts a failing pool once before backing off again — a
  transient blip, identical to how `PreviouslyUnseenNodePools` resets on
  restart.
- **NodePool deletion / rename.** Entries are pruned on `Reset` when a NodePool is
  deleted (via the `state.nodepool` controller). Even before the delete event is
  reconciled, stale entries are inert because each entry records the NodePool's UID; a
  recreated NodePool with the same name does not inherit them.
- **Stale failure after a reset.** Outcomes are recorded when each command completes,
  not in the order the commands started. Suppose replacements for drifted nodes A and B
  are launched, and later a replacement for node C is launched. A fails (pool backs
  off), then C succeeds (`Reset` deletes the entry, including `lastFailure`), then B
  fails. B started before C succeeded, but with `lastFailure` gone it is not treated as
  stale, so it re-arms back-off at `level=1`. It doesn't escalate past `level=1`
  because `Reset` already cleared the level, so the cost is at most one base-delay
  window. The next successful replacement resets the pool again. Ignoring B would
  require `Reset` to remember when the last successful attempt started; this RFC accepts
  the extra window instead of tracking that state.
- **HA / multiple replicas.** Karpenter runs a single active disruption reconciler
  (singleton); there is no cross-replica coordination concern.

## Testing plan

- **Unit (tracker):** `Fail` growth/cap, `Reset`, and `IsBackedOff` transitions
  (healthy → backing off → eligible → recovered), driven by a fake `clock.Clock`.
  Assert that repeated `Fail` calls *within* one window increment `level` only once (the
  no-op), that a delayed failure from the same attempt burst remains a no-op after
  `until`, and that a newly started attempt can increment after `until`. Inject a seeded
  `*rand.Rand` so jitter is deterministic; assert each window lands in `[½w, w)` and that
  two pools failed at the same instant with the same `level` get *different* `until`
  values (de-synchronization). Assert that a NodePool recreated with the same name and a
  new UID does not inherit the old object's back-off.
- **Unit (`Drift.ComputeCommands`):** with a backed-off NodePool, assert its candidates
  are skipped and a younger NodePool's candidate is selected instead; assert the pool
  becomes selectable again once its window elapses. With `NodePoolDriftBackoff=false`,
  assert a backed-off NodePool is still selected (oldest-first, no skip).
- **Unit (`StaticDrift.ComputeCommands`):** assert a backed-off static NodePool is
  skipped until its window elapses, and that disabling `NodePoolDriftBackoff` restores
  normal static drift selection.
- **Queue integration:** simulate an unrecoverable failure (replacement NodeClaim
  deleted, as in the ICE path) and assert `Fail` is invoked for the drift command's
  NodePool and *not* for consolidation commands.
- **Starvation regression (suite_test):** reproduce the issue scenario — several
  NodePools drifted at once, the oldest pool's replacements always ICE — and assert
  the youngest pool makes drift progress and that launch attempts for the failing
  pool are bounded per back-off window rather than per pass.

## Alternatives considered

- **Bump the failed candidate's drift `LastTransitionTime`.** Re-stamping the
  condition would deprioritize the candidate, but it mutates a user-visible status
  timestamp, is persisted, and pollutes drift-age semantics used elsewhere.
- **Finer-grained back-off buckets (per-NodeClaim / per-NodeClass, not just
  per-NodePool).** Raised in maintainer discussion on the issue: NodeClaim, NodePool,
  and NodeClass failures can each stem from a distinct class of coordinated failure
  (e.g. an AZ-scoped ICE affecting only some NodeClaims in a NodePool vs. a
  NodeClass-wide misconfiguration affecting every NodePool that references it).
  Deferred in favor of NodePool-level granularity for this RFC: it minimizes
  complexity, mirrors the existing `PreviouslyUnseenNodePools` precedent, and
  addresses the observed real-world failure modes (batched ICE, blocked scheduling)
  without additional state dimensions. Can be revisited if a use case emerges where
  NodePool-level tracking is too coarse (e.g. a single large NodePool spanning
  multiple AZs where only one AZ is capacity-constrained).

## Open questions

1. Should timeouts and ICE failures be weighted differently, or is uniform
   unrecoverable-failure handling sufficient for v1? Proposed: uniform for v1.
2. Is a per-NodePool skip event too noisy at scale, warranting rate-limiting or
   V(1)-only logging instead? Proposed: rate-limited event + V(1) log.

## Future work

- **Rotation within equivalence classes.** Today drift always selects the oldest
  candidate. If the oldest candidate in a pool is blocked for a candidate-specific
  reason, back-off keys on the whole NodePool and every retry re-selects that same
  doomed node. Rotating/randomizing the selected candidate *within an equivalence
  class* (candidates with interchangeable scheduling requirements) would let a pool's
  other candidates make progress while one stays stuck.
- **Cap probes to exactly one per window.** This RFC lets a just-eligible pool attempt
  up to a disruption-budget's worth of replacements before the first failure re-arms
  back-off. Capping that to a single "probe" per window would further cut wasted
  `CreateFleet` calls (from `≤ budget` to exactly 1) and shrink the transient
  global-concurrency and cordon blast radius — most valuable for large-budget pools,
  slow (timeout-class) failures that hold budget for the whole command timeout, or
  providers sensitive to launch throttling. It was deliberately dropped from v1 because
  it requires reserving a single in-flight probe slot (a `probing` flag plus a
  claim/release handle threaded through every non-dispatch path in `ComputeCommands` and
  the launch-failure path in the `Queue`), which is substantial complexity for a bounded,
  per-window efficiency gain. The window + attempt-start deduplication already provide
  the correctness guarantees (no indefinite starvation; escalation counts retry cycles). Worth
  reconsidering if back-off metrics show the per-window bursts are problematic in
  practice.

## References

- Issue: [Drift disruption can indefinitely starve NodePools under sustained
  replacement failures (#3080)](https://github.com/kubernetes-sigs/karpenter/issues/3080)
- Interactive model: `karpenter-drift-animation.html` (attached to the issue) — the
  "Back-off only" mode corresponds to this proposal.
- Precedent: `SingleNodeConsolidation.PreviouslyUnseenNodePools`
  (`pkg/controllers/disruption/singlenodeconsolidation.go`).
- Related: [#2927 — RFC for time slicing disruption](https://github.com/kubernetes-sigs/karpenter/pull/2927),
  a broader, longer-term proposal to restructure disruption around fairness; this
  RFC is a narrower, interim fix that does not depend on it.
