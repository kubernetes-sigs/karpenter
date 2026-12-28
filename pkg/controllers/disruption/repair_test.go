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
	"errors"
	"reflect"
	"sort"
	"strings"
	"time"

	opmetrics "github.com/awslabs/operatorpkg/metrics"
	"github.com/awslabs/operatorpkg/singleton"
	"github.com/awslabs/operatorpkg/status"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clocktesting "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/controllers/disruption"
	"sigs.k8s.io/karpenter/pkg/controllers/dynamicresources/deviceallocation"
	"sigs.k8s.io/karpenter/pkg/controllers/nodeclaim/lifecycle"
	"sigs.k8s.io/karpenter/pkg/controllers/provisioning"
	karpenterevents "sigs.k8s.io/karpenter/pkg/events"
	"sigs.k8s.io/karpenter/pkg/metrics"
	"sigs.k8s.io/karpenter/pkg/operator/options"
	"sigs.k8s.io/karpenter/pkg/state/virtualpods"
	"sigs.k8s.io/karpenter/pkg/test"
	. "sigs.k8s.io/karpenter/pkg/test/expectations"
	"sigs.k8s.io/karpenter/pkg/utils/resources"
)

type terminationTimestampPatchErrorClient struct {
	client.Client
	err      error
	failNext bool
}

func (c *terminationTimestampPatchErrorClient) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	if nodeClaim, ok := obj.(*v1.NodeClaim); ok &&
		c.failNext &&
		nodeClaim.Annotations[v1.NodeClaimTerminationTimestampAnnotationKey] != "" {
		c.failNext = false
		return c.err
	}
	return c.Client.Patch(ctx, obj, patch, opts...)
}

// errorClient fails lists of failList's type and patches of failPatch's type while err is set, and nothing else. It
// doesn't fail status patches.
type errorClient struct {
	client.Client
	failList  client.ObjectList
	failPatch client.Object
	err       error
}

func (c *errorClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if c.err != nil && reflect.TypeOf(list) == reflect.TypeOf(c.failList) {
		return c.err
	}
	return c.Client.List(ctx, list, opts...)
}

func (c *errorClient) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	if c.err != nil && reflect.TypeOf(obj) == reflect.TypeOf(c.failPatch) {
		return c.err
	}
	return c.Client.Patch(ctx, obj, patch, opts...)
}

// newRepairControllerWith builds a disruption controller that runs only repair. The controller and its repair method use
// kubeClient, so a spec can make their API calls fail, and the provisioner, queue and cluster state use env.Client.
func newRepairControllerWith(kubeClient client.Client) (*disruption.Repair, *disruption.Controller) {
	r := disruption.NewRepair(disruption.MakeConsolidation(env.Clock, cluster, kubeClient, prov, cloudProvider, recorder, queue))
	return r, disruption.NewController(ctx, env.Clock, kubeClient, prov, cloudProvider, recorder, cluster, queue, clusterCost,
		disruption.WithMethods(r))
}

// notPastDue stands for the empty blocked_reason of a node that isn't past due.
var notPastDue = opmetrics.Value{}

// expectBlockedReason runs the node metrics controller and checks that each node has one past-due row with the reason.
// For notPastDue, it also checks that the row has no condition and reports 0.
func expectBlockedReason(reason opmetrics.Value, nodes ...*corev1.Node) {
	GinkgoHelper()
	ExpectSingletonReconciled(ctx, nodeMetricsController)
	for _, n := range nodes {
		rows := FindMetricsWithLabelValues("karpenter_nodes_repair_past_due_time_seconds", map[string]string{"node_name": n.Name})
		Expect(rows).To(HaveLen(1), "past-due rows for node %s", n.Name)
		labels := MetricLabels(rows[0])
		Expect(labels).To(HaveKeyWithValue("blocked_reason", reason.Name), "labels for node %s", n.Name)
		if reason == notPastDue {
			Expect(labels).To(HaveKeyWithValue("condition", ""), "labels for node %s", n.Name)
			Expect(rows[0].GetGauge().GetValue()).To(BeZero(), "past-due time for node %s", n.Name)
		}
	}
}

// reinitializeAfterReboot puts the node in the state a successful reboot committed for reason leaves it in until the node
// initializes again, and syncs cluster state.
func reinitializeAfterReboot(nodeClaim *v1.NodeClaim, node *corev1.Node, reason v1.DisruptionReason) {
	GinkgoHelper()
	nc := ExpectExists(ctx, env.Client, nodeClaim)
	nc.StatusConditions().SetFalse(v1.ConditionTypeRebooting, v1.RebootReasonSucceeded, "node rebooted and rejoined the cluster")
	nc.StatusConditions().SetTrueWithReason(v1.ConditionTypeDisruptionReason, string(reason), string(reason))
	nc.StatusConditions().SetUnknownWithReason(v1.ConditionTypeInitialized, v1.RebootReasonRebooting, "rebooting")
	ExpectApplied(ctx, env.Client, nc)
	n := ExpectExists(ctx, env.Client, node)
	delete(n.Labels, v1.NodeInitializedLabelKey)
	ExpectApplied(ctx, env.Client, n)
	ExpectReconcileSucceeded(ctx, nodeClaimStateController, client.ObjectKeyFromObject(nc))
	ExpectReconcileSucceeded(ctx, nodeStateController, client.ObjectKeyFromObject(n))
}

// tickingClock is a fake clock that moves on a millisecond every time it is read.
type tickingClock struct {
	*clocktesting.FakeClock
}

func (c tickingClock) Now() time.Time {
	c.Step(time.Millisecond)
	return c.FakeClock.Now()
}

func (c tickingClock) Since(t time.Time) time.Duration { return c.Now().Sub(t) }

// These tests exercise end-user behavior of voluntary node repair. The disruption controller is built with only the
// Repair method so the behavior under test is isolated from consolidation/drift.

