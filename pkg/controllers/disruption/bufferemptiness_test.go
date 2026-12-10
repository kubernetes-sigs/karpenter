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

package disruption_test

import (
	"context"
	"fmt"
	"slices"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	v1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/controllers/disruption"
	"sigs.k8s.io/karpenter/pkg/controllers/state"
	"sigs.k8s.io/karpenter/pkg/metrics"
	"sigs.k8s.io/karpenter/pkg/test"
	. "sigs.k8s.io/karpenter/pkg/test/expectations"
)

var _ = Describe("BufferEmptiness", func() {
	var nodePool *v1.NodePool
	var bufferCtx context.Context
	var large, small *cloudprovider.InstanceType
	var largeNodeClaim, smallNodeClaim *v1.NodeClaim
	var largeNode, smallNode *corev1.Node
	var controller *disruption.Controller
	// duringValidation runs before the real validator checks the command
	var duringValidation func()

	BeforeEach(func() {
		nodePool = test.NodePool(v1.NodePool{Spec: v1.NodePoolSpec{Disruption: v1.Disruption{
			ConsolidateAfter:    v1.MustParseNillableDuration("0s"),
			ConsolidationPolicy: v1.ConsolidationPolicyWhenEmptyOrUnderutilized,
			Budgets:             []v1.Budget{{Nodes: "100%"}},
		}}})
		bufferCtx = capacityBufferContext()
		large, small = onDemandInstanceType("large", "8", 0.318), onDemandInstanceType("small", "4", 0.179)
		cloudProvider.InstanceTypes = []*cloudprovider.InstanceType{large, small}
		largeNodeClaim, largeNode = consolidatableNodeClaimAndNode(nodePool, large)
		smallNodeClaim, smallNode = consolidatableNodeClaimAndNode(nodePool, small)
		duringValidation = func() {}
		c := disruption.MakeConsolidation(env.Clock, cluster, env.Client, prov, cloudProvider, recorder, queue)
		validator := validateWithoutWait{before: func() { duringValidation() }, validator: disruption.NewBufferEmptinessValidator(c)}
		controller = disruption.NewController(bufferCtx, env.Clock, env.Client, prov, cloudProvider, recorder, cluster, queue, clusterCost, disruption.WithMethods(
			disruption.NewEmptiness(c, disruption.WithValidator(NopValidator{})),
			disruption.NewBufferEmptiness(c, disruption.WithValidator(validator)),
		))
	})
	// applySplitBuffer applies a buffer of four 1800m pods that the large node can hold on its own, split
	// across the large and small nodes the way the provisioner can leave it.
	applySplitBuffer := func(objects ...client.Object) {
		GinkgoHelper()
		objects = append(capacityBuffer("buffer", "1800m", 4), append(objects, nodePool, largeNodeClaim, largeNode, smallNodeClaim, smallNode)...)
		ExpectApplied(bufferCtx, env.Client, objects...)
		ExpectMakeNodesAndNodeClaimsInitializedAndStateUpdated(bufferCtx, env.Client, env.Clock, nodeStateController, nodeClaimStateController, []*corev1.Node{largeNode, smallNode}, []*v1.NodeClaim{largeNodeClaim, smallNodeClaim})
		cluster.UpdateBufferPodCounts(map[string]int{largeNode.Spec.ProviderID: 2, smallNode.Spec.ProviderID: 2})
	}
	// bufferEmptinessOnly returns a disruption controller that runs only BufferEmptiness
	bufferEmptinessOnly := func() *disruption.Controller {
		return disruption.NewController(bufferCtx, env.Clock, env.Client, prov, cloudProvider, recorder, cluster, queue, clusterCost,
			disruption.WithMethods(disruption.NewBufferEmptiness(disruption.MakeConsolidation(env.Clock, cluster, env.Client, prov, cloudProvider, recorder, queue), disruption.WithValidator(NopValidator{}))))
	}
	expectDeleted := func(nodes ...*corev1.Node) {
		GinkgoHelper()
		cmds := queue.GetCommands()
		Expect(cmds).To(HaveLen(1))
		Expect(cmds[0].Decision()).To(Equal(disruption.DeleteDecision))
		Expect(cmds[0].SourceNodeNames()).To(ConsistOf(lo.Map(nodes, func(n *corev1.Node, _ int) string { return n.Name })))
	}

	It("should run after Drift, and only with the CapacityBuffer feature gate", func() {
		names := func(ctx context.Context) []string {
			return lo.Map(disruption.NewMethods(ctx, env.Clock, cluster, env.Client, prov, cloudProvider, recorder, queue), func(m disruption.Method, _ int) string {
				return fmt.Sprintf("%T", m)
			})
		}
		Expect(names(ctx)).ToNot(ContainElement("*disruption.BufferEmptiness"))
		methods := names(bufferCtx)
		Expect(lo.IndexOf(methods, "*disruption.BufferEmptiness")).To(Equal(lo.IndexOf(methods, "*disruption.Drift") + 1))
	})
	It("should delete a node whose buffer pods fit on another node", func() {
		applySplitBuffer()

		ExpectSingletonReconciled(bufferCtx, controller)

		expectDeleted(smallNode)
		Expect(queue.GetCommands()[0].Method.Reason()).To(Equal(v1.DisruptionReasonEmpty))
	})
	It("should delete buffer nodes in WhenEmpty NodePools", func() {
		nodePool.Spec.Disruption.ConsolidationPolicy = v1.ConsolidationPolicyWhenEmpty
		applySplitBuffer()

		ExpectSingletonReconciled(bufferCtx, controller)

		expectDeleted(smallNode)
	})
	It("should not delete nodes whose buffer pods don't fit on other nodes", func() {
		medium := onDemandInstanceType("medium", "8", 0.318)
		cloudProvider.InstanceTypes = []*cloudprovider.InstanceType{medium}
		nodeClaim1, node1 := consolidatableNodeClaimAndNode(nodePool, medium)
		nodeClaim2, node2 := consolidatableNodeClaimAndNode(nodePool, medium)
		// Each node holds two of the four 3 CPU buffer pods
		applyBufferNodes(bufferCtx, append(capacityBuffer("buffer", "3", 4), nodePool, nodeClaim1, node1, nodeClaim2, node2), nil, []*corev1.Node{node1, node2}, []*v1.NodeClaim{nodeClaim1, nodeClaim2})
		cluster.UpdateBufferPodCounts(map[string]int{node1.Spec.ProviderID: 2, node2.Spec.ProviderID: 2})
		simulations := schedulingSimulations()

		ExpectSingletonReconciled(bufferCtx, controller)

		Expect(queue.GetCommands()).To(BeEmpty())
		Expect(recorder.DetectedEvent(fmt.Sprintf("Node %q has buffer pods that don't fit on other nodes", node1.Name))).To(BeTrue())
		Expect(recorder.DetectedEvent(fmt.Sprintf("Node %q has buffer pods that don't fit on other nodes", node2.Name))).To(BeTrue())
		// Emptiness skips the nodes without an event of its own, so this is the only explanation
		Expect(recorder.DetectedEvent(fmt.Sprintf("Node %q has buffer pods", node1.Name))).To(BeFalse())
		// The baseline, then one simulation per node
		Expect(schedulingSimulations() - simulations).To(BeEquivalentTo(3))
	})
	It("should not let a buffer that can't be scheduled block the deletion", func() {
		// No instance type fits the other buffer's pod
		applySplitBuffer(capacityBuffer("unschedulable", "100", 1)...)

		ExpectSingletonReconciled(bufferCtx, controller)

		expectDeleted(smallNode)
	})
	It("should keep the only buffer node when its buffer has nowhere else to go", func() {
		medium := onDemandInstanceType("medium", "8", 0.318)
		cloudProvider.InstanceTypes = []*cloudprovider.InstanceType{medium}
		nodeClaim, node := consolidatableNodeClaimAndNode(nodePool, medium)
		applyBufferNodes(bufferCtx, append(capacityBuffer("buffer", "3", 2), nodePool, nodeClaim, node), nil, []*corev1.Node{node}, []*v1.NodeClaim{nodeClaim})
		cluster.UpdateBufferPodCounts(map[string]int{node.Spec.ProviderID: 2})
		// Nothing can launch, so the simulation has no new node to put the buffer on
		medium.Offerings[0].Available = false

		ExpectSingletonReconciled(bufferCtx, controller)

		Expect(queue.GetCommands()).To(BeEmpty())
		Expect(recorder.DetectedEvent(fmt.Sprintf("Node %q has buffer pods that don't fit on other nodes", node.Name))).To(BeTrue())
	})
	It("should not let pending pods or other buffers that need a new node block the deletion", func() {
		// Both need a new xlarge node, since neither fits on an existing node
		cloudProvider.InstanceTypes = append(cloudProvider.InstanceTypes, onDemandInstanceType("xlarge", "16", 0.6))
		applySplitBuffer(append(capacityBuffer("other", "12", 1), test.UnschedulablePod(test.PodOptions{
			ResourceRequirements: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("12")}},
		}))...)

		ExpectSingletonReconciled(bufferCtx, controller)

		expectDeleted(smallNode)
		Expect(recorder.DetectedEvent(fmt.Sprintf("Node %q has buffer pods that don't fit on other nodes", smallNode.Name))).To(BeFalse())
	})
	It("should keep the node when its buffer only fits on an uninitialized node", func() {
		ExpectApplied(bufferCtx, env.Client, append(capacityBuffer("buffer", "1800m", 2), nodePool, largeNodeClaim, largeNode, smallNodeClaim, smallNode)...)
		// Cluster state knows the large node, but it hasn't initialized, like a node that is still launching
		ExpectReconcileSucceeded(bufferCtx, nodeStateController, client.ObjectKeyFromObject(largeNode))
		ExpectReconcileSucceeded(bufferCtx, nodeClaimStateController, client.ObjectKeyFromObject(largeNodeClaim))
		ExpectMakeNodesAndNodeClaimsInitializedAndStateUpdated(bufferCtx, env.Client, env.Clock, nodeStateController, nodeClaimStateController, []*corev1.Node{smallNode}, []*v1.NodeClaim{smallNodeClaim})
		cluster.UpdateBufferPodCounts(map[string]int{smallNode.Spec.ProviderID: 2})
		stateNode, ok := lo.Find(slices.Collect(cluster.Nodes()), func(n *state.StateNode) bool { return n.NodeClaim != nil && n.NodeClaim.Name == largeNodeClaim.Name })
		Expect(ok).To(BeTrue())
		Expect(stateNode.Initialized()).To(BeFalse())

		ExpectSingletonReconciled(bufferCtx, controller)

		Expect(queue.GetCommands()).To(BeEmpty())
	})
	It("should move buffer pods onto a node that is still within consolidateAfter", func() {
		nodePool.Spec.Disruption.ConsolidateAfter = v1.MustParseNillableDuration("5m")
		large = onDemandInstanceType("large", "16", 0.6)
		cloudProvider.InstanceTypes = []*cloudprovider.InstanceType{large, small}
		largeNodeClaim, largeNode = consolidatableNodeClaimAndNode(nodePool, large)
		// A pod just landed on the large node, so it is within consolidateAfter. The small node is past it.
		largeNodeClaim.Status.LastPodEventTime = metav1.NewTime(env.Clock.Now())
		smallNodeClaim.Status.LastPodEventTime = metav1.NewTime(env.Clock.Now().Add(-10 * time.Minute))
		pod := doNotDisruptPod("2")
		applySplitBuffer(pod)
		ExpectManualBinding(bufferCtx, env.Client, pod, largeNode)
		ExpectMakeNodesAndNodeClaimsInitializedAndStateUpdated(bufferCtx, env.Client, env.Clock, nodeStateController, nodeClaimStateController, []*corev1.Node{largeNode}, []*v1.NodeClaim{largeNodeClaim})

		ExpectSingletonReconciled(bufferCtx, controller)

		expectDeleted(smallNode)
	})
	It("should leave empty nodes without buffer pods to Emptiness", func() {
		nodeClaim1, node1 := consolidatableNodeClaimAndNode(nodePool, large)
		nodeClaim2, node2 := consolidatableNodeClaimAndNode(nodePool, large)
		applyBufferNodes(bufferCtx, append(capacityBuffer("buffer", "1", 4), nodePool, nodeClaim1, node1, nodeClaim2, node2), nil, []*corev1.Node{node1, node2}, []*v1.NodeClaim{nodeClaim1, nodeClaim2})
		// node2 could hold the buffer, but it is empty itself, so Emptiness deletes it first
		cluster.UpdateBufferPodCounts(map[string]int{node1.Spec.ProviderID: 4})

		ExpectSingletonReconciled(bufferCtx, controller)

		expectDeleted(node2)
		Expect(queue.GetCommands()[0].Method).To(BeAssignableToTypeOf(&disruption.Emptiness{}))
	})
	It("should only consider nodes that host buffer pods", func() {
		applySplitBuffer()
		// The small node no longer hosts buffer pods. Removing it would be free, but that is Emptiness's job.
		cluster.UpdateBufferPodCounts(map[string]int{largeNode.Spec.ProviderID: 2})
		simulations := schedulingSimulations()

		ExpectSingletonReconciled(bufferCtx, bufferEmptinessOnly())

		Expect(queue.GetCommands()).To(BeEmpty())
		// The baseline and the large node
		Expect(schedulingSimulations() - simulations).To(BeEquivalentTo(2))
	})
	It("should not build candidates when no node hosts buffer pods", func() {
		applySplitBuffer()
		cluster.UpdateBufferPodCounts(map[string]int{})
		evaluations := bufferEmptinessEvaluations()

		ExpectSingletonReconciled(bufferCtx, bufferEmptinessOnly())

		Expect(bufferEmptinessEvaluations()).To(Equal(evaluations))
	})
	It("should not build candidates when the nodes that host buffer pods have pods to reschedule", func() {
		applyBufferNodes(bufferCtx, append(capacityBuffer("buffer", "1800m", 2), nodePool, largeNodeClaim, largeNode),
			map[*corev1.Pod]*corev1.Node{test.Pod(): largeNode}, []*corev1.Node{largeNode}, []*v1.NodeClaim{largeNodeClaim})
		cluster.UpdateBufferPodCounts(map[string]int{largeNode.Spec.ProviderID: 2})
		evaluations := bufferEmptinessEvaluations()

		ExpectSingletonReconciled(bufferCtx, bufferEmptinessOnly())

		Expect(bufferEmptinessEvaluations()).To(Equal(evaluations))
	})
	It("should check a node that hosts buffer pods as soon as it becomes consolidatable", func() {
		smallNodeClaim.StatusConditions().SetFalse(v1.ConditionTypeConsolidatable, "WaitingOnConsolidateAfter", "")
		applySplitBuffer()
		controller = bufferEmptinessOnly()
		evaluations := bufferEmptinessEvaluations()
		ExpectSingletonReconciled(bufferCtx, controller)
		// The large node is consolidatable and empty, so candidates are built, but only the small node could go
		Expect(bufferEmptinessEvaluations()).To(Equal(evaluations + 1))
		Expect(queue.GetCommands()).To(BeEmpty())

		// Becoming consolidatable doesn't mark the cluster unconsolidated, so the next loop must still check it
		smallNodeClaim = ExpectExists(bufferCtx, env.Client, smallNodeClaim)
		smallNodeClaim.StatusConditions().SetTrue(v1.ConditionTypeConsolidatable)
		ExpectApplied(bufferCtx, env.Client, smallNodeClaim)
		ExpectReconcileSucceeded(bufferCtx, nodeClaimStateController, client.ObjectKeyFromObject(smallNodeClaim))
		ExpectSingletonReconciled(bufferCtx, controller)

		expectDeleted(smallNode)
	})
	It("should not build candidates again until the cluster changes", func() {
		medium := onDemandInstanceType("medium", "8", 0.318)
		cloudProvider.InstanceTypes = []*cloudprovider.InstanceType{medium}
		nodeClaim1, node1 := consolidatableNodeClaimAndNode(nodePool, medium)
		nodeClaim2, node2 := consolidatableNodeClaimAndNode(nodePool, medium)
		// Each node holds two of the four 3 CPU buffer pods, so neither can go
		applyBufferNodes(bufferCtx, append(capacityBuffer("buffer", "3", 4), nodePool, nodeClaim1, node1, nodeClaim2, node2), nil, []*corev1.Node{node1, node2}, []*v1.NodeClaim{nodeClaim1, nodeClaim2})
		cluster.UpdateBufferPodCounts(map[string]int{node1.Spec.ProviderID: 2, node2.Spec.ProviderID: 2})
		controller = bufferEmptinessOnly()
		evaluations := bufferEmptinessEvaluations()
		ExpectSingletonReconciled(bufferCtx, controller)
		Expect(bufferEmptinessEvaluations()).To(Equal(evaluations + 1))

		ExpectSingletonReconciled(bufferCtx, controller)

		Expect(bufferEmptinessEvaluations()).To(Equal(evaluations + 1))
	})
	It("should not score deletions in Balanced NodePools", func() {
		nodePool.Spec.Disruption.ConsolidationPolicy = v1.ConsolidationPolicyBalanced
		// A cheap node, whose deletion scoring would reject
		small = onDemandInstanceType("small", "4", 0.1)
		cloudProvider.InstanceTypes = []*cloudprovider.InstanceType{large, small}
		smallNodeClaim, smallNode = consolidatableNodeClaimAndNode(nodePool, small)
		applySplitBuffer()

		ExpectSingletonReconciled(bufferCtx, controller)

		expectDeleted(smallNode)
	})
	It("should leave Emptiness's eligible node count alone", func() {
		emptyNodeClaim, emptyNode := consolidatableNodeClaimAndNode(nodePool, large)
		applySplitBuffer(emptyNodeClaim, emptyNode)
		ExpectMakeNodesAndNodeClaimsInitializedAndStateUpdated(bufferCtx, env.Client, env.Clock, nodeStateController, nodeClaimStateController, []*corev1.Node{emptyNode}, []*v1.NodeClaim{emptyNodeClaim})
		// Block every deletion, so both methods run without acting
		nodePool.Spec.Disruption.Budgets = []v1.Budget{{Nodes: "0"}}
		ExpectApplied(bufferCtx, env.Client, nodePool)

		ExpectSingletonReconciled(bufferCtx, controller)

		// Emptiness counts only the node without buffer pods
		ExpectMetricGaugeValue(disruption.EligibleNodes, 1, map[string]string{metrics.ReasonLabel: "empty"})
	})
	It("should use the Empty disruption budget", func() {
		nodePool.Spec.Disruption.Budgets = []v1.Budget{{Nodes: "0", Reasons: []v1.DisruptionReason{v1.DisruptionReasonEmpty}}, {Nodes: "100%"}}
		applySplitBuffer()
		simulations := schedulingSimulations()

		ExpectSingletonReconciled(bufferCtx, controller)

		Expect(queue.GetCommands()).To(BeEmpty())
		// Only the baseline, since the budget blocks every candidate
		Expect(schedulingSimulations() - simulations).To(BeEquivalentTo(1))
	})
	It("should not use the Underutilized disruption budget", func() {
		nodePool.Spec.Disruption.Budgets = []v1.Budget{{Nodes: "0", Reasons: []v1.DisruptionReason{v1.DisruptionReasonUnderutilized}}, {Nodes: "100%"}}
		applySplitBuffer()

		ExpectSingletonReconciled(bufferCtx, controller)

		expectDeleted(smallNode)
	})
	It("should keep the node when its buffer pods stop fitting during validation", func() {
		applySplitBuffer()
		// During validation, a pod takes room on the large node, so the small node's buffer pods no longer fit there
		duringValidation = func() {
			applyBufferNodes(bufferCtx, nil, map[*corev1.Pod]*corev1.Node{doNotDisruptPod("2"): largeNode}, []*corev1.Node{largeNode}, []*v1.NodeClaim{largeNodeClaim})
		}

		ExpectSingletonReconciled(bufferCtx, controller)

		Expect(queue.GetCommands()).To(BeEmpty())
	})
	It("should stop after the timeout without marking the cluster consolidated", func() {
		disruption.BufferEmptinessTimeoutDuration = -time.Second
		DeferCleanup(func() { disruption.BufferEmptinessTimeoutDuration = time.Minute })
		applySplitBuffer()

		ExpectSingletonReconciled(bufferCtx, controller)
		Expect(queue.GetCommands()).To(BeEmpty())

		// Nothing changed in the cluster, so the next pass only runs because the first didn't mark it consolidated
		disruption.BufferEmptinessTimeoutDuration = time.Minute
		ExpectSingletonReconciled(bufferCtx, controller)

		expectDeleted(smallNode)
	})
})

