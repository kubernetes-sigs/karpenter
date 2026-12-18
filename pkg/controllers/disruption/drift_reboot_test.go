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
	"strconv"
	"strings"
	"time"

	"github.com/awslabs/operatorpkg/singleton"
	"github.com/awslabs/operatorpkg/status"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	clocktesting "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/controllers/disruption"
	nodeclaimdisruption "sigs.k8s.io/karpenter/pkg/controllers/nodeclaim/disruption"
	"sigs.k8s.io/karpenter/pkg/events"
	"sigs.k8s.io/karpenter/pkg/metrics"
	"sigs.k8s.io/karpenter/pkg/operator/options"
	"sigs.k8s.io/karpenter/pkg/test"
	. "sigs.k8s.io/karpenter/pkg/test/expectations"
	"sigs.k8s.io/karpenter/pkg/utils/resources"
)

const amiDrift cloudprovider.DriftReason = "AMIDrift"

var rebootDriftStatus = cloudprovider.DriftStatus{Action: cloudprovider.RebootNode, Reason: amiDrift}

func rebootingNodeClaims() []string {
	GinkgoHelper()
	return lo.FilterMap(ExpectNodeClaims(ctx, env.Client), func(nc *v1.NodeClaim, _ int) (string, bool) {
		return nc.Name, nc.StatusConditions().Get(v1.ConditionTypeRebooting).IsTrue()
	})
}

// driftedNodeClaimsAndNodes returns n NodeClaims and Nodes drifted for a provider reason.
func driftedNodeClaimsAndNodes(n int, nodePool *v1.NodePool) ([]*v1.NodeClaim, []*corev1.Node) {
	nodeClaims, nodes := test.NodeClaimsAndNodes(n, v1.NodeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Labels: map[string]string{
				v1.NodePoolLabelKey:            nodePool.Name,
				corev1.LabelInstanceTypeStable: mostExpensiveInstance.Name,
				v1.CapacityTypeLabelKey:        mostExpensiveOffering.Requirements.Get(v1.CapacityTypeLabelKey).Any(),
				corev1.LabelTopologyZone:       mostExpensiveOffering.Requirements.Get(corev1.LabelTopologyZone).Any(),
			},
		},
		Status: v1.NodeClaimStatus{
			Allocatable: map[corev1.ResourceName]resource.Quantity{
				corev1.ResourceCPU:  resource.MustParse("32"),
				corev1.ResourcePods: resource.MustParse("100"),
			},
		},
	})
	for _, nc := range nodeClaims {
		nc.StatusConditions().SetTrueWithReason(v1.ConditionTypeDrifted, string(amiDrift), string(amiDrift))
		Expect(nc.StatusConditions().Clear(v1.ConditionTypeConsolidatable)).To(Succeed())
	}
	return nodeClaims, nodes
}

func applyAndInitialize(nodePool *v1.NodePool, nodeClaims []*v1.NodeClaim, nodes []*corev1.Node) {
	GinkgoHelper()
	ExpectApplied(ctx, env.Client, nodePool)
	for i := range nodeClaims {
		ExpectApplied(ctx, env.Client, nodeClaims[i], nodes[i])
	}
	ExpectMakeNodesAndNodeClaimsInitializedAndStateUpdated(ctx, env.Client, env.Clock, nodeStateController, nodeClaimStateController, nodes, nodeClaims)
}

// failingRebootClient fails the first status patch it sees, which is the one committing the first reboot.
type failingRebootClient struct {
	client.Client
	failed *bool
}

func newFailingRebootClient() failingRebootClient {
	return failingRebootClient{Client: env.Client, failed: new(bool)}
}

func (c failingRebootClient) Status() client.SubResourceWriter {
	return failingRebootStatusWriter{SubResourceWriter: c.Client.Status(), failed: c.failed}
}

type failingRebootStatusWriter struct {
	client.SubResourceWriter
	failed *bool
}

func (w failingRebootStatusWriter) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
	if !*w.failed {
		*w.failed = true
		return fmt.Errorf("injected status patch failure")
	}
	return w.SubResourceWriter.Patch(ctx, obj, patch, opts...)
}

// computeCommands runs the method directly, so its error is visible.
func computeCommands(method disruption.Method) ([]disruption.Command, error) {
	GinkgoHelper()
	budgets, err := disruption.BuildDisruptionBudgetMapping(ctx, cluster, env.Clock, env.Client, cloudProvider, recorder, method.Reason())
	Expect(err).ToNot(HaveOccurred())
	candidates, err := disruption.GetCandidates(ctx, cluster, env.Client, recorder, env.Clock, cloudProvider, method.ShouldDisrupt, method.Class(), queue)
	Expect(err).ToNot(HaveOccurred())
	return method.ComputeCommands(ctx, budgets, candidates...)
}

// computeCommandsInOrder runs the method directly with the candidates first matches ahead, to fix the order.
func computeCommandsInOrder(method disruption.Method, first func(*disruption.Candidate) bool) []disruption.Command {
	GinkgoHelper()
	budgets, err := disruption.BuildDisruptionBudgetMapping(ctx, cluster, env.Clock, env.Client, cloudProvider, recorder, method.Reason())
	Expect(err).ToNot(HaveOccurred())
	candidates, err := disruption.GetCandidates(ctx, cluster, env.Client, recorder, env.Clock, cloudProvider, method.ShouldDisrupt, method.Class(), queue)
	Expect(err).ToNot(HaveOccurred())
	head, tail := lo.FilterReject(candidates, func(c *disruption.Candidate, _ int) bool { return first(c) })
	cmds, err := method.ComputeCommands(ctx, budgets, append(head, tail...)...)
	Expect(err).ToNot(HaveOccurred())
	return cmds
}

