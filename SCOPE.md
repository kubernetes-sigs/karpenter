## Scope Guidelines

Karpenter is a node autoscaler. It provisions compute capacity so pods can run, and removes capacity that is no longer needed. The project maintains a strong bias toward:

- **Saying "no"** to changes that don't clearly demonstrate broad benefit
- **Minimizing API surface** — no API is the best API
- **Simple solutions to complex problems** — features should "just work" without user knobs

### Out-of-Scope Categories

#### 1. Notification and Alerting Delivery

Karpenter emits Kubernetes events, status conditions, and Prometheus metrics. Delivering notifications (webhooks, Slack, email, PagerDuty) is the responsibility of external tooling that consumes these signals.

#### 2. Pod-Level Scheduling Decisions

Karpenter provisions nodes, not pods. Decisions about which pod runs on which node belong to the kube-scheduler. Features that attempt to influence pod placement, emit pod-level events for scheduling decisions, or duplicate scheduler functionality are out of scope.

#### 3. Exposing Internal Implementation Details

Karpenter exposes configuration that lets users express desired behavior — for example, consolidation policy or disruption budgets. What Karpenter does not accept is configuration that exposes internal implementation mechanics, like thread concurrency. Users should express *what* they want Karpenter to do, not *how* it does it internally.

#### 4. Provider-Specific Features

kubernetes-sigs/karpenter is the provider-neutral core. Features that are specific to a single cloud provider belong in that provider's repository (e.g. [karpenter-provider-aws](https://github.com/aws/karpenter-provider-aws), [karpenter-provider-azure](https://github.com/Azure/karpenter-provider-azure)). See the [full list of providers](README.md#karpenter-implementations). Only features that apply across all provider implementations belong here.

#### 5. Workload Management

Karpenter is not a workload manager. It is not responsible for scaling workloads or pods. Features that manage pod replicas, autoscale deployments, or otherwise control workload lifecycle belong in other systems (e.g. HPA, KEDA, VPA).

### Write Boundary

The categories above describe features. Karpenter's permissions describe the same line more precisely. Karpenter reads a wide set of cluster objects to make decisions, but it changes very few of them. Any proposal that needs Karpenter to change a new kind of object, or to change an existing one in a new way, is a scope change and needs an RFC (see [Feature Lifecycle](FEATURE_LIFECYCLE.md)).

Karpenter may change:

1. **Its own APIs:** NodePools, NodeClaims, and NodeOverlays.
2. **Nodes:** creating, labeling, tainting, and deleting the capacity it manages.
3. **Pods, only to drain them:** evicting or deleting pods on nodes it is disrupting.
4. **Coordination signals:** writing a field or annotation on an object it does not own. This is allowed only when the field or annotation is a channel Kubernetes already defines and another controller already honors. The behavior must be opt-in, and Karpenter must give users their own input if it takes over a field users could set themselves. For example, the `PodDeletionCostManagement` feature gate writes `controller.kubernetes.io/pod-deletion-cost` for the ReplicaSet controller, and users steer consolidation through `karpenter.sh/disruption-cost` instead.
5. **Supporting objects it needs to operate:** events, leader election and node leases, and the status of APIs it implements.

Changing anything else, such as replica counts, pod specs, priorities, or workload controller objects, is out of scope.

#### Current Write Permissions

The table below lists every resource that Karpenter's core RBAC (`kwok/charts/templates/clusterrole.yaml` and `kwok/charts/templates/role.yaml`) allows Karpenter to change. `hack/validation/write-boundary.sh` checks it against the chart during `make verify`, so a change to Karpenter's write permissions also has to change this section.

| Resource | Verbs | Rule | Reason |
|---|---|---|---|
| `karpenter.sh/nodeclaims` | create, delete, patch, update | 1 | Launching and terminating capacity |
| `karpenter.sh/nodeclaims/status` | create, delete, patch, update | 1 | NodeClaim lifecycle conditions |
| `karpenter.sh/nodeclaims/finalizers` | create, delete, patch, update | 1 | Termination finalizer |
| `karpenter.sh/nodepools` | patch, update | 1 | NodePool hash annotations |
| `karpenter.sh/nodepools/status` | patch, update | 1 | Resource counts and readiness |
| `karpenter.sh/nodepools/finalizers` | patch, update | 1 | NodePool finalizer |
| `karpenter.sh/nodeoverlays/status` | patch, update | 1 | Overlay validation conditions |
| `core/nodes` | create, delete, patch, update | 2 | Registration, labels, taints, termination |
| `core/nodes/status` | patch | 2 | Node status |
| `core/pods/eviction` | create | 3 | Draining disrupted nodes |
| `core/pods` | delete, patch, update | 3, 4 | `delete`: termination grace period while draining. `patch`: pod deletion cost (rule 4). `update` is not used by any controller today. |
| `autoscaling.x-k8s.io/capacitybuffers` | patch, update | 5 | Granted with status. Only status is written today. |
| `autoscaling.x-k8s.io/capacitybuffers/status` | patch, update | 5 | Capacity buffer status |
| `core/events` | create, patch | 5 | Observability |
| `coordination.k8s.io/leases` | create, delete, patch, update | 5 | Leader election, and node leases in `kube-node-lease` |
