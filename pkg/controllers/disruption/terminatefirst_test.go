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

	opmetrics "github.com/awslabs/operatorpkg/metrics"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/controllers/disruption"
	"sigs.k8s.io/karpenter/pkg/events"
	"sigs.k8s.io/karpenter/pkg/metrics"
	"sigs.k8s.io/karpenter/pkg/operator/options"
	"sigs.k8s.io/karpenter/pkg/scheduling"
	"sigs.k8s.io/karpenter/pkg/test"
	. "sigs.k8s.io/karpenter/pkg/test/expectations"
	"sigs.k8s.io/karpenter/pkg/utils/resources"
)

// instanceTypesErrorCloudProvider fails GetInstanceTypes for the named NodePools, so a disruption method given it hits a
// lookup error that candidate construction, which uses the unwrapped provider, doesn't.
type instanceTypesErrorCloudProvider struct {
	cloudprovider.CloudProvider
	nodePools []string
}

func (c *instanceTypesErrorCloudProvider) GetInstanceTypes(ctx context.Context, np *v1.NodePool) ([]*cloudprovider.InstanceType, error) {
	if np != nil && lo.Contains(c.nodePools, np.Name) {
		return nil, fmt.Errorf("injected instance type error")
	}
	return c.CloudProvider.GetInstanceTypes(ctx, np)
}

// Terminate-First Disruption (RFC kubernetes-sigs/karpenter#3203) end-to-end. A voluntary disruption of a
// capacity-constrained pool (a static NodePool at its replica count, or a reserved candidate whose reservation is
// full) issues a delete-only command and lets reactive provisioning refill the freed slot, instead of the
// replace-first it cannot stage.