// driftedEarlier moves the NodeClaim's Drifted transition an hour back, so Drift evaluates it first.
func driftedEarlier(nodeClaim *v1.NodeClaim) {
	GinkgoHelper()
	Expect(nodeClaim.StatusConditions().Clear(v1.ConditionTypeDrifted)).To(Succeed())
	nodeClaim.StatusConditions(status.WithClock(clocktesting.NewFakeClock(env.Clock.Now().Add(-time.Hour)))).SetTrueWithReason(
		v1.ConditionTypeDrifted, string(amiDrift), string(amiDrift))
}

// enableInPlaceDrift turns on the InPlaceDrift feature gate, keeping the other options already in ctx.
func enableInPlaceDrift() {
	opts := *options.FromContext(ctx)
	opts.FeatureGates.InPlaceDrift = true
	ctx = options.ToContext(ctx, &opts)
}

var _ = Describe("Drift In-Place Reboot", func() {
	var nodePool *v1.NodePool

	BeforeEach(func() {
		enableInPlaceDrift()
		nodePool = test.NodePool(v1.NodePool{
			Spec: v1.NodePoolSpec{
				Disruption: v1.Disruption{
					ConsolidateAfter: v1.MustParseNillableDuration("Never"),
					Budgets:          []v1.Budget{{Nodes: "100%"}},
				},
			},
		})
	})

	It("should commit an in-place reboot when the provider resolves drift with RebootNode", func() {
		nodeClaims, nodes := driftedNodeClaimsAndNodes(1, nodePool)
		cloudProvider.DriftStatuses[nodeClaims[0].Name] = rebootDriftStatus
		applyAndInitialize(nodePool, nodeClaims, nodes)

		result := ExpectSingletonReconciled(ctx, disruptionController)
		Expect(result.RequeueAfter).To(Equal(singleton.RequeueImmediately))

		Expect(queue.GetCommands()).To(BeEmpty())
		Expect(ExpectNodeClaims(ctx, env.Client)).To(HaveLen(1))
		Expect(ExpectExists(ctx, env.Client, nodes[0]).Spec.Taints).ToNot(ContainElement(v1.DisruptedNoScheduleTaint))

		nc := ExpectExists(ctx, env.Client, nodeClaims[0])
		Expect(nc.DeletionTimestamp.IsZero()).To(BeTrue())
		cond := nc.StatusConditions().Get(v1.ConditionTypeRebooting)
		Expect(cond.IsTrue()).To(BeTrue())
		Expect(cond.Reason).To(Equal(v1.RebootReasonRequested))
		Expect(cond.Message).To(Equal(fmt.Sprintf("rebooting to resolve drift (%s)", amiDrift)))
		Expect(nc.StatusConditions().Get(v1.ConditionTypeDisruptionReason).Reason).To(Equal(string(v1.DisruptionReasonDrifted)))
		// No NodeClaim TGP means an unbounded drain.
		Expect(nc.Annotations).ToNot(HaveKey(v1.RebootTerminationGracePeriodAnnotationKey))

		ExpectMetricCounterValue(disruption.DecisionsPerformedTotal, 1, map[string]string{
			"decision":          string(disruption.RebootDecision),
			metrics.ReasonLabel: strings.ToLower(string(v1.DisruptionReasonDrifted)),
		})
		ExpectMetricCounterValue(metrics.NodeClaimsDisruptedTotal, 1, map[string]string{
			metrics.ReasonLabel:   strings.ToLower(string(v1.DisruptionReasonDrifted)),
			metrics.NodePoolLabel: nodePool.Name,
		})

		// The next pass sees the reboot in cluster state, so it neither recommits it nor clears its DisruptionReason.
		result = ExpectSingletonReconciled(ctx, disruptionController)
		Expect(result.RequeueAfter).ToNot(Equal(singleton.RequeueImmediately))
		nc = ExpectExists(ctx, env.Client, nodeClaims[0])
		Expect(nc.StatusConditions().Get(v1.ConditionTypeDisruptionReason).IsTrue()).To(BeTrue())
		Expect(nc.StatusConditions().Get(v1.ConditionTypeRebooting).Reason).To(Equal(v1.RebootReasonRequested))
	})
	It("should stamp the NodeClaim's TGP as the reboot drain bound and admit candidates with blocking pods", func() {
		nodeClaims, nodes := driftedNodeClaimsAndNodes(1, nodePool)
		nodeClaims[0].Spec.TerminationGracePeriod = &metav1.Duration{Duration: 7 * time.Minute}
		cloudProvider.DriftStatuses[nodeClaims[0].Name] = rebootDriftStatus
		podLabels := map[string]string{"test": "value"}
		pod := test.Pod(test.PodOptions{ObjectMeta: metav1.ObjectMeta{Labels: podLabels}})
		pdb := test.PodDisruptionBudget(test.PDBOptions{Labels: podLabels, MaxUnavailable: fromInt(0)})
		ExpectApplied(ctx, env.Client, pod, pdb)
		applyAndInitialize(nodePool, nodeClaims, nodes)
		ExpectManualBinding(ctx, env.Client, pod, nodes[0])
		ExpectMakeNodesAndNodeClaimsInitializedAndStateUpdated(ctx, env.Client, env.Clock, nodeStateController, nodeClaimStateController, nodes, nodeClaims)

		ExpectSingletonReconciled(ctx, disruptionController)

		nc := ExpectExists(ctx, env.Client, nodeClaims[0])
		Expect(nc.StatusConditions().Get(v1.ConditionTypeRebooting).IsTrue()).To(BeTrue())
		Expect(nc.Annotations).To(HaveKeyWithValue(v1.RebootTerminationGracePeriodAnnotationKey, "7m0s"))
	})
	It("should replace through the existing path when the provider returns ReplaceNode", func() {
		nodeClaims, nodes := driftedNodeClaimsAndNodes(1, nodePool)
		cloudProvider.DriftStatuses[nodeClaims[0].Name] = cloudprovider.DriftStatus{Action: cloudprovider.ReplaceNode, Reason: amiDrift}
		applyAndInitialize(nodePool, nodeClaims, nodes)

		ExpectSingletonReconciled(ctx, disruptionController)

		cmds := queue.GetCommands()
		Expect(cmds).To(HaveLen(1))
		Expect(cmds[0].Decision()).To(Equal(disruption.DeleteDecision)) // the node is empty, so nothing needs a replacement
		Expect(cmds[0].Reboot).To(BeFalse())
		Expect(rebootingNodeClaims()).To(BeEmpty())
		Expect(ExpectExists(ctx, env.Client, nodes[0]).Spec.Taints).To(ContainElement(v1.DisruptedNoScheduleTaint))
	})
	DescribeTable("should skip a candidate whose drift status errors and move on to the next one",
		func(inProgress bool) {
			nodeClaims, nodes := driftedNodeClaimsAndNodes(2, nodePool)
			driftedEarlier(nodeClaims[0])
			if inProgress {
				cloudProvider.DriftOperationsInProgress.Insert(nodeClaims[0].Name)
			} else {
				cloudProvider.DriftStatusErrors[nodeClaims[0].Name] = fmt.Errorf("cloud API is unavailable")
			}
			cloudProvider.DriftStatuses[nodeClaims[1].Name] = rebootDriftStatus
			applyAndInitialize(nodePool, nodeClaims, nodes)

			ExpectSingletonReconciled(ctx, disruptionController)

			Expect(cloudProvider.GetDriftStatusCalls).To(ContainElement(nodeClaims[0].Name))
			Expect(rebootingNodeClaims()).To(ConsistOf(nodeClaims[1].Name))
			Expect(queue.GetCommands()).To(BeEmpty())
			Expect(ExpectExists(ctx, env.Client, nodes[0]).Spec.Taints).ToNot(ContainElement(v1.DisruptedNoScheduleTaint))
			Expect(ExpectExists(ctx, env.Client, nodeClaims[0]).StatusConditions().Get(v1.ConditionTypeDrifted).IsTrue()).To(BeTrue())
		},
		Entry("an in-place operation in progress", true),
		Entry("a plain error", false),
	)
	DescribeTable("should skip a candidate the provider doesn't consider drifted or answers with an invalid status",
		func(driftStatus cloudprovider.DriftStatus) {
			nodeClaims, nodes := driftedNodeClaimsAndNodes(1, nodePool)
			cloudProvider.DriftStatuses[nodeClaims[0].Name] = driftStatus
			applyAndInitialize(nodePool, nodeClaims, nodes)

			ExpectSingletonReconciled(ctx, disruptionController)

			Expect(cloudProvider.GetDriftStatusCalls).To(ContainElement(nodeClaims[0].Name))
			Expect(queue.GetCommands()).To(BeEmpty())
			Expect(rebootingNodeClaims()).To(BeEmpty())
			Expect(ExpectExists(ctx, env.Client, nodes[0]).Spec.Taints).ToNot(ContainElement(v1.DisruptedNoScheduleTaint))
			Expect(ExpectExists(ctx, env.Client, nodeClaims[0]).StatusConditions().Get(v1.ConditionTypeDrifted).IsTrue()).To(BeTrue())
		},
		Entry("NoOp", cloudprovider.NotDrifted),
		Entry("an empty status", cloudprovider.DriftStatus{}),
		Entry("an unsupported action", cloudprovider.DriftStatus{Action: "Teleport", Reason: amiDrift}),
		Entry("RebootNode without a reason", cloudprovider.DriftStatus{Action: cloudprovider.RebootNode}),
	)
	DescribeTable("should replace drift that core detected without asking the provider",
		func(reason cloudprovider.DriftReason) {
			nodeClaims, nodes := driftedNodeClaimsAndNodes(1, nodePool)
			nodeClaims[0].StatusConditions().SetTrueWithReason(v1.ConditionTypeDrifted, string(reason), string(reason))
			// A reboot can't resolve core-detected drift, so the provider's answer must not matter.
			cloudProvider.DriftStatuses[nodeClaims[0].Name] = rebootDriftStatus
			applyAndInitialize(nodePool, nodeClaims, nodes)

			ExpectSingletonReconciled(ctx, disruptionController)

			Expect(cloudProvider.GetDriftStatusCalls).ToNot(ContainElement(nodeClaims[0].Name))
			Expect(queue.GetCommands()).To(HaveLen(1))
			Expect(rebootingNodeClaims()).To(BeEmpty())
		},
		Entry("NodePoolDrifted", nodeclaimdisruption.NodePoolDrifted),
		Entry("RequirementsDrifted", nodeclaimdisruption.RequirementsDrifted),
		Entry("InstanceTypeNotFound", nodeclaimdisruption.InstanceTypeNotFound),
	)
	It("should respect the budget across passes before the informer observes the committed reboot", func() {
		nodePool.Spec.Disruption.Budgets = []v1.Budget{{Nodes: "1"}}
		nodeClaims, nodes := driftedNodeClaimsAndNodes(3, nodePool)
		for _, nc := range nodeClaims {
			cloudProvider.DriftStatuses[nc.Name] = rebootDriftStatus
		}
		applyAndInitialize(nodePool, nodeClaims, nodes)

		ExpectSingletonReconciled(ctx, disruptionController)
		Expect(rebootingNodeClaims()).To(HaveLen(1))

		// Cluster state was updated by the commit itself, without reconciling the NodeClaim state controller.
		ExpectSingletonReconciled(ctx, disruptionController)
		ExpectSingletonReconciled(ctx, disruptionController)
		Expect(rebootingNodeClaims()).To(HaveLen(1))
		ExpectMetricGaugeValue(disruption.NodePoolNodesConsumingBudgets, 1, map[string]string{
			metrics.NodePoolLabel: nodePool.Name,
			metrics.ReasonLabel:   strings.ToLower(string(v1.DisruptionReasonDrifted)),
		})
	})
	It("should keep the DisruptionReason of a committed reboot when cluster state hasn't observed it yet", func() {
		nodeClaims, nodes := driftedNodeClaimsAndNodes(1, nodePool)
		cloudProvider.DriftStatuses[nodeClaims[0].Name] = rebootDriftStatus
		applyAndInitialize(nodePool, nodeClaims, nodes)
		// The reboot is committed in the API server only, so the state node still looks like an idle outdated node.
		stored := nodeClaims[0].DeepCopy()
		nodeClaims[0].StatusConditions().SetTrueWithReason(v1.ConditionTypeRebooting, v1.RebootReasonRequested, fmt.Sprintf("rebooting to resolve drift (%s)", amiDrift))
		nodeClaims[0].StatusConditions().SetTrueWithReason(v1.ConditionTypeDisruptionReason, string(v1.DisruptionReasonDrifted), string(v1.DisruptionReasonDrifted))
		Expect(env.Client.Status().Patch(ctx, nodeClaims[0], client.MergeFrom(stored))).To(Succeed())

		ExpectSingletonReconciled(ctx, disruptionController)

		nc := ExpectExists(ctx, env.Client, nodeClaims[0])
		Expect(nc.StatusConditions().Get(v1.ConditionTypeRebooting).IsTrue()).To(BeTrue())
		Expect(nc.StatusConditions().Get(v1.ConditionTypeDisruptionReason)).ToNot(BeNil())
		Expect(nc.StatusConditions().Get(v1.ConditionTypeDisruptionReason).Reason).To(Equal(string(v1.DisruptionReasonDrifted)))
	})
	It("should not commit a reboot for a NodeClaim that is already rebooting in the API server, and reboot the next one", func() {
		nodeClaims, nodes := driftedNodeClaimsAndNodes(2, nodePool)
		driftedEarlier(nodeClaims[0])
		for _, nc := range nodeClaims {
			cloudProvider.DriftStatuses[nc.Name] = rebootDriftStatus
		}
		applyAndInitialize(nodePool, nodeClaims, nodes)
		// Cluster state lags: the API server already has a reboot that the state NodeClaim doesn't show yet.
		nc := ExpectExists(ctx, env.Client, nodeClaims[0])
		nc.StatusConditions().SetTrueWithReason(v1.ConditionTypeRebooting, v1.RebootReasonIssued, "rebooting for another reason")
		ExpectApplied(ctx, env.Client, nc)

		ExpectSingletonReconciled(ctx, disruptionController)

		nc = ExpectExists(ctx, env.Client, nodeClaims[0])
		Expect(nc.StatusConditions().Get(v1.ConditionTypeRebooting).Reason).To(Equal(v1.RebootReasonIssued))
		Expect(nc.StatusConditions().Get(v1.ConditionTypeRebooting).Message).To(Equal("rebooting for another reason"))
		Expect(ExpectExists(ctx, env.Client, nodeClaims[1]).StatusConditions().Get(v1.ConditionTypeRebooting).Reason).To(Equal(v1.RebootReasonRequested))
		Expect(queue.GetCommands()).To(BeEmpty())
	})
	It("should return the error when committing a reboot fails", func() {
		nodeClaims, nodes := driftedNodeClaimsAndNodes(2, nodePool)
		for _, nc := range nodeClaims {
			cloudProvider.DriftStatuses[nc.Name] = rebootDriftStatus
		}
		applyAndInitialize(nodePool, nodeClaims, nodes)
		drift := disruption.NewDrift(newFailingRebootClient(), cluster, prov, cloudProvider, recorder, env.Clock, nil)

		cmds, err := computeCommands(drift)

		Expect(err).To(MatchError(ContainSubstring("injected status patch failure")))
		Expect(cmds).To(BeEmpty())
		Expect(rebootingNodeClaims()).To(BeEmpty())
	})
	It("should neither ask the provider nor reboot when the Drifted budget is 0", func() {
		nodePool.Spec.Disruption.Budgets = []v1.Budget{{Nodes: "0", Reasons: []v1.DisruptionReason{v1.DisruptionReasonDrifted}}}
		nodeClaims, nodes := driftedNodeClaimsAndNodes(1, nodePool)
		cloudProvider.DriftStatuses[nodeClaims[0].Name] = rebootDriftStatus
		applyAndInitialize(nodePool, nodeClaims, nodes)

		ExpectSingletonReconciled(ctx, disruptionController)

		Expect(cloudProvider.GetDriftStatusCalls).To(BeEmpty())
		Expect(rebootingNodeClaims()).To(BeEmpty())
	})
	It("should neither ask the provider nor reboot a node with blocking pods when the NodeClaim has no TGP", func() {
		nodeClaims, nodes := driftedNodeClaimsAndNodes(1, nodePool)
		cloudProvider.DriftStatuses[nodeClaims[0].Name] = rebootDriftStatus
		pod := test.Pod(test.PodOptions{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{v1.DoNotDisruptAnnotationKey: "true"}}})
		ExpectApplied(ctx, env.Client, pod)
		applyAndInitialize(nodePool, nodeClaims, nodes)
		ExpectManualBinding(ctx, env.Client, pod, nodes[0])
		ExpectMakeNodesAndNodeClaimsInitializedAndStateUpdated(ctx, env.Client, env.Clock, nodeStateController, nodeClaimStateController, nodes, nodeClaims)

		ExpectSingletonReconciled(ctx, disruptionController)

		Expect(cloudProvider.GetDriftStatusCalls).To(BeEmpty())
		Expect(rebootingNodeClaims()).To(BeEmpty())
	})
})