var _ = Describe("Repair", func() {
	var nodePool *v1.NodePool
	var nodeClaim *v1.NodeClaim
	var node *corev1.Node
	var repairController *disruption.Controller
	var repair *disruption.Repair

	labels := func() map[string]string {
		return map[string]string{v1.NodePoolLabelKey: nodePool.Name, v1.CapacityTypeLabelKey: v1.CapacityTypeOnDemand, corev1.LabelTopologyZone: "test-zone-1a"}
	}
	labelsFor := func(np *v1.NodePool) map[string]string {
		return lo.Assign(labels(), map[string]string{v1.NodePoolLabelKey: np.Name})
	}
	// pastDue is a minute after an unhealthy node is past due under the suite's policy, since neither the policy nor the
	// NodeClaim bounds the drain.
	const pastDue = 30*time.Minute + lifecycle.RegistrationTimeout + time.Minute

	// initNode applies + initializes a node/nodeclaim and syncs cluster state. Initialization overwrites
	// Status.Conditions with Ready=True, so unhealthy conditions must be stamped AFTER this via markUnhealthy.
	initNode := func(nc *v1.NodeClaim, n *corev1.Node) {
		ExpectApplied(ctx, env.Client, nc, n)
		ExpectMakeNodesAndNodeClaimsInitializedAndStateUpdated(ctx, env.Client, env.Clock, nodeStateController, nodeClaimStateController, []*corev1.Node{n}, []*v1.NodeClaim{nc})
	}

	// bindReschedulablePod places a ReplicaSet-owned (reschedulable) pod on the node so pre-spin sizing has workload
	// demand to protect. Any overrides are applied on top.
	bindReschedulablePod := func(n *corev1.Node, overrides ...test.PodOptions) {
		rs := test.ReplicaSet()
		ExpectApplied(ctx, env.Client, rs)
		Expect(env.Client.Get(ctx, client.ObjectKeyFromObject(rs), rs)).To(Succeed())
		pod := test.Pod(append([]test.PodOptions{{ObjectMeta: metav1.ObjectMeta{
			Labels: map[string]string{"repair-test": "true"},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "apps/v1", Kind: "ReplicaSet", Name: rs.Name, UID: rs.UID, Controller: new(true), BlockOwnerDeletion: new(true),
			}},
		}}}, overrides...)...)
		ExpectApplied(ctx, env.Client, pod)
		ExpectManualBinding(ctx, env.Client, pod, n)
		ExpectReconcileSucceeded(ctx, nodeStateController, client.ObjectKeyFromObject(n))
	}

	// bindBlockingPod places a do-not-disrupt pod on the node. Such a pod blocks eviction, so the node is only a
	// disruption candidate when the drain is bounded by a hard deadline (repair's RepairPolicy TGP, or the NodeClaim TGP).
	bindBlockingPod := func(n *corev1.Node) *corev1.Pod {
		pod := test.Pod(test.PodOptions{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{v1.DoNotDisruptAnnotationKey: "true"}}})
		ExpectApplied(ctx, env.Client, pod)
		ExpectManualBinding(ctx, env.Client, pod, n)
		ExpectReconcileSucceeded(ctx, nodeStateController, client.ObjectKeyFromObject(n))
		return pod
	}

	// markUnhealthy appends a condition matching a RepairPolicy at the current fake-clock time, re-applies the node,
	// and re-syncs cluster state. Must be called AFTER initNode.
	markUnhealthyWithReason := func(n *corev1.Node, condType corev1.NodeConditionType, reason string) {
		n = ExpectExists(ctx, env.Client, n)
		if env.Clock.Now().Before(n.CreationTimestamp.Time) {
			env.Clock.SetTime(n.CreationTimestamp.Time)
		}
		n.Status.Conditions = append(n.Status.Conditions, corev1.NodeCondition{
			Type:               condType,
			Status:             corev1.ConditionFalse,
			Reason:             reason,
			LastTransitionTime: metav1.Time{Time: env.Clock.Now()},
		})
		ExpectApplied(ctx, env.Client, n)
		ExpectReconcileSucceeded(ctx, nodeStateController, client.ObjectKeyFromObject(n))
	}
	markUnhealthy := func(n *corev1.Node, condType corev1.NodeConditionType) {
		markUnhealthyWithReason(n, condType, "")
	}
	// markHealthy removes the condition and re-syncs cluster state.
	markHealthy := func(n *corev1.Node, condType corev1.NodeConditionType) {
		n = ExpectExists(ctx, env.Client, n)
		n.Status.Conditions = lo.Reject(n.Status.Conditions, func(c corev1.NodeCondition, _ int) bool { return c.Type == condType })
		ExpectApplied(ctx, env.Client, n)
		ExpectReconcileSucceeded(ctx, nodeStateController, client.ObjectKeyFromObject(n))
	}

	// newRepairController builds the repair-only disruption controller around the suite's cluster state, so specs that
	// call useRepairPolicies must call it again.
	newRepairController := func() {
		repair, repairController = newRepairControllerWith(env.Client)
	}

	BeforeEach(func() {
		ctx = options.ToContext(ctx, test.Options(test.OptionsFields{FeatureGates: test.FeatureGates{NodeRepair: new(true)}}))
		// Single default policy: BadNode/False, 30m toleration (the fake cloud provider default).
		useRepairPolicies([]cloudprovider.RepairPolicy{
			{ConditionType: "BadNode", ConditionStatus: corev1.ConditionFalse, TolerationDuration: 30 * time.Minute, Action: cloudprovider.ReplaceNode},
		})
		nodePool = test.NodePool()
		nodeClaim, node = test.NodeClaimAndNode(v1.NodeClaim{ObjectMeta: metav1.ObjectMeta{Labels: labels()}})
		ExpectApplied(ctx, env.Client, nodePool)
		// Repair runs as an isolated method so tests assert repair behavior only.
		newRepairController()
	})

	// Repair pre-spins a replacement (replace-then-terminate) and only after the toleration elapses.
	It("should pre-spin a replacement and terminate the unhealthy node only after the replacement is healthy", func() {
		initNode(nodeClaim, node)
		bindReschedulablePod(node)
		markUnhealthy(node, "BadNode")
		env.Clock.Step(31 * time.Minute) // past toleration

		ExpectSingletonReconciled(ctx, repairController)

		cmds := queue.GetCommands()
		Expect(cmds).To(HaveLen(1))
		// Pre-spin: the command carries a replacement (replace-then-terminate), it is NOT a bare delete.
		Expect(cmds[0].Decision()).To(Equal(disruption.ReplaceDecision))
		Expect(cmds[0].Replacements).To(HaveLen(1))

		Expect(ExpectExists(ctx, env.Client, nodeClaim).DeletionTimestamp.IsZero()).To(BeTrue())
		metricLabels := map[string]string{
			"condition":     "bad_node",
			"nodepool":      nodePool.Name,
			"capacity_type": v1.CapacityTypeOnDemand,
			"image_id":      cmds[0].Candidates[0].NodeClaim.Status.ImageID,
		}
		_, found := FindMetricWithLabelValues("karpenter_nodeclaims_unhealthy_disrupted_total", metricLabels)
		Expect(found).To(BeFalse())

		ExpectMakeNewNodeClaimsReady(ctx, env.Client, env.Clock, cluster, cloudProvider, cmds[0])
		ExpectObjectReconciled(ctx, env.Client, queue, cmds[0].Candidates[0].NodeClaim)
		ExpectMetricCounterValue(disruption.NodeClaimsUnhealthyDisruptedTotal, 1, metricLabels)
		ExpectNodeClaimsCascadeDeletion(ctx, env.Client, nodeClaim)
		ExpectNotFound(ctx, env.Client, nodeClaim)
	})

	It("should delete an empty unhealthy node without pre-spinning a replacement", func() {
		initNode(nodeClaim, node)
		markUnhealthy(node, "BadNode")
		env.Clock.Step(31 * time.Minute)

		ExpectSingletonReconciled(ctx, repairController)

		cmds := queue.GetCommands()
		Expect(cmds).To(HaveLen(1))
		Expect(cmds[0].Decision()).To(Equal(disruption.DeleteDecision))
		Expect(cmds[0].Replacements).To(BeEmpty())
	})

	It("should commit an in-place reboot (no replacement, no termination) for a RebootNode policy", func() {
		useRepairPolicies([]cloudprovider.RepairPolicy{
			{ConditionType: "BadNode", ConditionStatus: corev1.ConditionFalse, ReasonRegex: "RebootMe", TolerationDuration: 10 * time.Minute, Action: cloudprovider.RebootNode, TerminationGracePeriod: new(5 * time.Minute)},
			{ConditionType: "BadNode", ConditionStatus: corev1.ConditionFalse, TolerationDuration: 30 * time.Minute, Action: cloudprovider.ReplaceNode},
		})
		newRepairController()
		initNode(nodeClaim, node)
		markUnhealthyWithReason(node, "BadNode", "RebootMe")
		env.Clock.Step(11 * time.Minute)

		// A committed reboot stops the pass and requeues immediately.
		result := ExpectSingletonReconciled(ctx, repairController)
		Expect(result.RequeueAfter).To(Equal(singleton.RequeueImmediately))

		// Reboot is in-place, so nothing is queued.
		Expect(queue.GetCommands()).To(BeEmpty())

		// The NodeClaim is handed off to the reboot controller
		nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
		cond := nodeClaim.StatusConditions().Get(v1.ConditionTypeRebooting)
		Expect(cond.IsTrue()).To(BeTrue())
		Expect(cond.Reason).To(Equal(v1.RebootReasonRequested))
		Expect(nodeClaim.Annotations).To(HaveKeyWithValue(v1.RebootTerminationGracePeriodAnnotationKey, "5m0s"))
		Expect(nodeClaim.DeletionTimestamp.IsZero()).To(BeTrue())
		Expect(nodeClaim.StatusConditions().Get(v1.ConditionTypeDisruptionReason).Reason).To(Equal(string(v1.DisruptionReasonUnhealthy)))
		ExpectMetricCounterValue(disruption.DecisionsPerformedTotal, 1, map[string]string{
			"decision":          string(disruption.RebootDecision),
			metrics.ReasonLabel: strings.ToLower(string(v1.DisruptionReasonUnhealthy)),
		})
		ExpectMetricCounterValue(metrics.NodeClaimsDisruptedTotal, 1, map[string]string{
			metrics.ReasonLabel:          strings.ToLower(string(v1.DisruptionReasonUnhealthy)),
			metrics.NodePoolLabel:        nodePool.Name,
			metrics.TerminationModeLabel: metrics.TerminationModeEventual,
		})
		// The node has no pods, so this adds 0, but it still records the mode.
		ExpectMetricCounterValue(metrics.PodsDisruptionInitiatedTotal, 0, map[string]string{
			metrics.ReasonLabel:          strings.ToLower(string(v1.DisruptionReasonUnhealthy)),
			metrics.NodePoolLabel:        nodePool.Name,
			metrics.TerminationModeLabel: metrics.TerminationModeEventual,
		})
		ExpectMetricCounterValue(disruption.NodeClaimsUnhealthyDisruptedTotal, 1, map[string]string{
			"condition":                  "bad_node",
			metrics.NodePoolLabel:        nodePool.Name,
			metrics.TerminationModeLabel: metrics.TerminationModeEventual,
		})

		// The next pass must not recommit the reboot or clear its DisruptionReason.
		result = ExpectSingletonReconciled(ctx, repairController)
		Expect(result.RequeueAfter).ToNot(Equal(singleton.RequeueImmediately))
		nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
		Expect(nodeClaim.StatusConditions().Get(v1.ConditionTypeDisruptionReason).IsTrue()).To(BeTrue())
		Expect(nodeClaim.StatusConditions().Get(v1.ConditionTypeRebooting).Reason).To(Equal(v1.RebootReasonRequested))
	})

	It("should leave the reboot TGP annotation unset (unbounded) when neither policy nor NodeClaim sets one", func() {
		useRepairPolicies([]cloudprovider.RepairPolicy{
			{ConditionType: "BadNode", ConditionStatus: corev1.ConditionFalse, ReasonRegex: "RebootMe", TolerationDuration: 10 * time.Minute, Action: cloudprovider.RebootNode},
			{ConditionType: "BadNode", ConditionStatus: corev1.ConditionFalse, TolerationDuration: 30 * time.Minute, Action: cloudprovider.ReplaceNode},
		})
		newRepairController()
		initNode(nodeClaim, node)
		markUnhealthyWithReason(node, "BadNode", "RebootMe")
		env.Clock.Step(11 * time.Minute)

		ExpectSingletonReconciled(ctx, repairController)

		nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
		Expect(nodeClaim.StatusConditions().Get(v1.ConditionTypeRebooting).Reason).To(Equal(v1.RebootReasonRequested))
		// nil policy TGP + nil NodeClaim TGP -> unbounded graceful drain: the annotation is left unset (not "0s").
		Expect(nodeClaim.Annotations).ToNot(HaveKey(v1.RebootTerminationGracePeriodAnnotationKey))
	})

	It("should inherit the NodeClaim's TGP as the reboot bound when the policy sets none", func() {
		useRepairPolicies([]cloudprovider.RepairPolicy{
			{ConditionType: "BadNode", ConditionStatus: corev1.ConditionFalse, ReasonRegex: "RebootMe", TolerationDuration: 10 * time.Minute, Action: cloudprovider.RebootNode},
			{ConditionType: "BadNode", ConditionStatus: corev1.ConditionFalse, TolerationDuration: 30 * time.Minute, Action: cloudprovider.ReplaceNode},
		})
		newRepairController()
		nodeClaim.Spec.TerminationGracePeriod = &metav1.Duration{Duration: 7 * time.Minute}
		initNode(nodeClaim, node)
		markUnhealthyWithReason(node, "BadNode", "RebootMe")
		env.Clock.Step(11 * time.Minute)

		ExpectSingletonReconciled(ctx, repairController)

		nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
		Expect(nodeClaim.StatusConditions().Get(v1.ConditionTypeRebooting).Reason).To(Equal(v1.RebootReasonRequested))
		Expect(nodeClaim.Annotations).To(HaveKeyWithValue(v1.RebootTerminationGracePeriodAnnotationKey, "7m0s"))
	})

	It("should remove a stale reboot TGP annotation when the new reboot is unbounded", func() {
		useRepairPolicies([]cloudprovider.RepairPolicy{
			{ConditionType: "BadNode", ConditionStatus: corev1.ConditionFalse, ReasonRegex: "RebootMe", TolerationDuration: 10 * time.Minute, Action: cloudprovider.RebootNode},
			{ConditionType: "BadNode", ConditionStatus: corev1.ConditionFalse, TolerationDuration: 30 * time.Minute, Action: cloudprovider.ReplaceNode},
		})
		newRepairController()
		nodeClaim.Annotations = lo.Assign(nodeClaim.Annotations, map[string]string{v1.RebootTerminationGracePeriodAnnotationKey: "5m0s"})
		initNode(nodeClaim, node)
		markUnhealthyWithReason(node, "BadNode", "RebootMe")
		env.Clock.Step(11 * time.Minute)

		ExpectSingletonReconciled(ctx, repairController)

		nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
		Expect(nodeClaim.StatusConditions().Get(v1.ConditionTypeRebooting).Reason).To(Equal(v1.RebootReasonRequested))
		Expect(nodeClaim.Annotations).ToNot(HaveKey(v1.RebootTerminationGracePeriodAnnotationKey))
	})

	Context("reboot history", func() {
		BeforeEach(func() {
			useRepairPolicies([]cloudprovider.RepairPolicy{
				{ConditionType: "BadNode", ConditionStatus: corev1.ConditionFalse, ReasonRegex: "RebootMe", TolerationDuration: 10 * time.Minute, Action: cloudprovider.RebootNode},
				// Required default fallback; its toleration outlasts these specs so only history escalates to replace.
				{ConditionType: "BadNode", ConditionStatus: corev1.ConditionFalse, TolerationDuration: 48 * time.Hour, Action: cloudprovider.ReplaceNode},
			})
			newRepairController()
			initNode(nodeClaim, node)
			markUnhealthyWithReason(node, "BadNode", "RebootMe")
			env.Clock.Step(11 * time.Minute)
		})

		// rebootAndSucceed commits a reboot through repair, then completes it successfully while the fault persists,
		// so the node is eligible for repair again.
		rebootAndSucceed := func() {
			GinkgoHelper()
			// Commits on the first pass, even right after a previous reboot finished: the commit re-reads the
			// NodeClaim, so the sweep clearing the finished reboot's DisruptionReason in the same pass can't conflict.
			result := ExpectSingletonReconciled(ctx, repairController)
			Expect(result.RequeueAfter).To(Equal(singleton.RequeueImmediately))
			Expect(queue.GetCommands()).To(BeEmpty())
			nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
			Expect(nodeClaim.StatusConditions().Get(v1.ConditionTypeRebooting).Reason).To(Equal(v1.RebootReasonRequested))
			nodeClaim.StatusConditions().SetFalse(v1.ConditionTypeRebooting, v1.RebootReasonSucceeded, "node rebooted and rejoined the cluster")
			ExpectApplied(ctx, env.Client, nodeClaim)
			ExpectReconcileSucceeded(ctx, nodeClaimStateController, client.ObjectKeyFromObject(nodeClaim))
			node = ExpectExists(ctx, env.Client, node)
			for i := range node.Status.Conditions {
				if node.Status.Conditions[i].Type == "BadNode" {
					node.Status.Conditions[i].LastTransitionTime = metav1.Time{Time: env.Clock.Now()}
				}
			}
			ExpectApplied(ctx, env.Client, node)
			ExpectReconcileSucceeded(ctx, nodeStateController, client.ObjectKeyFromObject(node))
			env.Clock.Step(11 * time.Minute)
		}

		It("should escalate to replacement when the fault recurs after two successful reboots", func() {
			rebootAndSucceed()
			rebootAndSucceed()

			// A third occurrence within the window replaces the node instead of rebooting it again.
			ExpectSingletonReconciled(ctx, repairController)
			Expect(queue.GetCommands()).To(HaveLen(1))
			nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
			Expect(nodeClaim.StatusConditions().Get(v1.ConditionTypeRebooting).Reason).To(Equal(v1.RebootReasonSucceeded))
		})

		It("should reboot again once earlier reboots age out of the window", func() {
			rebootAndSucceed()
			rebootAndSucceed()

			// The history window runs on the repair clock, so reboots older than 24h no longer count.
			env.Clock.Step(25 * time.Hour)
			rebootAndSucceed()
		})
	})

	// Repair never fires before the policy toleration elapses.
	It("should not repair before the toleration duration elapses", func() {
		initNode(nodeClaim, node)
		markUnhealthy(node, "BadNode")
		env.Clock.Step(10 * time.Minute) // still within the 30m toleration

		ExpectSingletonReconciled(ctx, repairController)

		Expect(queue.GetCommands()).To(HaveLen(0))
	})

	It("should use a matching reason-specific policy instead of the fallback", func() {
		useRepairPolicies([]cloudprovider.RepairPolicy{
			{
				ConditionType:      "BadNode",
				ConditionStatus:    corev1.ConditionFalse,
				ReasonRegex:        `^FastFailure$`,
				TolerationDuration: 10 * time.Minute,
				Action:             cloudprovider.ReplaceNode,
			},
			{
				ConditionType:      "BadNode",
				ConditionStatus:    corev1.ConditionFalse,
				TolerationDuration: 30 * time.Minute,
				Action:             cloudprovider.ReplaceNode,
			},
		})
		newRepairController()
		initNode(nodeClaim, node)
		markUnhealthyWithReason(node, "BadNode", "FastFailure")
		env.Clock.Step(11 * time.Minute)

		ExpectSingletonReconciled(ctx, repairController)
		Expect(queue.GetCommands()).To(HaveLen(1))
	})

	It("should preserve condition age across a reason-only change", func() {
		useRepairPolicies([]cloudprovider.RepairPolicy{
			{
				ConditionType:      "BadNode",
				ConditionStatus:    corev1.ConditionFalse,
				ReasonRegex:        `^ImmediateReason$`,
				TolerationDuration: 30 * time.Minute,
				Action:             cloudprovider.ReplaceNode,
			},
			{
				ConditionType:      "BadNode",
				ConditionStatus:    corev1.ConditionFalse,
				TolerationDuration: 2 * time.Hour,
				Action:             cloudprovider.ReplaceNode,
			},
		})
		newRepairController()
		initNode(nodeClaim, node)
		env.Clock.Step(time.Hour)

		storedNode := ExpectExists(ctx, env.Client, node)
		storedNode.Status.Conditions = append(storedNode.Status.Conditions, corev1.NodeCondition{
			Type:               "BadNode",
			Status:             corev1.ConditionFalse,
			Reason:             "UnknownReason",
			LastTransitionTime: storedNode.CreationTimestamp,
		})
		ExpectApplied(ctx, env.Client, storedNode)
		ExpectReconcileSucceeded(ctx, nodeStateController, client.ObjectKeyFromObject(storedNode))

		ExpectSingletonReconciled(ctx, repairController)
		Expect(queue.GetCommands()).To(BeEmpty())

		storedNode = ExpectExists(ctx, env.Client, node)
		for i := range storedNode.Status.Conditions {
			if storedNode.Status.Conditions[i].Type == "BadNode" {
				storedNode.Status.Conditions[i].Reason = "ImmediateReason"
			}
		}
		ExpectApplied(ctx, env.Client, storedNode)
		ExpectReconcileSucceeded(ctx, nodeStateController, client.ObjectKeyFromObject(storedNode))

		ExpectSingletonReconciled(ctx, repairController)
		Expect(queue.GetCommands()).To(HaveLen(1))
	})

	It("should suppress an eligible fallback while a matching reason-specific policy is waiting", func() {
		useRepairPolicies([]cloudprovider.RepairPolicy{
			{
				ConditionType:      "BadNode",
				ConditionStatus:    corev1.ConditionFalse,
				ReasonRegex:        `FastFailure`,
				TolerationDuration: 30 * time.Minute,
				Action:             cloudprovider.ReplaceNode,
			},
			{
				ConditionType:   "BadNode",
				ConditionStatus: corev1.ConditionFalse,
				Action:          cloudprovider.ReplaceNode,
			},
		})
		newRepairController()
		initNode(nodeClaim, node)
		markUnhealthyWithReason(node, "BadNode", "PrefixFastFailureSuffix")
		env.Clock.Step(10 * time.Minute)

		ExpectSingletonReconciled(ctx, repairController)
		Expect(queue.GetCommands()).To(HaveLen(0))
	})

	It("should use the condition fallback for an unknown reason", func() {
		useRepairPolicies([]cloudprovider.RepairPolicy{
			{
				ConditionType:      "BadNode",
				ConditionStatus:    corev1.ConditionFalse,
				ReasonRegex:        `^KnownFailure$`,
				TolerationDuration: 10 * time.Minute,
				Action:             cloudprovider.ReplaceNode,
			},
			{
				ConditionType:      "BadNode",
				ConditionStatus:    corev1.ConditionFalse,
				TolerationDuration: 30 * time.Minute,
				Action:             cloudprovider.ReplaceNode,
			},
		})
		newRepairController()
		initNode(nodeClaim, node)
		markUnhealthyWithReason(node, "BadNode", "UnknownFailure")
		env.Clock.Step(31 * time.Minute)

		ExpectSingletonReconciled(ctx, repairController)
		Expect(queue.GetCommands()).To(HaveLen(1))
	})

	// do-not-repair blocks repair; do-not-disrupt does NOT (no behavior change for that annotation).
	It("should not repair a node carrying the do-not-repair annotation", func() {
		node.Annotations = lo.Assign(node.Annotations, map[string]string{v1.DoNotRepairAnnotationKey: "true"})
		initNode(nodeClaim, node)
		markUnhealthy(node, "BadNode")
		env.Clock.Step(31 * time.Minute)

		ExpectSingletonReconciled(ctx, repairController)
		Expect(queue.GetCommands()).To(HaveLen(0))
		// The veto is reported on both the Node and the NodeClaim, and again on the next pass, so it stays visible.
		vetoEvents := lo.Filter(recorder.Events(), func(e karpenterevents.Event, _ int) bool {
			return e.Reason == karpenterevents.DisruptionBlocked && e.Message == `repair is blocked through the "karpenter.sh/do-not-repair" annotation`
		})
		Expect(lo.Map(vetoEvents, func(e karpenterevents.Event, _ int) string {
			return string(e.InvolvedObject.(metav1.Object).GetUID())
		})).To(ConsistOf(string(node.UID), string(nodeClaim.UID)))
		recorder.Reset()
		ExpectSingletonReconciled(ctx, repairController)
		Expect(recorder.DetectedEvent(`repair is blocked through the "karpenter.sh/do-not-repair" annotation`)).To(BeTrue())
	})

	It("should not reboot a node carrying the do-not-repair annotation", func() {
		useRepairPolicies([]cloudprovider.RepairPolicy{
			{ConditionType: "BadNode", ConditionStatus: corev1.ConditionFalse, ReasonRegex: "RebootMe", TolerationDuration: 10 * time.Minute, Action: cloudprovider.RebootNode},
			{ConditionType: "BadNode", ConditionStatus: corev1.ConditionFalse, TolerationDuration: 30 * time.Minute, Action: cloudprovider.ReplaceNode},
		})
		newRepairController()
		node.Annotations = lo.Assign(node.Annotations, map[string]string{v1.DoNotRepairAnnotationKey: "true"})
		initNode(nodeClaim, node)
		markUnhealthyWithReason(node, "BadNode", "RebootMe")
		env.Clock.Step(11 * time.Minute) // only the reboot policy is eligible

		ExpectSingletonReconciled(ctx, repairController)
		Expect(ExpectExists(ctx, env.Client, nodeClaim).StatusConditions().Get(v1.ConditionTypeRebooting).IsTrue()).To(BeFalse())
		Expect(recorder.DetectedEvent(`repair is blocked through the "karpenter.sh/do-not-repair" annotation`)).To(BeTrue())
	})

	It("should report the do-not-repair veto ahead of an unbounded drain", func() {
		node.Annotations = lo.Assign(node.Annotations, map[string]string{v1.DoNotRepairAnnotationKey: "true"})
		initNode(nodeClaim, node)
		bindBlockingPod(node)
		markUnhealthy(node, "BadNode")
		env.Clock.Step(31 * time.Minute)

		ExpectSingletonReconciled(ctx, repairController)
		Expect(queue.GetCommands()).To(HaveLen(0))
		Expect(recorder.DetectedEvent(`repair is blocked through the "karpenter.sh/do-not-repair" annotation`)).To(BeTrue())
		Expect(recorder.DetectedEvent("repair requires a termination grace period to bypass blocking pods")).To(BeFalse())
	})

	It("should not report the do-not-repair veto while the node is still within its policy's toleration", func() {
		node.Annotations = lo.Assign(node.Annotations, map[string]string{v1.DoNotRepairAnnotationKey: "true"})
		initNode(nodeClaim, node)
		markUnhealthy(node, "BadNode")

		ExpectSingletonReconciled(ctx, repairController)
		Expect(queue.GetCommands()).To(HaveLen(0))
		Expect(recorder.Calls(karpenterevents.DisruptionBlocked)).To(Equal(0))
	})

	It("should still repair a node carrying only the do-not-disrupt annotation", func() {
		node.Annotations = lo.Assign(node.Annotations, map[string]string{v1.DoNotDisruptAnnotationKey: "true"})
		initNode(nodeClaim, node)
		markUnhealthy(node, "BadNode")
		env.Clock.Step(31 * time.Minute)

		ExpectSingletonReconciled(ctx, repairController)
		// do-not-disrupt does not block repair: a command is still produced.
		Expect(queue.GetCommands()).To(HaveLen(1))
	})

	// do-not-repair blocks only on the literal value "true"; any other value does not block repair.
	It("should still repair a node whose do-not-repair annotation is not \"true\"", func() {
		node.Annotations = lo.Assign(node.Annotations, map[string]string{v1.DoNotRepairAnnotationKey: "false"})
		initNode(nodeClaim, node)
		markUnhealthy(node, "BadNode")
		env.Clock.Step(31 * time.Minute)

		ExpectSingletonReconciled(ctx, repairController)
		Expect(queue.GetCommands()).To(HaveLen(1))
	})

	It("should not repair when an Unhealthy disruption budget is zero", func() {
		nodePool.Spec.Disruption.Budgets = []v1.Budget{{Nodes: "0", Reasons: []v1.DisruptionReason{v1.DisruptionReasonUnhealthy}}}
		ExpectApplied(ctx, env.Client, nodePool)
		initNode(nodeClaim, node)
		markUnhealthy(node, "BadNode")
		env.Clock.Step(31 * time.Minute)

		ExpectSingletonReconciled(ctx, repairController)

		Expect(queue.GetCommands()).To(BeEmpty())
	})

	It("should repair when a disruption budget without reasons is zero", func() {
		nodePool.Spec.Disruption.Budgets = []v1.Budget{{Nodes: "0"}}
		ExpectApplied(ctx, env.Client, nodePool)
		initNode(nodeClaim, node)
		markUnhealthy(node, "BadNode")
		env.Clock.Step(31 * time.Minute)

		ExpectSingletonReconciled(ctx, repairController)

		Expect(queue.GetCommands()).To(HaveLen(1))
	})

	It("should repair with the full policy decision once a blocking budget lifts", func() {
		useRepairPolicies([]cloudprovider.RepairPolicy{
			{ConditionType: "BadNode", ConditionStatus: corev1.ConditionFalse, TolerationDuration: 30 * time.Minute, TerminationGracePeriod: new(5 * time.Minute), Action: cloudprovider.ReplaceNode},
		})
		newRepairController()
		nodePool.Spec.Disruption.Budgets = []v1.Budget{{Nodes: "0", Reasons: []v1.DisruptionReason{v1.DisruptionReasonUnhealthy}}}
		ExpectApplied(ctx, env.Client, nodePool)
		initNode(nodeClaim, node)
		markUnhealthy(node, "BadNode")
		env.Clock.Step(31 * time.Minute)
		ExpectSingletonReconciled(ctx, repairController)
		Expect(queue.GetCommands()).To(BeEmpty())

		// The second pass reaches the same decision, which must still carry the policy's action and drain bound.
		nodePool.Spec.Disruption.Budgets = []v1.Budget{{Nodes: "100%"}}
		ExpectApplied(ctx, env.Client, nodePool)
		ExpectSingletonReconciled(ctx, repairController)
		cmds := queue.GetCommands()
		Expect(cmds).To(HaveLen(1))
		Expect(*cmds[0].Candidates[0].TerminationGracePeriod).To(Equal(5 * time.Minute))
	})

	It("should stop repairing a NodePool when more than 20% of its nodes are unhealthy", func() {
		const count = 10
		nodeClaims, nodes := test.NodeClaimsAndNodes(count, v1.NodeClaim{ObjectMeta: metav1.ObjectMeta{Labels: labels()}})
		for i := range nodes {
			initNode(nodeClaims[i], nodes[i])
		}
		// Only the first condition is eligible. The breaker must also count the two fresh conditions because correlated
		// failure protection begins when a node becomes unhealthy, not after its repair toleration elapses.
		markUnhealthy(nodes[0], "BadNode")
		env.Clock.Step(31 * time.Minute)
		markUnhealthy(nodes[1], "BadNode")
		markUnhealthy(nodes[2], "BadNode")

		ExpectSingletonReconciled(ctx, repairController)

		Expect(queue.GetCommands()).To(BeEmpty())
		blockedEvents := lo.Filter(recorder.Events(), func(event karpenterevents.Event, _ int) bool {
			return event.Reason == karpenterevents.NodeRepairBlocked
		})
		Expect(blockedEvents).To(HaveLen(3))
		Expect(lo.Map(blockedEvents, func(event karpenterevents.Event, _ int) string {
			return string(event.InvolvedObject.(metav1.Object).GetUID())
		})).To(ConsistOf(string(nodes[0].UID), string(nodeClaims[0].UID), string(nodePool.UID)))
		for _, event := range blockedEvents {
			Expect(event.Type).To(Equal(corev1.EventTypeWarning))
		}
	})

	DescribeTable("should count unhealthy rebooting nodes toward the circuit breaker only for repair reboots",
		func(reason v1.DisruptionReason, tripped bool) {
			const count = 10
			nodeClaims, nodes := test.NodeClaimsAndNodes(count, v1.NodeClaim{ObjectMeta: metav1.ObjectMeta{Labels: labels()}})
			for i := range nodes {
				initNode(nodeClaims[i], nodes[i])
			}
			markUnhealthy(nodes[0], "BadNode")
			env.Clock.Step(31 * time.Minute)
			// Two more nodes go unhealthy while they reboot, which would put the pool over 20% if they were counted.
			for _, i := range []int{1, 2} {
				nc := ExpectExists(ctx, env.Client, nodeClaims[i])
				nc.StatusConditions().SetTrueWithReason(v1.ConditionTypeRebooting, v1.RebootReasonIssued, "rebooting")
				nc.StatusConditions().SetTrueWithReason(v1.ConditionTypeDisruptionReason, string(reason), string(reason))
				ExpectApplied(ctx, env.Client, nc)
				ExpectReconcileSucceeded(ctx, nodeClaimStateController, client.ObjectKeyFromObject(nc))
				markUnhealthy(nodes[i], "BadNode")
			}

			ExpectSingletonReconciled(ctx, repairController)

			cmds := queue.GetCommands()
			if tripped {
				Expect(cmds).To(BeEmpty())
				Expect(recorder.Calls(karpenterevents.NodeRepairBlocked)).To(BeNumerically(">", 0))
				return
			}
			Expect(cmds).To(HaveLen(1))
			Expect(cmds[0].Candidates[0].NodeClaim.Name).To(Equal(nodeClaims[0].Name))
		},
		Entry("drift reboots are not counted", v1.DisruptionReasonDrifted, false),
		Entry("repair reboots are counted", v1.DisruptionReasonUnhealthy, true),
	)
	It("should not count a drift-rebooted node that is still re-initializing, across disruption passes", func() {
		const count = 10
		// Cluster state ignores an uninitialized node without an instance type label, so the nodes need one to be seen
		// re-initializing.
		nodeClaims, nodes := test.NodeClaimsAndNodes(count, v1.NodeClaim{ObjectMeta: metav1.ObjectMeta{
			Labels: lo.Assign(labels(), map[string]string{corev1.LabelInstanceTypeStable: "default-instance-type"}),
		}})
		for i := range nodes {
			initNode(nodeClaims[i], nodes[i])
		}
		markUnhealthy(nodes[0], "BadNode")
		env.Clock.Step(31 * time.Minute)
		// Two more nodes finished a drift reboot and are unhealthy while they re-initialize, which would put the pool over
		// 20% if they were counted.
		for _, i := range []int{1, 2} {
			reinitializeAfterReboot(nodeClaims[i], nodes[i], v1.DisruptionReasonDrifted)
			markUnhealthy(nodes[i], "BadNode")
		}

		// Each pass sweeps DisruptionReason from outdated nodes before repair counts unhealthy nodes, so the re-initializing
		// nodes must keep it on every pass, not only the first.
		for range 2 {
			ExpectSingletonReconciled(ctx, repairController)
			for _, i := range []int{1, 2} {
				Expect(ExpectExists(ctx, env.Client, nodeClaims[i]).StatusConditions().Get(v1.ConditionTypeDisruptionReason).IsTrue()).To(BeTrue())
			}
		}
		cmds := queue.GetCommands()
		Expect(cmds).To(HaveLen(1))
		Expect(cmds[0].Candidates[0].NodeClaim.Name).To(Equal(nodeClaims[0].Name))
		Expect(recorder.Calls(karpenterevents.NodeRepairBlocked)).To(BeZero())
	})
	It("should clear the DisruptionReason of a drift-rebooted node once it initializes", func() {
		nodeClaim.Labels[corev1.LabelInstanceTypeStable] = "default-instance-type"
		node.Labels[corev1.LabelInstanceTypeStable] = "default-instance-type"
		initNode(nodeClaim, node)
		reinitializeAfterReboot(nodeClaim, node, v1.DisruptionReasonDrifted)
		ExpectSingletonReconciled(ctx, repairController)
		Expect(ExpectExists(ctx, env.Client, nodeClaim).StatusConditions().Get(v1.ConditionTypeDisruptionReason).IsTrue()).To(BeTrue())

		ExpectMakeNodesAndNodeClaimsInitializedAndStateUpdated(ctx, env.Client, env.Clock, nodeStateController, nodeClaimStateController, []*corev1.Node{node}, []*v1.NodeClaim{nodeClaim})
		ExpectSingletonReconciled(ctx, repairController)
		Expect(ExpectExists(ctx, env.Client, nodeClaim).StatusConditions().Get(v1.ConditionTypeDisruptionReason)).To(BeNil())
	})
	It("should round the repair circuit-breaker threshold up for small NodePools", func() {
		const count = 3
		nodeClaims, nodes := test.NodeClaimsAndNodes(count, v1.NodeClaim{ObjectMeta: metav1.ObjectMeta{Labels: labels()}})
		for i := range nodes {
			initNode(nodeClaims[i], nodes[i])
		}
		markUnhealthy(nodes[0], "BadNode")
		env.Clock.Step(31 * time.Minute)

		ExpectSingletonReconciled(ctx, repairController)
		Expect(queue.GetCommands()).To(HaveLen(1))
	})

	// Ordering is prioritizable — a higher-priority fault repairs before a lower-priority one in the same pass.
	It("should repair the higher-priority condition first", func() {
		useRepairPolicies([]cloudprovider.RepairPolicy{
			{ConditionType: "LowPriority", ConditionStatus: corev1.ConditionFalse, TolerationDuration: 30 * time.Minute, Priority: 10, Action: cloudprovider.ReplaceNode},
			{ConditionType: "HighPriority", ConditionStatus: corev1.ConditionFalse, ReasonRegex: ".*", TolerationDuration: 30 * time.Minute, Priority: 90, Action: cloudprovider.ReplaceNode},
		})
		newRepairController()
		// Include healthy nodes to exercise ordering within a mixed NodePool.
		healthyClaims, healthyNodes := test.NodeClaimsAndNodes(8, v1.NodeClaim{ObjectMeta: metav1.ObjectMeta{Labels: labels()}})
		for i := range healthyNodes {
			initNode(healthyClaims[i], healthyNodes[i])
		}
		lowClaim, lowNode := test.NodeClaimAndNode(v1.NodeClaim{ObjectMeta: metav1.ObjectMeta{Labels: labels()}})
		highClaim, highNode := test.NodeClaimAndNode(v1.NodeClaim{ObjectMeta: metav1.ObjectMeta{Labels: labels()}})
		initNode(lowClaim, lowNode)
		initNode(highClaim, highNode)
		markUnhealthy(lowNode, "LowPriority")
		markUnhealthy(highNode, "HighPriority")
		env.Clock.Step(31 * time.Minute)

		ExpectSingletonReconciled(ctx, repairController)
		cmds := queue.GetCommands()
		Expect(cmds).To(HaveLen(1))
		// The budget allows one; ordering must pick the high-priority node.
		Expect(cmds[0].Candidates[0].Node.Name).To(Equal(highNode.Name))
	})

	// Two nodes that broke at the same moment have equal repair scores, so repair should pick the one whose name sorts
	// first. Repair checks each node at a slightly different time, so it must score both at one time before choosing.
	// Otherwise the node checked last would look more overdue and win.
	It("should break a tie by node name between candidates resolved at different times", func() {
		// Repair stops when more than 20% of a pool's nodes are unhealthy, so break only 2 of 10 nodes.
		nodeClaims, nodes := test.NodeClaimsAndNodes(10, v1.NodeClaim{ObjectMeta: metav1.ObjectMeta{Labels: labels()}})
		for i := range nodes {
			initNode(nodeClaims[i], nodes[i])
		}
		// Break both nodes at the same moment, after all nodes exist, so they're equally overdue.
		env.Clock.SetTime(time.Now())
		markUnhealthy(nodes[0], "BadNode")
		markUnhealthy(nodes[1], "BadNode")
		// Wait past the 30 minute toleration, so repair can act on both.
		env.Clock.Step(31 * time.Minute)

		candidates, err := disruption.GetCandidates(ctx, cluster, env.Client, recorder, env.Clock, cloudProvider, repair.ShouldDisrupt, disruption.RepairDisruptionClass, queue)
		Expect(err).NotTo(HaveOccurred())
		Expect(candidates).To(HaveLen(2))
		// candidates[0] has the name that sorts first, so it should win the tie.
		sort.Slice(candidates, func(i, j int) bool { return candidates[i].Name() < candidates[j].Name() })
		// Check the winner, then the other node one second later. If repair kept the score from when each node was
		// checked, the node checked later would look more overdue and win.
		Expect(repair.ShouldDisrupt(ctx, candidates[0])).To(BeTrue())
		env.Clock.Step(time.Second)
		Expect(repair.ShouldDisrupt(ctx, candidates[1])).To(BeTrue())

		// Pass the other node first, so repair has to compare the two to pick the winner.
		cmds, err := repair.ComputeCommands(ctx, map[string]int{nodePool.Name: 1}, candidates[1], candidates[0])
		Expect(err).NotTo(HaveOccurred())
		Expect(cmds).To(HaveLen(1))
		Expect(cmds[0].Candidates[0].Name()).To(Equal(candidates[0].Name()))
	})

	// Repair breaks score ties on disruption cost, and a node's cost depends on how much of its lifetime is left. So
	// every node's cost must be worked out as of the same time. Otherwise two identical nodes would get slightly
	// different costs, and the node checked last would look cheaper and win.
	It("should build every candidate of a pass as of one time", func() {
		// Give the nodes a lifetime (expireAfter), so their cost changes as time passes.
		nodeClaims, nodes := test.NodeClaimsAndNodes(2, v1.NodeClaim{ObjectMeta: metav1.ObjectMeta{Labels: labels()}, Spec: v1.NodeClaimSpec{ExpireAfter: v1.MustParseNillableDuration("720h")}})
		for i := range nodes {
			initNode(nodeClaims[i], nodes[i])
			// A pod gives the node a cost above zero. With no pods, both costs would be zero whatever the time.
			bindReschedulablePod(nodes[i])
			markUnhealthy(nodes[i], "BadNode")
		}
		// Wait past the 30 minute toleration, so repair can act on both.
		env.Clock.Step(31 * time.Minute)
		// Make both nodes the same age, so at any one moment they have the same time left and the same cost.
		stored := ExpectExists(ctx, env.Client, nodeClaims[1])
		stored.CreationTimestamp = ExpectExists(ctx, env.Client, nodeClaims[0]).CreationTimestamp
		cluster.UpdateNodeClaim(stored)
		// Use a clock that moves forward every time it's read, like a real clock does.
		clk := tickingClock{FakeClock: clocktesting.NewFakeClock(env.Clock.Now())}

		candidates, err := disruption.GetCandidates(ctx, cluster, env.Client, recorder, clk, cloudProvider, repair.ShouldDisrupt, disruption.RepairDisruptionClass, queue)
		Expect(err).NotTo(HaveOccurred())
		Expect(candidates).To(HaveLen(2))
		// Both nodes must get the same cost, even though the clock moved on between them.
		Expect(candidates[0].DisruptionCost).To(BeNumerically(">", 0))
		Expect(candidates[0].DisruptionCost).To(Equal(candidates[1].DisruptionCost))
	})

	It("should not score a node using a reason-specific policy that does not match", func() {
		useRepairPolicies([]cloudprovider.RepairPolicy{
			{ConditionType: "Diagnostic", ConditionStatus: corev1.ConditionFalse, ReasonRegex: "^Critical$", TolerationDuration: 30 * time.Minute, Priority: 90, Action: cloudprovider.ReplaceNode},
			{ConditionType: "Diagnostic", ConditionStatus: corev1.ConditionFalse, TolerationDuration: 30 * time.Minute, Priority: 10, Action: cloudprovider.ReplaceNode},
			{ConditionType: "MediumPriority", ConditionStatus: corev1.ConditionFalse, ReasonRegex: ".*", TolerationDuration: 30 * time.Minute, Priority: 50, Action: cloudprovider.ReplaceNode},
		})
		newRepairController()
		healthyClaims, healthyNodes := test.NodeClaimsAndNodes(8, v1.NodeClaim{ObjectMeta: metav1.ObjectMeta{Labels: labels()}})
		for i := range healthyNodes {
			initNode(healthyClaims[i], healthyNodes[i])
		}
		fallbackClaim, fallbackNode := test.NodeClaimAndNode(v1.NodeClaim{ObjectMeta: metav1.ObjectMeta{Labels: labels()}})
		mediumClaim, mediumNode := test.NodeClaimAndNode(v1.NodeClaim{ObjectMeta: metav1.ObjectMeta{Labels: labels()}})
		initNode(fallbackClaim, fallbackNode)
		initNode(mediumClaim, mediumNode)
		markUnhealthyWithReason(fallbackNode, "Diagnostic", "Unknown")
		markUnhealthy(mediumNode, "MediumPriority")
		env.Clock.Step(31 * time.Minute)

		ExpectSingletonReconciled(ctx, repairController)
		cmds := queue.GetCommands()
		Expect(cmds).To(HaveLen(1))
		Expect(cmds[0].Candidates[0].Node.Name).To(Equal(mediumNode.Name))
	})

	It("should not score a node using a matching policy whose toleration has not elapsed", func() {
		useRepairPolicies([]cloudprovider.RepairPolicy{
			{ConditionType: "Diagnostic", ConditionStatus: corev1.ConditionFalse, ReasonRegex: "^failure$", TolerationDuration: time.Hour, Priority: 100, Action: cloudprovider.ReplaceNode},
			{ConditionType: "Diagnostic", ConditionStatus: corev1.ConditionFalse, ReasonRegex: "failure", Priority: 0, Action: cloudprovider.ReplaceNode},
			{ConditionType: "Diagnostic", ConditionStatus: corev1.ConditionFalse, Priority: 0, Action: cloudprovider.ReplaceNode},
			{ConditionType: "MediumPriority", ConditionStatus: corev1.ConditionFalse, ReasonRegex: ".*", Priority: 50, Action: cloudprovider.ReplaceNode},
		})
		newRepairController()
		healthyClaims, healthyNodes := test.NodeClaimsAndNodes(8, v1.NodeClaim{ObjectMeta: metav1.ObjectMeta{Labels: labels()}})
		for i := range healthyNodes {
			initNode(healthyClaims[i], healthyNodes[i])
		}
		waitingClaim, waitingNode := test.NodeClaimAndNode(v1.NodeClaim{ObjectMeta: metav1.ObjectMeta{Labels: labels()}})
		mediumClaim, mediumNode := test.NodeClaimAndNode(v1.NodeClaim{ObjectMeta: metav1.ObjectMeta{Labels: labels()}})
		initNode(waitingClaim, waitingNode)
		initNode(mediumClaim, mediumNode)
		markUnhealthyWithReason(waitingNode, "Diagnostic", "failure")
		markUnhealthy(mediumNode, "MediumPriority")

		ExpectSingletonReconciled(ctx, repairController)
		cmds := queue.GetCommands()
		Expect(cmds).To(HaveLen(1))
		Expect(cmds[0].Candidates[0].Node.Name).To(Equal(mediumNode.Name))
	})

	It("should resolve the governing condition using only policies matching its reason", func() {
		diagnosticGracePeriod := 10 * time.Minute
		mediumGracePeriod := 5 * time.Minute
		useRepairPolicies([]cloudprovider.RepairPolicy{
			{ConditionType: "Diagnostic", ConditionStatus: corev1.ConditionFalse, ReasonRegex: "^Critical$", TolerationDuration: 30 * time.Minute, TerminationGracePeriod: new(time.Duration(0)), Priority: 90, Action: cloudprovider.ReplaceNode},
			{ConditionType: "Diagnostic", ConditionStatus: corev1.ConditionFalse, TolerationDuration: 30 * time.Minute, TerminationGracePeriod: &diagnosticGracePeriod, Priority: 10, Action: cloudprovider.ReplaceNode},
			{ConditionType: "MediumPriority", ConditionStatus: corev1.ConditionFalse, ReasonRegex: ".*", TolerationDuration: 30 * time.Minute, TerminationGracePeriod: &mediumGracePeriod, Priority: 50, Action: cloudprovider.ReplaceNode},
		})
		newRepairController()
		healthyClaims, healthyNodes := test.NodeClaimsAndNodes(4, v1.NodeClaim{ObjectMeta: metav1.ObjectMeta{Labels: labels()}})
		for i := range healthyNodes {
			initNode(healthyClaims[i], healthyNodes[i])
		}
		initNode(nodeClaim, node)
		markUnhealthyWithReason(node, "Diagnostic", "Unknown")
		markUnhealthy(node, "MediumPriority")
		env.Clock.Step(31 * time.Minute)

		ExpectSingletonReconciled(ctx, repairController)
		cmds := queue.GetCommands()
		Expect(cmds).To(HaveLen(1))
		Expect(cmds[0].Candidates[0].TerminationGracePeriod).NotTo(BeNil())
		Expect(*cmds[0].Candidates[0].TerminationGracePeriod).To(Equal(mediumGracePeriod))
	})

	// A node's score is the argmax of rank+age/τ over ALL its matching conditions, not the score of its
	// highest-priority condition. Node A has a fresh high-priority condition (just past toleration) and a long-starving
	// low-priority one; node B has a moderately-aged high-priority condition. Scoring A off only its high-priority
	// (fresh) condition would rank it below B and repair B first; the argmax lifts A above B on its starving condition.
	It("should order a node by its most urgent condition, not just its highest-priority one", func() {
		useRepairPolicies([]cloudprovider.RepairPolicy{
			{ConditionType: "LowPriority", ConditionStatus: corev1.ConditionFalse, TolerationDuration: 30 * time.Minute, Priority: 10, Action: cloudprovider.ReplaceNode},
			{ConditionType: "HighPriority", ConditionStatus: corev1.ConditionFalse, ReasonRegex: ".*", TolerationDuration: 30 * time.Minute, Priority: 90, Action: cloudprovider.ReplaceNode},
		})
		newRepairController()
		// Healthy peers ensure candidate ordering is evaluated in a realistically populated NodePool.
		healthyClaims, healthyNodes := test.NodeClaimsAndNodes(8, v1.NodeClaim{ObjectMeta: metav1.ObjectMeta{Labels: labels()}})
		for i := range healthyNodes {
			initNode(healthyClaims[i], healthyNodes[i])
		}
		aClaim, aNode := test.NodeClaimAndNode(v1.NodeClaim{ObjectMeta: metav1.ObjectMeta{Labels: labels()}})
		bClaim, bNode := test.NodeClaimAndNode(v1.NodeClaim{ObjectMeta: metav1.ObjectMeta{Labels: labels()}})
		initNode(aClaim, aNode)
		initNode(bClaim, bNode)

		markUnhealthy(aNode, "LowPriority")  // A's low-priority condition starts starving now
		env.Clock.Step(60 * time.Minute)     //
		markUnhealthy(bNode, "HighPriority") // B's high-priority condition is moderately aged
		env.Clock.Step(87 * time.Minute)     //
		markUnhealthy(aNode, "HighPriority") // A's high-priority condition is fresh (just past toleration)
		env.Clock.Step(33 * time.Minute)     // now: A.low age=5τ (score 5), A.high age≈0.1τ (score 1.1), B.high age=3τ (score 4)

		ExpectSingletonReconciled(ctx, repairController)
		cmds := queue.GetCommands()
		Expect(cmds).To(HaveLen(1))
		// argmax(A)=5 (its starving low-priority condition) > score(B)=4; scoring A off its fresh high-priority
		// condition (1.1) would have picked B.
		Expect(cmds[0].Candidates[0].Node.Name).To(Equal(aNode.Name))
	})

	// After any required replacements are ready, the drain deadline is stamped immediately before the delete
	// request (not at command-computation time), so replacement-launch latency can't erode the window. A forceful (0)
	// policy stamps an immediate deadline, so repair is never the unbounded hang.
	It("should stamp a forceful (immediate) termination deadline before requesting deletion", func() {
		useRepairPolicies([]cloudprovider.RepairPolicy{
			{ConditionType: "BadNode", ConditionStatus: corev1.ConditionFalse, TolerationDuration: 30 * time.Minute, TerminationGracePeriod: new(time.Duration(0)), Action: cloudprovider.ReplaceNode},
		})
		newRepairController()
		nodeClaim.Finalizers = append(nodeClaim.Finalizers, "karpenter.sh/test-finalizer") // survive Delete so we can read the stamp
		initNode(nodeClaim, node)
		markUnhealthy(node, "BadNode")
		env.Clock.Step(31 * time.Minute)

		ExpectSingletonReconciled(ctx, repairController)
		cmds := queue.GetCommands()
		Expect(cmds).To(HaveLen(1))
		// Not stamped at command-computation time...
		Expect(ExpectExists(ctx, env.Client, nodeClaim).Annotations).ToNot(HaveKey(v1.NodeClaimTerminationTimestampAnnotationKey))
		// ...stamped immediately before the queue requests candidate deletion.
		ExpectMakeNewNodeClaimsReady(ctx, env.Client, env.Clock, cluster, cloudProvider, cmds[0])
		ExpectObjectReconciled(ctx, env.Client, queue, cmds[0].Candidates[0].NodeClaim)
		Expect(ExpectExists(ctx, env.Client, nodeClaim).Annotations).To(
			HaveKeyWithValue(v1.NodeClaimTerminationTimestampAnnotationKey, env.Clock.Now().Format(time.RFC3339)))
	})

	It("should preserve an existing earlier termination deadline", func() {
		useRepairPolicies([]cloudprovider.RepairPolicy{
			{ConditionType: "BadNode", ConditionStatus: corev1.ConditionFalse, TolerationDuration: 30 * time.Minute, TerminationGracePeriod: new(10 * time.Minute), Action: cloudprovider.ReplaceNode},
		})
		newRepairController()
		nodeClaim.Finalizers = append(nodeClaim.Finalizers, "karpenter.sh/test-finalizer")
		initNode(nodeClaim, node)
		markUnhealthy(node, "BadNode")
		env.Clock.Step(31 * time.Minute)

		ExpectSingletonReconciled(ctx, repairController)
		cmds := queue.GetCommands()
		Expect(cmds).To(HaveLen(1))
		ExpectMakeNewNodeClaimsReady(ctx, env.Client, env.Clock, cluster, cloudProvider, cmds[0])

		deadline := env.Clock.Now().Add(5 * time.Minute)
		current := ExpectExists(ctx, env.Client, nodeClaim)
		current.Annotations = lo.Assign(current.Annotations, map[string]string{
			v1.NodeClaimTerminationTimestampAnnotationKey: deadline.Format(time.RFC3339),
		})
		Expect(env.Client.Update(ctx, current)).To(Succeed())

		ExpectObjectReconciled(ctx, env.Client, queue, cmds[0].Candidates[0].NodeClaim)
		Expect(ExpectExists(ctx, env.Client, nodeClaim).Annotations).To(
			HaveKeyWithValue(v1.NodeClaimTerminationTimestampAnnotationKey, deadline.Format(time.RFC3339)))
	})

	It("should retry a failed termination-deadline patch without losing the deadline", func() {
		useRepairPolicies([]cloudprovider.RepairPolicy{
			{ConditionType: "BadNode", ConditionStatus: corev1.ConditionFalse, TolerationDuration: 30 * time.Minute, TerminationGracePeriod: new(time.Duration(0)), Action: cloudprovider.ReplaceNode},
		})
		injectedErr := errors.New("injected termination timestamp patch failure")
		failingClient := &terminationTimestampPatchErrorClient{Client: env.Client, err: injectedErr, failNext: true}
		failingQueue := disruption.NewQueue(failingClient, recorder, cluster, env.Clock, prov, nodePoolBackoff)
		failingRepair := disruption.NewRepair(disruption.MakeConsolidation(env.Clock, cluster, failingClient, prov, cloudProvider, recorder, failingQueue))
		failingController := disruption.NewController(ctx, env.Clock, failingClient, prov, cloudProvider, recorder, cluster, failingQueue, clusterCost,
			disruption.WithMethods(failingRepair))

		nodeClaim.Finalizers = append(nodeClaim.Finalizers, "karpenter.sh/test-finalizer")
		initNode(nodeClaim, node)
		markUnhealthy(node, "BadNode")
		env.Clock.Step(31 * time.Minute)

		ExpectSingletonReconciled(ctx, failingController)
		cmds := failingQueue.GetCommands()
		Expect(cmds).To(HaveLen(1))
		ExpectMakeNewNodeClaimsReady(ctx, env.Client, env.Clock, cluster, cloudProvider, cmds[0])

		result := ExpectObjectReconciled(ctx, failingClient, failingQueue, cmds[0].Candidates[0].NodeClaim)
		Expect(result.RequeueAfter).To(BeNumerically(">", 0))
		Expect(failingClient.failNext).To(BeFalse())
		Expect(cmds[0].Candidates[0].NodeClaim.Annotations).ToNot(HaveKey(v1.NodeClaimTerminationTimestampAnnotationKey))
		current := ExpectExists(ctx, env.Client, nodeClaim)
		Expect(current.Annotations).ToNot(HaveKey(v1.NodeClaimTerminationTimestampAnnotationKey))
		Expect(current.DeletionTimestamp.IsZero()).To(BeTrue())

		ExpectObjectReconciled(ctx, failingClient, failingQueue, cmds[0].Candidates[0].NodeClaim)
		Expect(ExpectExists(ctx, env.Client, nodeClaim).Annotations).To(
			HaveKeyWithValue(v1.NodeClaimTerminationTimestampAnnotationKey, env.Clock.Now().Format(time.RFC3339)))
	})

	// When both the policy and the NodeClaim bound the drain, the smaller (most forceful) wins.
	It("should stamp min(policy TGP, NodeClaim TGP) before requesting deletion", func() {
		useRepairPolicies([]cloudprovider.RepairPolicy{
			{ConditionType: "BadNode", ConditionStatus: corev1.ConditionFalse, TolerationDuration: 30 * time.Minute, TerminationGracePeriod: new(20 * time.Minute), Action: cloudprovider.ReplaceNode},
		})
		newRepairController()
		nodeClaim.Spec.TerminationGracePeriod = &metav1.Duration{Duration: 5 * time.Minute}
		nodeClaim.Finalizers = append(nodeClaim.Finalizers, "karpenter.sh/test-finalizer") // survive Delete so we can read the stamp
		initNode(nodeClaim, node)
		markUnhealthy(node, "BadNode")
		env.Clock.Step(31 * time.Minute)

		ExpectSingletonReconciled(ctx, repairController)
		cmds := queue.GetCommands()
		Expect(cmds).To(HaveLen(1))
		ExpectMakeNewNodeClaimsReady(ctx, env.Client, env.Clock, cluster, cloudProvider, cmds[0])
		ExpectObjectReconciled(ctx, env.Client, queue, cmds[0].Candidates[0].NodeClaim)
		// min(20m, 5m) -> 5m, stamped immediately before the delete request.
		Expect(ExpectExists(ctx, env.Client, nodeClaim).Annotations).To(
			HaveKeyWithValue(v1.NodeClaimTerminationTimestampAnnotationKey, env.Clock.Now().Add(5*time.Minute).Format(time.RFC3339)))
	})

	It("should act on and meter the highest-priority eligible condition", func() {
		useRepairPolicies([]cloudprovider.RepairPolicy{
			{ConditionType: "LowPriority", ConditionStatus: corev1.ConditionFalse, TolerationDuration: 30 * time.Minute, Priority: 10, TerminationGracePeriod: new(15 * time.Minute), Action: cloudprovider.ReplaceNode},
			{ConditionType: "HighPriority", ConditionStatus: corev1.ConditionFalse, ReasonRegex: ".*", TolerationDuration: 30 * time.Minute, Priority: 90, TerminationGracePeriod: new(5 * time.Minute), Action: cloudprovider.ReplaceNode},
		})
		newRepairController()
		nodeClaim.Status.ImageID = "ami-test-1234"
		nodeClaim.Finalizers = append(nodeClaim.Finalizers, "karpenter.sh/test-finalizer")
		initNode(nodeClaim, node)
		markUnhealthy(node, "LowPriority")
		markUnhealthy(node, "HighPriority")
		env.Clock.Step(31 * time.Minute)

		ExpectSingletonReconciled(ctx, repairController)
		cmds := queue.GetCommands()
		Expect(cmds).To(HaveLen(1))
		ExpectObjectReconciled(ctx, env.Client, queue, cmds[0].Candidates[0].NodeClaim)
		Expect(ExpectExists(ctx, env.Client, nodeClaim).Annotations).To(
			HaveKeyWithValue(v1.NodeClaimTerminationTimestampAnnotationKey, env.Clock.Now().Add(5*time.Minute).Format(time.RFC3339)))
		ExpectMetricCounterValue(disruption.NodeClaimsUnhealthyDisruptedTotal, 1, map[string]string{
			disruption.RepairCondition.Name: "high_priority",
			metrics.NodePoolLabel:           nodePool.Name,
			metrics.CapacityTypeLabel:       v1.CapacityTypeOnDemand,
			disruption.ImageID.Name:         "ami-test-1234",
			metrics.TerminationModeLabel:    metrics.TerminationModeEventual,
		})
	})

	// A policy terminationGracePeriod of 0s overrides the NodeClaim's unset one, so both counters should say forceful.
	It("should report a forceful repair as forceful on the disrupted counter", func() {
		useRepairPolicies([]cloudprovider.RepairPolicy{
			{ConditionType: "BadNode", ConditionStatus: corev1.ConditionFalse, TolerationDuration: 30 * time.Minute, TerminationGracePeriod: new(time.Duration(0)), Action: cloudprovider.ReplaceNode},
		})
		newRepairController()
		initNode(nodeClaim, node)
		markUnhealthy(node, "BadNode")
		env.Clock.Step(31 * time.Minute)

		ExpectSingletonReconciled(ctx, repairController)
		cmds := queue.GetCommands()
		Expect(cmds).To(HaveLen(1))
		ExpectObjectReconciled(ctx, env.Client, queue, cmds[0].Candidates[0].NodeClaim)
		ExpectMetricCounterValue(disruption.NodeClaimsUnhealthyDisruptedTotal, 1, map[string]string{
			disruption.RepairCondition.Name: "bad_node",
			metrics.NodePoolLabel:           nodePool.Name,
			metrics.TerminationModeLabel:    metrics.TerminationModeForceful,
		})
		ExpectMetricCounterValue(metrics.NodeClaimsDisruptedTotal, 1, map[string]string{
			metrics.ReasonLabel:          strings.ToLower(string(v1.DisruptionReasonUnhealthy)),
			metrics.NodePoolLabel:        nodePool.Name,
			metrics.TerminationModeLabel: metrics.TerminationModeForceful,
		})
	})

	// The deadline is stamped only after required replacement readiness, so a replacement that never becomes healthy
	// leaves the original both un-terminated AND un-stamped (the bounded policy proves it would stamp if termination ran).
	It("should neither terminate nor stamp a deadline when the replacement never becomes healthy", func() {
		useRepairPolicies([]cloudprovider.RepairPolicy{
			{ConditionType: "BadNode", ConditionStatus: corev1.ConditionFalse, TolerationDuration: 30 * time.Minute, TerminationGracePeriod: new(10 * time.Minute), Action: cloudprovider.ReplaceNode},
		})
		newRepairController()
		initNode(nodeClaim, node)
		bindReschedulablePod(node)
		markUnhealthy(node, "BadNode")
		env.Clock.Step(31 * time.Minute)

		ExpectSingletonReconciled(ctx, repairController)
		cmds := queue.GetCommands()
		Expect(cmds).To(HaveLen(1))
		// Do NOT make the replacement ready; reconciling the queue must neither terminate nor stamp the original.
		ExpectObjectReconciled(ctx, env.Client, queue, cmds[0].Candidates[0].NodeClaim)
		nc := ExpectExists(ctx, env.Client, nodeClaim)
		Expect(nc.DeletionTimestamp.IsZero()).To(BeTrue())
		Expect(nc.Annotations).ToNot(HaveKey(v1.NodeClaimTerminationTimestampAnnotationKey))
	})

	It("should not bypass a blocking pod without a bounded drain", func() {
		initNode(nodeClaim, node)
		bindBlockingPod(node)
		markUnhealthy(node, "BadNode")
		env.Clock.Step(31 * time.Minute)

		ExpectSingletonReconciled(ctx, repairController)
		Expect(queue.GetCommands()).To(HaveLen(0))
		Expect(recorder.DetectedEvent("repair requires a termination grace period to bypass blocking pods")).To(BeTrue())
	})

	DescribeTable("should bypass a blocking pod",
		func(boundDrain func(), commandBound *time.Duration) {
			boundDrain()
			nodeClaim.Finalizers = append(nodeClaim.Finalizers, "karpenter.sh/test-finalizer") // survive Delete so we can read the annotations
			initNode(nodeClaim, node)
			bindBlockingPod(node)
			markUnhealthy(node, "BadNode")
			env.Clock.Step(31 * time.Minute)

			ExpectSingletonReconciled(ctx, repairController)
			cmds := queue.GetCommands()
			Expect(cmds).To(HaveLen(1))
			Expect(recorder.DetectedEvent("repair requires a termination grace period to bypass blocking pods")).To(BeFalse())
			Expect(cmds[0].Candidates[0].TerminationGracePeriod).To(Equal(commandBound))
			ExpectMakeNewNodeClaimsReady(ctx, env.Client, env.Clock, cluster, cloudProvider, cmds[0])
			ExpectObjectReconciled(ctx, env.Client, queue, cmds[0].Candidates[0].NodeClaim)
			current := ExpectExists(ctx, env.Client, nodeClaim)
			Expect(current.DeletionTimestamp.IsZero()).To(BeFalse())
			// The queue stamps a deadline only when the command carries a drain bound.
			if commandBound == nil {
				Expect(current.Annotations).ToNot(HaveKey(v1.NodeClaimTerminationTimestampAnnotationKey))
			} else {
				Expect(current.Annotations).To(HaveKeyWithValue(v1.NodeClaimTerminationTimestampAnnotationKey, env.Clock.Now().Add(*commandBound).Format(time.RFC3339)))
			}
		},
		// The suite's default policy sets no drain bound, so the command carries none.
		Entry("when only the NodeClaim bounds the drain, without stamping a deadline", func() {
			nodeClaim.Spec.TerminationGracePeriod = &metav1.Duration{Duration: 5 * time.Minute}
		}, nil),
		Entry("when a forceful policy bounds the drain at zero", func() {
			useRepairPolicies([]cloudprovider.RepairPolicy{
				{ConditionType: "BadNode", ConditionStatus: corev1.ConditionFalse, TolerationDuration: 30 * time.Minute, TerminationGracePeriod: new(time.Duration(0)), Action: cloudprovider.ReplaceNode},
			})
			newRepairController()
		}, new(time.Duration(0))),
	)

	It("should size replacement capacity for a blocking pod when the drain is bounded", func() {
		useRepairPolicies([]cloudprovider.RepairPolicy{
			{
				ConditionType:          "BadNode",
				ConditionStatus:        corev1.ConditionFalse,
				TolerationDuration:     30 * time.Minute,
				TerminationGracePeriod: new(5 * time.Minute),
				Action:                 cloudprovider.ReplaceNode,
			},
		})
		newRepairController()
		initNode(nodeClaim, node)
		blockingPod := bindBlockingPod(node)
		markUnhealthy(node, "BadNode")
		env.Clock.Step(31 * time.Minute)

		ExpectSingletonReconciled(ctx, repairController)
		cmds := queue.GetCommands()
		Expect(cmds).To(HaveLen(1))
		Expect(cmds[0].Decision()).To(Equal(disruption.ReplaceDecision))
		Expect(cmds[0].Replacements).To(HaveLen(1))
		Expect(cmds[0].Results.NewNodeClaims).To(HaveLen(1))
		Expect(lo.Map(cmds[0].Results.NewNodeClaims[0].Pods, func(p *corev1.Pod, _ int) string {
			return p.Name
		})).To(ContainElement(blockingPod.Name))
	})

	It("should repair a static NodePool with a one-for-one replacement from the same pool", func() {
		nodePool = test.StaticNodePool(v1.NodePool{
			Spec: v1.NodePoolSpec{
				Replicas: lo.ToPtr[int64](5),
				Disruption: v1.Disruption{
					Budgets: []v1.Budget{{Nodes: "100%"}},
				},
			},
		})
		ExpectApplied(ctx, env.Client, nodePool)
		nodeClaims, nodes := test.NodeClaimsAndNodes(5, v1.NodeClaim{ObjectMeta: metav1.ObjectMeta{Labels: labels()}})
		for i := range nodes {
			initNode(nodeClaims[i], nodes[i])
		}
		markUnhealthy(nodes[0], "BadNode")
		env.Clock.Step(31 * time.Minute)

		ExpectSingletonReconciled(ctx, repairController)

		cmds := queue.GetCommands()
		Expect(cmds).To(HaveLen(1))
		Expect(cmds[0].Candidates[0].NodePool.Name).To(Equal(nodePool.Name))
		Expect(cmds[0].Replacements).To(HaveLen(1))
		Expect(cmds[0].Replacements[0].NodePoolName).To(Equal(nodePool.Name))
		Expect(cmds[0].Replacements[0].IsStaticNodeClaim).To(BeTrue())
	})

	It("should honor a static NodePool node limit before reserving replacement capacity", func() {
		nodePool = test.StaticNodePool(v1.NodePool{
			Spec: v1.NodePoolSpec{
				Replicas: lo.ToPtr[int64](5),
				Limits:   v1.Limits{resources.Node: resource.MustParse("5")},
				Disruption: v1.Disruption{
					Budgets: []v1.Budget{{Nodes: "100%"}},
				},
			},
		})
		ExpectApplied(ctx, env.Client, nodePool)
		nodeClaims, nodes := test.NodeClaimsAndNodes(5, v1.NodeClaim{ObjectMeta: metav1.ObjectMeta{Labels: labels()}})
		for i := range nodes {
			initNode(nodeClaims[i], nodes[i])
		}
		markUnhealthy(nodes[0], "BadNode")
		env.Clock.Step(31 * time.Minute)

		ExpectSingletonReconciled(ctx, repairController)

		Expect(queue.GetCommands()).To(BeEmpty())
	})

	It("should release a static replacement reservation when command admission loses a race", func() {
		nodePool = test.StaticNodePool(v1.NodePool{
			Spec: v1.NodePoolSpec{
				Replicas: lo.ToPtr[int64](5),
				Limits:   v1.Limits{resources.Node: resource.MustParse("6")},
				Disruption: v1.Disruption{
					Budgets: []v1.Budget{{Nodes: "100%"}},
				},
			},
		})
		ExpectApplied(ctx, env.Client, nodePool)
		nodeClaims, nodes := test.NodeClaimsAndNodes(5, v1.NodeClaim{ObjectMeta: metav1.ObjectMeta{Labels: labels()}})
		for i := range nodes {
			initNode(nodeClaims[i], nodes[i])
		}
		markUnhealthy(nodes[0], "BadNode")
		env.Clock.Step(31 * time.Minute)
		candidates, err := disruption.GetCandidates(ctx, cluster, env.Client, recorder, env.Clock, cloudProvider, repair.ShouldDisrupt, disruption.RepairDisruptionClass, queue)
		Expect(err).NotTo(HaveOccurred())
		Expect(candidates).To(HaveLen(1))
		commands, err := repair.ComputeCommands(ctx, map[string]int{nodePool.Name: 1}, candidates...)
		Expect(err).NotTo(HaveOccurred())
		Expect(commands).To(HaveLen(1))

		queue.Lock()
		queue.ProviderIDToCommand[candidates[0].ProviderID()] = &commands[0]
		queue.Unlock()
		Expect(queue.StartCommand(ctx, &commands[0])).To(MatchError("candidate is being disrupted"))
		queue.Lock()
		delete(queue.ProviderIDToCommand, candidates[0].ProviderID())
		queue.Unlock()

		Expect(cluster.NodePoolState.ReserveNodeCount(nodePool.Name, 6, 1)).To(Equal(int64(1)))
		cluster.NodePoolState.ReleaseNodeCount(nodePool.Name, 1)
	})

	It("should propagate replacement simulation errors", func() {
		initNode(nodeClaim, node)
		markUnhealthy(node, "BadNode")
		env.Clock.Step(31 * time.Minute)
		candidates, err := disruption.GetCandidates(ctx, cluster, env.Client, recorder, env.Clock, cloudProvider, repair.ShouldDisrupt, disruption.RepairDisruptionClass, queue)
		Expect(err).NotTo(HaveOccurred())
		Expect(candidates).To(HaveLen(1))

		injectedErr := errors.New("injected pending pod list failure")
		failingClient := &errorClient{Client: env.Client, failList: &corev1.PodList{}, err: injectedErr}
		failingProvisioner := provisioning.NewProvisioner(
			failingClient,
			recorder,
			cloudProvider,
			cluster,
			env.Clock,
			deviceallocation.NewController(failingClient),
			virtualpods.NewVirtualPodCache(failingClient),
			store,
		)
		failingRepair := disruption.NewRepair(disruption.MakeConsolidation(
			env.Clock,
			cluster,
			failingClient,
			failingProvisioner,
			cloudProvider,
			recorder,
			queue,
		))

		commands, err := failingRepair.ComputeCommands(ctx, map[string]int{nodePool.Name: 1}, candidates...)
		Expect(commands).To(BeEmpty())
		Expect(err).To(MatchError(ContainSubstring(injectedErr.Error())))
	})

	It("should explicitly exclude standalone NodeClaims that have no safe replacement template", func() {
		standaloneClaim, standaloneNode := test.NodeClaimAndNode(v1.NodeClaim{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{
			v1.CapacityTypeLabelKey:  v1.CapacityTypeOnDemand,
			corev1.LabelTopologyZone: "test-zone-1a",
		}}})
		initNode(standaloneClaim, standaloneNode)
		markUnhealthy(standaloneNode, "BadNode")
		env.Clock.Step(31 * time.Minute)

		ExpectSingletonReconciled(ctx, repairController)

		Expect(queue.GetCommands()).To(BeEmpty())
		Expect(recorder.DetectedEvent("repair requires a NodePool to construct and budget a safe replacement")).To(BeTrue())
	})

	// A node whose unhealthy condition does not match any RepairPolicy is left alone.
	It("should not repair a node whose condition does not match any policy", func() {
		initNode(nodeClaim, node)
		markUnhealthy(node, "SomeOtherCondition")
		env.Clock.Step(31 * time.Minute)

		ExpectSingletonReconciled(ctx, repairController)
		Expect(queue.GetCommands()).To(HaveLen(0))
	})

	// Feature-gate off: repair does nothing even for an unhealthy node past toleration.
	It("should not repair when the NodeRepair feature gate is disabled", func() {
		ctx = options.ToContext(ctx, test.Options(test.OptionsFields{FeatureGates: test.FeatureGates{NodeRepair: new(false)}}))
		initNode(nodeClaim, node)
		markUnhealthy(node, "BadNode")
		env.Clock.Step(31 * time.Minute)

		ExpectSingletonReconciled(ctx, repairController)
		Expect(queue.GetCommands()).To(HaveLen(0))
	})

	It("should not repair when --legacy-node-repair is set", func() {
		ctx = options.ToContext(ctx, test.Options(test.OptionsFields{LegacyNodeRepair: new(true), FeatureGates: test.FeatureGates{NodeRepair: new(true)}}))
		initNode(nodeClaim, node)
		markUnhealthy(node, "BadNode")
		env.Clock.Step(31 * time.Minute)

		ExpectSingletonReconciled(ctx, repairController)
		Expect(queue.GetCommands()).To(HaveLen(0))
	})

	Context("uninitialized nodes", func() {
		// registerNode applies a node/nodeclaim that registered but never initialized and syncs cluster state. Cluster
		// state skips an uninitialized node until registration syncs its instance type label.
		registerNode := func(nc *v1.NodeClaim, n *corev1.Node) {
			n.Labels = lo.Assign(n.Labels, map[string]string{v1.NodeRegisteredLabelKey: "true", corev1.LabelInstanceTypeStable: "default-instance-type"})
			nc.StatusConditions().SetTrue(v1.ConditionTypeLaunched)
			nc.StatusConditions().SetTrue(v1.ConditionTypeRegistered)
			ExpectApplied(ctx, env.Client, nc, n)
			ExpectReconcileSucceeded(ctx, nodeStateController, client.ObjectKeyFromObject(n))
			ExpectReconcileSucceeded(ctx, nodeClaimStateController, client.ObjectKeyFromObject(nc))
		}

		It("should repair an unhealthy node that never initialized", func() {
			registerNode(nodeClaim, node)
			markUnhealthy(node, "BadNode")
			env.Clock.Step(31 * time.Minute)

			ExpectSingletonReconciled(ctx, repairController)
			cmds := queue.GetCommands()
			Expect(cmds).To(HaveLen(1))
			Expect(cmds[0].Decision()).To(Equal(disruption.DeleteDecision))

			ExpectObjectReconciled(ctx, env.Client, queue, cmds[0].Candidates[0].NodeClaim)
			ExpectNodeClaimsCascadeDeletion(ctx, env.Client, nodeClaim)
			ExpectNotFound(ctx, env.Client, nodeClaim)
			ExpectMetricCounterValue(disruption.NodeClaimsUnhealthyDisruptedTotal, 1, map[string]string{
				"condition":           "bad_node",
				metrics.NodePoolLabel: nodePool.Name,
			})
		})

		It("should not repair a node that never registered", func() {
			node.Labels = lo.Assign(node.Labels, map[string]string{corev1.LabelInstanceTypeStable: "default-instance-type"})
			nodeClaim.StatusConditions().SetTrue(v1.ConditionTypeLaunched)
			ExpectApplied(ctx, env.Client, nodeClaim, node)
			ExpectReconcileSucceeded(ctx, nodeStateController, client.ObjectKeyFromObject(node))
			ExpectReconcileSucceeded(ctx, nodeClaimStateController, client.ObjectKeyFromObject(nodeClaim))
			markUnhealthy(node, "BadNode")
			env.Clock.Step(31 * time.Minute)

			ExpectSingletonReconciled(ctx, repairController)
			Expect(queue.GetCommands()).To(BeEmpty())
			Expect(recorder.DetectedEvent("Node isn't initialized nor registered")).To(BeTrue())
		})

		It("should not repair before the toleration duration elapses", func() {
			registerNode(nodeClaim, node)
			markUnhealthy(node, "BadNode")
			env.Clock.Step(29 * time.Minute)

			ExpectSingletonReconciled(ctx, repairController)
			Expect(queue.GetCommands()).To(BeEmpty())
		})

		It("should repair without disruption budget", func() {
			nodePool.Spec.Disruption.Budgets = []v1.Budget{{Nodes: "0", Reasons: []v1.DisruptionReason{v1.DisruptionReasonUnhealthy}}}
			ExpectApplied(ctx, env.Client, nodePool)
			registerNode(nodeClaim, node)
			markUnhealthy(node, "BadNode")
			env.Clock.Step(31 * time.Minute)

			ExpectSingletonReconciled(ctx, repairController)
			Expect(queue.GetCommands()).To(HaveLen(1))
		})

		It("should not consume disruption budget for initialized nodes", func() {
			nodePool.Spec.Disruption.Budgets = []v1.Budget{{Nodes: "1", Reasons: []v1.DisruptionReason{v1.DisruptionReasonUnhealthy}}}
			ExpectApplied(ctx, env.Client, nodePool)
			registerNode(nodeClaim, node)
			markUnhealthy(node, "BadNode")
			env.Clock.Step(31 * time.Minute)
			ExpectSingletonReconciled(ctx, repairController)
			Expect(queue.GetCommands()).To(HaveLen(1))

			// Five healthy nodes keep the second repair under the 20% circuit breaker.
			nodeClaims, nodes := test.NodeClaimsAndNodes(5, v1.NodeClaim{ObjectMeta: metav1.ObjectMeta{Labels: labels()}})
			for i := range nodes {
				initNode(nodeClaims[i], nodes[i])
			}
			markUnhealthy(nodes[0], "BadNode")
			env.Clock.Step(31 * time.Minute)
			ExpectSingletonReconciled(ctx, repairController)
			Expect(queue.GetCommands()).To(HaveLen(2))
		})

		It("should measure the toleration from when the last reboot finished", func() {
			registerNode(nodeClaim, node)
			markUnhealthy(node, "BadNode")
			env.Clock.Step(40 * time.Minute)
			nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
			nodeClaim.StatusConditions(status.WithClock(env.Clock)).SetFalse(v1.ConditionTypeRebooting, v1.RebootReasonSucceeded, "node rebooted and rejoined the cluster")
			ExpectApplied(ctx, env.Client, nodeClaim)
			ExpectReconcileSucceeded(ctx, nodeClaimStateController, client.ObjectKeyFromObject(nodeClaim))

			env.Clock.Step(29 * time.Minute)
			ExpectSingletonReconciled(ctx, repairController)
			Expect(queue.GetCommands()).To(BeEmpty())

			env.Clock.Step(2 * time.Minute)
			ExpectSingletonReconciled(ctx, repairController)
			Expect(queue.GetCommands()).To(HaveLen(1))
		})

		It("should not repair a rebooting node", func() {
			registerNode(nodeClaim, node)
			markUnhealthy(node, "BadNode")
			nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
			nodeClaim.StatusConditions().SetTrueWithReason(v1.ConditionTypeRebooting, v1.RebootReasonIssued, "rebooting")
			ExpectApplied(ctx, env.Client, nodeClaim)
			ExpectReconcileSucceeded(ctx, nodeClaimStateController, client.ObjectKeyFromObject(nodeClaim))
			env.Clock.Step(31 * time.Minute)

			ExpectSingletonReconciled(ctx, repairController)
			Expect(queue.GetCommands()).To(BeEmpty())
		})

		It("should repair a node nominated for pending pods", func() {
			registerNode(nodeClaim, node)
			markUnhealthy(node, "BadNode")
			env.Clock.Step(31 * time.Minute)
			cluster.NominateNodeForPod(ctx, node.Spec.ProviderID)

			ExpectSingletonReconciled(ctx, repairController)
			Expect(queue.GetCommands()).To(HaveLen(1))
		})

		It("should not repair a node carrying the do-not-repair annotation", func() {
			node.Annotations = lo.Assign(node.Annotations, map[string]string{v1.DoNotRepairAnnotationKey: "true"})
			registerNode(nodeClaim, node)
			markUnhealthy(node, "BadNode")
			env.Clock.Step(31 * time.Minute)

			ExpectSingletonReconciled(ctx, repairController)
			Expect(queue.GetCommands()).To(BeEmpty())
		})

		It("should stop repairing a NodePool when more than 20% of its nodes are unhealthy", func() {
			nodeClaims, nodes := test.NodeClaimsAndNodes(3, v1.NodeClaim{ObjectMeta: metav1.ObjectMeta{Labels: labels()}})
			for i := range nodes {
				registerNode(nodeClaims[i], nodes[i])
			}
			markUnhealthy(nodes[0], "BadNode")
			markUnhealthy(nodes[1], "BadNode")
			env.Clock.Step(31 * time.Minute)

			ExpectSingletonReconciled(ctx, repairController)
			Expect(queue.GetCommands()).To(BeEmpty())
		})

		DescribeTable("should hold back a node whose pods would move to a node that is still initializing",
			func(addPods func(), reason opmetrics.Value, eventMessage string) {
				initNode(nodeClaim, node)
				bindReschedulablePod(node)
				addPods()
				// This node never initializes, but it has room for the candidate's pods.
				roomyNodeClaim, roomyNode := test.NodeClaimAndNode(v1.NodeClaim{
					ObjectMeta: metav1.ObjectMeta{Labels: labels()},
					Status: v1.NodeClaimStatus{
						Allocatable: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("32"), corev1.ResourcePods: resource.MustParse("100")},
					},
				})
				registerNode(roomyNodeClaim, roomyNode)
				markUnhealthy(node, "BadNode")
				env.Clock.Step(pastDue)

				ExpectSingletonReconciled(ctx, repairController)
				Expect(queue.GetCommands()).To(BeEmpty())
				// Repair's DisruptionBlocked event says why the pods can't move.
				Expect(recorder.Events()).To(ContainElement(And(HaveField("Reason", karpenterevents.DisruptionBlocked), HaveField("Message", ContainSubstring(eventMessage)))))
				expectBlockedReason(reason, node)
			},
			Entry("as waiting-on-initialization", func() {},
				disruption.RepairBlockedWaitingOnInitialization, "would schedule against uninitialized nodeclaim"),
			// The pending pod isn't on the candidate node, so it can't change the reason.
			Entry("as waiting-on-initialization even when an unrelated pending pod can't be scheduled", func() {
				ExpectApplied(ctx, env.Client, test.UnschedulablePod(test.PodOptions{NodeSelector: map[string]string{corev1.LabelTopologyZone: "test-zone-missing"}}))
			}, disruption.RepairBlockedWaitingOnInitialization, "would schedule against uninitialized nodeclaim"),
			// No node can take a pod pinned to a zone that doesn't exist, so waiting alone doesn't explain the block.
			Entry("as no-replacement when another of its pods can't be scheduled anywhere", func() {
				bindReschedulablePod(node, test.PodOptions{NodeSelector: map[string]string{corev1.LabelTopologyZone: "test-zone-missing"}})
			}, disruption.RepairBlockedNoReplacement, "test-zone-missing"),
		)
	})

	Context("held-back reasons", func() {
		// holdBackOnBudget gives the suite's nodepool a zero Unhealthy budget, makes its node past due, runs dc, and checks
		// that the node's blocked_reason is budget.
		holdBackOnBudget := func(dc *disruption.Controller) {
			GinkgoHelper()
			nodePool.Spec.Disruption.Budgets = []v1.Budget{{Nodes: "0", Reasons: []v1.DisruptionReason{v1.DisruptionReasonUnhealthy}}}
			ExpectApplied(ctx, env.Client, nodePool)
			initNode(nodeClaim, node)
			markUnhealthy(node, "BadNode")
			env.Clock.Step(pastDue)
			ExpectSingletonReconciled(ctx, dc)
			expectBlockedReason(disruption.RepairBlockedBudget, node)
		}

		It("should leave blocked_reason empty until the node is past due, even while repair holds it back", func() {
			nodePool.Spec.Disruption.Budgets = []v1.Budget{{Nodes: "0", Reasons: []v1.DisruptionReason{v1.DisruptionReasonUnhealthy}}}
			ExpectApplied(ctx, env.Client, nodePool)
			initNode(nodeClaim, node)
			markUnhealthy(node, "BadNode")
			// The budget holds the node back once its toleration ends, but the node isn't past due until the registration
			// timeout also passes.
			env.Clock.Step(31 * time.Minute)
			ExpectSingletonReconciled(ctx, repairController)
			Expect(queue.GetCommands()).To(BeEmpty())
			expectBlockedReason(notPastDue, node)

			env.Clock.Step(lifecycle.RegistrationTimeout)
			ExpectSingletonReconciled(ctx, repairController)
			expectBlockedReason(disruption.RepairBlockedBudget, node)
		})

		It("should give blocking-pods to a lone node, even though the pass then has no candidates", func() {
			initNode(nodeClaim, node)
			bindBlockingPod(node)
			markUnhealthy(node, "BadNode")
			env.Clock.Step(pastDue)

			// Repair holds the node back while it builds candidates, so the pass ends early with none.
			ExpectSingletonReconciled(ctx, repairController)
			Expect(queue.GetCommands()).To(BeEmpty())
			expectBlockedReason(disruption.RepairBlockedBlockingPods, node)
		})

		It("should give the breaker reason when the nodepool is also out of budget", func() {
			nodePool.Spec.Disruption.Budgets = []v1.Budget{{Nodes: "0", Reasons: []v1.DisruptionReason{v1.DisruptionReasonUnhealthy}}}
			ExpectApplied(ctx, env.Client, nodePool)
			nodeClaims, nodes := test.NodeClaimsAndNodes(3, v1.NodeClaim{ObjectMeta: metav1.ObjectMeta{Labels: labels()}})
			for i := range nodes {
				initNode(nodeClaims[i], nodes[i])
			}
			// Two unhealthy nodes out of three trip the 20% breaker.
			markUnhealthy(nodes[0], "BadNode")
			markUnhealthy(nodes[1], "BadNode")
			env.Clock.Step(pastDue)

			ExpectSingletonReconciled(ctx, repairController)
			// Repair's budget is zero too, so the breaker reason shows the breaker is checked first.
			ExpectMetricGaugeValue(disruption.NodePoolAllowedDisruptions, 0, map[string]string{
				metrics.NodePoolLabel: nodePool.Name,
				metrics.ReasonLabel:   strings.ToLower(string(v1.DisruptionReasonUnhealthy)),
			})
			expectBlockedReason(disruption.RepairBlockedBreaker, nodes[0], nodes[1])
			expectBlockedReason(notPastDue, nodes[2])
		})

		It("should give breaker and budget reasons even when repair acts on another nodepool first", func() {
			otherNodePool := test.NodePool()
			budgetNodePool := test.NodePool()
			budgetNodePool.Spec.Disruption.Budgets = []v1.Budget{{Nodes: "0", Reasons: []v1.DisruptionReason{v1.DisruptionReasonUnhealthy}}}
			ExpectApplied(ctx, env.Client, otherNodePool, budgetNodePool)
			otherNodeClaim, otherNode := test.NodeClaimAndNode(v1.NodeClaim{ObjectMeta: metav1.ObjectMeta{Labels: labelsFor(otherNodePool)}})
			initNode(otherNodeClaim, otherNode)
			// The other node has been unhealthy longer, so it scores higher and repair acts on it first.
			markUnhealthy(otherNode, "BadNode")
			env.Clock.Step(10 * time.Minute)
			nodeClaims, nodes := test.NodeClaimsAndNodes(3, v1.NodeClaim{ObjectMeta: metav1.ObjectMeta{Labels: labels()}})
			for i := range nodes {
				initNode(nodeClaims[i], nodes[i])
			}
			markUnhealthy(nodes[0], "BadNode")
			markUnhealthy(nodes[1], "BadNode")
			budgetNodeClaim, budgetNode := test.NodeClaimAndNode(v1.NodeClaim{ObjectMeta: metav1.ObjectMeta{Labels: labelsFor(budgetNodePool)}})
			initNode(budgetNodeClaim, budgetNode)
			markUnhealthy(budgetNode, "BadNode")
			env.Clock.Step(pastDue)

			ExpectSingletonReconciled(ctx, repairController)
			cmds := queue.GetCommands()
			Expect(cmds).To(HaveLen(1))
			Expect(cmds[0].Candidates[0].NodePool.Name).To(Equal(otherNodePool.Name))
			expectBlockedReason(disruption.RepairBlockedBreaker, nodes[0], nodes[1])
			expectBlockedReason(disruption.RepairBlockedBudget, budgetNode)
			// The queue marks the node that repair acts on for deletion.
			expectBlockedReason(disruption.RepairBlockedReplacing, otherNode)
			expectBlockedReason(notPastDue, nodes[2])
			// Repair checks every candidate against the breaker first, so nodes ranked after the one it acts on get the event.
			breakerEvents := lo.Filter(recorder.Events(), func(e karpenterevents.Event, _ int) bool { return e.Reason == karpenterevents.NodeRepairBlocked })
			Expect(lo.Map(breakerEvents, func(e karpenterevents.Event, _ int) string {
				return string(e.InvolvedObject.(metav1.Object).GetUID())
			})).To(ContainElements(string(nodes[0].UID), string(nodes[1].UID)))
		})

		It("should report 0 once a held-back node recovers, and record its past-due time once", func() {
			holdBackOnBudget(repairController)

			markHealthy(node, "BadNode")
			ExpectSingletonReconciled(ctx, repairController)
			expectBlockedReason(notPastDue, node)
			durationLabels := map[string]string{"nodepool": nodePool.Name, "condition": "bad_node"}
			ExpectMetricHistogramSampleCountValue("karpenter_nodes_repair_past_due_duration_seconds", 1, durationLabels)
			// Another run of the node metrics controller doesn't record it again.
			ExpectSingletonReconciled(ctx, nodeMetricsController)
			ExpectMetricHistogramSampleCountValue("karpenter_nodes_repair_past_due_duration_seconds", 1, durationLabels)
		})

		It("should give a node its new reason when another reason now holds it back", func() {
			nodePool.Spec.Disruption.Budgets = []v1.Budget{{Nodes: "0", Reasons: []v1.DisruptionReason{v1.DisruptionReasonUnhealthy}}}
			ExpectApplied(ctx, env.Client, nodePool)
			nodeClaims, nodes := test.NodeClaimsAndNodes(3, v1.NodeClaim{ObjectMeta: metav1.ObjectMeta{Labels: labels()}})
			for i := range nodes {
				initNode(nodeClaims[i], nodes[i])
			}
			// One unhealthy node of three is within the breaker's limit, so the budget holds it back.
			markUnhealthy(nodes[0], "BadNode")
			env.Clock.Step(pastDue)
			ExpectSingletonReconciled(ctx, repairController)
			expectBlockedReason(disruption.RepairBlockedBudget, nodes[0])

			// A second unhealthy node trips the breaker, which now holds the first node back instead.
			markUnhealthy(nodes[1], "BadNode")
			ExpectSingletonReconciled(ctx, repairController)
			expectBlockedReason(disruption.RepairBlockedBreaker, nodes[0])
		})

		It("should give reasons only for the nodes a failed repair pass checked", func() {
			// The blocked nodes get their own nodepool, so they don't trip the breaker of the node the budget holds back.
			blockedNodePool := test.NodePool()
			ExpectApplied(ctx, env.Client, blockedNodePool)
			addNodeWithBlockingPod := func() *corev1.Node {
				nc, n := test.NodeClaimAndNode(v1.NodeClaim{ObjectMeta: metav1.ObjectMeta{Labels: labelsFor(blockedNodePool)}})
				initNode(nc, n)
				bindBlockingPod(n)
				markUnhealthy(n, "BadNode")
				return n
			}
			failingClient := &errorClient{Client: env.Client}
			_, failingController := newRepairControllerWith(failingClient)
			first := addNodeWithBlockingPod()
			holdBackOnBudget(failingController)
			expectBlockedReason(disruption.RepairBlockedBlockingPods, first)

			// The second node is new, so its reason can only come from the failed pass below.
			second := addNodeWithBlockingPod()
			env.Clock.Step(pastDue)
			// Repair lists Nodes for the breaker after it checks blocking pods and before it checks budgets, so failing that
			// list stops the pass between the two.
			injectedErr := errors.New("injected list failure")
			failingClient.failList, failingClient.err = &corev1.NodeList{}, injectedErr
			err := ExpectSingletonReconcileFailed(ctx, failingController)
			Expect(err).To(MatchError(injectedErr))
			Expect(err).To(MatchError(ContainSubstring("computing disruption decision")))
			expectBlockedReason(disruption.RepairBlockedBlockingPods, first, second)
			expectBlockedReason(disruption.RepairBlockedUnknown, node)

			// NodePool lists fail now, so the pass fails while gathering candidates and gives no reasons at all.
			failingClient.failList = &v1.NodePoolList{}
			err = ExpectSingletonReconcileFailed(ctx, failingController)
			Expect(err).To(MatchError(injectedErr))
			Expect(err).To(MatchError(ContainSubstring("determining candidates")))
			expectBlockedReason(disruption.RepairBlockedUnknown, first, second, node)
		})

		It("should drop a node's budget reason once the budget lifts, even when the pass then fails", func() {
			holdBackOnBudget(repairController)

			// With the budget lifted and the nodepool NotReady, the replacement simulation finds no nodepools and the pass
			// fails. The budget no longer holds the node back, so its reason is dropped.
			nodePool.Spec.Disruption.Budgets = []v1.Budget{{Nodes: "100%"}}
			nodePool.StatusConditions().SetFalse(v1.ConditionTypeValidationSucceeded, "NotReady", "NotReady")
			ExpectApplied(ctx, env.Client, nodePool)
			Expect(ExpectSingletonReconcileFailed(ctx, repairController)).To(MatchError(provisioning.ErrNodePoolsNotFound))
			expectBlockedReason(disruption.RepairBlockedUnknown, node)
		})

		It("should keep the reasons given before a later candidate fails the pass", func() {
			// A static nodepool at its node limit gives its node no-replacement, without a simulation.
			staticNodePool := test.StaticNodePool(v1.NodePool{Spec: v1.NodePoolSpec{
				Replicas: lo.ToPtr[int64](1),
				Limits:   v1.Limits{resources.Node: resource.MustParse("1")},
			}})
			budgetNodePool := test.NodePool()
			budgetNodePool.Spec.Disruption.Budgets = []v1.Budget{{Nodes: "0", Reasons: []v1.DisruptionReason{v1.DisruptionReasonUnhealthy}}}
			breakerNodePool := test.NodePool()
			// Every dynamic nodepool is NotReady, so the replacement simulation for nodePool's node finds no nodepools and the
			// pass fails.
			for _, np := range []*v1.NodePool{nodePool, budgetNodePool, breakerNodePool} {
				np.StatusConditions().SetFalse(v1.ConditionTypeValidationSucceeded, "NotReady", "NotReady")
			}
			ExpectApplied(ctx, env.Client, staticNodePool, nodePool, budgetNodePool, breakerNodePool)
			staticNodeClaim, staticNode := test.NodeClaimAndNode(v1.NodeClaim{ObjectMeta: metav1.ObjectMeta{Labels: labelsFor(staticNodePool)}})
			budgetNodeClaim, budgetNode := test.NodeClaimAndNode(v1.NodeClaim{ObjectMeta: metav1.ObjectMeta{Labels: labelsFor(budgetNodePool)}})
			breakerNodeClaims, breakerNodes := test.NodeClaimsAndNodes(3, v1.NodeClaim{ObjectMeta: metav1.ObjectMeta{Labels: labelsFor(breakerNodePool)}})
			initNode(staticNodeClaim, staticNode)
			initNode(budgetNodeClaim, budgetNode)
			initNode(nodeClaim, node)
			for i := range breakerNodes {
				initNode(breakerNodeClaims[i], breakerNodes[i])
			}
			// The static node has been unhealthy longest, so repair checks it before nodePool's node.
			markUnhealthy(staticNode, "BadNode")
			env.Clock.Step(10 * time.Minute)
			markUnhealthy(node, "BadNode")
			markUnhealthy(budgetNode, "BadNode")
			// Two unhealthy nodes out of three trip the 20% breaker.
			markUnhealthy(breakerNodes[0], "BadNode")
			markUnhealthy(breakerNodes[1], "BadNode")
			env.Clock.Step(pastDue)

			Expect(ExpectSingletonReconcileFailed(ctx, repairController)).To(MatchError(provisioning.ErrNodePoolsNotFound))
			expectBlockedReason(disruption.RepairBlockedNoReplacement, staticNode)
			expectBlockedReason(disruption.RepairBlockedBudget, budgetNode)
			expectBlockedReason(disruption.RepairBlockedBreaker, breakerNodes[0], breakerNodes[1])
			expectBlockedReason(disruption.RepairBlockedUnknown, node)
		})

		It("should keep the last pass's reasons while cluster state isn't synced, since repair doesn't run", func() {
			holdBackOnBudget(repairController)
			// Lift the budget, so a pass that runs acts on the node and changes its reason.
			nodePool.Spec.Disruption.Budgets = []v1.Budget{{Nodes: "100%"}}
			ExpectApplied(ctx, env.Client, nodePool)

			// A NodeClaim without a provider ID, as during any launch, leaves cluster state unsynced.
			launching := test.NodeClaim(v1.NodeClaim{ObjectMeta: metav1.ObjectMeta{Labels: labels()}})
			launching.Status.ProviderID = ""
			ExpectApplied(ctx, env.Client, launching)
			ExpectReconcileSucceeded(ctx, nodeClaimStateController, client.ObjectKeyFromObject(launching))
			Expect(cluster.Synced(ctx)).To(BeFalse())
			ExpectSingletonReconciled(ctx, repairController)
			Expect(queue.GetCommands()).To(BeEmpty())
			expectBlockedReason(disruption.RepairBlockedBudget, node)

			// Once cluster state syncs, repair runs again and acts on the node.
			launching = ExpectExists(ctx, env.Client, launching)
			launching.Status.ProviderID = test.RandomProviderID()
			ExpectApplied(ctx, env.Client, launching)
			ExpectReconcileSucceeded(ctx, nodeClaimStateController, client.ObjectKeyFromObject(launching))
			Expect(cluster.Synced(ctx)).To(BeTrue())
			ExpectSingletonReconciled(ctx, repairController)
			Expect(queue.GetCommands()).To(HaveLen(1))
			expectBlockedReason(disruption.RepairBlockedReplacing, node)
		})

		It("should keep the last pass's reasons while a leftover disruption taint can't be removed, since repair doesn't run", func() {
			patchClient := &errorClient{Client: env.Client, failPatch: &corev1.Node{}}
			_, patchController := newRepairControllerWith(patchClient)
			holdBackOnBudget(patchController)
			// Lift the budget, so a pass that runs acts on the node and changes its reason.
			nodePool.Spec.Disruption.Budgets = []v1.Budget{{Nodes: "100%"}}
			ExpectApplied(ctx, env.Client, nodePool)

			// The patch that removes a leftover disruption taint gets a conflict, so Reconcile requeues without an error
			// before repair runs.
			node = ExpectExists(ctx, env.Client, node)
			node.Spec.Taints = append(node.Spec.Taints, v1.DisruptedNoScheduleTaint)
			ExpectApplied(ctx, env.Client, node)
			ExpectReconcileSucceeded(ctx, nodeStateController, client.ObjectKeyFromObject(node))
			patchClient.err = apierrors.NewConflict(corev1.Resource("nodes"), node.Name, errors.New("injected conflict"))
			ExpectSingletonReconciled(ctx, patchController)
			Expect(queue.GetCommands()).To(BeEmpty())
			expectBlockedReason(disruption.RepairBlockedBudget, node)

			// Once the patch succeeds, the next run removes the taint, and repair acts on the node.
			patchClient.err = nil
			ExpectSingletonReconciled(ctx, patchController)
			Expect(queue.GetCommands()).To(HaveLen(1))
			expectBlockedReason(disruption.RepairBlockedReplacing, node)
		})

		It("should keep a node's reason when its Node and NodeClaim update before repair's next pass", func() {
			holdBackOnBudget(repairController)

			// Cluster state rebuilds its copy of the node on every Node or NodeClaim reconcile, including the informers'
			// one-minute requeue.
			node = ExpectExists(ctx, env.Client, node)
			node.Labels["test-update"] = "true"
			ExpectApplied(ctx, env.Client, node)
			ExpectReconcileSucceeded(ctx, nodeStateController, client.ObjectKeyFromObject(node))
			expectBlockedReason(disruption.RepairBlockedBudget, node)
			nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
			nodeClaim.Labels["test-update"] = "true"
			ExpectApplied(ctx, env.Client, nodeClaim)
			ExpectReconcileSucceeded(ctx, nodeClaimStateController, client.ObjectKeyFromObject(nodeClaim))
			expectBlockedReason(disruption.RepairBlockedBudget, node)
		})

		It("should label a past-due node replacing once repair acts on it, and deleting once the queue deletes it", func() {
			// A finalizer keeps the NodeClaim while it is being deleted, so the node still has a row then.
			nodeClaim.Finalizers = append(nodeClaim.Finalizers, "karpenter.sh/test-finalizer")
			holdBackOnBudget(repairController)

			// Once the budget lifts, repair acts on the node, and the queue marks it for deletion.
			nodePool.Spec.Disruption.Budgets = []v1.Budget{{Nodes: "100%"}}
			ExpectApplied(ctx, env.Client, nodePool)
			ExpectSingletonReconciled(ctx, repairController)
			cmds := queue.GetCommands()
			Expect(cmds).To(HaveLen(1))
			expectBlockedReason(disruption.RepairBlockedReplacing, node)

			// The node runs no pods, so the queue deletes it without waiting for a replacement.
			ExpectObjectReconciled(ctx, env.Client, queue, cmds[0].Candidates[0].NodeClaim)
			ExpectReconcileSucceeded(ctx, nodeClaimStateController, client.ObjectKeyFromObject(nodeClaim))
			expectBlockedReason(disruption.RepairBlockedDeleting, node)
		})

		It("should give rebooting to a node that repair reboots with no drain limit, once the reboot runs past due", func() {
			useRepairPolicies([]cloudprovider.RepairPolicy{
				{ConditionType: "BadNode", ConditionStatus: corev1.ConditionFalse, ReasonRegex: "RebootMe", TolerationDuration: 10 * time.Minute, Action: cloudprovider.RebootNode},
				{ConditionType: "BadNode", ConditionStatus: corev1.ConditionFalse, TolerationDuration: 30 * time.Minute, Action: cloudprovider.ReplaceNode},
			})
			newRepairController()
			initNode(nodeClaim, node)
			markUnhealthyWithReason(node, "BadNode", "RebootMe")
			env.Clock.Step(11 * time.Minute)
			ExpectSingletonReconciled(ctx, repairController)
			// No reboot controller runs here, so the reboot never ends, as when a pod that can't be evicted keeps it waiting.
			Expect(ExpectExists(ctx, env.Client, nodeClaim).StatusConditions().Get(v1.ConditionTypeRebooting).IsTrue()).To(BeTrue())
			expectBlockedReason(notPastDue, node)

			// Nothing limits the drain, so the reboot gets only the registration timeout.
			env.Clock.Step(lifecycle.RegistrationTimeout + time.Minute)
			expectBlockedReason(disruption.RepairBlockedRebooting, node)
		})
	})
})