var _ = Describe("TerminateFirstDrift", func() {
	// bindReschedulablePod places a ReplicaSet-owned (reschedulable) pod on the node so the scheduling simulation has a
	// workload to protect — the replacement it produces is what terminate-first suppresses.
	bindReschedulablePod := func(node *corev1.Node) {
		rs := test.ReplicaSet()
		ExpectApplied(ctx, env.Client, rs)
		Expect(env.Client.Get(ctx, client.ObjectKeyFromObject(rs), rs)).To(Succeed())
		pod := test.Pod(test.PodOptions{ObjectMeta: metav1.ObjectMeta{OwnerReferences: []metav1.OwnerReference{{
			APIVersion: "apps/v1", Kind: "ReplicaSet", Name: rs.Name, UID: rs.UID, Controller: new(true), BlockOwnerDeletion: new(true),
		}}}})
		ExpectApplied(ctx, env.Client, pod)
		ExpectManualBinding(ctx, env.Client, pod, node)
	}

	// bindAntiAffinityPods binds `count` reschedulable, ReplicaSet-owned pods to the node that cannot co-locate (host
	// anti-affinity), so rescheduling them requires `count` separate nodes.
	bindAntiAffinityPods := func(node *corev1.Node, count int) {
		rs := test.ReplicaSet()
		ExpectApplied(ctx, env.Client, rs)
		Expect(env.Client.Get(ctx, client.ObjectKeyFromObject(rs), rs)).To(Succeed())
		for range count {
			pod := test.Pod(test.PodOptions{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{"tf-spread": "x"},
					OwnerReferences: []metav1.OwnerReference{{
						APIVersion: "apps/v1", Kind: "ReplicaSet", Name: rs.Name, UID: rs.UID, Controller: new(true), BlockOwnerDeletion: new(true),
					}},
				},
				PodAntiRequirements: []corev1.PodAffinityTerm{{
					TopologyKey:   corev1.LabelHostname,
					LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"tf-spread": "x"}},
				}},
			})
			ExpectApplied(ctx, env.Client, pod)
			ExpectManualBinding(ctx, env.Client, pod, node)
		}
	}

	expectRebootedNotTerminatedFirst := func(cmds []disruption.Command, nodePool *v1.NodePool, nodeClaim *v1.NodeClaim, node *corev1.Node) {
		GinkgoHelper()
		Expect(cmds).To(HaveLen(1))
		Expect(cmds[0].Decision()).To(Equal(disruption.RebootDecision))
		Expect(cmds[0].TerminateFirstReason).To(BeEmpty())
		Expect(cmds[0].Replacements).To(BeEmpty())
		nc := ExpectExists(ctx, env.Client, nodeClaim)
		Expect(nc.DeletionTimestamp.IsZero()).To(BeTrue())
		Expect(nc.StatusConditions().Get(v1.ConditionTypeRebooting).IsTrue()).To(BeTrue())
		Expect(ExpectExists(ctx, env.Client, node).Spec.Taints).ToNot(ContainElement(v1.DisruptedNoScheduleTaint))
		_, found := FindMetricWithLabelValues(ExpectMetricName(disruption.TerminateFirstDecisionsTotal.(*opmetrics.PrometheusCounter)), map[string]string{metrics.NodePoolLabel: nodePool.Name})
		Expect(found).To(BeFalse())
		budgets, err := disruption.BuildDisruptionBudgetMapping(ctx, cluster, env.Clock, env.Client, cloudProvider, recorder, v1.DisruptionReasonDrifted)
		Expect(err).ToNot(HaveOccurred())
		Expect(budgets[nodePool.Name]).To(BeZero())
	}

	Context("StaticDrift", func() {
		var nodePool *v1.NodePool
		var nodeClaim *v1.NodeClaim
		var node *corev1.Node
		var staticDriftController *disruption.Controller

		BeforeEach(func() {
			nodePool = test.StaticNodePool(v1.NodePool{Spec: v1.NodePoolSpec{
				Replicas:   new(int64(1)),
				Disruption: v1.Disruption{Budgets: []v1.Budget{{Nodes: "100%"}}},
			}})
			nodeClaim, node = test.NodeClaimAndNode(v1.NodeClaim{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{
					v1.NodePoolLabelKey:            nodePool.Name,
					corev1.LabelInstanceTypeStable: mostExpensiveInstance.Name,
					v1.CapacityTypeLabelKey:        mostExpensiveOffering.Requirements.Get(v1.CapacityTypeLabelKey).Any(),
					corev1.LabelTopologyZone:       mostExpensiveOffering.Requirements.Get(corev1.LabelTopologyZone).Any(),
				}},
				Status: v1.NodeClaimStatus{
					ProviderID:  test.RandomProviderID(),
					Allocatable: map[corev1.ResourceName]resource.Quantity{corev1.ResourceCPU: resource.MustParse("32"), corev1.ResourcePods: resource.MustParse("100")},
				},
			})
			nodeClaim.StatusConditions().SetTrue(v1.ConditionTypeDrifted)
			staticDriftController = disruption.NewController(ctx, env.Clock, env.Client, prov, cloudProvider, recorder, cluster, queue, clusterCost,
				disruption.WithMethods(disruption.NewStaticDrift(env.Client, cluster, prov, cloudProvider, recorder, env.Clock, nodePoolBackoff)))
		})

		It("issues a delete-only command for a static NodePool at its node limit when TerminateFirstDrift is enabled", func() {
			ctx = options.ToContext(ctx, test.Options(test.OptionsFields{FeatureGates: test.FeatureGates{TerminateFirstDrift: new(true)}}))
			// At the node limit (limit == replicas == 1): the pool can't stage a replacement without bursting over the
			// limit, so terminate-first applies.
			nodePool.Spec.Limits = v1.Limits{resources.Node: resource.MustParse("1")}
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node)
			ExpectMakeNodesAndNodeClaimsInitializedAndStateUpdated(ctx, env.Client, env.Clock, nodeStateController, nodeClaimStateController, []*corev1.Node{node}, []*v1.NodeClaim{nodeClaim})

			ExpectSingletonReconciled(ctx, staticDriftController)

			cmds := queue.GetCommands()
			Expect(cmds).To(HaveLen(1))
			Expect(cmds[0].Decision()).To(Equal(disruption.TerminateFirstDecision))
			ExpectMetricCounterValue(disruption.TerminateFirstDecisionsTotal, 1, map[string]string{metrics.NodePoolLabel: nodePool.Name, metrics.ReasonLabel: "drifted", disruption.TerminateFirstReasonDim.Name: string(disruption.TerminateFirstStaticAtLimit)})
			Expect(cmds[0].Replacements).To(HaveLen(0))
		})

		It("reboots in place instead of terminating first at the node limit when the provider resolves drift with RebootNode", func() {
			enableRebootForDrift()
			ctx = options.ToContext(ctx, test.Options(test.OptionsFields{FeatureGates: test.FeatureGates{TerminateFirstDrift: new(true)}}))
			nodePool.Spec.Limits = v1.Limits{resources.Node: resource.MustParse("1")}
			cloudProvider.DriftStatuses[nodeClaim.Name] = rebootDriftStatus
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node)
			ExpectMakeNodesAndNodeClaimsInitializedAndStateUpdated(ctx, env.Client, env.Clock, nodeStateController, nodeClaimStateController, []*corev1.Node{node}, []*v1.NodeClaim{nodeClaim})

			cmds, err := computeCommands(disruption.NewStaticDrift(env.Client, cluster, prov, cloudProvider, recorder, env.Clock, nodePoolBackoff))

			Expect(err).ToNot(HaveOccurred())
			expectRebootedNotTerminatedFirst(cmds, nodePool, nodeClaim, node)
			// The reboot reserves no limits.nodes slot.
			Expect(cluster.NodePoolState.ReserveNodeCount(nodePool.Name, 2, 1)).To(BeEquivalentTo(int64(1)))
		})

		It("blocks instead of terminating first when the static NodePool at its node limit is NotReady", func() {
			ctx = options.ToContext(ctx, test.Options(test.OptionsFields{FeatureGates: test.FeatureGates{TerminateFirstDrift: new(true)}}))
			nodePool.Spec.Limits = v1.Limits{resources.Node: resource.MustParse("1")}
			nodePool.StatusConditions().SetFalse(v1.ConditionTypeValidationSucceeded, "NotReady", "NotReady")
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node)
			ExpectMakeNodesAndNodeClaimsInitializedAndStateUpdated(ctx, env.Client, env.Clock, nodeStateController, nodeClaimStateController, []*corev1.Node{node}, []*v1.NodeClaim{nodeClaim})

			ExpectSingletonReconciled(ctx, staticDriftController)

			Expect(queue.GetCommands()).To(HaveLen(0))
			Expect(recorder.DetectedEvent("static NodePool is at its node limit and cannot stage a replacement")).To(BeTrue())
		})

		It("replaces-first for a static NodePool below its node limit even when TerminateFirstDrift is enabled", func() {
			ctx = options.ToContext(ctx, test.Options(test.OptionsFields{FeatureGates: test.FeatureGates{TerminateFirstDrift: new(true)}}))
			// Below the node limit (limit 2 > replicas 1): the pool can stage a replacement without bursting over the
			// limit, so it replaces-first rather than terminating first even with the gate on.
			nodePool.Spec.Limits = v1.Limits{resources.Node: resource.MustParse("2")}
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node)
			ExpectMakeNodesAndNodeClaimsInitializedAndStateUpdated(ctx, env.Client, env.Clock, nodeStateController, nodeClaimStateController, []*corev1.Node{node}, []*v1.NodeClaim{nodeClaim})

			ExpectSingletonReconciled(ctx, staticDriftController)

			cmds := queue.GetCommands()
			Expect(cmds).To(HaveLen(1))
			Expect(cmds[0].Decision()).To(Equal(disruption.ReplaceDecision))
			Expect(cmds[0].Replacements).To(HaveLen(1))
		})

		It("replaces-first for a static NodePool when TerminateFirstDrift is disabled", func() {
			ctx = options.ToContext(ctx, test.Options(test.OptionsFields{FeatureGates: test.FeatureGates{TerminateFirstDrift: new(false)}}))
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node)
			ExpectMakeNodesAndNodeClaimsInitializedAndStateUpdated(ctx, env.Client, env.Clock, nodeStateController, nodeClaimStateController, []*corev1.Node{node}, []*v1.NodeClaim{nodeClaim})

			ExpectSingletonReconciled(ctx, staticDriftController)

			cmds := queue.GetCommands()
			Expect(cmds).To(HaveLen(1))
			Expect(cmds[0].Decision()).To(Equal(disruption.ReplaceDecision))
			Expect(cmds[0].Replacements).To(HaveLen(1))
		})

		// limits.nodes leaves headroom (limit 2 > replicas 1), but a reserved-only template can't launch a replacement
		// while its reservation is full, so a reserved candidate terminates first instead.
		Context("Capacity Reservations", func() {
			var reservationID string

			BeforeEach(func() {
				reservationID = "r-" + mostExpensiveInstance.Name
				mostExpensiveInstance.Requirements.Add(scheduling.NewRequirement(cloudprovider.ReservationIDLabel, corev1.NodeSelectorOpIn, reservationID))
				mostExpensiveInstance.Requirements.Get(v1.CapacityTypeLabelKey).Insert(v1.CapacityTypeReserved)
				nodePool.Spec.Limits = v1.Limits{resources.Node: resource.MustParse("2")}
				nodePool.Spec.Template.Spec.Requirements = []v1.NodeSelectorRequirementWithMinValues{
					{Key: corev1.LabelInstanceTypeStable, Operator: corev1.NodeSelectorOpIn, Values: []string{mostExpensiveInstance.Name}},
					{Key: v1.CapacityTypeLabelKey, Operator: corev1.NodeSelectorOpIn, Values: []string{v1.CapacityTypeReserved}},
				}
				nodeClaim.Labels[v1.CapacityTypeLabelKey] = v1.CapacityTypeReserved
				nodeClaim.Labels[cloudprovider.ReservationIDLabel] = reservationID
				node.Labels[v1.CapacityTypeLabelKey] = v1.CapacityTypeReserved
				node.Labels[cloudprovider.ReservationIDLabel] = reservationID
			})

			withReservation := func(capacity int) {
				mostExpensiveInstance.Offerings = append(mostExpensiveInstance.Offerings, &cloudprovider.Offering{
					Price:               mostExpensiveOffering.Price / 1_000_000.0,
					Available:           true,
					Compatible:          true,
					ReservationCapacity: capacity,
					Requirements: scheduling.NewLabelRequirements(map[string]string{
						v1.CapacityTypeLabelKey:          v1.CapacityTypeReserved,
						corev1.LabelTopologyZone:         mostExpensiveOffering.Requirements.Get(corev1.LabelTopologyZone).Any(),
						cloudprovider.ReservationIDLabel: reservationID,
					}),
				})
			}

			It("issues a delete-only command when the reservation is full", func() {
				ctx = options.ToContext(ctx, test.Options(test.OptionsFields{FeatureGates: test.FeatureGates{ReservedCapacity: new(true), TerminateFirstDrift: new(true)}}))
				withReservation(0)
				ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node)
				ExpectMakeNodesAndNodeClaimsInitializedAndStateUpdated(ctx, env.Client, env.Clock, nodeStateController, nodeClaimStateController, []*corev1.Node{node}, []*v1.NodeClaim{nodeClaim})

				ExpectSingletonReconciled(ctx, staticDriftController)

				cmds := queue.GetCommands()
				Expect(cmds).To(HaveLen(1))
				Expect(cmds[0].Decision()).To(Equal(disruption.TerminateFirstDecision))
				ExpectMetricCounterValue(disruption.TerminateFirstDecisionsTotal, 1, map[string]string{metrics.NodePoolLabel: nodePool.Name, metrics.ReasonLabel: "drifted", disruption.TerminateFirstReasonDim.Name: string(disruption.TerminateFirstNoReservedCapacity)})
				Expect(cmds[0].Replacements).To(HaveLen(0))
				// The delete-only path must not hold the limits.nodes slot it never uses.
				Expect(cluster.NodePoolState.ReserveNodeCount(nodePool.Name, 2, 1)).To(BeEquivalentTo(int64(1)))
			})

			// One NodePool's lookup failure must neither stop drift for the others nor leak the limits.nodes slots they reserve.
			It("still drifts other static NodePools when one NodePool's instance types can't be resolved", func() {
				ctx = options.ToContext(ctx, test.Options(test.OptionsFields{FeatureGates: test.FeatureGates{ReservedCapacity: new(true), TerminateFirstDrift: new(true)}}))
				withReservation(0)
				healthyPool := test.StaticNodePool(v1.NodePool{Spec: v1.NodePoolSpec{
					Replicas:   new(int64(1)),
					Limits:     v1.Limits{resources.Node: resource.MustParse("2")},
					Disruption: v1.Disruption{Budgets: []v1.Budget{{Nodes: "100%"}}},
				}})
				healthyNodeClaim, healthyNode := test.NodeClaimAndNode(v1.NodeClaim{
					ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{
						v1.NodePoolLabelKey:            healthyPool.Name,
						corev1.LabelInstanceTypeStable: mostExpensiveInstance.Name,
						v1.CapacityTypeLabelKey:        v1.CapacityTypeOnDemand,
						corev1.LabelTopologyZone:       mostExpensiveOffering.Requirements.Get(corev1.LabelTopologyZone).Any(),
					}},
					Status: v1.NodeClaimStatus{ProviderID: test.RandomProviderID()},
				})
				healthyNodeClaim.StatusConditions().SetTrue(v1.ConditionTypeDrifted)
				ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node, healthyPool, healthyNodeClaim, healthyNode)
				ExpectMakeNodesAndNodeClaimsInitializedAndStateUpdated(ctx, env.Client, env.Clock, nodeStateController, nodeClaimStateController,
					[]*corev1.Node{node, healthyNode}, []*v1.NodeClaim{nodeClaim, healthyNodeClaim})
				erroring := &instanceTypesErrorCloudProvider{CloudProvider: cloudProvider, nodePools: []string{nodePool.Name}}
				staticDriftController = disruption.NewController(ctx, env.Clock, env.Client, prov, cloudProvider, recorder, cluster, queue, clusterCost,
					disruption.WithMethods(disruption.NewStaticDrift(env.Client, cluster, prov, erroring, recorder, env.Clock, nodePoolBackoff)))

				ExpectSingletonReconciled(ctx, staticDriftController)

				cmds := queue.GetCommands()
				Expect(cmds).To(HaveLen(1))
				Expect(cmds[0].Decision()).To(Equal(disruption.ReplaceDecision))
				Expect(cmds[0].Candidates[0].NodeClaim.Name).To(Equal(healthyNodeClaim.Name))
			})

			// The on-demand fallback is only temporarily unavailable, so the NodePool waits for it instead of terminating first.
			It("replaces-first when the template's on-demand offerings are unavailable", func() {
				ctx = options.ToContext(ctx, test.Options(test.OptionsFields{FeatureGates: test.FeatureGates{ReservedCapacity: new(true), TerminateFirstDrift: new(true)}}))
				for _, o := range mostExpensiveInstance.Offerings {
					o.Available = false
				}
				withReservation(0)
				nodePool.Spec.Template.Spec.Requirements[1].Values = []string{v1.CapacityTypeReserved, v1.CapacityTypeOnDemand}
				ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node)
				ExpectMakeNodesAndNodeClaimsInitializedAndStateUpdated(ctx, env.Client, env.Clock, nodeStateController, nodeClaimStateController, []*corev1.Node{node}, []*v1.NodeClaim{nodeClaim})

				ExpectSingletonReconciled(ctx, staticDriftController)

				cmds := queue.GetCommands()
				Expect(cmds).To(HaveLen(1))
				Expect(cmds[0].Decision()).To(Equal(disruption.ReplaceDecision))
			})

			It("issues a delete-only command when the template's on-demand offerings are not Compatible", func() {
				ctx = options.ToContext(ctx, test.Options(test.OptionsFields{FeatureGates: test.FeatureGates{ReservedCapacity: new(true), TerminateFirstDrift: new(true)}}))
				for _, o := range mostExpensiveInstance.Offerings {
					o.Available = false
					o.Compatible = false
				}
				withReservation(0)
				nodePool.Spec.Template.Spec.Requirements[1].Values = []string{v1.CapacityTypeReserved, v1.CapacityTypeOnDemand}
				ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node)
				ExpectMakeNodesAndNodeClaimsInitializedAndStateUpdated(ctx, env.Client, env.Clock, nodeStateController, nodeClaimStateController, []*corev1.Node{node}, []*v1.NodeClaim{nodeClaim})

				ExpectSingletonReconciled(ctx, staticDriftController)

				cmds := queue.GetCommands()
				Expect(cmds).To(HaveLen(1))
				Expect(cmds[0].Decision()).To(Equal(disruption.TerminateFirstDecision))
				Expect(cmds[0].Replacements).To(HaveLen(0))
			})

			// e.g. a zone the type isn't offered in, or the NodeClass has no subnet in.
			It("issues a delete-only command when the template's on-demand offerings are unavailable only outside the instance type's zones", func() {
				ctx = options.ToContext(ctx, test.Options(test.OptionsFields{FeatureGates: test.FeatureGates{ReservedCapacity: new(true), TerminateFirstDrift: new(true)}}))
				zone := mostExpensiveOffering.Zone()
				mostExpensiveInstance.Requirements.Add(scheduling.NewRequirement(corev1.LabelTopologyZone, corev1.NodeSelectorOpIn, zone))
				mostExpensiveInstance.Offerings = []*cloudprovider.Offering{{
					Compatible:   true,
					Price:        mostExpensiveOffering.Price,
					Requirements: scheduling.NewLabelRequirements(map[string]string{v1.CapacityTypeLabelKey: v1.CapacityTypeOnDemand, corev1.LabelTopologyZone: zone + "-elsewhere"}),
				}}
				withReservation(0)
				nodePool.Spec.Template.Spec.Requirements[1].Values = []string{v1.CapacityTypeReserved, v1.CapacityTypeOnDemand}
				ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node)
				ExpectMakeNodesAndNodeClaimsInitializedAndStateUpdated(ctx, env.Client, env.Clock, nodeStateController, nodeClaimStateController, []*corev1.Node{node}, []*v1.NodeClaim{nodeClaim})

				ExpectSingletonReconciled(ctx, staticDriftController)

				cmds := queue.GetCommands()
				Expect(cmds).To(HaveLen(1))
				Expect(cmds[0].Decision()).To(Equal(disruption.TerminateFirstDecision))
				Expect(cmds[0].Replacements).To(HaveLen(0))
			})

			// The fake's offerings carry no instance-type label, as on AWS, so only filtering instance types by the template
			// keeps a reservation outside the template from counting as capacity for the replacement.
			It("treats the reservations as full when only an instance type outside the template has capacity", func() {
				ctx = options.ToContext(ctx, test.Options(test.OptionsFields{FeatureGates: test.FeatureGates{ReservedCapacity: new(true), TerminateFirstDrift: new(true)}}))
				withReservation(0)
				leastExpensiveInstance.Offerings = append(leastExpensiveInstance.Offerings, &cloudprovider.Offering{
					Price:               leastExpensiveOffering.Price / 1_000_000.0,
					Available:           true,
					Compatible:          true,
					ReservationCapacity: 1,
					Requirements: scheduling.NewLabelRequirements(map[string]string{
						v1.CapacityTypeLabelKey:          v1.CapacityTypeReserved,
						corev1.LabelTopologyZone:         mostExpensiveOffering.Requirements.Get(corev1.LabelTopologyZone).Any(),
						cloudprovider.ReservationIDLabel: "r-other",
					}),
				})
				ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node)
				ExpectMakeNodesAndNodeClaimsInitializedAndStateUpdated(ctx, env.Client, env.Clock, nodeStateController, nodeClaimStateController, []*corev1.Node{node}, []*v1.NodeClaim{nodeClaim})

				ExpectSingletonReconciled(ctx, staticDriftController)

				cmds := queue.GetCommands()
				Expect(cmds).To(HaveLen(1))
				Expect(cmds[0].Decision()).To(Equal(disruption.TerminateFirstDecision))
			})

			// Candidate order is arbitrary, so with a budget of 1 the one candidate that frees a usable slot must be moved
			// ahead of those that don't.
			It("terminates first the candidate holding an offered reservation slot ahead of those that don't", func() {
				ctx = options.ToContext(ctx, test.Options(test.OptionsFields{FeatureGates: test.FeatureGates{ReservedCapacity: new(true), TerminateFirstDrift: new(true)}}))
				withReservation(0)
				const unoffered = 20
				nodePool.Spec.Replicas = new(int64(unoffered + 1))
				nodePool.Spec.Limits = v1.Limits{resources.Node: resource.MustParse(fmt.Sprint(unoffered + 2))}
				nodePool.Spec.Disruption.Budgets = []v1.Budget{{Nodes: "1"}}
				nodeClaims, nodes := []*v1.NodeClaim{nodeClaim}, []*corev1.Node{node}
				for range unoffered {
					nc, n := test.NodeClaimAndNode(v1.NodeClaim{
						ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{
							v1.NodePoolLabelKey:              nodePool.Name,
							corev1.LabelInstanceTypeStable:   mostExpensiveInstance.Name,
							v1.CapacityTypeLabelKey:          v1.CapacityTypeReserved,
							corev1.LabelTopologyZone:         mostExpensiveOffering.Requirements.Get(corev1.LabelTopologyZone).Any(),
							cloudprovider.ReservationIDLabel: "r-canceled",
						}},
						Status: v1.NodeClaimStatus{ProviderID: test.RandomProviderID()},
					})
					nc.StatusConditions().SetTrue(v1.ConditionTypeDrifted)
					nodeClaims, nodes = append(nodeClaims, nc), append(nodes, n)
				}
				ExpectApplied(ctx, env.Client, nodePool)
				for i := range nodes {
					ExpectApplied(ctx, env.Client, nodeClaims[i], nodes[i])
				}
				ExpectMakeNodesAndNodeClaimsInitializedAndStateUpdated(ctx, env.Client, env.Clock, nodeStateController, nodeClaimStateController, nodes, nodeClaims)

				ExpectSingletonReconciled(ctx, staticDriftController)

				cmds := queue.GetCommands()
				Expect(cmds).To(HaveLen(1))
				Expect(cmds[0].Decision()).To(Equal(disruption.TerminateFirstDecision))
				Expect(cmds[0].Candidates[0].NodeClaim.Name).To(Equal(nodeClaim.Name))
			})

			// Only a reserved node holds a reservation slot, whatever reservation label it carries, so a NodePool with no
			// reserved candidates is still blocked rather than pre-spinning a replacement that can't launch.
			It("blocks a non-reserved node carrying a stale reservation label when the reservations are full", func() {
				ctx = options.ToContext(ctx, test.Options(test.OptionsFields{FeatureGates: test.FeatureGates{ReservedCapacity: new(true), TerminateFirstDrift: new(true)}}))
				withReservation(0)
				nodeClaim.Labels[v1.CapacityTypeLabelKey] = v1.CapacityTypeOnDemand
				node.Labels[v1.CapacityTypeLabelKey] = v1.CapacityTypeOnDemand
				ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node)
				ExpectMakeNodesAndNodeClaimsInitializedAndStateUpdated(ctx, env.Client, env.Clock, nodeStateController, nodeClaimStateController, []*corev1.Node{node}, []*v1.NodeClaim{nodeClaim})

				ExpectSingletonReconciled(ctx, staticDriftController)

				Expect(queue.GetCommands()).To(HaveLen(0))
				Expect(recorder.DetectedEvent("static NodePool's capacity reservations are full and cannot stage a replacement")).To(BeTrue())
			})

			It("blocks a node whose reservation is no longer offered when the reservations are full", func() {
				ctx = options.ToContext(ctx, test.Options(test.OptionsFields{FeatureGates: test.FeatureGates{ReservedCapacity: new(true), TerminateFirstDrift: new(true)}}))
				withReservation(0)
				nodeClaim.Labels[cloudprovider.ReservationIDLabel] = "r-canceled"
				node.Labels[cloudprovider.ReservationIDLabel] = "r-canceled"
				ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node)
				ExpectMakeNodesAndNodeClaimsInitializedAndStateUpdated(ctx, env.Client, env.Clock, nodeStateController, nodeClaimStateController, []*corev1.Node{node}, []*v1.NodeClaim{nodeClaim})

				ExpectSingletonReconciled(ctx, staticDriftController)

				Expect(queue.GetCommands()).To(HaveLen(0))
				Expect(recorder.DetectedEvent("static NodePool's capacity reservations are full and cannot stage a replacement")).To(BeTrue())
			})

			It("replaces-first when the reservation has capacity", func() {
				ctx = options.ToContext(ctx, test.Options(test.OptionsFields{FeatureGates: test.FeatureGates{ReservedCapacity: new(true), TerminateFirstDrift: new(true)}}))
				withReservation(1)
				ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node)
				ExpectMakeNodesAndNodeClaimsInitializedAndStateUpdated(ctx, env.Client, env.Clock, nodeStateController, nodeClaimStateController, []*corev1.Node{node}, []*v1.NodeClaim{nodeClaim})

				ExpectSingletonReconciled(ctx, staticDriftController)

				cmds := queue.GetCommands()
				Expect(cmds).To(HaveLen(1))
				Expect(cmds[0].Decision()).To(Equal(disruption.ReplaceDecision))
				Expect(cmds[0].Replacements).To(HaveLen(1))
			})

			It("replaces-first regardless of the reservation when TerminateFirstDrift is disabled", func() {
				ctx = options.ToContext(ctx, test.Options(test.OptionsFields{FeatureGates: test.FeatureGates{ReservedCapacity: new(true), TerminateFirstDrift: new(false)}}))
				withReservation(0)
				ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node)
				ExpectMakeNodesAndNodeClaimsInitializedAndStateUpdated(ctx, env.Client, env.Clock, nodeStateController, nodeClaimStateController, []*corev1.Node{node}, []*v1.NodeClaim{nodeClaim})

				ExpectSingletonReconciled(ctx, staticDriftController)

				cmds := queue.GetCommands()
				Expect(cmds).To(HaveLen(1))
				Expect(cmds[0].Decision()).To(Equal(disruption.ReplaceDecision))
				Expect(cmds[0].Replacements).To(HaveLen(1))
			})

			// A candidate that can only be reported blocked takes no budget, so it can't hold back a reboot behind it.
			It("reboots a candidate behind one that can't be replaced when the reservations are full", func() {
				enableRebootForDrift()
				ctx = options.ToContext(ctx, test.Options(test.OptionsFields{FeatureGates: test.FeatureGates{ReservedCapacity: new(true), TerminateFirstDrift: new(true)}}))
				withReservation(0)
				nodePool.Spec.Replicas = new(int64(2))
				nodePool.Spec.Limits = v1.Limits{resources.Node: resource.MustParse("3")}
				nodePool.Spec.Disruption.Budgets = []v1.Budget{{Nodes: "1"}}
				nodeClaim.Labels[v1.CapacityTypeLabelKey] = v1.CapacityTypeOnDemand
				node.Labels[v1.CapacityTypeLabelKey] = v1.CapacityTypeOnDemand
				rebootNodeClaim, rebootNode := test.NodeClaimAndNode(v1.NodeClaim{
					ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{
						v1.NodePoolLabelKey:            nodePool.Name,
						corev1.LabelInstanceTypeStable: mostExpensiveInstance.Name,
						v1.CapacityTypeLabelKey:        v1.CapacityTypeOnDemand,
						corev1.LabelTopologyZone:       mostExpensiveOffering.Requirements.Get(corev1.LabelTopologyZone).Any(),
					}},
					Status: v1.NodeClaimStatus{ProviderID: test.RandomProviderID()},
				})
				rebootNodeClaim.StatusConditions().SetTrue(v1.ConditionTypeDrifted)
				cloudProvider.DriftStatuses[nodeClaim.Name] = cloudprovider.DriftStatus{Action: cloudprovider.ReplaceNode, Reason: amiDrift}
				cloudProvider.DriftStatuses[rebootNodeClaim.Name] = rebootDriftStatus
				ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node, rebootNodeClaim, rebootNode)
				ExpectMakeNodesAndNodeClaimsInitializedAndStateUpdated(ctx, env.Client, env.Clock, nodeStateController, nodeClaimStateController, []*corev1.Node{node, rebootNode}, []*v1.NodeClaim{nodeClaim, rebootNodeClaim})

				cmds := computeCommandsInOrder(disruption.NewStaticDrift(env.Client, cluster, prov, cloudProvider, recorder, env.Clock, nodePoolBackoff),
					func(c *disruption.Candidate) bool { return c.NodeClaim.Name == nodeClaim.Name })

				Expect(cmds).To(HaveLen(1))
				Expect(cmds[0].Decision()).To(Equal(disruption.RebootDecision))
				Expect(cmds[0].Candidates[0].NodeClaim.Name).To(Equal(rebootNodeClaim.Name))
			})

			// A non-reserved candidate frees no reservation slot, so terminating it first wouldn't let the refill launch.
			It("only terminates reserved candidates first when the reservation is full", func() {
				ctx = options.ToContext(ctx, test.Options(test.OptionsFields{FeatureGates: test.FeatureGates{ReservedCapacity: new(true), TerminateFirstDrift: new(true)}}))
				withReservation(0)
				nodePool.Spec.Replicas = new(int64(2))
				nodePool.Spec.Limits = v1.Limits{resources.Node: resource.MustParse("3")}
				odNodeClaim, odNode := test.NodeClaimAndNode(v1.NodeClaim{
					ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{
						v1.NodePoolLabelKey:            nodePool.Name,
						corev1.LabelInstanceTypeStable: mostExpensiveInstance.Name,
						v1.CapacityTypeLabelKey:        v1.CapacityTypeOnDemand,
						corev1.LabelTopologyZone:       mostExpensiveOffering.Requirements.Get(corev1.LabelTopologyZone).Any(),
					}},
					Status: v1.NodeClaimStatus{ProviderID: test.RandomProviderID()},
				})
				odNodeClaim.StatusConditions().SetTrue(v1.ConditionTypeDrifted)
				ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node, odNodeClaim, odNode)
				ExpectMakeNodesAndNodeClaimsInitializedAndStateUpdated(ctx, env.Client, env.Clock, nodeStateController, nodeClaimStateController, []*corev1.Node{node, odNode}, []*v1.NodeClaim{nodeClaim, odNodeClaim})

				ExpectSingletonReconciled(ctx, staticDriftController)

				cmds := queue.GetCommands()
				Expect(cmds).To(HaveLen(1))
				Expect(cmds[0].Decision()).To(Equal(disruption.TerminateFirstDecision))
				Expect(cmds[0].Candidates[0].NodeClaim.Name).To(Equal(nodeClaim.Name))
				Expect(recorder.Calls(events.DisruptionBlocked)).To(BeNumerically(">", 0))
			})
		})
	})

	Context("Drift/Reserved", func() {
		var nodePool *v1.NodePool
		var nodeClaim *v1.NodeClaim
		var node *corev1.Node
		var driftController *disruption.Controller
		var reservationID string

		// setupReservedOffering appends a reserved offering to mostExpensiveInstance and constrains the NodePool to that
		// instance type. reservationCapacity is the remaining free slots (0 = full) and available reflects whether the
		// reservation is usable for non-capacity reasons — matching the provider model where Available is decoupled from
		// ReservationCapacity (full-but-healthy = available:true, cap:0; something-else-wrong = available:false).
		// capacityTypes are the capacity types the NodePool permits.
		setupReservedOffering := func(reservationCapacity int, available bool, capacityTypes ...string) {
			reservationID = "r-" + mostExpensiveInstance.Name
			mostExpensiveInstance.Requirements.Add(scheduling.NewRequirement(cloudprovider.ReservationIDLabel, corev1.NodeSelectorOpIn, reservationID))
			mostExpensiveInstance.Requirements.Get(v1.CapacityTypeLabelKey).Insert(v1.CapacityTypeReserved)
			mostExpensiveInstance.Offerings = append(mostExpensiveInstance.Offerings, &cloudprovider.Offering{
				Price:               mostExpensiveOffering.Price / 1_000_000.0,
				Available:           available,
				Compatible:          true,
				ReservationCapacity: reservationCapacity,
				Requirements: scheduling.NewLabelRequirements(map[string]string{
					v1.CapacityTypeLabelKey:          v1.CapacityTypeReserved,
					corev1.LabelTopologyZone:         mostExpensiveOffering.Requirements.Get(corev1.LabelTopologyZone).Any(),
					cloudprovider.ReservationIDLabel: reservationID,
				}),
			})
			ExpectSingletonReconciled(ctx, pricingController)

			nodePool = test.NodePool(v1.NodePool{Spec: v1.NodePoolSpec{
				Disruption: v1.Disruption{ConsolidateAfter: v1.MustParseNillableDuration("1h"), Budgets: []v1.Budget{{Nodes: "100%"}}},
				Template: v1.NodeClaimTemplate{Spec: v1.NodeClaimTemplateSpec{Requirements: []v1.NodeSelectorRequirementWithMinValues{
					{Key: corev1.LabelInstanceTypeStable, Operator: corev1.NodeSelectorOpIn, Values: []string{mostExpensiveInstance.Name}},
					{Key: v1.CapacityTypeLabelKey, Operator: corev1.NodeSelectorOpIn, Values: capacityTypes},
				}}},
			}})
			nodeClaim, node = test.NodeClaimAndNode(v1.NodeClaim{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{
					v1.NodePoolLabelKey:              nodePool.Name,
					corev1.LabelInstanceTypeStable:   mostExpensiveInstance.Name,
					v1.CapacityTypeLabelKey:          v1.CapacityTypeReserved,
					corev1.LabelTopologyZone:         mostExpensiveOffering.Requirements.Get(corev1.LabelTopologyZone).Any(),
					cloudprovider.ReservationIDLabel: reservationID,
				}},
				Status: v1.NodeClaimStatus{
					ProviderID:  test.RandomProviderID(),
					Allocatable: map[corev1.ResourceName]resource.Quantity{corev1.ResourceCPU: resource.MustParse("32"), corev1.ResourcePods: resource.MustParse("100")},
				},
			})
			nodeClaim.StatusConditions().SetTrue(v1.ConditionTypeDrifted)
			driftController = disruption.NewController(ctx, env.Clock, env.Client, prov, cloudProvider, recorder, cluster, queue, clusterCost,
				disruption.WithMethods(disruption.NewDrift(env.Client, cluster, prov, cloudProvider, recorder, env.Clock, nodePoolBackoff)))
		}

		It("issues a delete-only command when the reservation is full and there is no fallback", func() {
			ctx = options.ToContext(ctx, test.Options(test.OptionsFields{FeatureGates: test.FeatureGates{TerminateFirstDrift: new(true), ReservedCapacity: new(true)}}))
			setupReservedOffering(0, true, v1.CapacityTypeReserved) // full but healthy (row 1), reserved-only pool
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node)
			ExpectMakeNodesAndNodeClaimsInitializedAndStateUpdated(ctx, env.Client, env.Clock, nodeStateController, nodeClaimStateController, []*corev1.Node{node}, []*v1.NodeClaim{nodeClaim})
			bindReschedulablePod(node)
			ExpectReconcileSucceeded(ctx, nodeStateController, client.ObjectKeyFromObject(node))

			ExpectSingletonReconciled(ctx, driftController)

			cmds := queue.GetCommands()
			Expect(cmds).To(HaveLen(1))
			Expect(cmds[0].Decision()).To(Equal(disruption.TerminateFirstDecision))
			ExpectMetricCounterValue(disruption.TerminateFirstDecisionsTotal, 1, map[string]string{metrics.NodePoolLabel: nodePool.Name, metrics.ReasonLabel: "drifted", disruption.TerminateFirstReasonDim.Name: string(disruption.TerminateFirstNoReservedCapacity)})
			Expect(cmds[0].Replacements).To(HaveLen(0))
			// The delete-only command must carry the pass-2 (credit-back) Results — that's what Record uses to nominate
			// existing nodes for the freed pods. Pin the payload (kills the "drop Results" / "return pass-1" mutations):
			// pass 2 places the pod on the credited reservation as a reserved NodeClaim; pass-1/empty Results would not.
			Expect(cmds[0].Results.NewNodeClaims).To(HaveLen(1))
			Expect(cmds[0].Results.NewNodeClaims[0].Requirements.Get(v1.CapacityTypeLabelKey).Has(v1.CapacityTypeReserved)).To(BeTrue())
			Expect(cmds[0].Results.NewNodeClaims[0].Requirements.Get(cloudprovider.ReservationIDLabel).Has(reservationID)).To(BeTrue())
		})

		It("reboots a reserved node in a full reservation in place instead of terminating it first when the provider resolves drift with RebootNode", func() {
			enableRebootForDrift()
			ctx = options.ToContext(ctx, test.Options(test.OptionsFields{FeatureGates: test.FeatureGates{TerminateFirstDrift: new(true), ReservedCapacity: new(true)}}))
			setupReservedOffering(0, true, v1.CapacityTypeReserved) // full but healthy, reserved-only pool
			cloudProvider.DriftStatuses[nodeClaim.Name] = rebootDriftStatus
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node)
			ExpectMakeNodesAndNodeClaimsInitializedAndStateUpdated(ctx, env.Client, env.Clock, nodeStateController, nodeClaimStateController, []*corev1.Node{node}, []*v1.NodeClaim{nodeClaim})
			bindReschedulablePod(node)
			ExpectReconcileSucceeded(ctx, nodeStateController, client.ObjectKeyFromObject(node))

			cmds, err := computeCommands(disruption.NewDrift(env.Client, cluster, prov, cloudProvider, recorder, env.Clock, nodePoolBackoff))

			Expect(err).ToNot(HaveOccurred())
			expectRebootedNotTerminatedFirst(cmds, nodePool, nodeClaim, node)
		})

		// kubectl describe node shows this event, so it should say why the node goes first.
		It("says why the node goes before its replacement in the termination event", func() {
			ctx = options.ToContext(ctx, test.Options(test.OptionsFields{FeatureGates: test.FeatureGates{TerminateFirstDrift: new(true), ReservedCapacity: new(true)}}))
			setupReservedOffering(0, true, v1.CapacityTypeReserved) // full but healthy, reserved-only pool
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node)
			ExpectMakeNodesAndNodeClaimsInitializedAndStateUpdated(ctx, env.Client, env.Clock, nodeStateController, nodeClaimStateController, []*corev1.Node{node}, []*v1.NodeClaim{nodeClaim})
			bindReschedulablePod(node)
			ExpectReconcileSucceeded(ctx, nodeStateController, client.ObjectKeyFromObject(node))

			ExpectSingletonReconciled(ctx, driftController)
			cmds := queue.GetCommands()
			Expect(cmds).To(HaveLen(1))
			Expect(cmds[0].Decision()).To(Equal(disruption.TerminateFirstDecision))
			recorder.Reset()
			ExpectObjectReconciled(ctx, env.Client, queue, cmds[0].Candidates[0].NodeClaim)

			// The RFC allows a distinct reason or message, so check them together.
			nodeEvents := lo.FilterMap(recorder.Events(), func(e events.Event, _ int) (string, bool) {
				_, onNode := e.InvolvedObject.(*corev1.Node)
				return e.Reason + ": " + e.Message, onNode
			})
			Expect(nodeEvents).To(HaveLen(1))
			// A replace-first drift gets this event.
			Expect(nodeEvents[0]).NotTo(Equal(events.DisruptionTerminating + ": Disrupting Node: Drifted"))
			// Here the node goes first because its reservation is full.
			Expect(nodeEvents[0]).To(MatchRegexp(`(?i)reserv`))
		})

		It("does NOT terminate-first when more reschedulable pods need the reservation than the freed slot can hold", func() {
			ctx = options.ToContext(ctx, test.Options(test.OptionsFields{FeatureGates: test.FeatureGates{TerminateFirstDrift: new(true), ReservedCapacity: new(true)}}))
			setupReservedOffering(0, true, v1.CapacityTypeReserved) // full but healthy, reserved-only pool
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node)
			ExpectMakeNodesAndNodeClaimsInitializedAndStateUpdated(ctx, env.Client, env.Clock, nodeStateController, nodeClaimStateController, []*corev1.Node{node}, []*v1.NodeClaim{nodeClaim})
			// Two reschedulable pods that can't co-locate need two nodes, but crediting the candidate's reservation frees
			// only one slot. Pass 2 runs strict, so the surplus pod fails and we must NOT terminate-first — a fallback
			// pass-2 would phantom-schedule both and wrongly terminate-first. Pins strict-vs-fallback in pass 2 (G1).
			bindAntiAffinityPods(node, 2)
			ExpectReconcileSucceeded(ctx, nodeStateController, client.ObjectKeyFromObject(node))

			ExpectSingletonReconciled(ctx, driftController)
			Expect(queue.GetCommands()).To(HaveLen(0))
			Expect(recorder.Calls(events.DisruptionBlocked)).To(BeNumerically(">", 0)) // the candidate is reported Blocked, not silently skipped
		})

		It("does NOT terminate-first when the reservation is full AND otherwise unavailable (something else wrong)", func() {
			ctx = options.ToContext(ctx, test.Options(test.OptionsFields{FeatureGates: test.FeatureGates{TerminateFirstDrift: new(true), ReservedCapacity: new(true)}}))
			setupReservedOffering(0, false, v1.CapacityTypeReserved) // full AND unavailable (row 2): expiring / ICE'd / incompatible
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node)
			ExpectMakeNodesAndNodeClaimsInitializedAndStateUpdated(ctx, env.Client, env.Clock, nodeStateController, nodeClaimStateController, []*corev1.Node{node}, []*v1.NodeClaim{nodeClaim})
			bindReschedulablePod(node)
			ExpectReconcileSucceeded(ctx, nodeStateController, client.ObjectKeyFromObject(node))

			ExpectSingletonReconciled(ctx, driftController)

			// The offering is unavailable, so the simulation can't stage a reserved replacement and drift is Blocked.
			// Freeing the candidate's slot wouldn't fix an expiring/ICE'd reservation, so we must NOT terminate-first.
			Expect(queue.GetCommands()).To(HaveLen(0))
			Expect(recorder.Calls(events.DisruptionBlocked)).To(BeNumerically(">", 0)) // the candidate is reported Blocked, not silently skipped
		})

		It("does NOT drift when TerminateFirstDrift is disabled and the reservation is full with no fallback (Blocked)", func() {
			ctx = options.ToContext(ctx, test.Options(test.OptionsFields{FeatureGates: test.FeatureGates{TerminateFirstDrift: new(false), ReservedCapacity: new(true)}}))
			setupReservedOffering(0, true, v1.CapacityTypeReserved) // full but healthy (row 1), reserved-only pool
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node)
			ExpectMakeNodesAndNodeClaimsInitializedAndStateUpdated(ctx, env.Client, env.Clock, nodeStateController, nodeClaimStateController, []*corev1.Node{node}, []*v1.NodeClaim{nodeClaim})
			bindReschedulablePod(node)
			ExpectReconcileSucceeded(ctx, nodeStateController, client.ObjectKeyFromObject(node))

			ExpectSingletonReconciled(ctx, driftController)

			// With the gate off, drift takes its normal replace-first path. In fallback mode a full reservation no longer
			// yields a phantom reserved-only replacement — it can't stage a replacement, so drift is Blocked and issues
			// no command (matching upstream behavior for a full reserved-only node). Terminate-first is exactly what
			// unblocks this case, and it's gated off here.
			Expect(queue.GetCommands()).To(HaveLen(0))
			Expect(recorder.Calls(events.DisruptionBlocked)).To(BeNumerically(">", 0)) // the candidate is reported Blocked, not silently skipped
		})

		It("replaces-first when the reservation is full but an on-demand fallback exists", func() {
			ctx = options.ToContext(ctx, test.Options(test.OptionsFields{FeatureGates: test.FeatureGates{TerminateFirstDrift: new(true), ReservedCapacity: new(true)}}))
			setupReservedOffering(0, true, v1.CapacityTypeReserved, v1.CapacityTypeOnDemand) // full but healthy, on-demand fallback allowed
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node)
			ExpectMakeNodesAndNodeClaimsInitializedAndStateUpdated(ctx, env.Client, env.Clock, nodeStateController, nodeClaimStateController, []*corev1.Node{node}, []*v1.NodeClaim{nodeClaim})
			bindReschedulablePod(node)
			ExpectReconcileSucceeded(ctx, nodeStateController, client.ObjectKeyFromObject(node))

			ExpectSingletonReconciled(ctx, driftController)

			cmds := queue.GetCommands()
			Expect(cmds).To(HaveLen(1))
			Expect(cmds[0].Decision()).To(Equal(disruption.ReplaceDecision))
			Expect(cmds[0].Replacements).To(HaveLen(1))
		})

		DescribeTable("a full reservation with unavailable on-demand offerings",
			func(mutate func(), nodeSelector map[string]string, terminateFirst bool) {
				ctx = options.ToContext(ctx, test.Options(test.OptionsFields{FeatureGates: test.FeatureGates{TerminateFirstDrift: new(true), ReservedCapacity: new(true)}}))
				for _, o := range mostExpensiveInstance.Offerings {
					o.Available = false
				}
				mutate()
				setupReservedOffering(0, true, v1.CapacityTypeReserved, v1.CapacityTypeOnDemand)
				ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node)
				ExpectMakeNodesAndNodeClaimsInitializedAndStateUpdated(ctx, env.Client, env.Clock, nodeStateController, nodeClaimStateController, []*corev1.Node{node}, []*v1.NodeClaim{nodeClaim})
				rs := test.ReplicaSet()
				ExpectApplied(ctx, env.Client, rs)
				Expect(env.Client.Get(ctx, client.ObjectKeyFromObject(rs), rs)).To(Succeed())
				pod := test.Pod(test.PodOptions{NodeSelector: nodeSelector, ObjectMeta: metav1.ObjectMeta{OwnerReferences: []metav1.OwnerReference{{
					APIVersion: "apps/v1", Kind: "ReplicaSet", Name: rs.Name, UID: rs.UID, Controller: new(true), BlockOwnerDeletion: new(true),
				}}}})
				ExpectApplied(ctx, env.Client, pod)
				ExpectManualBinding(ctx, env.Client, pod, node)
				ExpectReconcileSucceeded(ctx, nodeStateController, client.ObjectKeyFromObject(node))

				ExpectSingletonReconciled(ctx, driftController)

				cmds := queue.GetCommands()
				if !terminateFirst {
					Expect(cmds).To(HaveLen(0))
					Expect(recorder.Calls(events.DisruptionBlocked)).To(BeNumerically(">", 0))
					return
				}
				Expect(cmds).To(HaveLen(1))
				Expect(cmds[0].Decision()).To(Equal(disruption.TerminateFirstDecision))
				Expect(cmds[0].Replacements).To(HaveLen(0))
				Expect(cmds[0].Results.NewNodeClaims).To(HaveLen(1))
				Expect(cmds[0].Results.NewNodeClaims[0].Requirements.Get(cloudprovider.ReservationIDLabel).Has(reservationID)).To(BeTrue())
			},
			Entry("waits when on-demand is transiently unavailable", func() {}, nil, false),
			Entry("terminates first when on-demand is not Compatible", func() {
				for _, o := range mostExpensiveInstance.Offerings {
					o.Compatible = false
				}
			}, nil, true),
			Entry("terminates first when the instance type has no on-demand offering", func() {
				mostExpensiveInstance.Offerings = nil
			}, nil, true),
			// e.g. a zone the type isn't offered in, or the NodeClass has no subnet in.
			Entry("terminates first when on-demand is unavailable only outside the instance type's zones", func() {
				zone := mostExpensiveOffering.Zone()
				mostExpensiveInstance.Requirements.Add(scheduling.NewRequirement(corev1.LabelTopologyZone, corev1.NodeSelectorOpIn, zone))
				mostExpensiveInstance.Offerings = []*cloudprovider.Offering{{
					Compatible:   true,
					Price:        mostExpensiveOffering.Price,
					Requirements: scheduling.NewLabelRequirements(map[string]string{v1.CapacityTypeLabelKey: v1.CapacityTypeOnDemand, corev1.LabelTopologyZone: zone + "-elsewhere"}),
				}}
			}, nil, true),
			Entry("terminates first when the pod can't use on-demand", func() {}, map[string]string{v1.CapacityTypeLabelKey: v1.CapacityTypeReserved}, true),
		)

		// The transient fallback is another instance type than the candidate's.
		It("waits when only another instance type in the NodePool has transiently unavailable on-demand", func() {
			ctx = options.ToContext(ctx, test.Options(test.OptionsFields{FeatureGates: test.FeatureGates{TerminateFirstDrift: new(true), ReservedCapacity: new(true)}}))
			for _, o := range mostExpensiveInstance.Offerings {
				o.Available, o.Compatible = false, false // the candidate's own type has no on-demand fallback, ever
			}
			for _, o := range leastExpensiveInstance.Offerings {
				o.Available = false // another type in the NodePool is ICE'd, but may come back
			}
			setupReservedOffering(0, true, v1.CapacityTypeReserved, v1.CapacityTypeOnDemand)
			nodePool.Spec.Template.Spec.Requirements[0].Values = []string{mostExpensiveInstance.Name, leastExpensiveInstance.Name}
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node)
			ExpectMakeNodesAndNodeClaimsInitializedAndStateUpdated(ctx, env.Client, env.Clock, nodeStateController, nodeClaimStateController, []*corev1.Node{node}, []*v1.NodeClaim{nodeClaim})
			bindReschedulablePod(node)
			ExpectReconcileSucceeded(ctx, nodeStateController, client.ObjectKeyFromObject(node))

			ExpectSingletonReconciled(ctx, driftController)

			Expect(queue.GetCommands()).To(HaveLen(0))
			Expect(recorder.Calls(events.DisruptionBlocked)).To(BeNumerically(">", 0))
		})

		It("terminates first when another instance type in the NodePool has on-demand that's not Compatible", func() {
			ctx = options.ToContext(ctx, test.Options(test.OptionsFields{FeatureGates: test.FeatureGates{TerminateFirstDrift: new(true), ReservedCapacity: new(true)}}))
			for _, o := range mostExpensiveInstance.Offerings {
				o.Available, o.Compatible = false, false
			}
			for _, o := range leastExpensiveInstance.Offerings {
				o.Available, o.Compatible = false, false
			}
			setupReservedOffering(0, true, v1.CapacityTypeReserved, v1.CapacityTypeOnDemand)
			nodePool.Spec.Template.Spec.Requirements[0].Values = []string{mostExpensiveInstance.Name, leastExpensiveInstance.Name}
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node)
			ExpectMakeNodesAndNodeClaimsInitializedAndStateUpdated(ctx, env.Client, env.Clock, nodeStateController, nodeClaimStateController, []*corev1.Node{node}, []*v1.NodeClaim{nodeClaim})
			bindReschedulablePod(node)
			ExpectReconcileSucceeded(ctx, nodeStateController, client.ObjectKeyFromObject(node))

			ExpectSingletonReconciled(ctx, driftController)

			cmds := queue.GetCommands()
			Expect(cmds).To(HaveLen(1))
			Expect(cmds[0].Decision()).To(Equal(disruption.TerminateFirstDecision))
		})

		It("replaces-first when the reservation still has a spare slot", func() {
			ctx = options.ToContext(ctx, test.Options(test.OptionsFields{FeatureGates: test.FeatureGates{TerminateFirstDrift: new(true), ReservedCapacity: new(true)}}))
			setupReservedOffering(5, true, v1.CapacityTypeReserved) // spare reservation capacity -> can grow in place
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node)
			ExpectMakeNodesAndNodeClaimsInitializedAndStateUpdated(ctx, env.Client, env.Clock, nodeStateController, nodeClaimStateController, []*corev1.Node{node}, []*v1.NodeClaim{nodeClaim})
			bindReschedulablePod(node)
			ExpectReconcileSucceeded(ctx, nodeStateController, client.ObjectKeyFromObject(node))

			ExpectSingletonReconciled(ctx, driftController)

			cmds := queue.GetCommands()
			Expect(cmds).To(HaveLen(1))
			Expect(cmds[0].Decision()).To(Equal(disruption.ReplaceDecision))
		})

		// Two weighted NodePools — reserved-only NP1 (higher weight) + on-demand NP2 (lower weight). Drift of the NP1
		// node should fall through to NP2 (replace-first onto on-demand) rather than terminate-first, whenever the OD
		// NodePool can host the pods. This is the two-pass behavior: pass 1 (RequireReservedCapacity) makes NP1's full
		// reservation not satisfy the pod, so the scheduler falls through to NP2.
		setupODFallbackNodePool := func() *v1.NodePool {
			nodePool.Spec.Weight = new(int32(100))
			od := test.NodePool(v1.NodePool{Spec: v1.NodePoolSpec{
				Weight:     new(int32(1)),
				Disruption: v1.Disruption{ConsolidateAfter: v1.MustParseNillableDuration("1h"), Budgets: []v1.Budget{{Nodes: "100%"}}},
				Template: v1.NodeClaimTemplate{Spec: v1.NodeClaimTemplateSpec{Requirements: []v1.NodeSelectorRequirementWithMinValues{
					{Key: v1.CapacityTypeLabelKey, Operator: corev1.NodeSelectorOpIn, Values: []string{v1.CapacityTypeOnDemand}},
				}}},
			}})
			return od
		}

		It("weighted: a full-but-healthy reserved NodePool replaces-first onto a lower-weight on-demand NodePool (does NOT terminate-first)", func() {
			ctx = options.ToContext(ctx, test.Options(test.OptionsFields{FeatureGates: test.FeatureGates{TerminateFirstDrift: new(true), ReservedCapacity: new(true)}}))
			setupReservedOffering(0, true, v1.CapacityTypeReserved) // full but healthy (Available=true, cap=0)
			od := setupODFallbackNodePool()
			ExpectApplied(ctx, env.Client, nodePool, od, nodeClaim, node)
			ExpectMakeNodesAndNodeClaimsInitializedAndStateUpdated(ctx, env.Client, env.Clock, nodeStateController, nodeClaimStateController, []*corev1.Node{node}, []*v1.NodeClaim{nodeClaim})
			bindReschedulablePod(node)
			ExpectReconcileSucceeded(ctx, nodeStateController, client.ObjectKeyFromObject(node))

			ExpectSingletonReconciled(ctx, driftController)
			cmds := queue.GetCommands()
			// Pass 1 (RequireReservedCapacity): NP1's full reservation doesn't satisfy the pod, so it falls through to
			// the lower-weight on-demand NP2 and we replace-first there — no terminate-first when the pool can grow
			// elsewhere.
			Expect(cmds).To(HaveLen(1))
			Expect(cmds[0].Decision()).To(Equal(disruption.ReplaceDecision))
			Expect(cmds[0].Replacements[0].Requirements.Get(v1.CapacityTypeLabelKey).Has(v1.CapacityTypeOnDemand)).To(BeTrue())
		})

		It("weighted: an unavailable reserved NodePool replaces-first onto a lower-weight on-demand NodePool", func() {
			ctx = options.ToContext(ctx, test.Options(test.OptionsFields{FeatureGates: test.FeatureGates{TerminateFirstDrift: new(true), ReservedCapacity: new(true)}}))
			setupReservedOffering(0, false, v1.CapacityTypeReserved) // full AND unavailable (Available=false)
			od := setupODFallbackNodePool()
			ExpectApplied(ctx, env.Client, nodePool, od, nodeClaim, node)
			ExpectMakeNodesAndNodeClaimsInitializedAndStateUpdated(ctx, env.Client, env.Clock, nodeStateController, nodeClaimStateController, []*corev1.Node{node}, []*v1.NodeClaim{nodeClaim})
			bindReschedulablePod(node)
			ExpectReconcileSucceeded(ctx, nodeStateController, client.ObjectKeyFromObject(node))

			ExpectSingletonReconciled(ctx, driftController)
			cmds := queue.GetCommands()
			// NP1's reserved offering is unavailable (skipped entirely), so NP1 can't host the pod and it falls through
			// to the lower-weight OD NP2 -> replace-first with an on-demand replacement.
			Expect(cmds).To(HaveLen(1))
			Expect(cmds[0].Decision()).To(Equal(disruption.ReplaceDecision))
			Expect(cmds[0].Replacements[0].Requirements.Get(v1.CapacityTypeLabelKey).Has(v1.CapacityTypeOnDemand)).To(BeTrue())
		})
	})
})
