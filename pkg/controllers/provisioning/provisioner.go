/*
Copyright The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package provisioning

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/awslabs/operatorpkg/option"
	"github.com/awslabs/operatorpkg/reconciler"
	"github.com/awslabs/operatorpkg/serrors"
	"github.com/awslabs/operatorpkg/singleton"
	"github.com/awslabs/operatorpkg/status"

	"sigs.k8s.io/karpenter/pkg/state/virtualpods"

	"github.com/samber/lo"
	"go.uber.org/multierr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/klog/v2"
	"k8s.io/utils/clock"
	controllerruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	"sigs.k8s.io/karpenter/pkg/operator/options"
	"sigs.k8s.io/karpenter/pkg/state/prediction"

	v1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/controllers/dynamicresources/deviceallocation"
	nodeclaimlifecycle "sigs.k8s.io/karpenter/pkg/controllers/nodeclaim/lifecycle"
	scheduler "sigs.k8s.io/karpenter/pkg/controllers/provisioning/scheduling"
	"sigs.k8s.io/karpenter/pkg/controllers/state"
	"sigs.k8s.io/karpenter/pkg/events"
	"sigs.k8s.io/karpenter/pkg/metrics"
	"sigs.k8s.io/karpenter/pkg/operator/injection"
	"sigs.k8s.io/karpenter/pkg/scheduling"
	"sigs.k8s.io/karpenter/pkg/scheduling/dynamicresources"
	"sigs.k8s.io/karpenter/pkg/utils/daemonset"
	nodeutils "sigs.k8s.io/karpenter/pkg/utils/node"
	nodepoolutils "sigs.k8s.io/karpenter/pkg/utils/nodepool"
	"sigs.k8s.io/karpenter/pkg/utils/pretty"
)

// LaunchOptions are the set of options that can be used to trigger certain
// actions and configuration during scheduling
type LaunchOptions struct {
	RecordPodNomination bool
	Reason              string
}

// RecordPodNomination causes nominate pod events to be recorded against the node.
func RecordPodNomination(o *LaunchOptions) {
	o.RecordPodNomination = true
}

func WithReason(reason string) func(*LaunchOptions) {
	return func(o *LaunchOptions) { o.Reason = reason }
}

// Provisioner waits for enqueued pods, batches them, creates capacity and binds the pods to the capacity.
type Provisioner struct {
	cloudProvider              cloudprovider.CloudProvider
	kubeClient                 client.Client
	batcher                    *Batcher[types.UID]
	volumeTopology             *scheduler.VolumeTopology
	cluster                    *state.Cluster
	recorder                   events.Recorder
	cm                         *pretty.ChangeMonitor
	clock                      clock.Clock
	deviceAllocationController *deviceallocation.Controller
	virtualPodCache            *virtualpods.Cache
	predictionStore            *prediction.Store
}

func NewProvisioner(kubeClient client.Client, recorder events.Recorder,
	cloudProvider cloudprovider.CloudProvider, cluster *state.Cluster,
	clock clock.Clock, deviceAllocationController *deviceallocation.Controller, virtualPodCache *virtualpods.Cache,
	predictionStore *prediction.Store,
) *Provisioner {
	p := &Provisioner{
		batcher:                    NewBatcher[types.UID](clock),
		cloudProvider:              cloudProvider,
		kubeClient:                 kubeClient,
		volumeTopology:             scheduler.NewVolumeTopology(kubeClient),
		cluster:                    cluster,
		recorder:                   recorder,
		cm:                         pretty.NewChangeMonitor(),
		clock:                      clock,
		deviceAllocationController: deviceAllocationController,
		virtualPodCache:            virtualPodCache,
		predictionStore:            predictionStore,
	}
	return p
}

func (p *Provisioner) PredictionStoreHydrated(ctx context.Context) bool {
	return p.predictionStore.Hydrated(ctx)
}

func (p *Provisioner) Trigger(uid types.UID) {
	p.batcher.Trigger(uid)
}

// TriggerReconcile wakes the provisioner without associating the trigger with a
// specific object.
func (p *Provisioner) TriggerReconcile() {
	p.batcher.TriggerNow()
}

// CloudProvider is the cloud provider the provisioner resolves instance types from.
func (p *Provisioner) CloudProvider() cloudprovider.CloudProvider {
	return p.cloudProvider
}

func (p *Provisioner) Name() string {
	return "provisioner"
}

func (p *Provisioner) Register(_ context.Context, m manager.Manager) error {
	return controllerruntime.NewControllerManagedBy(m).
		Named(p.Name()).
		WatchesRawSource(singleton.Source()).
		Complete(singleton.AsReconciler(p))
}

func (p *Provisioner) Reconcile(ctx context.Context) (result reconciler.Result, err error) {
	ctx = injection.WithControllerName(ctx, p.Name())

	// Batch pods
	if triggered := p.batcher.Wait(ctx); !triggered {
		return reconciler.Result{RequeueAfter: singleton.RequeueImmediately}, nil
	}
	// We need to ensure that our internal cluster state mechanism is synced before we proceed
	// with making any scheduling decision off of our state nodes. Otherwise, we have the potential to make
	// a scheduling decision based on a smaller subset of nodes in our cluster state than actually exist.
	if !p.cluster.Synced(ctx) {
		return reconciler.Result{RequeueAfter: singleton.RequeueImmediately}, nil
	}
	if options.FromContext(ctx).FeatureGates.PredictionEnabled && !p.predictionStore.Hydrated(ctx) {
		return reconciler.Result{RequeueAfter: singleton.RequeueImmediately}, nil
	}

	// Schedule pods to potential nodes, exit if nothing to do
	results, err := p.Schedule(ctx)
	if err != nil {
		return reconciler.Result{}, err
	}
	// Update CapacityBuffer state. Two things happen here:
	// 1. Patch the Provisioning condition on each buffer (FitsExistingCapacity vs RequiresNewCapacity).
	// 2. Update cluster.bufferPodCounts so the emptiness disruption path knows
	//    which nodes host buffer capacity and should not be deleted as "empty".
	//    Consolidation does NOT use this — it naturally accounts for buffer pods
	//    because GetPendingPods injects them into the simulation's pending set.
	if options.FromContext(ctx).FeatureGates.CapacityBuffer {
		if err := p.updateBufferProvisioningStatus(ctx, results); err != nil {
			log.FromContext(ctx).Error(err, "updating CapacityBuffer provisioning status")
		}
		p.cluster.UpdateBufferPodCounts(bufferPodCountsFromResults(results))
	}
	if len(results.NewNodeClaims) == 0 {
		return reconciler.Result{RequeueAfter: singleton.RequeueImmediately}, nil
	}
	if _, err = p.CreateNodeClaims(ctx, results.NewNodeClaims, WithReason(metrics.ProvisionedReason), RecordPodNomination); err != nil {
		return reconciler.Result{}, err
	}
	return reconciler.Result{RequeueAfter: singleton.RequeueImmediately}, nil
}

// CreateNodeClaims launches nodes passed into the function in parallel. It returns a slice of the successfully created node
// names as well as a multierr of any errors that occurred while launching nodes
func (p *Provisioner) CreateNodeClaims(ctx context.Context, nodeClaims []*scheduler.NodeClaim, opts ...option.Function[LaunchOptions]) ([]string, error) {
	// Create capacity and bind pods
	errs := make([]error, len(nodeClaims))
	nodeClaimNames := make([]string, len(nodeClaims))
	workqueue.ParallelizeUntil(ctx, len(nodeClaims), len(nodeClaims), func(i int) {
		// create a new context to avoid a data race on the ctx variable
		if name, err := p.Create(ctx, nodeClaims[i], opts...); err != nil {
			errs[i] = fmt.Errorf("creating node claim, %w", err)
		} else {
			nodeClaimNames[i] = name
		}

		// Regardless of if we successfully created the NodeClaim or not, we should release the reservation. If the NodeClaim
		// was successfully created, we've updated the active node count in Create already. If we failed, we should release
		// the reservation and allow the provisioner to create new NodeClaims in a subsequent attempt.
		// NOTE: Only applies to static NodePools since node limits are not supported for dynamic NodePools
		if nodeClaims[i].IsStaticNodeClaim {
			p.cluster.NodePoolState.ReleaseNodeCount(nodeClaims[i].NodePoolName, 1)
		}
	})
	return nodeClaimNames, multierr.Combine(errs...)
}

func (p *Provisioner) GetPendingPods(ctx context.Context) ([]*corev1.Pod, error) {
	// filter for provisionable pods first, so we don't check for validity/PVCs on pods we won't provision anyway
	// (e.g. those owned by daemonsets)
	pods, err := nodeutils.GetProvisionablePods(ctx, p.kubeClient)
	if err != nil {
		return nil, fmt.Errorf("listing pods, %w", err)
	}
	rejectedPods, pods := lo.FilterReject(pods, func(po *corev1.Pod, _ int) bool {
		if err := p.Validate(ctx, po); err != nil {
			// Mark in memory that this pod is unschedulable
			p.cluster.MarkPodSchedulingDecisions(ctx, map[*corev1.Pod]error{po: fmt.Errorf("ignoring pod, %w", err)}, nil, nil)
			log.FromContext(ctx).WithValues("Pod", klog.KObj(po)).V(1).Info("ignoring pod", "error", err)
			// Don't create pod events for pods that are specifically avoiding scheduling to Karpenter-managed capacity
			if !errors.Is(err, KarpenterManagedLabelDoesNotExistError) {
				p.recorder.Publish(scheduler.PodFailedToScheduleEvent(po, err))
			}
			return true
		}
		return false
	})
	scheduler.IgnoredPodCount.Set(float64(len(rejectedPods)), nil)
	p.consolidationWarnings(ctx, pods)
	// Inject CapacityBuffer virtual pods AFTER the Validate filter so we don't
	// run PVC topology checks on synthetic pods or pollute cluster state with
	// their "decisions". Gated by the feature flag.
	if options.FromContext(ctx).FeatureGates.CapacityBuffer {
		pods = append(pods, p.virtualPodCache.GetAll(ctx)...)
	}
	return pods, nil
}

// consolidationWarnings potentially writes logs warning about possible unexpected interactions
// between scheduling constraints and consolidation
func (p *Provisioner) consolidationWarnings(ctx context.Context, pods []*corev1.Pod) {
	// We have pending pods that have preferred anti-affinity or topology spread constraints.  These can interact
	// unexpectedly with consolidation, so we warn once per hour when we see these pods.
	antiAffinityPods := lo.FilterMap(pods, func(po *corev1.Pod, _ int) (client.ObjectKey, bool) {
		if po.Spec.Affinity != nil && po.Spec.Affinity.PodAntiAffinity != nil {
			if len(po.Spec.Affinity.PodAntiAffinity.PreferredDuringSchedulingIgnoredDuringExecution) != 0 && options.FromContext(ctx).PreferencePolicy != options.PreferencePolicyIgnore {
				if p.cm.HasChanged(string(po.UID), "pod-antiaffinity") {
					return client.ObjectKeyFromObject(po), true
				}
			}
		}
		return client.ObjectKey{}, false
	})
	topologySpreadPods := lo.FilterMap(pods, func(po *corev1.Pod, _ int) (client.ObjectKey, bool) {
		for _, tsc := range po.Spec.TopologySpreadConstraints {
			if tsc.WhenUnsatisfiable == corev1.ScheduleAnyway && options.FromContext(ctx).PreferencePolicy != options.PreferencePolicyIgnore {
				if p.cm.HasChanged(string(po.UID), "pod-topology-spread") {
					return client.ObjectKeyFromObject(po), true
				}
			}
		}
		return client.ObjectKey{}, false
	})
	// We reduce the amount of logging that we do per-pod by grouping log lines like this together
	if len(antiAffinityPods) > 0 {
		log.FromContext(ctx).WithValues("pods", pretty.Slice(antiAffinityPods, 10)).Info("pod(s) have a preferred Anti-Affinity which can prevent consolidation")
	}
	if len(topologySpreadPods) > 0 {
		log.FromContext(ctx).WithValues("pods", pretty.Slice(topologySpreadPods, 10)).Info("pod(s) have a preferred TopologySpreadConstraint which can prevent consolidation")
	}
}

var ErrNodePoolsNotFound = errors.New("no nodepools found")

func (p *Provisioner) NewScheduler(
	ctx context.Context,
	pods []*corev1.Pod,
	stateNodes []*state.StateNode,
	deletingPodUIDs sets.Set[types.UID],
	opts ...scheduler.Options,
) (*scheduler.Scheduler, error) {
	nodePools, err := nodepoolutils.ListManaged(ctx, p.kubeClient, p.cloudProvider)
	if err != nil {
		return nil, fmt.Errorf("listing nodepools, %w", err)
	}
	nodePools = lo.Filter(nodePools, func(np *v1.NodePool, _ int) bool {
		if nodepoolutils.IsStatic(np) {
			return false
		}
		if !np.StatusConditions().IsTrue(status.ConditionReady) {
			log.FromContext(ctx).WithValues("NodePool", klog.KObj(np)).Error(err, "ignoring nodepool, not ready")
			return false
		}
		return np.DeletionTimestamp.IsZero()
	})
	if len(nodePools) == 0 {
		return nil, ErrNodePoolsNotFound
	}

	// nodeTemplates generated from NodePools are ordered by weight
	// since they are stored within a slice and scheduling
	// will always attempt to schedule on the first nodeTemplate
	nodepoolutils.OrderByWeight(nodePools)

	instanceTypes := map[string][]*cloudprovider.InstanceType{}
	for _, np := range nodePools {
		its, err := p.cloudProvider.GetInstanceTypes(ctx, np)
		if err != nil {
			if cloudprovider.IsUnevaluatedNodePoolError(err) {
				log.FromContext(ctx).WithValues("NodePool", klog.KObj(np)).V(1).Info("skipping, awaiting nodeoverlay evaluation")
				continue
			}
			if errors.Is(err, context.DeadlineExceeded) {
				return nil, fmt.Errorf("getting instance types, %w", err)
			}
			log.FromContext(ctx).WithValues("NodePool", klog.KObj(np)).Error(err, "skipping, unable to resolve instance types")
			continue
		}
		if len(its) == 0 {
			log.FromContext(ctx).WithValues("NodePool", klog.KObj(np)).Info("skipping, no resolved instance types found")
			continue
		}
		instanceTypes[np.Name] = its
	}

	// Get volume topology requirements WITHOUT modifying pods.
	// Volume requirements are passed separately and added to nodeRequirements only.
	// Pods that fail volume topology lookup are excluded from scheduling.
	pods, volumeReqs, err := p.getVolumeTopologyRequirements(ctx, pods)
	if err != nil {
		return nil, fmt.Errorf("getting volume topology requirements, %w", err)
	}

	// Inject cluster-level default topology spread constraints (from --scheduler-config) into the scheduling-time pod
	// copies for any pod that declares none of its own, mirroring kube-scheduler's PodTopologySpread plugin. This is
	// done here, once at ingestion (before the first topology.Update), so all downstream machinery - TopologyGroup
	// synthesis, ScheduleAnyway relaxation, and consolidation - flows through the existing per-pod path with no new
	// logic. The injected constraints exist only on these scheduling-time copies and are never written back to the API
	// server.
	scheduler.NewDefaultTopologySpreadInjector(p.kubeClient).Inject(ctx, pods)

	// Calculate cluster topology, if a context error occurs, it is wrapped and returned
	stopTopologyTimer := metrics.Measure(scheduler.TopologyBuildDurationSeconds, map[string]string{scheduler.ControllerLabel: injection.GetControllerName(ctx)})
	topology, err := scheduler.NewTopology(ctx, p.kubeClient, p.cluster, stateNodes, nodePools, instanceTypes, pods, opts...)
	stopTopologyTimer()
	if err != nil {
		return nil, fmt.Errorf("tracking topology counts, %w", err)
	}
	daemonSetPods, err := p.getDaemonSetPods(ctx)
	if err != nil {
		return nil, fmt.Errorf("getting daemon pods, %w", err)
	}

	// Build the DRA device allocator for this scheduling loop. Slice/device gathering happens here (rather than in the
	// scheduler) so the same filtering can be reused by other schedulers, e.g. disruption. When DRA support is disabled,
	// the allocator is left nil and the scheduler short-circuits DRA pods.
	var allocator *dynamicresources.Allocator
	if !options.FromContext(ctx).IgnoreDRARequests {
		inClusterSlices, err := p.gatherResourceSlices(ctx, stateNodes)
		if err != nil {
			return nil, fmt.Errorf("gathering resourceslices, %w", err)
		}
		allocatedDevices, err := p.gatherAllocatedDevices(ctx, deletingPodUIDs)
		if err != nil {
			return nil, fmt.Errorf("gathering allocated devices, %w", err)
		}
		allocator = dynamicresources.NewAllocator(inClusterSlices, allocatedDevices, dynamicresources.BuildAttributeBindings(instanceTypes), p.kubeClient, deletingPodUIDs)
	}

	predictionStore := lo.Ternary(options.FromContext(ctx).FeatureGates.PredictionEnabled, p.predictionStore, nil)
	// Pass volumeReqs to scheduler - added to nodeRequirements for NodeClaim zone selection
	return scheduler.NewScheduler(ctx, p.kubeClient, nodePools, p.cluster, stateNodes, topology, instanceTypes, daemonSetPods, p.recorder, p.clock, volumeReqs, allocator, deletingPodUIDs, predictionStore, opts...), nil
}

func (p *Provisioner) Schedule(ctx context.Context) (scheduler.Results, error) {
	defer metrics.Measure(scheduler.DurationSeconds, map[string]string{scheduler.ControllerLabel: injection.GetControllerName(ctx)})()
	start := time.Now()

	// We collect the nodes with their used capacities before we get the list of pending pods. This ensures that
	// the node capacities we schedule against are always >= what the actual capacity is at any given instance. This
	// prevents over-provisioning at the cost of potentially under-provisioning which will self-heal during the next
	// scheduling loop when we launch a new node.  When this order is reversed, our node capacity may be reduced by pods
	// that have bound which we then provision new un-needed capacity for.
	// -------
	// We don't consider the nodes that are MarkedForDeletion since this capacity shouldn't be considered
	// as persistent capacity for the cluster (since it will soon be removed). Additionally, we are scheduling for
	// the pods that are on these nodes so the MarkedForDeletion node capacity can't be considered.
	nodes := p.cluster.DeepCopyNodes()

	// Get pods, exit if nothing to do
	pendingPods, err := p.GetPendingPods(ctx)
	if err != nil {
		return scheduler.Results{}, err
	}
	pendingPods = p.filterClaimedPods(ctx, pendingPods)

	// Get pods from nodes that are preparing for deletion
	// We do this after getting the pending pods so that we undershoot if pods are
	// actively migrating from a node that is being deleted
	// NOTE: The assumption is that these nodes are cordoned and no additional pods will schedule to them
	deletingNodePods, err := nodes.Deleting().CurrentlyReschedulablePods(ctx, p.kubeClient, p.clock, p.recorder)
	if err != nil {
		return scheduler.Results{}, err
	}

	pods := append(pendingPods, deletingNodePods...)
	// nothing to schedule, so just return success
	if len(pods) == 0 {
		return scheduler.Results{}, nil
	}
	deletingPodUIDs := sets.New(lo.Map(deletingNodePods, func(p *corev1.Pod, _ int) types.UID { return p.UID })...)
	log.FromContext(ctx).V(1).WithValues("pending-pods", len(pendingPods), "deleting-pods", len(deletingNodePods)).Info("computing scheduling decision for provisionable pod(s)")

	opts := []scheduler.Options{
		scheduler.DisableReservedCapacityFallback,
		scheduler.NumConcurrentReconciles(int(math.Ceil(float64(options.FromContext(ctx).CPURequests) / 1000.0))),
		scheduler.MinValuesPolicy(options.FromContext(ctx).MinValuesPolicy),
	}
	if options.FromContext(ctx).PreferencePolicy == options.PreferencePolicyIgnore {
		opts = append(opts, scheduler.IgnorePreferences)
	}
	s, err := p.NewScheduler(
		ctx,
		pods,
		nodes.Active(),
		deletingPodUIDs,
		opts...,
	)
	if err != nil {
		if errors.Is(err, ErrNodePoolsNotFound) {
			log.FromContext(ctx).Info("no dynamic nodepools found")
			p.cluster.MarkPodSchedulingDecisions(ctx, lo.SliceToMap(pods, func(p *corev1.Pod) (*corev1.Pod, error) {
				return p, fmt.Errorf("no dynamic nodepools found")
			}), nil, nil)
			return scheduler.Results{}, nil
		}
		return scheduler.Results{}, fmt.Errorf("creating scheduler, %w", err)
	}

	// Timeout the Solve() method after 1m to ensure that we move faster through provisioning
	timeoutCtx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()

	results, err := s.Solve(timeoutCtx, pods)
	// context errors are ignored because we want to finish provisioning for what has already been scheduled
	if err != nil && !errors.Is(err, context.DeadlineExceeded) {
		return scheduler.Results{}, err
	}
	results = results.TruncateInstanceTypes(ctx, scheduler.MaxInstanceTypes)
	reservedOfferingErrors := results.ReservedOfferingErrors()
	if len(reservedOfferingErrors) != 0 {
		log.FromContext(ctx).V(1).WithValues(
			"Pods", pretty.Slice(lo.Map(lo.Keys(reservedOfferingErrors), func(p *corev1.Pod, _ int) string {
				return klog.KRef(p.Namespace, p.Name).String()
			}), 5),
		).Info("deferring scheduling decision for provisionable pod(s) to future simulation due to limited reserved offering capacity")
	}
	scheduler.UnschedulablePodsCount.Set(
		// A reserved offering error doesn't indicate a pod is unschedulable, just that the scheduling decision was deferred.
		float64(len(results.PodErrors)-len(reservedOfferingErrors)),
		map[string]string{
			scheduler.ControllerLabel: injection.GetControllerName(ctx),
		},
	)
	if len(results.NewNodeClaims) > 0 {
		log.FromContext(ctx).WithValues(
			"Pods", pretty.Slice(lo.Map(pods, func(p *corev1.Pod, _ int) string {
				return klog.KObj(p).String()
			}), 5),
			"duration", time.Since(start),
		).Info("found provisionable pod(s)")
	}
	// Mark in memory when these pods were marked as schedulable or when we made a decision on the pods.
	// Virtual buffer pods are excluded — they never exist in etcd, so their entries would never be
	// cleaned up and would leak memory when buffers are deleted or scaled down.
	p.cluster.MarkPodSchedulingDecisions(ctx,
		filterVirtualPodErrors(results.PodErrors),
		filterVirtualPodMapping(results.NodePoolToPodMapping()),
		// Only passing existing nodes here and not new nodeClaims because
		// these nodeClaims don't have a name until they are created
		filterVirtualPodMapping(results.ExistingNodeToPodMapping()))
	results.Record(ctx, p.recorder, p.cluster)
	return results, nil
}

func (p *Provisioner) Create(ctx context.Context, n *scheduler.NodeClaim, opts ...option.Function[LaunchOptions]) (string, error) {
	ctx = log.IntoContext(ctx, log.FromContext(ctx).WithValues("NodePool", klog.KRef("", n.NodePoolName)))
	options := option.Resolve(opts...)
	latest := &v1.NodePool{}
	if err := p.kubeClient.Get(ctx, types.NamespacedName{Name: n.NodePoolName}, latest); err != nil {
		return "", fmt.Errorf("getting current resource usage, %w", err)
	}
	if err := latest.Spec.Limits.ExceededBy(p.cluster.NodePoolResourcesFor(n.NodePoolName)); err != nil {
		return "", err
	}
	nodeClaim := n.ToNodeClaim()

	if err := p.kubeClient.Create(ctx, nodeClaim); err != nil {
		return "", err
	}

	// Update pod to nodeClaim mapping for newly created nodeClaims. We do
	// this here because nodeClaim does not have a name until it is created.
	p.cluster.UpdatePodToNodeClaimMapping(map[string][]*corev1.Pod{nodeClaim.Name: n.Pods})

	instanceTypeRequirement, _ := lo.Find(nodeClaim.Spec.Requirements, func(req v1.NodeSelectorRequirementWithMinValues) bool {
		return req.Key == corev1.LabelInstanceTypeStable
	})

	log.FromContext(ctx).WithValues("NodeClaim", klog.KObj(nodeClaim), "requests", nodeClaim.Spec.Resources.Requests, "instance-types", instanceTypeList(instanceTypeRequirement.Values)).
		Info("created nodeclaim")

	if val, ok := nodeClaim.Annotations[v1.NodeClaimMinValuesRelaxedAnnotationKey]; ok {
		metrics.NodeClaimsCreatedTotal.Inc(map[string]string{
			metrics.ReasonLabel:           options.Reason,
			metrics.NodePoolLabel:         nodeClaim.Labels[v1.NodePoolLabelKey],
			metrics.MinValuesRelaxedLabel: val,
		})
	} else {
		// If annotation is missing for any reason, assume that min values wasn't relaxed.
		metrics.NodeClaimsCreatedTotal.Inc(map[string]string{
			metrics.ReasonLabel:           options.Reason,
			metrics.NodePoolLabel:         nodeClaim.Labels[v1.NodePoolLabelKey],
			metrics.MinValuesRelaxedLabel: "false",
		})
	}
	// Update the nodeclaim manually in state to avoid eventual consistency delay races with our watcher.
	// This is essential to avoiding races where disruption can create a replacement node, then immediately
	// requeue. This can race with controller-runtime's internal cache as it watches events on the cluster
	// to then trigger cluster state updates. Triggering it manually ensures that Karpenter waits for the
	// internal cache to sync before moving onto another disruption loop.
	p.cluster.UpdateNodeClaim(nodeClaim)
	if option.Resolve(opts...).RecordPodNomination {
		for _, pod := range n.Pods {
			p.recorder.Publish(scheduler.NominatePodEvent(pod, nil, nodeClaim))
		}
	}
	return nodeClaim.Name, nil
}

func instanceTypeList(names []string) string {
	var itSb strings.Builder
	for i, name := range names {
		// print the first 5 instance types only (indices 0-4)
		if i > 4 {
			lo.Must(fmt.Fprintf(&itSb, " and %d other(s)", len(names)-i))
			break
		} else if i > 0 {
			lo.Must(fmt.Fprint(&itSb, ", "))
		}
		lo.Must(fmt.Fprint(&itSb, name))
	}
	return itSb.String()
}

func (p *Provisioner) getDaemonSetPods(ctx context.Context) ([]*corev1.Pod, error) {
	daemonSetList := &appsv1.DaemonSetList{}
	if err := p.kubeClient.List(ctx, daemonSetList); err != nil {
		return nil, fmt.Errorf("listing daemonsets, %w", err)
	}

	return lo.Map(daemonSetList.Items, func(d appsv1.DaemonSet, _ int) *corev1.Pod {
		pod := p.cluster.GetDaemonSetPod(&d)
		if pod == nil {
			pod = daemonset.PodForDaemonSet(&d)
		}
		// Replacing retrieved pod affinity with daemonset pod template required node affinity since this is overridden
		// by the daemonset controller during pod creation
		// https://github.com/kubernetes/kubernetes/blob/c5cf0ac1889f55ab51749798bec684aed876709d/pkg/controller/daemon/util/daemonset_util.go#L176
		if d.Spec.Template.Spec.Affinity != nil && d.Spec.Template.Spec.Affinity.NodeAffinity != nil && d.Spec.Template.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution != nil {
			if pod.Spec.Affinity == nil {
				pod.Spec.Affinity = &corev1.Affinity{}
			}
			if pod.Spec.Affinity.NodeAffinity == nil {
				pod.Spec.Affinity.NodeAffinity = &corev1.NodeAffinity{}
			}
			pod.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution = d.Spec.Template.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution
		}
		return pod
	}), nil
}

func (p *Provisioner) Validate(ctx context.Context, pod *corev1.Pod) error {
	return multierr.Combine(
		validateKarpenterManagedLabelCanExist(pod),
		validateNodeSelector(ctx, pod),
		validateAffinity(ctx, pod),
		p.volumeTopology.ValidatePersistentVolumeClaims(ctx, pod),
	)
}

var KarpenterManagedLabelDoesNotExistError = serrors.Wrap(fmt.Errorf("configured to not run on a Karpenter provisioned node"), "requirement", fmt.Sprintf("%s %s", v1.NodePoolLabelKey, corev1.NodeSelectorOpDoesNotExist))

// validateKarpenterManagedLabelCanExist provides a more clear error message in the event of scheduling a pod that specifically doesn't
// want to run on a Karpenter node (e.g. a Karpenter controller replica).
func validateKarpenterManagedLabelCanExist(p *corev1.Pod) error {
	for _, req := range scheduling.NewPodRequirements(p) {
		if req.Key == v1.NodePoolLabelKey && req.Operator() == corev1.NodeSelectorOpDoesNotExist {
			return KarpenterManagedLabelDoesNotExistError
		}
	}
	return nil
}

// getVolumeTopologyRequirements collects volume topology requirements for each pod
// WITHOUT modifying the pods. These requirements will be added to nodeRequirements
// (for NodeClaim zone selection) but NOT to pod affinities (for correct TSC counting).
func (p *Provisioner) getVolumeTopologyRequirements(ctx context.Context, pods []*corev1.Pod) ([]*corev1.Pod, map[types.UID][]scheduling.Requirements, error) {
	var schedulablePods []*corev1.Pod
	volumeReqs := make(map[types.UID][]scheduling.Requirements)
	for _, pod := range pods {
		reqs, err := p.volumeTopology.GetRequirements(ctx, pod)
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				return nil, nil, err
			}
			log.FromContext(ctx).WithValues("Pod", klog.KObj(pod)).Error(err, "failed getting volume topology requirements")
			continue
		}
		if len(reqs) > 0 {
			volumeReqs[pod.UID] = reqs
		}
		schedulablePods = append(schedulablePods, pod)
	}
	return schedulablePods, volumeReqs, nil
}

func validateNodeSelector(ctx context.Context, p *corev1.Pod) (errs error) {
	terms := lo.MapToSlice(p.Spec.NodeSelector, func(k string, v string) corev1.NodeSelectorTerm {
		return corev1.NodeSelectorTerm{
			MatchExpressions: []corev1.NodeSelectorRequirement{
				{
					Key:      k,
					Operator: corev1.NodeSelectorOpIn,
					Values:   []string{v},
				},
			},
		}
	})
	for _, term := range terms {
		errs = multierr.Append(errs, validateNodeSelectorTerm(ctx, term))
	}
	return errs
}

func validateAffinity(ctx context.Context, p *corev1.Pod) (errs error) {
	if p.Spec.Affinity == nil {
		return nil
	}
	if p.Spec.Affinity.NodeAffinity != nil {
		if p.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution != nil {
			for _, term := range p.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms {
				errs = multierr.Append(errs, validateNodeSelectorTerm(ctx, term))
			}
		}
	}
	return errs
}

func validateNodeSelectorTerm(ctx context.Context, term corev1.NodeSelectorTerm) (errs error) {
	if term.MatchFields != nil {
		errs = multierr.Append(errs, fmt.Errorf("node selector term with matchFields is not supported"))
	}
	if term.MatchExpressions != nil {
		for _, requirement := range term.MatchExpressions {
			errs = multierr.Append(errs, v1.ValidateRequirement(ctx,
				v1.NodeSelectorRequirementWithMinValues{
					Key:      requirement.Key,
					Operator: requirement.Operator,
					Values:   requirement.Values,
				}))
		}
	}
	return errs
}

// filterClaimedPods drops pending pods whose in-flight NodeClaim is still live and healthy.
// The provisioner already provisioned capacity for them; without this guard the next reconciliation
// loop re-simulates the still-pending pods and creates duplicate NodeClaims before the first node registers/binds.
func (p *Provisioner) filterClaimedPods(ctx context.Context, pods []*corev1.Pod) []*corev1.Pod {
	unclaimed := make([]*corev1.Pod, 0, len(pods))
	claimed := 0
	for _, po := range pods {
		if p.isPodClaimedByInFlightNodeClaim(ctx, po) {
			claimed++
		} else {
			unclaimed = append(unclaimed, po)
		}
	}
	if claimed > 0 {
		log.FromContext(ctx).V(1).WithValues("count", claimed).Info("skipping pending pod(s) already claimed by in-flight nodeclaim(s)")
	}
	return unclaimed
}

// isPodClaimedByInFlightNodeClaim returns true while the pod has a mapping to a live in-flight
// NodeClaim that is still healthy. The release conditions mirror the nodeclaim liveness controller's
// deletion bounds (LaunchTimeout, RegistrationTimeout) plus the API-level deletion signals and
// cluster-state mark used by disruption. Once the NodeClaim is Initialized, the node's real
// capacity is modeled in cluster state and simulation is accurate again, so the pod is released
// and the scheduler decides whether a corrective NodeClaim is needed.
// Fail-open on API errors and on a missing mapping, preferring to re-simulate rather than starve a pod.
func (p *Provisioner) isPodClaimedByInFlightNodeClaim(ctx context.Context, pod *corev1.Pod) bool {
	podKey := client.ObjectKeyFromObject(pod)
	nodeClaimName := p.cluster.PodNodeClaimMapping(podKey)
	if nodeClaimName == "" {
		return false
	}

	nodeClaim := &v1.NodeClaim{}
	if err := p.kubeClient.Get(ctx, types.NamespacedName{Name: nodeClaimName}, nodeClaim); err != nil {
		if kerrors.IsNotFound(err) {
			// The API object is gone. Drop only the mapping; keep the pod's metric state intact so
			// scheduling-latency observations for this still-pending pod aren't reset.
			p.cluster.DeletePodNodeClaimMapping(podKey)
		}
		return false
	}

	// API-level signals that the NodeClaim is going away.
	if !nodeClaim.DeletionTimestamp.IsZero() {
		return false
	}
	if nodeClaim.StatusConditions().Get(v1.ConditionTypeInstanceTerminating).IsTrue() {
		return false
	}

	// Cluster-state signal: the backing node is marked for deletion by disruption/termination.
	// This covers test helpers that simulate node deletion at the state level only, and
	// API-cache lag between a nodeClaim deletion and informer visibility.
	if p.cluster.NodeClaimMarkedForDeletion(nodeClaimName) {
		return false
	}

	// Launch failure: the nodeClaim can't launch and has been stuck beyond the liveness controller's
	// own launch-timeout bound — release the pod without waiting for the controller to actually delete the object.
	if p.nodeClaimLaunchFailed(nodeClaim) {
		return false
	}

	// Never registered: bound by the registration timeout the liveness controller uses.
	if p.nodeClaimRegistrationExpired(nodeClaim) {
		return false
	}

	// Once initialized the node is real, the simulation is accurate, and the pod should bind
	// within seconds — release so a truly-misfit pod can get a corrective NodeClaim instead of waiting indefinitely.
	if nodeClaim.StatusConditions().Get(v1.ConditionTypeInitialized).IsTrue() {
		return false
	}

	return true
}

// nodeClaimLaunchFailed reports whether the NodeClaim can't launch and has been stuck beyond the
// liveness controller's launch-timeout bound, without waiting for the controller to delete the object.
func (p *Provisioner) nodeClaimLaunchFailed(nodeClaim *v1.NodeClaim) bool {
	launched := nodeClaim.StatusConditions().Get(v1.ConditionTypeLaunched)
	return launched != nil && !launched.IsTrue() &&
		p.clock.Since(launched.LastTransitionTime.Time) > nodeclaimlifecycle.LaunchTimeout
}

// nodeClaimRegistrationExpired reports whether the NodeClaim never registered before the
// registration timeout the liveness controller uses.
func (p *Provisioner) nodeClaimRegistrationExpired(nodeClaim *v1.NodeClaim) bool {
	return !nodeClaim.StatusConditions().Get(v1.ConditionTypeRegistered).IsTrue() &&
		p.clock.Since(nodeClaim.CreationTimestamp.Time) > nodeclaimlifecycle.RegistrationTimeout
}
