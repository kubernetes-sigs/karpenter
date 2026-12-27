# In-Place Drift Remediation

Let a cloud provider resolve drift on an existing node in place, through the reboot lifecycle, instead of replacing the node.

## Motivation

Today drift has one remedy: replace the node.
When a NodeClass or NodePool changes, every affected node drifts, and Karpenter launches a replacement, drains the old node and terminates it.
For most fleets that is the right call.
For nodes that hold state on local disks, or run on capacity that is hard to get back, it is expensive: terminating the instance discards the local data and releases the capacity.

Some drift does not need a new instance.
A provider may be able to change the boot image of a running instance through a reboot, keeping the instance, its local disks and its capacity.
On AWS, EC2 [`CreateReplaceRootVolumeTask`](https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/replace-root.html) does this for AMI drift; the AWS design is in [aws/karpenter-provider-aws#9786](https://github.com/aws/karpenter-provider-aws/pull/9786).

[#3259](https://github.com/kubernetes-sigs/karpenter/pull/3259) added `Reboot` as a node action and noted that the same lifecycle would later carry root volume replacement.
In that review the open question was how a provider decides which API to call for an in-place action.
This RFC answers it for drift: core asks the provider whether it can resolve a drifted NodeClaim in place, and runs the existing reboot lifecycle when it can.
Tracking issue: [aws/karpenter-provider-aws#8735](https://github.com/aws/karpenter-provider-aws/issues/8735).

### Use Cases

- **Stateful workloads on local disks.** Shuffle data, KV stores, search indices and model caches on local NVMe take hours to rebuild. A routine image rollout currently forces every node through that rebuild.
- **Hard-to-reacquire capacity.** Nodes on capacity reservations or scarce instance types may not get equivalent capacity back after termination. An image update should not put that capacity at risk.
- **Patch compliance on long-lived nodes.** Teams that block drift on stateful pools to protect their data fall behind on OS patches. In-place remediation lets them take patches without giving up the data.

### Non-Goals

- **Deciding which drift can be resolved in place.** That is the provider's call. Core never inspects images, user data or other provider configuration.
- **A core opt-in API.** Each provider defines its own opt-in on its NodeClass, because every safety check is provider-specific.
- **Drift a provider cannot resolve in place.** It keeps replacing.
- **Rolling back to the previous image.** Core does not track image history.
- **Rebooting without a drain.** In-place remediation drains like every reboot, honoring PDBs and `terminationGracePeriod`. Pods with node-local PersistentVolumes come back to the same node through the volume's node affinity. Keeping pods bound to the node across the reboot, for caches outside a PersistentVolume, would skip PDBs and changes the reboot primitive for repair too, so it is left to a separate proposal.

## Proposal

### Proposed Spec

No new core API fields or CRDs.

Two breaking `CloudProvider` changes: `GetDriftStatus` replaces `IsDrifted`, and `Reboot` takes the reason that committed the reboot.

```go
// GetDriftStatus returns whether a NodeClaim drifted, why, and how core should resolve it.
// Providers that do not support in-place remediation never return Reboot.
GetDriftStatus(ctx context.Context, nodeClaim *v1.NodeClaim) (DriftStatus, error)

type DriftStatus struct {
	// Action is NoOp when the NodeClaim has not drifted.
	Action DisruptionAction
	// Reason is written as the Drifted condition reason, as IsDrifted's DriftReason is today.
	Reason DriftReason
}

// Reboot restarts the instance in place. operationID identifies one logical reboot and is stable across retries
// and restarts; reason is the disruption reason that committed the reboot, such as Drifted or Unhealthy.
Reboot(ctx context.Context, nodeClaim *v1.NodeClaim, operationID string, reason v1.DisruptionReason) error
```

`DisruptionAction` is today's `RepairAction` renamed and generalized, so drift and repair share one type:

- `NoOp`: not drifted. Previously `IsDrifted` returned no reason.
- `Replace`: drifted, replace the node. Previously `IsDrifted` returned a reason.
- `Reboot`: drifted, and the provider resolves it in place through the reboot lifecycle. New.

`Reboot` previously took only the operation ID. The reason is passed explicitly so a provider doesn't depend on how long a core condition lives.

`DriftOperationInProgressError` is a new well-known error, like `NodeClaimNotFoundError`, that `GetDriftStatus` returns while an in-place operation is still running (step 4). It is an expected answer, so `karpenter_cloudprovider_errors_total` doesn't count it.

### How It Works

```mermaid
sequenceDiagram
    participant Core as Core (drift + reboot controller)
    participant CP as CloudProvider
    Core->>CP: GetDriftStatus(nc)
    CP-->>Core: Reboot
    Core->>Core: commit reboot (Rebooting=Requested, DisruptionReason=Drifted)
    Core->>Core: fence + drain
    Core->>CP: Reboot(nc, opID)
    loop every 15s, up to 20m
        Core->>Core: new boot ID and Ready?
    end
    Core->>Core: RebootSucceeded, hold budget until Initialized
    Note over Core,CP: next drift pass
    Core->>CP: GetDriftStatus(nc)
    CP-->>Core: NoOp
```

1. **Decide before committing.** Core cannot tell whether an in-place change is safe for this node, and committing drains the node, so the provider answers first through `GetDriftStatus`.
   `Reboot` means the provider will resolve this drift in place.
   `Replace` means today's drift path: simulate, pre-spin a replacement, terminate.
   Core asks again at commit time only while the `InPlaceDrift` feature gate is enabled; with it off, core replaces all drift as today.
2. **Reuse the reboot lifecycle.** Core commits the node to the existing reboot controller with `DisruptionReason=Drifted`, skipping scheduling simulation and replacement.
   The reboot controller passes the committing reason to `CloudProvider.Reboot` as its `reason` argument, read from the persisted `DisruptionReason` condition, since the call runs after the drain and possibly after a restart.
   For example, the AWS provider runs its in-place drift operation (a root volume replacement) when the reason is `Drifted`, and a plain reboot for any other reason.
   Since the drain can run long after the decision, the provider re-checks the drift before acting.
   If the re-check finds the drift can no longer be resolved in place, the provider returns `NodeRebootFailedError`.
   Core then fails the reboot and deletes the NodeClaim, and the provisioner launches a replacement for the pods the drain already evicted.
   A transient re-check error is retried, and a reboot that is never issued fails the same way when its issuance timeout ends.
   `operationID` is the provider's idempotency key.
3. **Keep the reboot lifecycle reason-agnostic.** The reboot controller completes on a new boot ID and `Ready`, as it does for any reboot.
   It does not read the image back or ask about drift, so it never encodes why the node rebooted.
   Keeping `Status.ImageID` current after an in-place change is the provider's job, because only the provider can confirm when its APIs reflect the new image.
4. **Confirm the drift is resolved on the next drift pass.** A new boot ID and `Ready` prove the node restarted, not that the drift was resolved.
   A failed operation that reboots on the old image looks the same.
   The drift method calls `GetDriftStatus` again, as it does for every node, and every provider that returns `Reboot` must answer it as follows:
   - **Operation in progress:** `DriftOperationInProgressError`.
     Core leaves the `Drifted` condition as it is, commits no disruption for the node, and checks it again after a longer delay than it uses for other errors.
     Returning `Reboot` here could start a second reboot: once the first one succeeds the node has a new boot ID, so a new commit gets a new `operationID` and drains the node again.
   - **Change confirmed:** `NoOp`.
     After an in-place reboot, the provider reports the NodeClaim as no longer drifted only once it can confirm the change took effect.
     How a provider confirms that is provider specific and lives in the provider's design.
   - **Operation failed:** `Replace`.
     It takes today's drift path, so the replacement launches before the node is drained.
5. **Leave escalation to the provider.** The provider's `Replace` is what escalates a failed operation, and the provider decides when to stop resolving drift in place.
   Drift does not use repair's `RebootHistory`, so a node can take several image rollouts within 24 hours, and drift and repair signals stay separate.
   Repair keeps its history and escalation unchanged.

### Interaction with Existing Features

- **Disruption budgets.** In-place nodes count against the `Drifted` budget until they are `Initialized` again, as every rebooted node does since [#3497](https://github.com/kubernetes-sigs/karpenter/pull/3497). A `Drifted` budget of `0` stops in-place remediation and replacements alike.
  A rebooted node that never re-initializes keeps its `Drifted` budget slot until it initializes or is removed.
- **Static NodePools.** Static drift goes through `StaticDrift`, not `Drift`, and takes the same `Reboot` path. Reboots go first: core asks the provider about every drifted candidate, reboots up to the `Drifted` budget, and replaces the rest with what is left of it. A reboot keeps the node count, so the `limits.nodes` and capacity reservation checks that gate a replacement do not apply. A NodePool that is still scaling down holds reboots too.
- **Blocking pods.** Drift admits nodes with PDB or `do-not-disrupt` blockers only when the NodeClaim has a `terminationGracePeriod`.
- **Pod downtime.** In-place remediation keeps the instance at the cost of a longer pod outage.
  Replacement pre-spins a node, so evicted pods schedule and start right away.
  A reboot first drains the node or waits out its `terminationGracePeriod`, then reboots, and only after it is `Ready` again can pods schedule on it.
  Scheduling models a rebooting node's capacity as returning, so pending pods that fit on it wait for it instead of triggering a new node.
  The 20 minute observation window does not bound that wait.
  It only covers the time from `CloudProvider.Reboot` to a new boot ID and `Ready`.
  Re-initialization after the reboot succeeds has no bound, so pod downtime can exceed 20 minutes.
  The node is also advertised as returning during the drain before `CloudProvider.Reboot`.
  Drift only admits nodes with blocking pods when they have a `terminationGracePeriod`, but a PDB can start blocking after that decision, and without a `terminationGracePeriod` the drain has no bound.
  Some pods can be evicted while others keep the drain from finishing, and the evicted pods wait for the node while provisioning of new nodes for them is suppressed.
  User-facing docs must lead with this tradeoff.
- **Repair.** `ValidateNodeDisruptable` already blocks all other disruption while a node is rebooting. Repair reboots stay plain reboots. Resolving drift during a repair reboot would spend the `Unhealthy` budget on drift, even when the `Drifted` budget is `0`. An `Unhealthy` node that is also drifted is repaired first and resolved in place on a later drift pass, under the `Drifted` budget.
- **Failure.** The reboot controller already deletes the NodeClaim when a reboot after disruption fails, with the drain bounded by the committed grace period. No replacement is pre-spun: pods go through normal provisioning, and a static NodePool refills to its replicas. No new failure state is added.
- **Consolidation.** A node being remediated in place is treated like any rebooting node. `ValidateNodeDisruptable` keeps it from being a consolidation candidate. A node that finishes in-place remediation is no longer drifted and is evaluated normally.

### Observability

- `Rebooting` condition with `DisruptionReason=Drifted` for the in-place lifecycle. The existing reboot events and metrics cover it.
- A `reason` label (`Drifted`, `Unhealthy`) on `karpenter_nodes_reboots_total`, `karpenter_nodes_reboot_duration_seconds` and `karpenter_nodes_reboot_recovery_duration_seconds`, so operators can see how long in-place drift takes apart from repair reboots. Providers keep only their own operation outcome metrics.
- An event on every `Replace` decision for a NodeClaim whose provider supports in-place remediation.

### Edge Cases

- **More than one drift reason.** The provider returns `Replace` unless it can resolve every reason in place.
- **Controller restart mid-operation.** `Reboot` is called again with the same `operationID` and reason, so the provider joins the existing operation.
- **Operation fails and the node reboots on the old image.** The reboot succeeds, the next `GetDriftStatus` returns `Replace`, and the node is replaced through today's drift path.
- **Operation fails before the node reboots.** A provider that sees the operation rejected returns `NodeRebootFailedError`, so the reboot fails right away. Otherwise no new boot ID appears and the reboot fails when the observation window ends, and the node stays drained for that window. Either way the NodeClaim is deleted.

## Alternatives Considered

### `driftPolicy` on the NodePool

A core enum (`Replace | InPlacePreferred`) on `NodePool.spec.disruption`.
Rejected because every safety check is provider-specific, so core would expose a knob whose meaning it cannot define.
NodeClasses for stateful pools are already separate in practice.

### A dedicated `ReplaceImage` primitive with a target image

`GetDriftStatus` returns a target image and core calls a new method with it.
Rejected because the reboot lifecycle already covers drain, fence, observe and failure.
The provider can resolve the image from its NodeClass, so core never needs to know what an image is.

### Separate `DriftRemediation` and `RebootStatus` hooks

Keep `IsDrifted`, add `DriftRemediation` to choose between in-place and replace, and add `RebootStatus` so core polls the provider for the operation's state.
Rejected because `GetDriftStatus` answers both questions with one method: before the reboot it picks the action, and on the next drift pass it confirms the drift is gone.
The cost is fail-fast: an operation that fails before the node reboots, without the provider rejecting it, is detected when the observation window ends rather than immediately.

### A dedicated `terminationGracePeriod` for reboots

A separate grace period that bounds the drain before an in-place reboot.
Not added for now: the NodeClaim's `terminationGracePeriod` already bounds the drain for every disruption, including reboots, and there is no evidence yet that in-place reboots need a different bound.
It can be added later without breaking existing NodeClaims.

### Operator tooling outside Karpenter

Scripts that call the provider's in-place APIs directly.
Rejected because they bypass disruption budgets, drains and drift state, and race Karpenter's own drift.

## Backward Compatibility

- No new core API fields or CRDs. Users see no change until they enable the `InPlaceDrift` feature gate and their provider returns `Reboot`.
- Breaking for providers: `IsDrifted` is replaced by `GetDriftStatus`, `RepairAction` is renamed to `DisruptionAction`, and `Reboot` takes a `reason` argument after the operation ID. A provider migrates by returning `NoOp` where `IsDrifted` returned no reason and `Replace` with that reason where it returned one, so drift behaves as today. Repair policies move to the renamed type, and `Reboot` gains the `reason` parameter.

## Graduation Criteria

- **Alpha:** behind the core `InPlaceDrift` feature gate, off by default, plus each provider's NodeClass opt-in, also off by default. Both must be on for a node to reboot for drift. Proves the `GetDriftStatus` decision and the post-reboot drift check with one provider (AWS) on real fleets.
- **Beta:** after production data on operation duration, used to tune the 20 minute window.
- **Graduation follows the reboot primitive ([#3259](https://github.com/kubernetes-sigs/karpenter/pull/3259)):** in-place drift reuses its lifecycle, so it reaches each stage only after reboot does.

## Open Questions

1. Is the 20 minute observation window right, or should the provider supply it per operation? AWS root volume replacements typically take 2 to 10 minutes.
2. Should a later version let a repair reboot also resolve drift in place, and if so, should it need both the `Unhealthy` and `Drifted` budgets?