// validateWithoutWait runs before, then validates the command with the validator, skipping the validation wait
type validateWithoutWait struct {
	before    func()
	validator disruption.Validator
}

func (v validateWithoutWait) Validate(ctx context.Context, cmd disruption.Command, _ time.Duration) (disruption.Command, error) {
	v.before()
	return v.validator.Validate(ctx, cmd, 0)
}

// bufferEmptinessEvaluations returns how many times BufferEmptiness has built candidates and evaluated them
func bufferEmptinessEvaluations() uint64 {
	GinkgoHelper()
	m, found := FindMetricWithLabelValues("karpenter_voluntary_disruption_decision_evaluation_duration_seconds", map[string]string{
		disruption.ConsolidationTypeLabel: disruption.BufferEmptyConsolidationType.Name,
	})
	if !found {
		return 0
	}
	return m.GetHistogram().GetSampleCount()
}

// schedulingSimulations returns how many scheduling simulations have run so far, across all controllers
func schedulingSimulations() uint64 {
	GinkgoHelper()
	families, err := crmetrics.Registry.Gather()
	Expect(err).ToNot(HaveOccurred())
	var count uint64
	for _, family := range families {
		if family.GetName() != "karpenter_scheduler_scheduling_duration_seconds" {
			continue
		}
		for _, m := range family.GetMetric() {
			count += m.GetHistogram().GetSampleCount()
		}
	}
	return count
}
