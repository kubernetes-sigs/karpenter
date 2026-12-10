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

// nolint:gosec
package disruption_test

import (
	"context"
	"fmt"
	"sort"
	"sync/atomic"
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
	"sigs.k8s.io/karpenter/pkg/metrics"
	"sigs.k8s.io/karpenter/pkg/test"
	. "sigs.k8s.io/karpenter/pkg/test/expectations"
)

var _ = Describe("Emptiness", func() {
	var nodePool *v1.NodePool
	var nodeClaims []*v1.NodeClaim
	var nodeClaim *v1.NodeClaim
	var nodeClaim2 *v1.NodeClaim
	var nodes []*corev1.Node
	var node *corev1.Node
	var node2 *corev1.Node

	BeforeEach(func() {
		nodePool = test.NodePool(v1.NodePool{
			Spec: v1.NodePoolSpec{
				Disruption: v1.Disruption{
					ConsolidateAfter:    v1.MustParseNillableDuration("0s"),
					ConsolidationPolicy: v1.ConsolidationPolicyWhenEmpty,
					// Disrupt away!
					Budgets: []v1.Budget{{
						Nodes: "100%",
					}},
				},
			},
		})
		nodeClaims, nodes = test.NodeClaimsAndNodes(2, v1.NodeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Labels: map[string]string{
					v1.NodePoolLabelKey:            nodePool.Name,
					corev1.LabelInstanceTypeStable: leastExpensiveSpotInstance.Name,
					v1.CapacityTypeLabelKey:        leastExpensiveSpotOffering.Requirements.Get(v1.CapacityTypeLabelKey).Any(),
					corev1.LabelTopologyZone:       leastExpensiveSpotOffering.Requirements.Get(corev1.LabelTopologyZone).Any(),
				},
			},
			Status: v1.NodeClaimStatus{
				Allocatable: map[corev1.ResourceName]resource.Quantity{
					corev1.ResourceCPU:  resource.MustParse("32"),
					corev1.ResourcePods: resource.MustParse("100"),
				},
			},
		})
		nodeClaim, nodeClaim2 = nodeClaims[0], nodeClaims[1]
		node, node2 = nodes[0], nodes[1]
		nodeClaim.StatusConditions().SetTrue(v1.ConditionTypeConsolidatable)
		nodeClaim2.StatusConditions().SetTrue(v1.ConditionTypeConsolidatable)
		disruption.EligibleNodes.Reset()
	})
	Context("Metrics", func() {
		It("should correctly report eligible nodes", func() {
			pod := test.Pod()
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node, pod)
			ExpectManualBinding(ctx, env.Client, pod, node)

			// inform cluster state about nodes and nodeclaims
			ExpectMakeNodesAndNodeClaimsInitializedAndStateUpdated(ctx, env.Client, env.Clock, nodeStateController, nodeClaimStateController, []*corev1.Node{node}, []*v1.NodeClaim{nodeClaim})
			ExpectSingletonReconciled(ctx, disruptionController)
			// Node has a pod, so Emptiness skips it (disruption cost > base)
			ExpectMetricGaugeValue(disruption.EligibleNodes, 0, map[string]string{
				metrics.ReasonLabel: "empty",
			})

			ExpectDeleted(ctx, env.Client, pod)
			ExpectMakeNodesAndNodeClaimsInitializedAndStateUpdated(ctx, env.Client, env.Clock, nodeStateController, nodeClaimStateController, []*corev1.Node{node}, []*v1.NodeClaim{nodeClaim})
			ExpectSingletonReconciled(ctx, disruptionController)

			// Pod deleted, node is now empty. Emptiness claims it.
			ExpectMetricGaugeValue(disruption.EligibleNodes, 1, map[string]string{
				metrics.ReasonLabel: "empty",
			})
		})
	})
	Context("Budgets", func() {
		var numNodes = 10
		It("should allow all empty nodes to be disrupted", func() {
			nodeClaims, nodes = test.NodeClaimsAndNodes(numNodes, v1.NodeClaim{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						v1.NodePoolLabelKey:            nodePool.Name,
						corev1.LabelInstanceTypeStable: leastExpensiveInstance.Name,
						v1.CapacityTypeLabelKey:        leastExpensiveOffering.Requirements.Get(v1.CapacityTypeLabelKey).Any(),
						corev1.LabelTopologyZone:       leastExpensiveOffering.Requirements.Get(corev1.LabelTopologyZone).Any(),
					},
				},
				Status: v1.NodeClaimStatus{
					Allocatable: map[corev1.ResourceName]resource.Quantity{
						corev1.ResourceCPU:  resource.MustParse("32"),
						corev1.ResourcePods: resource.MustParse("100"),
					},
				},
			})
			nodePool.Spec.Disruption.Budgets = []v1.Budget{{Nodes: "100%"}}

			ExpectApplied(ctx, env.Client, nodePool)
			for i := range numNodes {
				nodeClaims[i].StatusConditions().SetTrue(v1.ConditionTypeConsolidatable)
				ExpectApplied(ctx, env.Client, nodeClaims[i], nodes[i])
			}

			// inform cluster state about nodes and nodeclaims
			ExpectMakeNodesAndNodeClaimsInitializedAndStateUpdated(ctx, env.Client, env.Clock, nodeStateController, nodeClaimStateController, nodes, nodeClaims)
			ExpectSingletonReconciled(ctx, disruptionController)

			metric, found := FindMetricWithLabelValues("karpenter_nodepools_allowed_disruptions", map[string]string{
				metrics.NodePoolLabel: nodePool.Name,
			})
			Expect(found).To(BeTrue())
			Expect(metric.GetGauge().GetValue()).To(BeNumerically("==", 10))

			// Execute command, thus deleting 10 nodes
			cmds := queue.GetCommands()
			Expect(cmds).To(HaveLen(1))
			ExpectObjectReconciled(ctx, env.Client, queue, cmds[0].Candidates[0].NodeClaim)

			Expect(len(ExpectNodeClaims(ctx, env.Client))).To(Equal(0))
		})
		It("should allow no empty nodes to be disrupted", func() {
			nodeClaims, nodes = test.NodeClaimsAndNodes(numNodes, v1.NodeClaim{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						v1.NodePoolLabelKey:            nodePool.Name,
						corev1.LabelInstanceTypeStable: leastExpensiveInstance.Name,
						v1.CapacityTypeLabelKey:        leastExpensiveOffering.Requirements.Get(v1.CapacityTypeLabelKey).Any(),
						corev1.LabelTopologyZone:       leastExpensiveOffering.Requirements.Get(corev1.LabelTopologyZone).Any(),
					},
				},
				Status: v1.NodeClaimStatus{
					Allocatable: map[corev1.ResourceName]resource.Quantity{
						corev1.ResourceCPU:  resource.MustParse("32"),
						corev1.ResourcePods: resource.MustParse("100"),
					},
				},
			})
			nodePool.Spec.Disruption.Budgets = []v1.Budget{{Nodes: "0%"}}

			ExpectApplied(ctx, env.Client, nodePool)
			for i := range numNodes {
				nodeClaims[i].StatusConditions().SetTrue(v1.ConditionTypeConsolidatable)
				ExpectApplied(ctx, env.Client, nodeClaims[i], nodes[i])
			}

			// inform cluster state about nodes and nodeclaims
			ExpectMakeNodesAndNodeClaimsInitializedAndStateUpdated(ctx, env.Client, env.Clock, nodeStateController, nodeClaimStateController, nodes, nodeClaims)
			ExpectSingletonReconciled(ctx, disruptionController)

			metric, found := FindMetricWithLabelValues("karpenter_nodepools_allowed_disruptions", map[string]string{
				metrics.NodePoolLabel: nodePool.Name,
			})
			Expect(found).To(BeTrue())
			Expect(metric.GetGauge().GetValue()).To(BeNumerically("==", 0))

			// There should be no commands in the queue
			cmds := queue.GetCommands()
			Expect(cmds).To(HaveLen(0))

			Expect(len(ExpectNodeClaims(ctx, env.Client))).To(Equal(numNodes))
		})
		It("should only allow 3 empty nodes to be disrupted", func() {
			nodeClaims, nodes = test.NodeClaimsAndNodes(numNodes, v1.NodeClaim{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						v1.NodePoolLabelKey:            nodePool.Name,
						corev1.LabelInstanceTypeStable: leastExpensiveInstance.Name,
						v1.CapacityTypeLabelKey:        leastExpensiveOffering.Requirements.Get(v1.CapacityTypeLabelKey).Any(),
						corev1.LabelTopologyZone:       leastExpensiveOffering.Requirements.Get(corev1.LabelTopologyZone).Any(),
					},
				},
				Status: v1.NodeClaimStatus{
					Allocatable: map[corev1.ResourceName]resource.Quantity{
						corev1.ResourceCPU:  resource.MustParse("32"),
						corev1.ResourcePods: resource.MustParse("100"),
					},
				},
			})
			nodePool.Spec.Disruption.Budgets = []v1.Budget{{Nodes: "30%"}}

			ExpectApplied(ctx, env.Client, nodePool)
			for i := range numNodes {
				nodeClaims[i].StatusConditions().SetTrue(v1.ConditionTypeConsolidatable)
				ExpectApplied(ctx, env.Client, nodeClaims[i], nodes[i])
			}

			// inform cluster state about nodes and nodeclaims
			ExpectMakeNodesAndNodeClaimsInitializedAndStateUpdated(ctx, env.Client, env.Clock, nodeStateController, nodeClaimStateController, nodes, nodeClaims)
			ExpectSingletonReconciled(ctx, disruptionController)

			metric, found := FindMetricWithLabelValues("karpenter_nodepools_allowed_disruptions", map[string]string{
				metrics.NodePoolLabel: nodePool.Name,
			})
			Expect(found).To(BeTrue())
			Expect(metric.GetGauge().GetValue()).To(BeNumerically("==", 3))

			// Execute command, thus deleting 3 nodes
			cmds := queue.GetCommands()
			Expect(cmds).To(HaveLen(1))
			ExpectObjectReconciled(ctx, env.Client, queue, cmds[0].Candidates[0].NodeClaim)

			Expect(len(ExpectNodeClaims(ctx, env.Client))).To(Equal(7))
		})
		It("should allow 2 nodes from each nodePool to be deleted", func() {
			// Create 10 nodepools
			nps := test.NodePools(10, v1.NodePool{
				Spec: v1.NodePoolSpec{
					Disruption: v1.Disruption{
						ConsolidateAfter:    v1.MustParseNillableDuration("30s"),
						ConsolidationPolicy: v1.ConsolidationPolicyWhenEmpty,
						Budgets: []v1.Budget{{
							// 1/2 of 3 nodes == 1.5 nodes. This should round up to 2.
							Nodes: "50%",
						}},
					},
				},
			})
			ExpectApplied(ctx, env.Client, nodePool)
			for i := range nps {
				ExpectApplied(ctx, env.Client, nps[i])
			}
			nodeClaims = make([]*v1.NodeClaim, 0, 30)
			nodes = make([]*corev1.Node, 0, 30)
			// Create 3 nodes for each nodePool
			for _, np := range nps {
				ncs, ns := test.NodeClaimsAndNodes(3, v1.NodeClaim{
					ObjectMeta: metav1.ObjectMeta{
						Labels: map[string]string{
							v1.NodePoolLabelKey:            np.Name,
							corev1.LabelInstanceTypeStable: leastExpensiveInstance.Name,
							v1.CapacityTypeLabelKey:        leastExpensiveOffering.Requirements.Get(v1.CapacityTypeLabelKey).Any(),
							corev1.LabelTopologyZone:       leastExpensiveOffering.Requirements.Get(corev1.LabelTopologyZone).Any(),
						},
					},
					Status: v1.NodeClaimStatus{
						Allocatable: map[corev1.ResourceName]resource.Quantity{
							corev1.ResourceCPU:  resource.MustParse("32"),
							corev1.ResourcePods: resource.MustParse("100"),
						},
					},
				})
				nodeClaims = append(nodeClaims, ncs...)
				nodes = append(nodes, ns...)
			}
			ExpectApplied(ctx, env.Client, nodePool)
			for i := 0; i < len(nodeClaims); i++ {
				nodeClaims[i].StatusConditions().SetTrue(v1.ConditionTypeConsolidatable)
				ExpectApplied(ctx, env.Client, nodeClaims[i], nodes[i])
			}

			// inform cluster state about nodes and nodeclaims
			ExpectMakeNodesAndNodeClaimsInitializedAndStateUpdated(ctx, env.Client, env.Clock, nodeStateController, nodeClaimStateController, nodes, nodeClaims)
			ExpectSingletonReconciled(ctx, disruptionController)

			for _, np := range nps {
				metric, found := FindMetricWithLabelValues("karpenter_nodepools_allowed_disruptions", map[string]string{
					metrics.NodePoolLabel: np.Name,
				})
				Expect(found).To(BeTrue())
				Expect(metric.GetGauge().GetValue()).To(BeNumerically("==", 2))
			}

			// Execute the command in the queue, only deleting 20 nodes
			cmds := queue.GetCommands()
			Expect(cmds).To(HaveLen(1))
			ExpectObjectReconciled(ctx, env.Client, queue, cmds[0].Candidates[0].NodeClaim)

			Expect(len(ExpectNodeClaims(ctx, env.Client))).To(Equal(10))
		})
		It("should allow all nodes from each nodePool to be deleted", func() {
			// Create 10 nodepools
			nps := test.NodePools(10, v1.NodePool{
				Spec: v1.NodePoolSpec{
					Disruption: v1.Disruption{
						ConsolidateAfter:    v1.MustParseNillableDuration("30s"),
						ConsolidationPolicy: v1.ConsolidationPolicyWhenEmpty,
						Budgets: []v1.Budget{{
							Nodes: "100%",
						}},
					},
				},
			})
			ExpectApplied(ctx, env.Client, nodePool)
			for i := range nps {
				ExpectApplied(ctx, env.Client, nps[i])
			}
			nodeClaims = make([]*v1.NodeClaim, 0, 30)
			nodes = make([]*corev1.Node, 0, 30)
			// Create 3 nodes for each nodePool
			for _, np := range nps {
				ncs, ns := test.NodeClaimsAndNodes(3, v1.NodeClaim{
					ObjectMeta: metav1.ObjectMeta{
						Labels: map[string]string{
							v1.NodePoolLabelKey:            np.Name,
							corev1.LabelInstanceTypeStable: leastExpensiveInstance.Name,
							v1.CapacityTypeLabelKey:        leastExpensiveOffering.Requirements.Get(v1.CapacityTypeLabelKey).Any(),
							corev1.LabelTopologyZone:       leastExpensiveOffering.Requirements.Get(corev1.LabelTopologyZone).Any(),
						},
					},
					Status: v1.NodeClaimStatus{
						Allocatable: map[corev1.ResourceName]resource.Quantity{
							corev1.ResourceCPU:  resource.MustParse("32"),
							corev1.ResourcePods: resource.MustParse("100"),
						},
					},
				})
				nodeClaims = append(nodeClaims, ncs...)
				nodes = append(nodes, ns...)
			}
			ExpectApplied(ctx, env.Client, nodePool)
			for i := 0; i < len(nodeClaims); i++ {
				nodeClaims[i].StatusConditions().SetTrue(v1.ConditionTypeConsolidatable)
				ExpectApplied(ctx, env.Client, nodeClaims[i], nodes[i])
			}

			// inform cluster state about nodes and nodeclaims
			ExpectMakeNodesAndNodeClaimsInitializedAndStateUpdated(ctx, env.Client, env.Clock, nodeStateController, nodeClaimStateController, nodes, nodeClaims)
			ExpectSingletonReconciled(ctx, disruptionController)

			for _, np := range nps {
				metric, found := FindMetricWithLabelValues("karpenter_nodepools_allowed_disruptions", map[string]string{
					metrics.NodePoolLabel: np.Name,
				})
				Expect(found).To(BeTrue())
				Expect(metric.GetGauge().GetValue()).To(BeNumerically("==", 3))
			}

			// Execute the command in the queue, deleting all nodes
			cmds := queue.GetCommands()
			Expect(cmds).To(HaveLen(1))
			ExpectObjectReconciled(ctx, env.Client, queue, cmds[0].Candidates[0].NodeClaim)

			Expect(len(ExpectNodeClaims(ctx, env.Client))).To(Equal(0))
		})
	})
	Context("Emptiness", func() {
		It("can delete empty nodes", func() {
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node)

			// inform cluster state about nodes and nodeclaims
			ExpectMakeNodesAndNodeClaimsInitializedAndStateUpdated(ctx, env.Client, env.Clock, nodeStateController, nodeClaimStateController, []*corev1.Node{node}, []*v1.NodeClaim{nodeClaim})
			ExpectSingletonReconciled(ctx, disruptionController)
			ExpectObjectReconciled(ctx, env.Client, queue, nodeClaim)

			// Cascade any deletion of the nodeClaim to the node
			ExpectNodeClaimsCascadeDeletion(ctx, env.Client, nodeClaim)

			// we should delete the empty node
			Expect(ExpectNodeClaims(ctx, env.Client)).To(HaveLen(0))
			Expect(ExpectNodes(ctx, env.Client)).To(HaveLen(0))
			ExpectNotFound(ctx, env.Client, nodeClaim, node)
		})
		It("can delete empty and drifted nodes", func() {
			nodeClaim.StatusConditions().SetTrue(v1.ConditionTypeDrifted)
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node)

			// inform cluster state about nodes and nodeclaims
			ExpectMakeNodesAndNodeClaimsInitializedAndStateUpdated(ctx, env.Client, env.Clock, nodeStateController, nodeClaimStateController, []*corev1.Node{node}, []*v1.NodeClaim{nodeClaim})
			ExpectSingletonReconciled(ctx, disruptionController)
			ExpectObjectReconciled(ctx, env.Client, queue, nodeClaim)

			// The node is both empty and drifted. Drift runs before Emptiness in
			// the method list, so it claims the node. Verify deletion succeeds and
			// the metric reflects "drifted" as the reason.
			ExpectNodeClaimsCascadeDeletion(ctx, env.Client, nodeClaim)
			Expect(ExpectNodeClaims(ctx, env.Client)).To(HaveLen(0))
			Expect(ExpectNodes(ctx, env.Client)).To(HaveLen(0))
			ExpectNotFound(ctx, env.Client, nodeClaim, node)
			ExpectMetricGaugeValue(disruption.EligibleNodes, 1, map[string]string{
				metrics.ReasonLabel: "drifted",
			})
		})
		It("should ignore nodes without the consolidatable status condition", func() {
			_ = nodeClaim.StatusConditions().Clear(v1.ConditionTypeConsolidatable)
			ExpectApplied(ctx, env.Client, nodeClaim, node, nodePool)

			// inform cluster state about nodes and nodeclaims
			ExpectMakeNodesAndNodeClaimsInitializedAndStateUpdated(ctx, env.Client, env.Clock, nodeStateController, nodeClaimStateController, []*corev1.Node{node}, []*v1.NodeClaim{nodeClaim})

			ExpectSingletonReconciled(ctx, disruptionController)

			// Expect to not create or delete more nodeclaims
			Expect(ExpectNodeClaims(ctx, env.Client)).To(HaveLen(1))
			Expect(ExpectNodes(ctx, env.Client)).To(HaveLen(1))
			ExpectExists(ctx, env.Client, nodeClaim)
		})
		It("should ignore nodes with the karpenter.sh/do-not-disrupt annotation", func() {
			node.Annotations = lo.Assign(node.Annotations, map[string]string{v1.DoNotDisruptAnnotationKey: "true"})
			ExpectApplied(ctx, env.Client, nodeClaim, node, nodePool)

			// inform cluster state about nodes and nodeclaims
			ExpectMakeNodesAndNodeClaimsInitializedAndStateUpdated(ctx, env.Client, env.Clock, nodeStateController, nodeClaimStateController, []*corev1.Node{node}, []*v1.NodeClaim{nodeClaim})

			ExpectSingletonReconciled(ctx, disruptionController)

			// Expect to not create or delete more nodeclaims
			Expect(ExpectNodeClaims(ctx, env.Client)).To(HaveLen(1))
			Expect(ExpectNodes(ctx, env.Client)).To(HaveLen(1))
			ExpectExists(ctx, env.Client, nodeClaim)
		})
		It("should delete nodes with the karpenter.sh/do-not-disrupt annotation set to false", func() {
			node.Annotations = lo.Assign(node.Annotations, map[string]string{v1.DoNotDisruptAnnotationKey: "false"})
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node)

			// inform cluster state about nodes and nodeclaims
			ExpectMakeNodesAndNodeClaimsInitializedAndStateUpdated(ctx, env.Client, env.Clock, nodeStateController, nodeClaimStateController, []*corev1.Node{node}, []*v1.NodeClaim{nodeClaim})
			ExpectSingletonReconciled(ctx, disruptionController)
			ExpectObjectReconciled(ctx, env.Client, queue, nodeClaim)

			// Cascade any deletion of the nodeClaim to the node
			ExpectNodeClaimsCascadeDeletion(ctx, env.Client, nodeClaim)

			// we should delete the empty node
			Expect(ExpectNodeClaims(ctx, env.Client)).To(HaveLen(0))
			Expect(ExpectNodes(ctx, env.Client)).To(HaveLen(0))
			ExpectNotFound(ctx, env.Client, nodeClaim, node)
		})
		It("should ignore nodes that have pods", func() {
			pod := test.Pod()
			ExpectApplied(ctx, env.Client, nodeClaim, node, nodePool, pod)
			ExpectManualBinding(ctx, env.Client, pod, node)

			// inform cluster state about nodes and nodeclaims
			ExpectMakeNodesAndNodeClaimsInitializedAndStateUpdated(ctx, env.Client, env.Clock, nodeStateController, nodeClaimStateController, []*corev1.Node{node}, []*v1.NodeClaim{nodeClaim})

			ExpectSingletonReconciled(ctx, disruptionController)

			// Expect to not create or delete more nodeclaims
			Expect(ExpectNodeClaims(ctx, env.Client)).To(HaveLen(1))
			Expect(ExpectNodes(ctx, env.Client)).To(HaveLen(1))
			ExpectExists(ctx, env.Client, nodeClaim)
		})
		DescribeTable("should ignore nodes whose pods have a large negative disruption cost",
			func(annotation string) {
				pod := test.Pod(test.PodOptions{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{annotation: "-351877556"}}})
				ExpectApplied(ctx, env.Client, nodeClaim, node, nodePool, pod)
				ExpectManualBinding(ctx, env.Client, pod, node)

				ExpectMakeNodesAndNodeClaimsInitializedAndStateUpdated(ctx, env.Client, env.Clock, nodeStateController, nodeClaimStateController, []*corev1.Node{node}, []*v1.NodeClaim{nodeClaim})

				ExpectSingletonReconciled(ctx, disruptionController)

				Expect(queue.GetCommands()).To(BeEmpty())
				Expect(ExpectNodeClaims(ctx, env.Client)).To(HaveLen(1))
				ExpectExists(ctx, env.Client, nodeClaim)
			},
			Entry("pod-deletion-cost", corev1.PodDeletionCost),
			Entry("karpenter.sh/disruption-cost", v1.DisruptionCostAnnotationKey),
		)
		It("should ignore nodes with the consolidatable status condition set to false", func() {
			nodeClaim.StatusConditions().SetFalse(v1.ConditionTypeConsolidatable, "NotEmpty", "NotEmpty")
			ExpectApplied(ctx, env.Client, nodeClaim, node, nodePool)

			// inform cluster state about nodes and nodeclaims
			ExpectMakeNodesAndNodeClaimsInitializedAndStateUpdated(ctx, env.Client, env.Clock, nodeStateController, nodeClaimStateController, []*corev1.Node{node}, []*v1.NodeClaim{nodeClaim})

			ExpectSingletonReconciled(ctx, disruptionController)

			// Expect to not create or delete more nodeclaims
			Expect(ExpectNodeClaims(ctx, env.Client)).To(HaveLen(1))
			ExpectExists(ctx, env.Client, nodeClaim)
		})
	})
	It("can delete multiple empty nodes", func() {
		ExpectApplied(ctx, env.Client, nodeClaim, node, nodeClaim2, node2, nodePool)

		// inform cluster state about nodes and nodeclaims
		ExpectMakeNodesAndNodeClaimsInitializedAndStateUpdated(ctx, env.Client, env.Clock, nodeStateController, nodeClaimStateController, []*corev1.Node{node, node2}, []*v1.NodeClaim{nodeClaim, nodeClaim2})
		ExpectSingletonReconciled(ctx, disruptionController)

		cmds := queue.GetCommands()
		Expect(cmds).To(HaveLen(1))
		ExpectObjectReconciled(ctx, env.Client, queue, cmds[0].Candidates[0].NodeClaim)

		// Cascade any deletion of the nodeclaim to the node
		ExpectNodeClaimsCascadeDeletion(ctx, env.Client, nodeClaim, nodeClaim2)

		// we should delete the empty nodes
		Expect(ExpectNodeClaims(ctx, env.Client)).To(HaveLen(0))
		Expect(ExpectNodes(ctx, env.Client)).To(HaveLen(0))
		ExpectNotFound(ctx, env.Client, nodeClaim)
		ExpectNotFound(ctx, env.Client, nodeClaim2)
	})
	It("considers pending pods when consolidating", func() {
		largeTypes := lo.Filter(cloudProvider.InstanceTypes, func(item *cloudprovider.InstanceType, index int) bool {
			return item.Capacity.Cpu().Cmp(resource.MustParse("64")) >= 0
		})
		sort.Slice(largeTypes, func(i, j int) bool {
			return largeTypes[i].Offerings[0].Price < largeTypes[j].Offerings[0].Price
		})

		largeCheapType := largeTypes[0]
		nodeClaim, node = test.NodeClaimAndNode(v1.NodeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Labels: map[string]string{
					v1.NodePoolLabelKey:            nodePool.Name,
					corev1.LabelInstanceTypeStable: largeCheapType.Name,
					v1.CapacityTypeLabelKey:        largeCheapType.Offerings[0].Requirements.Get(v1.CapacityTypeLabelKey).Any(),
					corev1.LabelTopologyZone:       largeCheapType.Offerings[0].Requirements.Get(corev1.LabelTopologyZone).Any(),
				},
			},
			Status: v1.NodeClaimStatus{
				Allocatable: map[corev1.ResourceName]resource.Quantity{
					corev1.ResourceCPU:  *largeCheapType.Capacity.Cpu(),
					corev1.ResourcePods: *largeCheapType.Capacity.Pods(),
				},
			},
		})

		// there is a pending pod that should land on the node
		pod := test.UnschedulablePod(test.PodOptions{
			ResourceRequirements: corev1.ResourceRequirements{
				Requests: map[corev1.ResourceName]resource.Quantity{
					corev1.ResourceCPU: resource.MustParse("1"),
				},
			},
		})
		unsched := test.UnschedulablePod(test.PodOptions{
			ResourceRequirements: corev1.ResourceRequirements{
				Requests: map[corev1.ResourceName]resource.Quantity{
					corev1.ResourceCPU: resource.MustParse("62"),
				},
			},
		})

		ExpectApplied(ctx, env.Client, nodeClaim, node, pod, unsched, nodePool)

		// bind one of the pods to the node
		ExpectManualBinding(ctx, env.Client, pod, node)

		// inform cluster state about nodes and nodeclaims
		ExpectMakeNodesAndNodeClaimsInitializedAndStateUpdated(ctx, env.Client, env.Clock, nodeStateController, nodeClaimStateController, []*corev1.Node{node}, []*v1.NodeClaim{nodeClaim})

		ExpectSingletonReconciled(ctx, disruptionController)

		// we don't need any new nodes and consolidation should notice the huge pending pod that needs the large
		// node to schedule, which prevents the large expensive node from being replaced
		Expect(ExpectNodeClaims(ctx, env.Client)).To(HaveLen(1))
		Expect(ExpectNodes(ctx, env.Client)).To(HaveLen(1))
		ExpectExists(ctx, env.Client, nodeClaim)
	})
	It("will consider a node with a DaemonSet pod as empty", func() {
		// assign the nodeclaims to the least expensive offering so we don't get a replacement
		nodeClaim.Labels = lo.Assign(nodeClaim.Labels, map[string]string{
			corev1.LabelInstanceTypeStable: leastExpensiveInstance.Name,
			v1.CapacityTypeLabelKey:        leastExpensiveOffering.Requirements.Get(v1.CapacityTypeLabelKey).Any(),
			corev1.LabelTopologyZone:       leastExpensiveOffering.Requirements.Get(corev1.LabelTopologyZone).Any(),
		})
		node.Labels = lo.Assign(node.Labels, map[string]string{
			corev1.LabelInstanceTypeStable: leastExpensiveInstance.Name,
			v1.CapacityTypeLabelKey:        leastExpensiveOffering.Requirements.Get(v1.CapacityTypeLabelKey).Any(),
			corev1.LabelTopologyZone:       leastExpensiveOffering.Requirements.Get(corev1.LabelTopologyZone).Any(),
		})

		ds := test.DaemonSet()
		ExpectApplied(ctx, env.Client, ds, nodeClaim, node, nodePool)

		// Pods owned by a Deployment
		pod := test.Pod(test.PodOptions{
			ObjectMeta: metav1.ObjectMeta{
				OwnerReferences: []metav1.OwnerReference{
					{
						APIVersion:         "apps/v1",
						Kind:               "DaemonSet",
						Name:               ds.Name,
						UID:                ds.UID,
						Controller:         new(true),
						BlockOwnerDeletion: new(true),
					},
				},
			},
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
		})
		ExpectApplied(ctx, env.Client, pod)

		ExpectManualBinding(ctx, env.Client, pod, node)

		// inform cluster state about nodes and nodeclaims
		ExpectMakeNodesAndNodeClaimsInitializedAndStateUpdated(ctx, env.Client, env.Clock, nodeStateController, nodeClaimStateController, []*corev1.Node{node}, []*v1.NodeClaim{nodeClaim})
		ExpectSingletonReconciled(ctx, disruptionController)
		ExpectObjectReconciled(ctx, env.Client, queue, nodeClaim)

		// Cascade any deletion of the nodeclaim to the node
		ExpectNodeClaimsCascadeDeletion(ctx, env.Client, nodeClaim)

		// we should delete the empty node
		Expect(ExpectNodeClaims(ctx, env.Client)).To(HaveLen(0))
		Expect(ExpectNodes(ctx, env.Client)).To(HaveLen(0))
		ExpectNotFound(ctx, env.Client, nodeClaim, node)
	})
	It("will consider a node with terminating Deployment pods as empty", func() {
		// assign the nodeclaims to the least expensive offering so we don't get a replacement
		nodeClaim.Labels = lo.Assign(nodeClaim.Labels, map[string]string{
			corev1.LabelInstanceTypeStable: leastExpensiveInstance.Name,
			v1.CapacityTypeLabelKey:        leastExpensiveOffering.Requirements.Get(v1.CapacityTypeLabelKey).Any(),
			corev1.LabelTopologyZone:       leastExpensiveOffering.Requirements.Get(corev1.LabelTopologyZone).Any(),
		})
		node.Labels = lo.Assign(node.Labels, map[string]string{
			corev1.LabelInstanceTypeStable: leastExpensiveInstance.Name,
			v1.CapacityTypeLabelKey:        leastExpensiveOffering.Requirements.Get(v1.CapacityTypeLabelKey).Any(),
			corev1.LabelTopologyZone:       leastExpensiveOffering.Requirements.Get(corev1.LabelTopologyZone).Any(),
		})

		rs := test.ReplicaSet()
		ExpectApplied(ctx, env.Client, rs, nodeClaim, node, nodePool)

		// Pod owned by a Deployment
		pods := test.Pods(3, test.PodOptions{
			ObjectMeta: metav1.ObjectMeta{
				OwnerReferences: []metav1.OwnerReference{
					{
						APIVersion:         "apps/v1",
						Kind:               "ReplicaSet",
						Name:               rs.Name,
						UID:                rs.UID,
						Controller:         new(true),
						BlockOwnerDeletion: new(true),
					},
				},
			},
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
		})
		ExpectApplied(ctx, env.Client, lo.Map(pods, func(p *corev1.Pod, _ int) client.Object { return p })...)

		for _, p := range pods {
			ExpectManualBinding(ctx, env.Client, p, node)
		}

		// Evict the pods off of the node
		for _, p := range pods {
			// Trigger an eviction to set the deletion timestamp but not delete the pod
			ExpectEvicted(ctx, env.Client, p)
			ExpectExists(ctx, env.Client, p)
		}

		// inform cluster state about nodes and nodeclaims
		ExpectMakeNodesAndNodeClaimsInitializedAndStateUpdated(ctx, env.Client, env.Clock, nodeStateController, nodeClaimStateController, []*corev1.Node{node}, []*v1.NodeClaim{nodeClaim})
		ExpectSingletonReconciled(ctx, disruptionController)
		ExpectObjectReconciled(ctx, env.Client, queue, nodeClaim)

		// Cascade any deletion of the nodeclaim to the node
		ExpectNodeClaimsCascadeDeletion(ctx, env.Client, nodeClaim)

		// we should delete the empty node
		Expect(ExpectNodeClaims(ctx, env.Client)).To(HaveLen(0))
		Expect(ExpectNodes(ctx, env.Client)).To(HaveLen(0))
		ExpectNotFound(ctx, env.Client, nodeClaim, node)
	})
	It("will not consider a node with a terminating StatefulSet pod as empty", func() {
		// assign the nodeclaims to the least expensive offering so we don't get a replacement
		nodeClaim.Labels = lo.Assign(nodeClaim.Labels, map[string]string{
			corev1.LabelInstanceTypeStable: leastExpensiveInstance.Name,
			v1.CapacityTypeLabelKey:        leastExpensiveOffering.Requirements.Get(v1.CapacityTypeLabelKey).Any(),
			corev1.LabelTopologyZone:       leastExpensiveOffering.Requirements.Get(corev1.LabelTopologyZone).Any(),
		})
		node.Labels = lo.Assign(node.Labels, map[string]string{
			corev1.LabelInstanceTypeStable: leastExpensiveInstance.Name,
			v1.CapacityTypeLabelKey:        leastExpensiveOffering.Requirements.Get(v1.CapacityTypeLabelKey).Any(),
			corev1.LabelTopologyZone:       leastExpensiveOffering.Requirements.Get(corev1.LabelTopologyZone).Any(),
		})

		ss := test.StatefulSet()
		ExpectApplied(ctx, env.Client, ss, nodeClaim, node, nodePool)

		// Pod owned by a StatefulSet
		pod := test.Pod(test.PodOptions{
			ObjectMeta: metav1.ObjectMeta{
				OwnerReferences: []metav1.OwnerReference{
					{
						APIVersion:         "apps/v1",
						Kind:               "StatefulSet",
						Name:               ss.Name,
						UID:                ss.UID,
						Controller:         new(true),
						BlockOwnerDeletion: new(true),
					},
				},
			},
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
		})
		ExpectApplied(ctx, env.Client, pod)

		ExpectManualBinding(ctx, env.Client, pod, node)

		// Trigger an eviction to set the deletion timestamp but not delete the pod
		ExpectEvicted(ctx, env.Client, pod)
		ExpectExists(ctx, env.Client, pod)

		// inform cluster state about nodes and nodeclaims
		ExpectMakeNodesAndNodeClaimsInitializedAndStateUpdated(ctx, env.Client, env.Clock, nodeStateController, nodeClaimStateController, []*corev1.Node{node}, []*v1.NodeClaim{nodeClaim})

		ExpectSingletonReconciled(ctx, disruptionController)
		cmds := queue.GetCommands()
		Expect(cmds).To(HaveLen(0))

		// Cascade any deletion of the nodeclaim to the node
		ExpectNodeClaimsCascadeDeletion(ctx, env.Client, nodeClaim)

		// we shouldn't delete the node due to emptiness with a statefulset terminating pod
		Expect(ExpectNodeClaims(ctx, env.Client)).To(HaveLen(1))
		Expect(ExpectNodes(ctx, env.Client)).To(HaveLen(1))
		ExpectExists(ctx, env.Client, nodeClaim)
		ExpectExists(ctx, env.Client, node)
	})
	It("should wait for the node TTL for empty nodes before consolidating", func() {
		disruptionController = disruption.NewController(ctx, env.Clock, env.Client, prov, cloudProvider, recorder, cluster, queue, clusterCost, disruption.WithMethods(NewMethodsWithRealValidator()...))
		ExpectApplied(ctx, env.Client, nodeClaims[0], nodes[0], nodePool)

		// inform cluster state about nodes and nodeclaims
		ExpectMakeNodesAndNodeClaimsInitializedAndStateUpdated(ctx, env.Client, env.Clock, nodeStateController, nodeClaimStateController, []*corev1.Node{nodes[0]}, []*v1.NodeClaim{nodeClaims[0]})

		finished := atomic.Bool{}
		ExpectParallelized(
			func() {
				defer finished.Store(true)
				ExpectSingletonReconciled(ctx, disruptionController)
			},
			func() {
				// wait for the controller to block on the validation timeout
				Eventually(env.Clock.HasWaiters, time.Second*10).Should(BeTrue())
				// controller should be blocking during the timeout
				Expect(finished.Load()).To(BeFalse())
				// and the node should not be deleted yet
				ExpectExists(ctx, env.Client, nodeClaims[0])
				// advance the clock so that the timeout expires
				env.Clock.Step(31 * time.Second)
				// controller should finish
				Eventually(finished.Load, 10*time.Second).Should(BeTrue())
			},
		)
		// Process the item so that the nodes can be deleted
		ExpectObjectReconciled(ctx, env.Client, queue, nodeClaim)

		// Cascade any deletion of the nodeclaim to the node
		ExpectNodeClaimsCascadeDeletion(ctx, env.Client, nodeClaims[0])

		// nodeclaim should be deleted after the TTL due to emptiness
		Expect(ExpectNodeClaims(ctx, env.Client)).To(HaveLen(0))
		Expect(ExpectNodes(ctx, env.Client)).To(HaveLen(0))
		ExpectNotFound(ctx, env.Client, nodeClaims[0], nodes[0])
	})
	Context("Static NodePool", func() {
		It("should not consolidate static NodePool nodes", func() {
			staticNp := test.StaticNodePool(v1.NodePool{
				Spec: v1.NodePoolSpec{
					Replicas:   new(int64(2)), // Static nodepool with 2 desired replica
					Disruption: v1.Disruption{},
				},
			})

			nodeClaims, nodes := test.NodeClaimsAndNodes(2, v1.NodeClaim{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						v1.NodePoolLabelKey:        staticNp.Name,
						v1.NodeInitializedLabelKey: "true",
					},
				},
				Status: v1.NodeClaimStatus{
					Capacity: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("10"),
						corev1.ResourceMemory: resource.MustParse("1000Mi"),
						corev1.ResourcePods:   resource.MustParse("2"),
					},
				},
			})
			for _, nc := range nodeClaims {
				nc.StatusConditions().SetTrue(v1.ConditionTypeConsolidatable)
			}
			c := disruption.MakeConsolidation(env.Clock, cluster, env.Client, prov, cloudProvider, recorder, queue)
			emptyConsolidation := disruption.NewEmptiness(c)
			singleNodeConsolidation := disruption.NewSingleNodeConsolidation(c)
			multiNodeConsolidation := disruption.NewMultiNodeConsolidation(c)

			ExpectApplied(ctx, env.Client, staticNp, nodeClaims[0], nodeClaims[1], nodes[0], nodes[1])

			// inform cluster state about nodes and nodeClaims
			ExpectMakeNodesAndNodeClaimsInitializedAndStateUpdated(ctx, env.Client, env.Clock, nodeStateController, nodeClaimStateController, []*corev1.Node{nodes[0], nodes[1]}, []*v1.NodeClaim{nodeClaims[0], nodeClaims[1]})

			candidates, err := disruption.GetCandidates(ctx, cluster, env.Client, recorder, env.Clock, cloudProvider, emptyConsolidation.ShouldDisrupt, emptyConsolidation.Class(), queue)
			Expect(err).To(Succeed())
			Expect(candidates).To(HaveLen(0))

			candidates, err = disruption.GetCandidates(ctx, cluster, env.Client, recorder, env.Clock, cloudProvider, singleNodeConsolidation.ShouldDisrupt, singleNodeConsolidation.Class(), queue)
			Expect(err).To(Succeed())
			Expect(candidates).To(HaveLen(0))

			candidates, err = disruption.GetCandidates(ctx, cluster, env.Client, recorder, env.Clock, cloudProvider, multiNodeConsolidation.ShouldDisrupt, multiNodeConsolidation.Class(), queue)
			Expect(err).To(Succeed())
			Expect(candidates).To(HaveLen(0))
		})
	})
	Context("Buffer pod protection", func() {
		It("should not disrupt a node that hosts virtual buffer pods", func() {
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node)
			ExpectMakeNodesAndNodeClaimsInitializedAndStateUpdated(ctx, env.Client, env.Clock, nodeStateController, nodeClaimStateController, []*corev1.Node{node}, []*v1.NodeClaim{nodeClaim})

			// Mark the node as hosting buffer pods
			cluster.UpdateBufferPodCounts(map[string]int{
				node.Spec.ProviderID: 3,
			})

			ExpectSingletonReconciled(ctx, disruptionController)

			// Node should NOT be deleted because it hosts buffer capacity
			Expect(ExpectNodeClaims(ctx, env.Client)).To(HaveLen(1))
			Expect(ExpectNodes(ctx, env.Client)).To(HaveLen(1))
			ExpectExists(ctx, env.Client, nodeClaim)
		})

		It("should disrupt a node once buffer pods are cleared", func() {
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node)
			ExpectMakeNodesAndNodeClaimsInitializedAndStateUpdated(ctx, env.Client, env.Clock, nodeStateController, nodeClaimStateController, []*corev1.Node{node}, []*v1.NodeClaim{nodeClaim})

			// First: mark node as hosting buffer pods
			cluster.UpdateBufferPodCounts(map[string]int{
				node.Spec.ProviderID: 2,
			})

			ExpectSingletonReconciled(ctx, disruptionController)
			Expect(ExpectNodeClaims(ctx, env.Client)).To(HaveLen(1))

			// Now: buffer consumed (real pods took the space, or buffer deleted). Step the clock so the change
			// marks the cluster unconsolidated after the first pass marked it consolidated.
			env.Clock.Step(time.Second)
			cluster.UpdateBufferPodCounts(map[string]int{})

			ExpectSingletonReconciled(ctx, disruptionController)
			ExpectObjectReconciled(ctx, env.Client, queue, nodeClaim)
			ExpectNodeClaimsCascadeDeletion(ctx, env.Client, nodeClaim)

			// Node should now be deleted
			Expect(ExpectNodeClaims(ctx, env.Client)).To(HaveLen(0))
			Expect(ExpectNodes(ctx, env.Client)).To(HaveLen(0))
		})

		It("should only protect the specific node with buffer pods, not others", func() {
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node, nodeClaim2, node2)
			ExpectMakeNodesAndNodeClaimsInitializedAndStateUpdated(ctx, env.Client, env.Clock, nodeStateController, nodeClaimStateController, []*corev1.Node{node, node2}, []*v1.NodeClaim{nodeClaim, nodeClaim2})

			// Only node1 hosts buffer pods
			cluster.UpdateBufferPodCounts(map[string]int{
				node.Spec.ProviderID: 1,
			})

			ExpectSingletonReconciled(ctx, disruptionController)
			ExpectObjectReconciled(ctx, env.Client, queue, nodeClaim2)
			ExpectNodeClaimsCascadeDeletion(ctx, env.Client, nodeClaim2)

			// node2 should be deleted (no buffer), node1 should remain
			Expect(ExpectNodeClaims(ctx, env.Client)).To(HaveLen(1))
			ExpectExists(ctx, env.Client, nodeClaim)
			ExpectNotFound(ctx, env.Client, nodeClaim2)
		})

		It("should not consider a node with real pods AND buffer pods as empty", func() {
			pod := test.Pod()
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node, pod)
			ExpectManualBinding(ctx, env.Client, pod, node)
			ExpectMakeNodesAndNodeClaimsInitializedAndStateUpdated(ctx, env.Client, env.Clock, nodeStateController, nodeClaimStateController, []*corev1.Node{node}, []*v1.NodeClaim{nodeClaim})

			// Node has both real pods and buffer pods
			cluster.UpdateBufferPodCounts(map[string]int{
				node.Spec.ProviderID: 2,
			})

			ExpectSingletonReconciled(ctx, disruptionController)

			// Node should NOT be empty-deleted (it has real pods)
			Expect(ExpectNodeClaims(ctx, env.Client)).To(HaveLen(1))
			ExpectExists(ctx, env.Client, nodeClaim)
		})

		It("should protect multiple nodes that each host buffer pods", func() {
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node, nodeClaim2, node2)
			ExpectMakeNodesAndNodeClaimsInitializedAndStateUpdated(ctx, env.Client, env.Clock, nodeStateController, nodeClaimStateController, []*corev1.Node{node, node2}, []*v1.NodeClaim{nodeClaim, nodeClaim2})

			// Both nodes host buffer pods
			cluster.UpdateBufferPodCounts(map[string]int{
				node.Spec.ProviderID:  2,
				node2.Spec.ProviderID: 3,
			})

			ExpectSingletonReconciled(ctx, disruptionController)

			// Neither node should be deleted
			Expect(ExpectNodeClaims(ctx, env.Client)).To(HaveLen(2))
			ExpectExists(ctx, env.Client, nodeClaim)
			ExpectExists(ctx, env.Client, nodeClaim2)
		})

		It("should not protect a node with zero buffer pod count", func() {
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node)
			ExpectMakeNodesAndNodeClaimsInitializedAndStateUpdated(ctx, env.Client, env.Clock, nodeStateController, nodeClaimStateController, []*corev1.Node{node}, []*v1.NodeClaim{nodeClaim})

			// Buffer pods were cleared (count = 0 explicitly)
			cluster.UpdateBufferPodCounts(map[string]int{
				node.Spec.ProviderID: 0,
			})

			ExpectSingletonReconciled(ctx, disruptionController)
			ExpectObjectReconciled(ctx, env.Client, queue, nodeClaim)
			ExpectNodeClaimsCascadeDeletion(ctx, env.Client, nodeClaim)

			// Node should be deleted — zero buffer pods means it's empty
			Expect(ExpectNodeClaims(ctx, env.Client)).To(HaveLen(0))
		})
	})
	Context("Buffer pods that fit on other nodes", func() {
		var bufferCtx context.Context
		var large, small *cloudprovider.InstanceType
		var largeNodeClaim, smallNodeClaim *v1.NodeClaim
		var largeNode, smallNode *corev1.Node

		BeforeEach(func() {
			bufferCtx = capacityBufferContext()
			large, small = onDemandInstanceType("large", "8", 0.318), onDemandInstanceType("small", "4", 0.179)
			cloudProvider.InstanceTypes = []*cloudprovider.InstanceType{large, small}
			largeNodeClaim, largeNode = consolidatableNodeClaimAndNode(nodePool, large)
			smallNodeClaim, smallNode = consolidatableNodeClaimAndNode(nodePool, small)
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

		It("should disrupt a node whose buffer pods fit on another node", func() {
			applySplitBuffer()

			ExpectSingletonReconciled(bufferCtx, disruptionController)

			cmds := queue.GetCommands()
			Expect(cmds).To(HaveLen(1))
			Expect(cmds[0].SourceNodeNames()).To(ConsistOf(smallNode.Name))
		})
		It("should not disrupt nodes whose buffer pods don't fit on other nodes", func() {
			medium := onDemandInstanceType("medium", "8", 0.318)
			cloudProvider.InstanceTypes = []*cloudprovider.InstanceType{medium}
			nodeClaim1, node1 := consolidatableNodeClaimAndNode(nodePool, medium)
			nodeClaim2, node2 := consolidatableNodeClaimAndNode(nodePool, medium)
			// Each node holds two of the four 3 CPU buffer pods
			applyBufferNodes(bufferCtx, append(capacityBuffer("buffer", "3", 4), nodePool, nodeClaim1, node1, nodeClaim2, node2), nil, []*corev1.Node{node1, node2}, []*v1.NodeClaim{nodeClaim1, nodeClaim2})
			cluster.UpdateBufferPodCounts(map[string]int{node1.Spec.ProviderID: 2, node2.Spec.ProviderID: 2})
			simulations := schedulingSimulations()

			ExpectSingletonReconciled(bufferCtx, disruptionController)

			Expect(queue.GetCommands()).To(BeEmpty())
			Expect(recorder.DetectedEvent(fmt.Sprintf("Node %q has buffer pods that don't fit on other nodes", node1.Name))).To(BeTrue())
			Expect(recorder.DetectedEvent(fmt.Sprintf("Node %q has buffer pods that don't fit on other nodes", node2.Name))).To(BeTrue())
			// Each node has 2 CPU left, so a 3 CPU buffer pod has nowhere to go and only the baseline is simulated
			Expect(schedulingSimulations() - simulations).To(BeEquivalentTo(1))
		})
		It("should count smaller pods that could move elsewhere as room for buffer pods", func() {
			// Name the nodes so the scheduler fills the small node first
			smallNode.Name, largeNode.Name = "a-"+smallNode.Name, "b-"+largeNode.Name
			smallNodeClaim.Status.NodeName, largeNodeClaim.Status.NodeName = smallNode.Name, largeNode.Name
			pendingPods := lo.Times(3, func(_ int) client.Object {
				return test.UnschedulablePod(test.PodOptions{
					ResourceRequirements: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2")}},
				})
			})
			// The two 3 CPU buffer pods go one on each node. The large node then takes two of the 2 CPU pending pods and
			// has 1 CPU left, but those pending pods can move to a new node to make room for the small node's buffer pod.
			ExpectApplied(bufferCtx, env.Client, append(capacityBuffer("buffer", "3", 2), append(pendingPods, nodePool, largeNodeClaim, largeNode, smallNodeClaim, smallNode)...)...)
			ExpectMakeNodesAndNodeClaimsInitializedAndStateUpdated(bufferCtx, env.Client, env.Clock, nodeStateController, nodeClaimStateController, []*corev1.Node{largeNode, smallNode}, []*v1.NodeClaim{largeNodeClaim, smallNodeClaim})
			cluster.UpdateBufferPodCounts(map[string]int{largeNode.Spec.ProviderID: 1, smallNode.Spec.ProviderID: 1})

			ExpectSingletonReconciled(bufferCtx, disruptionController)

			cmds := queue.GetCommands()
			Expect(cmds).To(HaveLen(1))
			Expect(cmds[0].SourceNodeNames()).To(ConsistOf(smallNode.Name))
		})
		It("should not let other buffers or pending pods that can't use existing nodes block the disruption", func() {
			// No instance type fits the other buffer's pod, and the pending pod needs a new node
			cloudProvider.InstanceTypes = append(cloudProvider.InstanceTypes, onDemandInstanceType("xlarge", "16", 0.6))
			applySplitBuffer(append(capacityBuffer("unschedulable", "100", 1), test.UnschedulablePod(test.PodOptions{
				ResourceRequirements: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("12")}},
			}))...)

			ExpectSingletonReconciled(bufferCtx, disruptionController)

			cmds := queue.GetCommands()
			Expect(cmds).To(HaveLen(1))
			Expect(cmds[0].SourceNodeNames()).To(ConsistOf(smallNode.Name))
		})
		It("should move buffer pods onto a node that is still within consolidateAfter", func() {
			nodePool.Spec.Disruption.ConsolidateAfter = v1.MustParseNillableDuration("5m")
			large = onDemandInstanceType("large", "16", 0.6)
			cloudProvider.InstanceTypes = []*cloudprovider.InstanceType{large, small}
			largeNodeClaim, largeNode = consolidatableNodeClaimAndNode(nodePool, large)
			// A pod just landed on the large node, so it is within consolidateAfter
			largeNodeClaim.Status.LastPodEventTime = metav1.NewTime(env.Clock.Now())
			pod := doNotDisruptPod("2")
			applySplitBuffer(pod)
			ExpectManualBinding(bufferCtx, env.Client, pod, largeNode)
			ExpectMakeNodesAndNodeClaimsInitializedAndStateUpdated(bufferCtx, env.Client, env.Clock, nodeStateController, nodeClaimStateController, []*corev1.Node{largeNode}, []*v1.NodeClaim{largeNodeClaim})

			ExpectSingletonReconciled(bufferCtx, disruptionController)

			cmds := queue.GetCommands()
			Expect(cmds).To(HaveLen(1))
			Expect(cmds[0].SourceNodeNames()).To(ConsistOf(smallNode.Name))
		})
		It("should check buffer nodes that can all go together in one simulation", func() {
			large = onDemandInstanceType("large", "16", 0.6)
			cloudProvider.InstanceTypes = []*cloudprovider.InstanceType{large, small}
			largeNodeClaim, largeNode = consolidatableNodeClaimAndNode(nodePool, large)
			// Three small nodes each hold one buffer pod, and the large node has room for all three
			var nodes []*corev1.Node
			var nodeClaims []*v1.NodeClaim
			objects := capacityBuffer("buffer", "1800m", 3)
			counts := map[string]int{}
			for range 3 {
				nc, n := consolidatableNodeClaimAndNode(nodePool, small)
				nodes, nodeClaims, objects = append(nodes, n), append(nodeClaims, nc), append(objects, nc, n)
				counts[n.Spec.ProviderID] = 1
			}
			applyBufferNodes(bufferCtx, append(objects, nodePool, largeNodeClaim, largeNode), map[*corev1.Pod]*corev1.Node{doNotDisruptPod("1"): largeNode},
				append(nodes, largeNode), append(nodeClaims, largeNodeClaim))
			cluster.UpdateBufferPodCounts(counts)
			simulations := schedulingSimulations()

			ExpectSingletonReconciled(bufferCtx, disruptionController)

			cmds := queue.GetCommands()
			Expect(cmds).To(HaveLen(1))
			Expect(cmds[0].SourceNodeNames()).To(ConsistOf(lo.Map(nodes, func(n *corev1.Node, _ int) string { return n.Name })))
			// The baseline, one simulation for all three nodes, and the re-check after validation
			Expect(schedulingSimulations() - simulations).To(BeEquivalentTo(3))
		})
		It("should check buffer pods against the nodes left after removing empty nodes without buffer pods", func() {
			nodeClaim1, node1 := consolidatableNodeClaimAndNode(nodePool, large)
			nodeClaim2, node2 := consolidatableNodeClaimAndNode(nodePool, large)
			applyBufferNodes(bufferCtx, append(capacityBuffer("buffer", "1", 4), nodePool, nodeClaim1, node1, nodeClaim2, node2), nil, []*corev1.Node{node1, node2}, []*v1.NodeClaim{nodeClaim1, nodeClaim2})
			// node2 could hold the buffer, but it is empty itself, so it goes first
			cluster.UpdateBufferPodCounts(map[string]int{node1.Spec.ProviderID: 4})

			ExpectSingletonReconciled(bufferCtx, disruptionController)

			cmds := queue.GetCommands()
			Expect(cmds).To(HaveLen(1))
			Expect(cmds[0].SourceNodeNames()).To(ConsistOf(node2.Name))
		})
		It("should drop the nodes with buffer pods but keep other empty nodes when the buffer stops fitting during validation", func() {
			emptyNodeClaim, emptyNode := consolidatableNodeClaimAndNode(nodePool, small)
			applySplitBuffer(emptyNodeClaim, emptyNode)
			ExpectMakeNodesAndNodeClaimsInitializedAndStateUpdated(bufferCtx, env.Client, env.Clock, nodeStateController, nodeClaimStateController, []*corev1.Node{emptyNode}, []*v1.NodeClaim{emptyNodeClaim})
			// During validation, a pod takes room on the large node, so the buffer no longer fits there
			emptiness := disruption.NewEmptiness(disruption.MakeConsolidation(env.Clock, cluster, env.Client, prov, cloudProvider, recorder, queue), disruption.WithValidator(validatorFunc(func() {
				pod := doNotDisruptPod("2")
				applyBufferNodes(bufferCtx, nil, map[*corev1.Pod]*corev1.Node{pod: largeNode}, []*corev1.Node{largeNode}, []*v1.NodeClaim{largeNodeClaim})
			})))
			controller := disruption.NewController(bufferCtx, env.Clock, env.Client, prov, cloudProvider, recorder, cluster, queue, clusterCost, disruption.WithMethods(emptiness))

			ExpectSingletonReconciled(bufferCtx, controller)

			cmds := queue.GetCommands()
			Expect(cmds).To(HaveLen(1))
			Expect(cmds[0].SourceNodeNames()).To(ConsistOf(emptyNode.Name))
		})
		It("should not simulate nodes whose buffer pods only fit on nodes they can't schedule to", func() {
			medium, xlarge := onDemandInstanceType("medium", "8", 0.318), onDemandInstanceType("xlarge", "16", 0.6)
			cloudProvider.InstanceTypes = []*cloudprovider.InstanceType{medium, xlarge}
			otherNodePool := test.NodePool(v1.NodePool{Spec: v1.NodePoolSpec{Disruption: nodePool.Spec.Disruption}})
			nodeClaim1, node1 := consolidatableNodeClaimAndNode(nodePool, medium)
			nodeClaim2, node2 := consolidatableNodeClaimAndNode(nodePool, medium)
			otherNodeClaim, otherNode := consolidatableNodeClaimAndNode(otherNodePool, xlarge)
			// The other NodePool's node has room for a 3 CPU buffer pod, but the buffer only selects this NodePool
			buffer := capacityBuffer("buffer", "3", 4)
			buffer[0].(*corev1.PodTemplate).Template.Spec.NodeSelector = map[string]string{v1.NodePoolLabelKey: nodePool.Name}
			applyBufferNodes(bufferCtx, append(buffer, nodePool, otherNodePool, nodeClaim1, node1, nodeClaim2, node2, otherNodeClaim, otherNode), map[*corev1.Pod]*corev1.Node{doNotDisruptPod("1"): otherNode},
				[]*corev1.Node{node1, node2, otherNode}, []*v1.NodeClaim{nodeClaim1, nodeClaim2, otherNodeClaim})
			cluster.UpdateBufferPodCounts(map[string]int{node1.Spec.ProviderID: 2, node2.Spec.ProviderID: 2})
			simulations := schedulingSimulations()

			ExpectSingletonReconciled(bufferCtx, disruptionController)

			Expect(queue.GetCommands()).To(BeEmpty())
			Expect(schedulingSimulations() - simulations).To(BeEquivalentTo(1))
		})
		It("should not simulate when budgets block every node that hosts buffer pods", func() {
			nodePool.Spec.Disruption.Budgets = []v1.Budget{{Nodes: "0"}}
			applySplitBuffer()
			simulations := schedulingSimulations()

			ExpectSingletonReconciled(bufferCtx, disruptionController)

			Expect(queue.GetCommands()).To(BeEmpty())
			Expect(schedulingSimulations() - simulations).To(BeEquivalentTo(0))
		})
		It("should stop checking buffer pods after the timeout without marking the cluster consolidated", func() {
			disruption.EmptinessBufferTimeoutDuration = -time.Second
			DeferCleanup(func() { disruption.EmptinessBufferTimeoutDuration = time.Minute })
			applySplitBuffer()

			ExpectSingletonReconciled(bufferCtx, disruptionController)
			Expect(queue.GetCommands()).To(BeEmpty())

			// Nothing changed in the cluster, so the next pass only runs because the first didn't mark it consolidated
			disruption.EmptinessBufferTimeoutDuration = time.Minute
			ExpectSingletonReconciled(bufferCtx, disruptionController)

			cmds := queue.GetCommands()
			Expect(cmds).To(HaveLen(1))
			Expect(cmds[0].SourceNodeNames()).To(ConsistOf(smallNode.Name))
		})
	})
})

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

// validatorFunc runs the function during validation, then accepts the command unchanged
type validatorFunc func()

func (f validatorFunc) Validate(_ context.Context, cmd disruption.Command, _ time.Duration) (disruption.Command, error) {
	f()
	return cmd, nil
}