var _ = Describe("StaticDrift In-Place Reboot", func() {
	var nodePool *v1.NodePool

	BeforeEach(func() {
		enableInPlaceDrift()
		nodePool = test.StaticNodePool(v1.NodePool{
			Spec: v1.NodePoolSpec{
				Replicas:   new(int64(3)),
				Disruption: v1.Disruption{Budgets: []v1.Budget{{Nodes: "100%"}}},
			},
		})
	})

	It("should reboot at the node limit without reserving it or reporting the candidates blocked", func() {
		nodePool.Spec.Limits = v1.Limits{resources.Node: resource.MustParse("3")}
		nodeClaims, nodes := driftedNodeClaimsAndNodes(3, nodePool)
		for _, nc := range nodeClaims {
			cloudProvider.DriftStatuses[nc.Name] = rebootDriftStatus
		}
		applyAndInitialize(nodePool, nodeClaims, nodes)

		result := ExpectSingletonReconciled(ctx, disruptionController)
		Expect(result.RequeueAfter).To(Equal(singleton.RequeueImmediately))

		Expect(rebootingNodeClaims()).To(HaveLen(3))
		Expect(queue.GetCommands()).To(BeEmpty())
		Expect(recorder.Calls(events.DisruptionBlocked)).To(BeZero())
		for _, nc := range nodeClaims {
			Expect(ExpectExists(ctx, env.Client, nc).StatusConditions().Get(v1.ConditionTypeDisruptionReason).Reason).To(Equal(string(v1.DisruptionReasonDrifted)))
		}
		// Reboots reserve no limits.nodes slot.
		Expect(cluster.NodePoolState.ReserveNodeCount(nodePool.Name, 4, 1)).To(Equal(int64(1)))
		ExpectMetricCounterValue(disruption.DecisionsPerformedTotal, 3, map[string]string{
			"decision":          string(disruption.RebootDecision),
			metrics.ReasonLabel: strings.ToLower(string(v1.DisruptionReasonDrifted)),
		})
	})
	It("should neither reboot nor ask the provider while the NodePool is scaling down", func() {
		nodePool.Spec.Replicas = new(int64(1))
		nodePool.Spec.Disruption.Budgets = []v1.Budget{{Nodes: "1"}}
		nodeClaims, nodes := driftedNodeClaimsAndNodes(2, nodePool)
		for _, nc := range nodeClaims {
			cloudProvider.DriftStatuses[nc.Name] = rebootDriftStatus
		}
		applyAndInitialize(nodePool, nodeClaims, nodes)

		ExpectSingletonReconciled(ctx, disruptionController)

		Expect(cloudProvider.GetDriftStatusCalls).To(BeEmpty())
		Expect(rebootingNodeClaims()).To(BeEmpty())
		Expect(queue.GetCommands()).To(BeEmpty())

		// Once the pool is back at its replicas, the reboot goes ahead.
		nodePool.Spec.Replicas = new(int64(2))
		ExpectApplied(ctx, env.Client, nodePool)
		ExpectSingletonReconciled(ctx, disruptionController)
		Expect(rebootingNodeClaims()).To(HaveLen(1))
	})
	It("should consume the budget across passes before the informer observes the committed reboots", func() {
		nodePool.Spec.Replicas = new(int64(5))
		nodePool.Spec.Disruption.Budgets = []v1.Budget{{Nodes: "2"}}
		nodeClaims, nodes := driftedNodeClaimsAndNodes(5, nodePool)
		for _, nc := range nodeClaims {
			cloudProvider.DriftStatuses[nc.Name] = rebootDriftStatus
		}
		applyAndInitialize(nodePool, nodeClaims, nodes)

		ExpectSingletonReconciled(ctx, disruptionController)
		Expect(rebootingNodeClaims()).To(HaveLen(2))
		// Every candidate is asked, so the reboots can go first.
		Expect(cloudProvider.GetDriftStatusCalls).To(HaveLen(5))

		ExpectSingletonReconciled(ctx, disruptionController)
		Expect(rebootingNodeClaims()).To(HaveLen(2))
	})
	DescribeTable("should split the budget between reboots and replacements",
		func(replicas, replacing int) {
			nodePool.Spec.Replicas = new(int64(replicas))
			nodePool.Spec.Disruption.Budgets = []v1.Budget{{Nodes: "2"}}
			nodeClaims, nodes := driftedNodeClaimsAndNodes(replicas, nodePool)
			replaced := sets.New(lo.Map(nodeClaims[:replacing], func(nc *v1.NodeClaim, _ int) string { return nc.Name })...)
			for _, nc := range nodeClaims {
				cloudProvider.DriftStatuses[nc.Name] = lo.Ternary(replaced.Has(nc.Name),
					cloudprovider.DriftStatus{Action: cloudprovider.ReplaceNode, Reason: amiDrift}, rebootDriftStatus)
			}
			applyAndInitialize(nodePool, nodeClaims, nodes)

			ExpectSingletonReconciled(ctx, disruptionController)

			rebooting := rebootingNodeClaims()
			cmds := queue.GetCommands()
			// Two disruptions in total, whatever the candidate order.
			Expect(len(rebooting) + len(cmds)).To(Equal(2))
			for _, name := range rebooting {
				Expect(replaced.Has(name)).To(BeFalse())
			}
			for _, cmd := range cmds {
				Expect(cmd.Decision()).To(Equal(disruption.ReplaceDecision))
				Expect(replaced.Has(cmd.Candidates[0].NodeClaim.Name)).To(BeTrue())
			}
		},
		Entry("mostly reboots", 4, 1),
		// Replacements get only the budget the reboots leave.
		Entry("mostly replacements", 3, 2),
	)
	It("should reboot one candidate and block the replacement of another at the node limit", func() {
		nodePool.Spec.Replicas = new(int64(2))
		nodePool.Spec.Limits = v1.Limits{resources.Node: resource.MustParse(strconv.Itoa(2))}
		nodeClaims, nodes := driftedNodeClaimsAndNodes(2, nodePool)
		cloudProvider.DriftStatuses[nodeClaims[0].Name] = rebootDriftStatus
		cloudProvider.DriftStatuses[nodeClaims[1].Name] = cloudprovider.DriftStatus{Action: cloudprovider.ReplaceNode, Reason: amiDrift}
		applyAndInitialize(nodePool, nodeClaims, nodes)

		ExpectSingletonReconciled(ctx, disruptionController)

		Expect(rebootingNodeClaims()).To(ConsistOf(nodeClaims[0].Name))
		Expect(queue.GetCommands()).To(BeEmpty())
		Expect(recorder.Calls(events.DisruptionBlocked)).To(BeNumerically(">", 0))
	})
	It("should still reboot candidates behind replace-only ones at the node limit without terminate-first", func() {
		nodePool.Spec.Replicas = new(int64(4))
		nodePool.Spec.Limits = v1.Limits{resources.Node: resource.MustParse("4")}
		nodePool.Spec.Disruption.Budgets = []v1.Budget{{Nodes: "2"}}
		nodeClaims, nodes := driftedNodeClaimsAndNodes(4, nodePool)
		replaced := sets.New(nodeClaims[0].Name, nodeClaims[1].Name)
		for _, nc := range nodeClaims {
			cloudProvider.DriftStatuses[nc.Name] = lo.Ternary(replaced.Has(nc.Name),
				cloudprovider.DriftStatus{Action: cloudprovider.ReplaceNode, Reason: amiDrift}, rebootDriftStatus)
		}
		applyAndInitialize(nodePool, nodeClaims, nodes)
		cloudProvider.GetDriftStatusCalls = nil

		cmds := computeCommandsInOrder(disruption.NewStaticDrift(env.Client, cluster, prov, cloudProvider, recorder, env.Clock, nil),
			func(c *disruption.Candidate) bool { return replaced.Has(c.NodeClaim.Name) })

		Expect(cloudProvider.GetDriftStatusCalls).To(HaveLen(4))
		Expect(rebootingNodeClaims()).To(ConsistOf(nodeClaims[2].Name, nodeClaims[3].Name))
		Expect(cmds).To(HaveLen(2))
		for _, cmd := range cmds {
			Expect(cmd.Reboot).To(BeTrue())
		}
	})
	It("should charge the budget for a NodeClaim already rebooting in the API server but not in cluster state", func() {
		nodePool.Spec.Replicas = new(int64(3))
		nodePool.Spec.Disruption.Budgets = []v1.Budget{{Nodes: "1"}}
		nodeClaims, nodes := driftedNodeClaimsAndNodes(3, nodePool)
		for _, nc := range nodeClaims {
			cloudProvider.DriftStatuses[nc.Name] = rebootDriftStatus
		}
		applyAndInitialize(nodePool, nodeClaims, nodes)
		// Another process committed a reboot that cluster state hasn't observed, so the budget doesn't count it.
		stored := ExpectExists(ctx, env.Client, nodeClaims[0])
		updated := stored.DeepCopy()
		updated.StatusConditions().SetTrueWithReason(v1.ConditionTypeRebooting, v1.RebootReasonRequested, "rebooting for another reason")
		Expect(env.Client.Status().Patch(ctx, updated, client.MergeFrom(stored))).To(Succeed())

		computeCommandsInOrder(disruption.NewStaticDrift(env.Client, cluster, prov, cloudProvider, recorder, env.Clock, nil),
			func(c *disruption.Candidate) bool { return c.NodeClaim.Name == nodeClaims[0].Name })

		Expect(rebootingNodeClaims()).To(ConsistOf(nodeClaims[0].Name))
	})
	It("should reboot before replacing, whatever the candidate order", func() {
		nodePool.Spec.Replicas = new(int64(4))
		nodePool.Spec.Disruption.Budgets = []v1.Budget{{Nodes: "2"}}
		nodeClaims, nodes := driftedNodeClaimsAndNodes(4, nodePool)
		replaced := sets.New(nodeClaims[0].Name, nodeClaims[1].Name)
		for _, nc := range nodeClaims {
			cloudProvider.DriftStatuses[nc.Name] = lo.Ternary(replaced.Has(nc.Name),
				cloudprovider.DriftStatus{Action: cloudprovider.ReplaceNode, Reason: amiDrift}, rebootDriftStatus)
		}
		applyAndInitialize(nodePool, nodeClaims, nodes)

		// The candidates to replace come first, and the pool has room to replace them.
		cmds := computeCommandsInOrder(disruption.NewStaticDrift(env.Client, cluster, prov, cloudProvider, recorder, env.Clock, nil),
			func(c *disruption.Candidate) bool { return replaced.Has(c.NodeClaim.Name) })

		Expect(rebootingNodeClaims()).To(ConsistOf(nodeClaims[2].Name, nodeClaims[3].Name))
		Expect(cmds).To(HaveLen(2))
		for _, cmd := range cmds {
			Expect(cmd.Reboot).To(BeTrue())
		}
	})
	DescribeTable("should ask every candidate and replace up to the budget when none is rebooted",
		func(limit int64, terminateFirst bool, wantCmds int) {
			if terminateFirst {
				ctx = options.ToContext(ctx, test.Options(test.OptionsFields{FeatureGates: test.FeatureGates{TerminateFirstDrift: new(true), InPlaceDrift: new(true)}}))
			}
			nodePool.Spec.Replicas = new(int64(6))
			nodePool.Spec.Limits = v1.Limits{resources.Node: *resource.NewQuantity(limit, resource.DecimalSI)}
			nodePool.Spec.Disruption.Budgets = []v1.Budget{{Nodes: "2"}}
			nodeClaims, nodes := driftedNodeClaimsAndNodes(6, nodePool)
			for _, nc := range nodeClaims {
				cloudProvider.DriftStatuses[nc.Name] = cloudprovider.DriftStatus{Action: cloudprovider.ReplaceNode, Reason: amiDrift}
			}
			applyAndInitialize(nodePool, nodeClaims, nodes)
			cloudProvider.GetDriftStatusCalls = nil

			cmds := computeCommandsInOrder(disruption.NewStaticDrift(env.Client, cluster, prov, cloudProvider, recorder, env.Clock, nil),
				func(*disruption.Candidate) bool { return false })

			Expect(cloudProvider.GetDriftStatusCalls).To(HaveLen(6))
			Expect(cmds).To(HaveLen(wantCmds))
			for _, cmd := range cmds {
				Expect(cmd.Reboot).To(BeFalse())
			}
			Expect(rebootingNodeClaims()).To(BeEmpty())
		},
		// At the limit without terminate-first, the replacements can only be reported blocked.
		Entry("at the node limit", int64(6), false, 0),
		Entry("below the node limit", int64(8), false, 2),
		Entry("at the node limit with terminate-first", int64(6), true, 2),
	)
	It("should skip candidates whose drift status errors, is in progress, is NoOp or is invalid", func() {
		nodePool.Spec.Replicas = new(int64(6))
		nodeClaims, nodes := driftedNodeClaimsAndNodes(6, nodePool)
		cloudProvider.DriftStatusErrors[nodeClaims[0].Name] = fmt.Errorf("cloud API is unavailable")
		cloudProvider.DriftOperationsInProgress.Insert(nodeClaims[1].Name)
		cloudProvider.DriftStatuses[nodeClaims[2].Name] = cloudprovider.NotDrifted
		cloudProvider.DriftStatuses[nodeClaims[3].Name] = cloudprovider.DriftStatus{Action: "Teleport", Reason: amiDrift}
		cloudProvider.DriftStatuses[nodeClaims[4].Name] = cloudprovider.DriftStatus{Action: cloudprovider.ReplaceNode}
		cloudProvider.DriftStatuses[nodeClaims[5].Name] = rebootDriftStatus
		applyAndInitialize(nodePool, nodeClaims, nodes)

		ExpectSingletonReconciled(ctx, disruptionController)

		Expect(cloudProvider.GetDriftStatusCalls).To(ContainElements(lo.Map(nodeClaims[:5], func(nc *v1.NodeClaim, _ int) string { return nc.Name })))
		Expect(rebootingNodeClaims()).To(ConsistOf(nodeClaims[5].Name))
		Expect(queue.GetCommands()).To(BeEmpty())
	})
	It("should skip a candidate whose reboot commit fails and still reboot the others", func() {
		// The failed attempt still uses budget, so a budget of 2 leaves room for one reboot.
		nodePool.Spec.Disruption.Budgets = []v1.Budget{{Nodes: "2"}}
		nodeClaims, nodes := driftedNodeClaimsAndNodes(3, nodePool)
		for _, nc := range nodeClaims {
			cloudProvider.DriftStatuses[nc.Name] = rebootDriftStatus
		}
		applyAndInitialize(nodePool, nodeClaims, nodes)
		staticDrift := disruption.NewStaticDrift(newFailingRebootClient(), cluster, prov, cloudProvider, recorder, env.Clock, nil)

		cmds, err := computeCommands(staticDrift)

		Expect(err).ToNot(HaveOccurred())
		Expect(cmds).To(HaveLen(1))
		Expect(cmds[0].Reboot).To(BeTrue())
		Expect(rebootingNodeClaims()).To(HaveLen(1))
	})
	DescribeTable("should only reboot when the NodePool can refill a failed reboot",
		func(notReady, deleting, wantReboot bool) {
			nodePool.Spec.Replicas = new(int64(1))
			if notReady {
				nodePool.StatusConditions().SetFalse(v1.ConditionTypeValidationSucceeded, "NotReady", "NotReady")
			}
			if deleting {
				nodePool.Finalizers = append(nodePool.Finalizers, "test.karpenter.sh/finalizer")
			}
			nodeClaims, nodes := driftedNodeClaimsAndNodes(1, nodePool)
			cloudProvider.DriftStatuses[nodeClaims[0].Name] = rebootDriftStatus
			applyAndInitialize(nodePool, nodeClaims, nodes)
			if deleting {
				Expect(env.Client.Delete(ctx, nodePool)).To(Succeed())
				Expect(ExpectExists(ctx, env.Client, nodePool).DeletionTimestamp.IsZero()).To(BeFalse())
			}
			cloudProvider.GetDriftStatusCalls = nil

			cmds, err := computeCommands(disruption.NewStaticDrift(env.Client, cluster, prov, cloudProvider, recorder, env.Clock, nil))

			Expect(err).ToNot(HaveOccurred())
			// The provider is asked, so the guard and not candidate filtering is what holds the reboot.
			Expect(cloudProvider.GetDriftStatusCalls).To(ContainElement(nodeClaims[0].Name))
			if wantReboot {
				Expect(cmds).To(HaveLen(1))
				Expect(cmds[0].Reboot).To(BeTrue())
				Expect(rebootingNodeClaims()).To(ConsistOf(nodeClaims[0].Name))
				return
			}
			Expect(cmds).To(BeEmpty())
			Expect(rebootingNodeClaims()).To(BeEmpty())
			Expect(ExpectExists(ctx, env.Client, nodeClaims[0]).StatusConditions().Get(v1.ConditionTypeDrifted).IsTrue()).To(BeTrue())
		},
		Entry("Ready", false, false, true),
		Entry("NotReady", true, false, false),
		Entry("deleting", false, true, false),
	)
	It("should neither ask the provider nor reboot when the Drifted budget is 0", func() {
		nodePool.Spec.Disruption.Budgets = []v1.Budget{{Nodes: "0", Reasons: []v1.DisruptionReason{v1.DisruptionReasonDrifted}}}
		nodeClaims, nodes := driftedNodeClaimsAndNodes(3, nodePool)
		for _, nc := range nodeClaims {
			cloudProvider.DriftStatuses[nc.Name] = rebootDriftStatus
		}
		applyAndInitialize(nodePool, nodeClaims, nodes)

		ExpectSingletonReconciled(ctx, disruptionController)

		Expect(cloudProvider.GetDriftStatusCalls).To(BeEmpty())
		Expect(rebootingNodeClaims()).To(BeEmpty())
	})
})

