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
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/cloudprovider/fake"
	"sigs.k8s.io/karpenter/pkg/controllers/disruption"
	"sigs.k8s.io/karpenter/pkg/events"
	"sigs.k8s.io/karpenter/pkg/operator/options"
	"sigs.k8s.io/karpenter/pkg/scheduling"
	"sigs.k8s.io/karpenter/pkg/test"
	. "sigs.k8s.io/karpenter/pkg/test/expectations"
)

var _ = Describe("Consolidation Splitting", func() {
	var nodePool *v1.NodePool
	var nodeClaim *v1.NodeClaim
	var node *corev1.Node
	var labels = map[string]string{"app": "split"}

	onDemand := func(price float64) cloudprovider.Offering {
		return cloudprovider.Offering{
			Available:  true,
			Compatible: true,
			Requirements: scheduling.NewLabelRequirements(map[string]string{
				v1.CapacityTypeLabelKey:  v1.CapacityTypeOnDemand,
				corev1.LabelTopologyZone: "test-zone-1",
			}),
			Price: price,
		}
	}
	instanceType := func(name, cpu string, price float64) *cloudprovider.InstanceType {
		return fake.NewInstanceType(name,
			fake.WithResources(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu), corev1.ResourcePods: resource.MustParse("32")}),
			fake.WithOfferings(onDemand(price)))
	}
	// setupWith puts one "large" node in the cluster running two 1-CPU pods with hostname anti-affinity, required or
	// preferred.
	setupWith := func(preferred bool, types ...*cloudprovider.InstanceType) []*corev1.Pod {
		cloudProvider.InstanceTypes = types
		ExpectSingletonReconciled(ctx, pricingController)
		nodePool = test.NodePool(v1.NodePool{Spec: v1.NodePoolSpec{Disruption: v1.Disruption{
			ConsolidationPolicy: v1.ConsolidationPolicyWhenEmptyOrUnderutilized,
			Budgets:             []v1.Budget{{Nodes: "100%"}},
			ConsolidateAfter:    v1.MustParseNillableDuration("0s"),
		}}})
		nodeClaim, node = test.NodeClaimAndNode(v1.NodeClaim{
			ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{
				v1.NodePoolLabelKey:            nodePool.Name,
				corev1.LabelInstanceTypeStable: "large",
				v1.CapacityTypeLabelKey:        v1.CapacityTypeOnDemand,
				corev1.LabelTopologyZone:       "test-zone-1",
			}},
			Status: v1.NodeClaimStatus{Allocatable: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("16"), corev1.ResourcePods: resource.MustParse("32")}},
		})
		nodeClaim.StatusConditions().SetTrue(v1.ConditionTypeConsolidatable)
		rs := test.ReplicaSet()
		ExpectApplied(ctx, env.Client, rs)
		term := corev1.PodAffinityTerm{LabelSelector: &metav1.LabelSelector{MatchLabels: labels}, TopologyKey: corev1.LabelHostname}
		podOpts := test.PodOptions{
			ResourceRequirements: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")}},
			ObjectMeta: metav1.ObjectMeta{Labels: labels, OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "apps/v1", Kind: "ReplicaSet", Name: rs.Name, UID: rs.UID, Controller: lo.ToPtr(true), BlockOwnerDeletion: lo.ToPtr(true),
			}}},
		}
		// The pods share a node today (the rule was added later, or a preference was relaxed at launch), but the
		// scheduling simulation puts them on separate nodes if they move.
		if preferred {
			podOpts.PodAntiPreferences = []corev1.WeightedPodAffinityTerm{{Weight: 100, PodAffinityTerm: term}}
		} else {
			podOpts.PodAntiRequirements = []corev1.PodAffinityTerm{term}
		}
		pods := test.Pods(2, podOpts)
		ExpectApplied(ctx, env.Client, pods[0], pods[1], nodeClaim, node, nodePool)
		ExpectManualBinding(ctx, env.Client, pods[0], node)
		ExpectManualBinding(ctx, env.Client, pods[1], node)
		ExpectMakeNodesAndNodeClaimsInitializedAndStateUpdated(ctx, env.Client, env.Clock, nodeStateController, nodeClaimStateController, []*corev1.Node{node}, []*v1.NodeClaim{nodeClaim})
		return pods
	}
	setup := func(types ...*cloudprovider.InstanceType) []*corev1.Pod { return setupWith(false, types...) }
	withSplitting := func(enabled bool) {
		ctx = options.ToContext(ctx, test.Options(test.OptionsFields{FeatureGates: test.FeatureGates{ConsolidationSplitting: lo.ToPtr(enabled)}}))
	}
	worstPrice := func(r *disruption.Replacement) float64 {
		return lo.Max(lo.Map(r.InstanceTypeOptions, func(it *cloudprovider.InstanceType, _ int) float64 {
			return it.Offerings.Launchable().WorstLaunchPrice(r.Requirements)
		}))
	}

	It("doesn't split without the feature gate", func() {
		withSplitting(false)
		setup(instanceType("small", "2", 1), instanceType("large", "16", 10))
		ExpectSingletonReconciled(ctx, disruptionController)
		Expect(queue.GetCommands()).To(BeEmpty())
		Expect(recorder.DetectedEvent("Can't remove without creating 2 candidates")).To(BeTrue())
	})
	It("replaces one node with two cheaper nodes", func() {
		withSplitting(true)
		setup(instanceType("small", "2", 1), instanceType("large", "16", 10))
		ExpectSingletonReconciled(ctx, disruptionController)

		cmds := queue.GetCommands()
		Expect(cmds).To(HaveLen(1))
		Expect(cmds[0].Candidates).To(HaveLen(1))
		Expect(cmds[0].Replacements).To(HaveLen(2))
		for _, r := range cmds[0].Replacements {
			Expect(lo.Map(r.InstanceTypeOptions, func(it *cloudprovider.InstanceType, _ int) string { return it.Name })).To(ConsistOf("small"))
		}
		Expect(cmds[0].EstimatedSavings()).To(BeNumerically("~", 8, 0.001))

		ExpectMakeNewNodeClaimsReady(ctx, env.Client, env.Clock, cluster, cloudProvider, cmds[0])
		ExpectObjectReconciled(ctx, env.Client, queue, cmds[0].Candidates[0].NodeClaim)
		ExpectNodeClaimsCascadeDeletion(ctx, env.Client, nodeClaim)
		ExpectNotFound(ctx, env.Client, nodeClaim, node)
		Expect(ExpectNodeClaims(ctx, env.Client)).To(HaveLen(2))
	})
	It("replaces one node with two cheaper nodes when the pods only prefer separate hosts", func() {
		withSplitting(true)
		setupWith(true, instanceType("small", "2", 1), instanceType("large", "16", 10))
		ExpectSingletonReconciled(ctx, disruptionController)
		cmds := queue.GetCommands()
		Expect(cmds).To(HaveLen(1))
		Expect(cmds[0].Replacements).To(HaveLen(2))
		Expect(cmds[0].EstimatedSavings()).To(BeNumerically("~", 8, 0.001))
	})
	It("doesn't split when the replacements cost as much as the node", func() {
		withSplitting(true)
		setup(instanceType("small", "2", 1), instanceType("large", "16", 2))
		ExpectSingletonReconciled(ctx, disruptionController)
		Expect(queue.GetCommands()).To(BeEmpty())
		Expect(recorder.Calls(events.Unconsolidatable)).To(BeNumerically(">", 0))
		Expect(recorder.DetectedEvent("Can't replace with 2 cheaper nodes")).To(BeTrue())
	})
	It("keeps the worst-case price of all replacements below the node's price", func() {
		withSplitting(true)
		// Several types could host each pod. Some are individually cheaper than the large node but too expensive once
		// two of them are needed.
		setup(
			instanceType("small", "2", 1),
			instanceType("medium", "4", 3),
			instanceType("xlarge", "8", 4.5),
			instanceType("xxlarge", "12", 6),
			instanceType("large", "16", 10),
		)
		ExpectSingletonReconciled(ctx, disruptionController)
		cmds := queue.GetCommands()
		Expect(cmds).To(HaveLen(1))
		Expect(cmds[0].Replacements).To(HaveLen(2))
		total := lo.SumBy(cmds[0].Replacements, worstPrice)
		Expect(total).To(BeNumerically("<", 10))
		// Each replacement's floor is small ($1), so each may cost up to $1 + ($10 - $2) / 2 = $5. small, medium and
		// xlarge stay; xxlarge ($6) and large go. The worst case is 2 x $4.50 = $9.
		Expect(total).To(BeNumerically("~", 9, 0.001))
	})
	It("leaves all-spot candidates to the existing spot-to-spot path", func() {
		withSplitting(true)
		spot := func(price float64) cloudprovider.Offering {
			o := onDemand(price)
			o.Requirements = scheduling.NewLabelRequirements(map[string]string{v1.CapacityTypeLabelKey: v1.CapacityTypeSpot, corev1.LabelTopologyZone: "test-zone-1"})
			return o
		}
		small := fake.NewInstanceType("small", fake.WithResources(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2"), corev1.ResourcePods: resource.MustParse("32")}), fake.WithOfferings(spot(1)))
		large := fake.NewInstanceType("large", fake.WithResources(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("16"), corev1.ResourcePods: resource.MustParse("32")}), fake.WithOfferings(spot(10)))
		cloudProvider.InstanceTypes = []*cloudprovider.InstanceType{small, large}
		setup(small, large)
		nodeClaim.Labels[v1.CapacityTypeLabelKey] = v1.CapacityTypeSpot
		node.Labels[v1.CapacityTypeLabelKey] = v1.CapacityTypeSpot
		ExpectApplied(ctx, env.Client, nodeClaim, node)
		ExpectMakeNodesAndNodeClaimsInitializedAndStateUpdated(ctx, env.Client, env.Clock, nodeStateController, nodeClaimStateController, []*corev1.Node{node}, []*v1.NodeClaim{nodeClaim})
		ExpectSingletonReconciled(ctx, disruptionController)
		Expect(queue.GetCommands()).To(BeEmpty())
	})
})