var _ = Describe("Drift with InPlaceDrift disabled", func() {
	It("should replace a drifted node without asking the provider", func() {
		nodePool := test.NodePool(v1.NodePool{
			Spec: v1.NodePoolSpec{
				Disruption: v1.Disruption{
					ConsolidateAfter: v1.MustParseNillableDuration("Never"),
					Budgets:          []v1.Budget{{Nodes: "100%"}},
				},
			},
		})
		nodeClaims, nodes := driftedNodeClaimsAndNodes(1, nodePool)
		cloudProvider.DriftStatuses[nodeClaims[0].Name] = rebootDriftStatus
		applyAndInitialize(nodePool, nodeClaims, nodes)
		cloudProvider.GetDriftStatusCalls = nil

		ExpectSingletonReconciled(ctx, disruptionController)

		Expect(cloudProvider.GetDriftStatusCalls).To(BeEmpty())
		Expect(rebootingNodeClaims()).To(BeEmpty())
		cmds := queue.GetCommands()
		Expect(cmds).To(HaveLen(1))
		Expect(cmds[0].Decision()).To(Equal(disruption.DeleteDecision)) // the node is empty, so nothing needs a replacement
		Expect(cmds[0].Reboot).To(BeFalse())
		Expect(ExpectExists(ctx, env.Client, nodes[0]).Spec.Taints).To(ContainElement(v1.DisruptedNoScheduleTaint))
	})
	DescribeTable("should replace a static NodePool's drifted nodes without asking the provider",
		func(limit int64, wantCmds int) {
			nodePool := test.StaticNodePool(v1.NodePool{
				Spec: v1.NodePoolSpec{
					Replicas:   new(int64(3)),
					Disruption: v1.Disruption{Budgets: []v1.Budget{{Nodes: "2"}}},
				},
			})
			nodePool.Spec.Limits = v1.Limits{resources.Node: *resource.NewQuantity(limit, resource.DecimalSI)}
			nodeClaims, nodes := driftedNodeClaimsAndNodes(3, nodePool)
			for _, nc := range nodeClaims {
				cloudProvider.DriftStatuses[nc.Name] = rebootDriftStatus
			}
			applyAndInitialize(nodePool, nodeClaims, nodes)
			cloudProvider.GetDriftStatusCalls = nil

			cmds, err := computeCommands(disruption.NewStaticDrift(env.Client, cluster, prov, cloudProvider, recorder, env.Clock, nil))

			Expect(err).ToNot(HaveOccurred())
			Expect(cloudProvider.GetDriftStatusCalls).To(BeEmpty())
			Expect(rebootingNodeClaims()).To(BeEmpty())
			Expect(cmds).To(HaveLen(wantCmds))
			for _, cmd := range cmds {
				Expect(cmd.Reboot).To(BeFalse())
				Expect(cmd.Replacements).To(HaveLen(1))
			}
			if wantCmds == 0 {
				Expect(recorder.DetectedEvent("static NodePool is at its node limit and cannot stage a replacement")).To(BeTrue())
			}
		},
		Entry("below the node limit", int64(5), 2),
		Entry("at the node limit", int64(3), 0),
	)
})
