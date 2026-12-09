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

package node_test

import (
	"context"
	"time"

	opmetrics "github.com/awslabs/operatorpkg/metrics"
	"github.com/awslabs/operatorpkg/status"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	prometheusmodel "github.com/prometheus/client_model/go"
	"github.com/samber/lo"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/controllers/disruption"
	"sigs.k8s.io/karpenter/pkg/controllers/metrics/node"
	"sigs.k8s.io/karpenter/pkg/controllers/node/health"
	"sigs.k8s.io/karpenter/pkg/controllers/nodeclaim/lifecycle"
	"sigs.k8s.io/karpenter/pkg/controllers/state"
	"sigs.k8s.io/karpenter/pkg/controllers/state/informer"
	"sigs.k8s.io/karpenter/pkg/operator/options"
	"sigs.k8s.io/karpenter/pkg/state/cost"
	"sigs.k8s.io/karpenter/pkg/test"
	. "sigs.k8s.io/karpenter/pkg/test/expectations"
	"sigs.k8s.io/karpenter/pkg/test/nodemetrics"
)

var _ = Describe("Repair Past Due", func() {
	const (
		pastDueTimeMetric     = "karpenter_nodes_repair_past_due_time_seconds"
		pastDueDurationMetric = "karpenter_nodes_repair_past_due_duration_seconds"
	)
	var repairCtx context.Context
	var repairCluster *state.Cluster
	var repairNodeController *informer.NodeController
	var repairNodeClaimController *informer.NodeClaimController
	var repairMetricsController *node.Controller

	nodeRepair := test.OptionsFields{FeatureGates: test.FeatureGates{NodeRepair: new(true)}}

	// badNode is the default policy: a node is past due after its 30m toleration, the 15m registration timeout and its
	// 10m drain bound.
	badNode := cloudprovider.RepairPolicy{
		ConditionType:          "BadNode",
		ConditionStatus:        corev1.ConditionFalse,
		TolerationDuration:     30 * time.Minute,
		TerminationGracePeriod: new(10 * time.Minute),
		Action:                 cloudprovider.ReplaceNode,
	}
	// fatalDisk only matches the Fatal reason: a node is past due after its 10m toleration, the 15m registration timeout
	// and its 5m drain bound.
	fatalDisk := cloudprovider.RepairPolicy{
		ConditionType:          "BadDisk",
		ConditionStatus:        corev1.ConditionFalse,
		ReasonRegex:            "^Fatal$",
		TolerationDuration:     10 * time.Minute,
		TerminationGracePeriod: new(5 * time.Minute),
		Action:                 cloudprovider.ReplaceNode,
	}
	badNodeCondition := corev1.NodeCondition{Type: "BadNode", Status: corev1.ConditionFalse}
	healthyNodeCondition := corev1.NodeCondition{Type: "BadNode", Status: corev1.ConditionTrue}
	fatalDiskCondition := corev1.NodeCondition{Type: "BadDisk", Status: corev1.ConditionFalse, Reason: "Fatal"}
	healthyDiskCondition := corev1.NodeCondition{Type: "BadDisk", Status: corev1.ConditionTrue}

	// startRepair builds cluster state and the metrics controller from the options and policies, as the operator does
	// once at startup.
	startRepair := func(fields test.OptionsFields, policies ...cloudprovider.RepairPolicy) {
		cloudProvider.RepairPolicy = policies
		repairCtx = options.ToContext(ctx, test.Options(fields))
		matcher := lo.Must(health.NewRepairPolicyMatcher(repairCtx, cloudProvider))
		repairCluster = state.NewCluster(env.Clock, env.Client, cloudProvider, state.WithRepairPolicyMatcher(matcher))
		repairNodeController = informer.NewNodeController(env.Client, repairCluster)
		repairNodeClaimController = informer.NewNodeClaimController(env.Client, cloudProvider, repairCluster, cost.NewClusterCost(repairCtx, cloudProvider, env.Client))
		repairMetricsController = node.NewController(env.Clock, repairCluster)
		// The metrics controller never sets cluster state's synced flag, so set it as another controller would.
		Expect(repairCluster.Synced(repairCtx)).To(BeTrue(), "startRepair needs an empty cluster to mark cluster state synced")
	}
	nodeClaimIn := func(nodePool string) *v1.NodeClaim {
		return test.NodeClaim(v1.NodeClaim{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{v1.NodePoolLabelKey: nodePool}}})
	}
	nodePoolNodeClaim := func() *v1.NodeClaim { return nodeClaimIn("default") }
	// applyCondition sets the node's condition as of now and updates cluster state.
	applyCondition := func(n *corev1.Node, condition corev1.NodeCondition) *corev1.Node {
		n = ExpectExists(repairCtx, env.Client, n)
		// Repair counts a condition from no earlier than the node's creation, so keep the clock from starting before it.
		if env.Clock.Now().Before(n.CreationTimestamp.Time) {
			env.Clock.SetTime(n.CreationTimestamp.Time)
		}
		condition.LastTransitionTime = metav1.NewTime(env.Clock.Now())
		n.Status.Conditions = append(lo.Reject(n.Status.Conditions, func(c corev1.NodeCondition, _ int) bool {
			return c.Type == condition.Type
		}), condition)
		ExpectApplied(repairCtx, env.Client, n)
		ExpectReconcileSucceeded(repairCtx, repairNodeController, client.ObjectKeyFromObject(n))
		return n
	}
	// unhealthyNode creates an initialized node for the NodeClaim, with the condition starting now.
	unhealthyNode := func(nodeClaim *v1.NodeClaim, condition corev1.NodeCondition) *corev1.Node {
		n := test.NodeClaimLinkedNode(nodeClaim)
		ExpectApplied(repairCtx, env.Client, nodeClaim, n)
		ExpectMakeNodesAndNodeClaimsInitializedAndStateUpdated(repairCtx, env.Client, env.Clock, repairNodeController, repairNodeClaimController, []*corev1.Node{n}, []*v1.NodeClaim{nodeClaim})
		return applyCondition(n, condition)
	}
	healthyNode := func(nodeClaim *v1.NodeClaim) *corev1.Node {
		return unhealthyNode(nodeClaim, healthyNodeCondition)
	}
	// setDoNotRepair sets or removes do-not-repair on the node only, which is where repair reads it once the node
	// registers.
	setDoNotRepair := func(n *corev1.Node, veto bool) {
		n = ExpectExists(repairCtx, env.Client, n)
		if veto {
			n.Annotations = lo.Assign(n.Annotations, map[string]string{v1.DoNotRepairAnnotationKey: "true"})
		} else {
			delete(n.Annotations, v1.DoNotRepairAnnotationKey)
		}
		ExpectApplied(repairCtx, env.Client, n)
		ExpectReconcileSucceeded(repairCtx, repairNodeController, client.ObjectKeyFromObject(n))
	}
	// startReboot starts the NodeClaim's reboot as of now and updates cluster state. Like repair, it sets the reboot's
	// drain limit, or leaves it unset when there is none.
	startReboot := func(nodeClaim *v1.NodeClaim, drainLimit *time.Duration) {
		nodeClaim = ExpectExists(repairCtx, env.Client, nodeClaim)
		delete(nodeClaim.Annotations, v1.RebootTerminationGracePeriodAnnotationKey)
		if drainLimit != nil {
			nodeClaim.Annotations = lo.Assign(nodeClaim.Annotations, map[string]string{v1.RebootTerminationGracePeriodAnnotationKey: drainLimit.String()})
		}
		nodeClaim.StatusConditions(status.WithClock(env.Clock)).SetTrueWithReason(v1.ConditionTypeRebooting, v1.RebootReasonRequested, "rebooting")
		ExpectApplied(repairCtx, env.Client, nodeClaim)
		ExpectReconcileSucceeded(repairCtx, repairNodeClaimController, client.ObjectKeyFromObject(nodeClaim))
	}
	// finishReboot ends the NodeClaim's reboot as of now and updates cluster state.
	finishReboot := func(nodeClaim *v1.NodeClaim) {
		nodeClaim = ExpectExists(repairCtx, env.Client, nodeClaim)
		nodeClaim.StatusConditions(status.WithClock(env.Clock)).SetFalse(v1.ConditionTypeRebooting, v1.RebootReasonSucceeded, "rebooted")
		ExpectApplied(repairCtx, env.Client, nodeClaim)
		ExpectReconcileSucceeded(repairCtx, repairNodeClaimController, client.ObjectKeyFromObject(nodeClaim))
	}
	// onlyLabels checks that the metric has exactly one series and returns its labels.
	onlyLabels := func(name string) map[string]string {
		GinkgoHelper()
		series := FindMetricsWithLabelValues(name, nil)
		Expect(series).To(HaveLen(1), "series of %s", name)
		return MetricLabels(series[0])
	}
	// pastDueRow is the part of a karpenter_nodes_repair_past_due_time_seconds row that the specs check.
	type pastDueRow struct {
		nodeName      string
		nodePool      string
		condition     string
		blockedReason string
		pastDue       time.Duration
	}
	// pastDueRows returns the rows that the last pass reported.
	pastDueRows := func() []pastDueRow {
		return lo.Map(FindMetricsWithLabelValues(pastDueTimeMetric, nil), func(m *prometheusmodel.Metric, _ int) pastDueRow {
			labels := MetricLabels(m)
			return pastDueRow{nodeName: labels["node_name"], nodePool: labels["nodepool"], condition: labels["condition"],
				blockedReason: labels["blocked_reason"], pastDue: time.Duration(m.GetGauge().GetValue() * float64(time.Second))}
		})
	}
	// holdBack sets why repair's latest pass held back each node, as the repair disruption method would. Each node must
	// already be in cluster state, which ignores the others.
	holdBack := func(reasons map[*corev1.Node]opmetrics.Value) {
		repairCluster.UpdateRepairBlockedReasons(lo.MapEntries(reasons, func(n *corev1.Node, reason opmetrics.Value) (string, string) {
			return n.Spec.ProviderID, reason.Name
		}))
	}
	// expectPastDue runs a pass and checks how many nodes are past due under each condition. It also checks that each
	// managed node in a NodePool has one row, and that a row has a condition and a blocked reason, or neither and is 0.
	expectPastDue := func(counts map[string]int) {
		GinkgoHelper()
		ExpectSingletonReconciled(repairCtx, repairMetricsController)
		rows := pastDueRows()
		var managed []string
		for _, n := range repairCluster.DeepCopyNodes() {
			if n.Node != nil && n.Managed() && n.Labels()[v1.NodePoolLabelKey] != "" {
				managed = append(managed, n.Node.Name)
			}
		}
		Expect(lo.Map(rows, func(row pastDueRow, _ int) string { return row.nodeName })).To(ConsistOf(managed), "each managed node in a NodePool should have one row")
		for _, row := range rows {
			// A row has both labels while the node is past due, and neither while it isn't.
			Expect(row.blockedReason == "").To(Equal(row.condition == ""), "row for "+row.nodeName)
			if row.condition == "" {
				Expect(row.pastDue).To(BeZero(), row.nodeName+" isn't past due, so it should report 0")
			}
		}
		for condition, count := range counts {
			Expect(lo.CountBy(rows, func(row pastDueRow) bool { return row.condition == condition })).To(Equal(count), "past-due nodes under "+condition)
		}
	}
	// expectPastDueAfter checks that one node counts under the condition after wait, but not a minute before.
	expectPastDueAfter := func(wait time.Duration, condition string) {
		GinkgoHelper()
		env.Clock.Step(wait - time.Minute)
		expectPastDue(map[string]int{condition: 0})
		env.Clock.Step(2 * time.Minute)
		expectPastDue(map[string]int{condition: 1})
	}
	// expectRecorded checks how many stretches the histogram recorded under the nodepool and condition, and their total
	// time. It reads 0 when nothing was recorded under them.
	expectRecorded := func(nodePool, condition string, count int, total time.Duration) {
		GinkgoHelper()
		labels := map[string]string{"nodepool": nodePool, "condition": condition}
		series, _ := FindMetricWithLabelValues(pastDueDurationMetric, labels)
		Expect(series.GetHistogram().GetSampleCount()).To(Equal(uint64(count)), "stretches recorded under %v", labels)
		Expect(series.GetHistogram().GetSampleSum()).To(BeNumerically("~", total.Seconds()), "time recorded under %v", labels)
	}
	// expectPastDueRows checks the rows from the last pass. It runs no pass itself, since another pass could hide a value
	// that was wrong in the last one.
	expectPastDueRows := func(want ...pastDueRow) {
		GinkgoHelper()
		Expect(pastDueRows()).To(ConsistOf(want))
	}
	expectNoSeries := func() {
		GinkgoHelper()
		ExpectSingletonReconciled(repairCtx, repairMetricsController)
		Expect(FindMetricsWithLabelValues(pastDueTimeMetric, nil)).To(BeEmpty())
		Expect(FindMetricsWithLabelValues(pastDueDurationMetric, nil)).To(BeEmpty())
	}

	BeforeEach(func() {
		// Cluster state only syncs once it has seen every NodeClaim and Node, so start from an empty cluster.
		ExpectCleanedUp(ctx, env.Client)
		// The API server keeps condition times to the second, so start on a whole second to keep durations exact.
		env.Clock.SetTime(time.Now().Truncate(time.Second))
	})
	AfterEach(func() {
		cloudProvider.RepairPolicy = nil
		ExpectCleanedUp(ctx, env.Client)
		// Each spec builds its own controller, so drop the series it left in the shared metrics.
		nodemetrics.Reset()
	})

	Context("Repair", func() {
		BeforeEach(func() {
			startRepair(nodeRepair, badNode, fatalDisk)
		})
		It("should report 0, with an empty condition, for each managed node that isn't past due", func() {
			Expect(ExpectMetricName(node.RepairPastDueDurationSeconds.(*opmetrics.PrometheusHistogram))).To(Equal(pastDueDurationMetric))
			Expect(ExpectMetricName(node.RepairPastDueTimeSeconds.(*opmetrics.PrometheusGauge))).To(Equal(pastDueTimeMetric))
			// With no nodes, there is nothing to report.
			expectNoSeries()
			healthy := healthyNode(nodePoolNodeClaim())
			unhealthy := unhealthyNode(nodePoolNodeClaim(), badNodeCondition)
			expectPastDue(map[string]int{"bad_node": 0, "bad_disk": 0})
			expectPastDueRows(pastDueRow{healthy.Name, "default", "", "", 0}, pastDueRow{unhealthy.Name, "default", "", "", 0})
			Expect(FindMetricsWithLabelValues(pastDueDurationMetric, nil)).To(BeEmpty())
		})
		It("should not report a count of past-due nodes, since the values above 0 give it", func() {
			unhealthyNode(nodePoolNodeClaim(), badNodeCondition)
			healthyNode(nodePoolNodeClaim())
			env.Clock.Step(2 * time.Hour)
			expectPastDue(map[string]int{"bad_node": 1})
			Expect(lo.CountBy(pastDueRows(), func(row pastDueRow) bool { return row.pastDue > 0 })).To(Equal(1))
			Expect(FindMetricsWithLabelValues("karpenter_nodes_repair_past_due", nil)).To(BeEmpty())
		})
		It("should label the gauge like the other node metrics, and the histogram by nodepool and condition only", func() {
			// It has no instance type label, so cluster cost doesn't look up a NodePool that the spec doesn't create.
			n := unhealthyNode(test.NodeClaim(v1.NodeClaim{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{
				v1.NodePoolLabelKey:        "default",
				corev1.LabelTopologyZone:   "test-zone-1",
				corev1.LabelTopologyRegion: "test-region",
				corev1.LabelArchStable:     "arm64",
				v1.CapacityTypeLabelKey:    v1.CapacityTypeOnDemand,
			}}}), badNodeCondition)
			expectPastDue(map[string]int{"bad_node": 0})
			lifetime, found := FindMetricWithLabelValues(ExpectMetricName(node.Lifetime.(*opmetrics.PrometheusGauge)), map[string]string{"node_name": n.Name})
			Expect(found).To(BeTrue())
			nodeLabels := MetricLabels(lifetime)
			Expect(nodeLabels).To(And(
				HaveKeyWithValue("managed", "true"),
				HaveKeyWithValue("nodepool", "default"),
				HaveKeyWithValue("zone", "test-zone-1"),
				HaveKeyWithValue("region", "test-region"),
				HaveKeyWithValue("arch", "arm64"),
				HaveKeyWithValue("capacity_type", v1.CapacityTypeOnDemand),
			))
			Expect(onlyLabels(pastDueTimeMetric)).To(Equal(lo.Assign(nodeLabels, map[string]string{"condition": "", "blocked_reason": ""})))

			// No repair pass runs in this suite, so a past-due node's reason is unknown unless a spec sets one.
			env.Clock.Step(56 * time.Minute)
			expectPastDue(map[string]int{"bad_node": 1})
			Expect(onlyLabels(pastDueTimeMetric)).To(Equal(lo.Assign(nodeLabels, map[string]string{"condition": "bad_node", "blocked_reason": "unknown"})))

			applyCondition(n, healthyNodeCondition)
			expectPastDue(map[string]int{"bad_node": 0})
			Expect(onlyLabels(pastDueDurationMetric)).To(Equal(map[string]string{"nodepool": "default", "condition": "bad_node"}))
		})
		It("should label a past-due node with why repair's latest pass held it back, or unknown", func() {
			held := unhealthyNode(nodePoolNodeClaim(), badNodeCondition)
			// Step the clock before each new node, since applyCondition moves the clock up to a new node's creation time,
			// which would add time to the earlier nodes.
			env.Clock.Step(time.Minute)
			unexplained := unhealthyNode(nodePoolNodeClaim(), badNodeCondition)
			env.Clock.Step(29 * time.Minute)
			early := unhealthyNode(nodePoolNodeClaim(), badNodeCondition)
			// At 60m, the first two nodes are past due, and the last isn't until 85m.
			env.Clock.Step(30 * time.Minute)
			holdBack(map[*corev1.Node]opmetrics.Value{held: disruption.RepairBlockedBudget, early: disruption.RepairBlockedBreaker})
			expectPastDue(map[string]int{"bad_node": 2})
			// A node that isn't past due has an empty blocked_reason, even when repair holds it back.
			expectPastDueRows(
				pastDueRow{held.Name, "default", "bad_node", "budget", 5 * time.Minute},
				pastDueRow{unexplained.Name, "default", "bad_node", "unknown", 4 * time.Minute},
				pastDueRow{early.Name, "default", "", "", 0},
			)
		})
		It("should label a past-due node replacing and then deleting once repair acts on it, and record how long it was past due once it is gone", func() {
			nodeClaim := nodePoolNodeClaim()
			n := unhealthyNode(nodeClaim, badNodeCondition)
			holdBack(map[*corev1.Node]opmetrics.Value{n: disruption.RepairBlockedBudget})
			// The budget holds the node back from when it is past due at 55m until 65m.
			env.Clock.Step(55 * time.Minute)
			expectPastDue(map[string]int{"bad_node": 1})
			expectPastDueRows(pastDueRow{n.Name, "default", "bad_node", "budget", 0})

			// The disruption queue marks the node while its replacement launches, which beats repair's older reason.
			env.Clock.Step(10 * time.Minute)
			repairCluster.MarkForDeletion(n.Spec.ProviderID)
			expectPastDue(map[string]int{"bad_node": 1})
			expectPastDueRows(pastDueRow{n.Name, "default", "bad_node", "replacing", 10 * time.Minute})

			// The queue deletes the node at 67m.
			env.Clock.Step(2 * time.Minute)
			ExpectDeletionTimestampSet(repairCtx, env.Client, nodeClaim, n)
			ExpectReconcileSucceeded(repairCtx, repairNodeClaimController, client.ObjectKeyFromObject(nodeClaim))
			ExpectReconcileSucceeded(repairCtx, repairNodeController, client.ObjectKeyFromObject(n))
			expectPastDue(map[string]int{"bad_node": 1})
			expectPastDueRows(pastDueRow{n.Name, "default", "bad_node", "deleting", 12 * time.Minute})

			// It's gone at 68m, after 13m past due.
			env.Clock.Step(time.Minute)
			ExpectFinalizersRemoved(repairCtx, env.Client, nodeClaim, n)
			ExpectNotFound(repairCtx, env.Client, nodeClaim, n)
			ExpectReconcileSucceeded(repairCtx, repairNodeClaimController, client.ObjectKeyFromObject(nodeClaim))
			ExpectReconcileSucceeded(repairCtx, repairNodeController, client.ObjectKeyFromObject(n))
			ExpectSingletonReconciled(repairCtx, repairMetricsController)
			expectRecorded("default", "bad_node", 1, 13*time.Minute)
		})
		It("should replace a past-due node's row when its reason changes, and keep counting its time", func() {
			n := unhealthyNode(nodePoolNodeClaim(), badNodeCondition)
			holdBack(map[*corev1.Node]opmetrics.Value{n: disruption.RepairBlockedBudget})
			env.Clock.Step(60 * time.Minute)
			expectPastDue(map[string]int{"bad_node": 1})
			expectPastDueRows(pastDueRow{n.Name, "default", "bad_node", "budget", 5 * time.Minute})

			// The breaker holds the node back now. The node keeps one row, and its time still counts from 55m.
			holdBack(map[*corev1.Node]opmetrics.Value{n: disruption.RepairBlockedBreaker})
			env.Clock.Step(10 * time.Minute)
			expectPastDue(map[string]int{"bad_node": 1})
			expectPastDueRows(pastDueRow{n.Name, "default", "bad_node", "breaker", 15 * time.Minute})
			expectRecorded("default", "bad_node", 0, 0)
		})
		It("should record each node that stops being past due in the same pass", func() {
			first := unhealthyNode(nodePoolNodeClaim(), badNodeCondition)
			// Step the clock first, so creating the second node can't move it and add a second to the first node's time.
			env.Clock.Step(time.Minute)
			second := unhealthyNode(nodePoolNodeClaim(), badNodeCondition)
			// They are past due from 55m and 56m, and both recover at 60m.
			env.Clock.Step(59 * time.Minute)
			expectPastDue(map[string]int{"bad_node": 2})
			applyCondition(first, healthyNodeCondition)
			applyCondition(second, healthyNodeCondition)
			expectPastDue(map[string]int{"bad_node": 0})
			expectRecorded("default", "bad_node", 2, 9*time.Minute)
		})
		It("should report and record each node under its own nodepool", func() {
			healthy := healthyNode(nodePoolNodeClaim())
			otherNodeClaim := nodeClaimIn("other")
			disk := unhealthyNode(otherNodeClaim, fatalDiskCondition)
			// The other nodepool's node is past due from 30m, and the default nodepool's node stays healthy.
			env.Clock.Step(31 * time.Minute)
			expectPastDue(map[string]int{"bad_node": 0, "bad_disk": 1})
			expectPastDueRows(pastDueRow{healthy.Name, "default", "", "", 0}, pastDueRow{disk.Name, "other", "bad_disk", "unknown", time.Minute})
			// Another pass while the node is still past due records nothing.
			expectPastDue(map[string]int{"bad_node": 0, "bad_disk": 1})
			expectRecorded("other", "bad_disk", 0, 0)

			applyCondition(disk, healthyDiskCondition)
			expectPastDue(map[string]int{"bad_disk": 0})
			expectRecorded("other", "bad_disk", 1, time.Minute)
			expectRecorded("default", "bad_disk", 0, 0)
			expectPastDueRows(pastDueRow{healthy.Name, "default", "", "", 0}, pastDueRow{disk.Name, "other", "", "", 0})

			// Once the other nodepool's node is gone, its 0 row goes too, and nothing more is recorded.
			ExpectDeleted(repairCtx, env.Client, otherNodeClaim, disk)
			ExpectReconcileSucceeded(repairCtx, repairNodeClaimController, client.ObjectKeyFromObject(otherNodeClaim))
			ExpectReconcileSucceeded(repairCtx, repairNodeController, client.ObjectKeyFromObject(disk))
			expectPastDue(map[string]int{"bad_node": 0, "bad_disk": 0})
			expectPastDueRows(pastDueRow{healthy.Name, "default", "", "", 0})
			expectRecorded("other", "bad_disk", 1, time.Minute)
		})
		It("should not emit any series until another controller marks cluster state synced", func() {
			// Clear the synced flag that startRepair set.
			repairCluster.SetSynced(false)
			unhealthyNode(nodePoolNodeClaim(), badNodeCondition)
			n := unhealthyNode(nodePoolNodeClaim(), badNodeCondition)
			env.Clock.Step(2 * time.Hour)
			expectNoSeries()
			// A node that stops being past due before cluster state is marked synced isn't recorded.
			applyCondition(n, healthyNodeCondition)
			expectNoSeries()
			// Cluster state has every NodeClaim and Node, but the metrics controller doesn't set the flag itself.
			Expect(repairCluster.HasSynced()).To(BeFalse())

			Expect(repairCluster.Synced(repairCtx)).To(BeTrue())
			expectPastDue(map[string]int{"bad_node": 1, "bad_disk": 0})
			expectRecorded("default", "bad_node", 0, 0)
		})
		It("should keep reporting while NodeClaims are still launching", func() {
			unhealthyNode(nodePoolNodeClaim(), badNodeCondition)
			env.Clock.Step(2 * time.Hour)
			expectPastDue(map[string]int{"bad_node": 1})
			// Neither NodeClaim has a node yet, and the sync check fails until the one with no provider ID launches.
			launched, launching := nodePoolNodeClaim(), nodePoolNodeClaim()
			launching.Status.ProviderID = ""
			ExpectApplied(repairCtx, env.Client, launched, launching)
			ExpectReconcileSucceeded(repairCtx, repairNodeClaimController, client.ObjectKeyFromObject(launched))
			ExpectReconcileSucceeded(repairCtx, repairNodeClaimController, client.ObjectKeyFromObject(launching))
			Expect(repairCluster.Synced(repairCtx)).To(BeFalse())
			Expect(repairCluster.HasSynced()).To(BeTrue())
			expectPastDue(map[string]int{"bad_node": 1})
		})
		DescribeTable("should count a node once its condition outlasts the toleration, the registration timeout and the drain bound",
			func(policyBound, nodeClaimBound *time.Duration, drainBound time.Duration) {
				policy := badNode
				policy.TerminationGracePeriod = policyBound
				startRepair(nodeRepair, policy)
				nodeClaim := nodePoolNodeClaim()
				if nodeClaimBound != nil {
					nodeClaim.Spec.TerminationGracePeriod = &metav1.Duration{Duration: *nodeClaimBound}
				}
				unhealthyNode(nodeClaim, badNodeCondition)

				expectPastDueAfter(badNode.TolerationDuration+lifecycle.RegistrationTimeout+drainBound, "bad_node")
			},
			Entry("using the policy's drain bound", new(10*time.Minute), nil, 10*time.Minute),
			Entry("using the policy's drain bound when the NodeClaim's is longer", new(5*time.Minute), new(time.Hour), 5*time.Minute),
			Entry("using a shorter NodeClaim termination grace period", new(10*time.Minute), new(time.Minute), time.Minute),
			Entry("using the NodeClaim termination grace period when the policy sets none", nil, new(5*time.Minute), 5*time.Minute),
			Entry("using no drain bound when nothing sets one", nil, nil, time.Duration(0)),
		)
		It("should use each condition's own policy, matched by reason", func() {
			unhealthyNode(nodePoolNodeClaim(), fatalDiskCondition)
			// A reason the specific policy doesn't match falls back to the default policy.
			unhealthyNode(nodePoolNodeClaim(), corev1.NodeCondition{Type: "BadDisk", Status: corev1.ConditionFalse, Reason: "Worn"})
			unhealthyNode(nodePoolNodeClaim(), badNodeCondition)

			env.Clock.Step(29 * time.Minute)
			expectPastDue(map[string]int{"bad_disk": 0, "bad_node": 0})
			env.Clock.Step(2 * time.Minute)
			expectPastDue(map[string]int{"bad_disk": 1, "bad_node": 0})
			env.Clock.Step(25 * time.Minute)
			expectPastDue(map[string]int{"bad_disk": 2, "bad_node": 1})
		})
		It("should report how long each node has been past due while it is past due", func() {
			first := unhealthyNode(nodePoolNodeClaim(), badNodeCondition)
			env.Clock.Step(10 * time.Minute)
			disk := unhealthyNode(nodePoolNodeClaim(), fatalDiskCondition)
			later := unhealthyNode(nodePoolNodeClaim(), badNodeCondition)

			// At 60m, the first node has been past due since 55m and the disk node since 40m. The later node is past due
			// from 65m, so it still reports 0.
			env.Clock.Step(50 * time.Minute)
			expectPastDue(map[string]int{"bad_node": 1, "bad_disk": 1})
			expectPastDueRows(
				pastDueRow{first.Name, "default", "bad_node", "unknown", 5 * time.Minute},
				pastDueRow{disk.Name, "default", "bad_disk", "unknown", 20 * time.Minute},
				pastDueRow{later.Name, "default", "", "", 0},
			)
			// At 70m, the times have grown and the later node is past due too.
			env.Clock.Step(10 * time.Minute)
			expectPastDue(map[string]int{"bad_node": 2, "bad_disk": 1})
			expectPastDueRows(
				pastDueRow{first.Name, "default", "bad_node", "unknown", 15 * time.Minute},
				pastDueRow{disk.Name, "default", "bad_disk", "unknown", 30 * time.Minute},
				pastDueRow{later.Name, "default", "bad_node", "unknown", 5 * time.Minute},
			)
		})
		It("should count a node once, under the condition repair acts on", func() {
			// The reboot policy: a node is past due after its 5m toleration, the 15m registration timeout and its 5m drain
			// bound.
			startRepair(nodeRepair, badNode, cloudprovider.RepairPolicy{
				ConditionType:          "BadDisk",
				ConditionStatus:        corev1.ConditionFalse,
				ReasonRegex:            "^Transient$",
				TolerationDuration:     5 * time.Minute,
				TerminationGracePeriod: new(5 * time.Minute),
				Action:                 cloudprovider.RebootNode,
			})
			n := unhealthyNode(nodePoolNodeClaim(), badNodeCondition)
			applyCondition(n, corev1.NodeCondition{Type: "BadDisk", Status: corev1.ConditionFalse, Reason: "Transient"})

			env.Clock.Step(24 * time.Minute)
			expectPastDue(map[string]int{"bad_disk": 0, "bad_node": 0})
			// Repair acts on the reboot for BadDisk, which is past due.
			env.Clock.Step(2 * time.Minute)
			expectPastDue(map[string]int{"bad_disk": 1, "bad_node": 0})
			expectPastDueRows(pastDueRow{n.Name, "default", "bad_disk", "unknown", time.Minute})
			// Repair now acts on the replace for BadNode, but the node stays past due from 25m, so nothing is recorded.
			env.Clock.Step(5 * time.Minute)
			expectPastDue(map[string]int{"bad_disk": 0, "bad_node": 1})
			expectRecorded("default", "bad_disk", 0, 0)
			expectPastDueRows(pastDueRow{n.Name, "default", "bad_node", "unknown", 6 * time.Minute})

			// Both recover at 40m, so the whole stretch is recorded under the condition repair acted on last.
			env.Clock.Step(9 * time.Minute)
			applyCondition(n, healthyNodeCondition)
			applyCondition(n, healthyDiskCondition)
			expectPastDue(map[string]int{"bad_disk": 0, "bad_node": 0})
			expectRecorded("default", "bad_node", 1, 15*time.Minute)
			expectRecorded("default", "bad_disk", 0, 0)
			expectPastDueRows(pastDueRow{n.Name, "default", "", "", 0})
		})
		DescribeTable("should record the whole stretch when another condition keeps the node past due",
			func(recoverAt time.Duration) {
				n := unhealthyNode(nodePoolNodeClaim(), fatalDiskCondition)
				applyCondition(n, badNodeCondition)
				// BadDisk makes the node past due from 30m.
				env.Clock.Step(31 * time.Minute)
				expectPastDue(map[string]int{"bad_disk": 1, "bad_node": 0})
				expectPastDueRows(pastDueRow{n.Name, "default", "bad_disk", "unknown", time.Minute})

				// BadDisk recovers. BadNode's policy has been eligible since 30m, so the node stays past due, whether or not
				// BadNode's own deadline at 55m has passed.
				env.Clock.Step(recoverAt - 31*time.Minute)
				applyCondition(n, healthyDiskCondition)
				expectPastDue(map[string]int{"bad_disk": 0, "bad_node": 1})
				expectRecorded("default", "bad_node", 0, 0)
				// Its time still counts from 30m.
				expectPastDueRows(pastDueRow{n.Name, "default", "bad_node", "unknown", recoverAt - 30*time.Minute})

				// The node was past due from 30m until BadNode recovers at 70m.
				env.Clock.Step(70*time.Minute - recoverAt)
				applyCondition(n, healthyNodeCondition)
				expectPastDue(map[string]int{"bad_disk": 0, "bad_node": 0})
				expectRecorded("default", "bad_node", 1, 40*time.Minute)
				expectRecorded("default", "bad_disk", 0, 0)
				expectPastDueRows(pastDueRow{n.Name, "default", "", "", 0})
			},
			Entry("when BadDisk recovers before BadNode's own deadline", 40*time.Minute),
			Entry("when BadDisk recovers after BadNode's own deadline", 60*time.Minute),
		)
		It("should keep a node past due when only its condition's reason changes, to one whose policy has a later deadline", func() {
			n := unhealthyNode(nodePoolNodeClaim(), fatalDiskCondition)
			// The Fatal policy makes the node past due from 30m.
			env.Clock.Step(35 * time.Minute)
			expectPastDue(map[string]int{"bad_disk": 1})

			// The condition keeps its transition time, so the default policy that now matches has been eligible since 30m.
			// Alone, it would make the node past due only from 55m.
			n = ExpectExists(repairCtx, env.Client, n)
			for i := range n.Status.Conditions {
				if n.Status.Conditions[i].Type == fatalDiskCondition.Type {
					n.Status.Conditions[i].Reason = "Worn"
				}
			}
			ExpectApplied(repairCtx, env.Client, n)
			ExpectReconcileSucceeded(repairCtx, repairNodeController, client.ObjectKeyFromObject(n))
			expectPastDue(map[string]int{"bad_disk": 1})
			expectPastDueRows(pastDueRow{n.Name, "default", "bad_disk", "unknown", 5 * time.Minute})
			expectRecorded("default", "bad_disk", 0, 0)
		})
		It("should not record or report the time do-not-repair blocked repair", func() {
			n := unhealthyNode(nodePoolNodeClaim(), badNodeCondition)
			// The node is past due from 55m until do-not-repair blocks repair at 65m. Then it reports 0.
			env.Clock.Step(60 * time.Minute)
			expectPastDue(map[string]int{"bad_node": 1})
			env.Clock.Step(5 * time.Minute)
			setDoNotRepair(n, true)
			expectPastDue(map[string]int{"bad_node": 0})
			expectPastDueRows(pastDueRow{n.Name, "default", "", "", 0})
			expectRecorded("default", "bad_node", 1, 10*time.Minute)

			// Removing do-not-repair at 100m starts a new stretch, which ends when the node recovers at 110m.
			env.Clock.Step(35 * time.Minute)
			expectPastDue(map[string]int{"bad_node": 0})
			setDoNotRepair(n, false)
			expectPastDue(map[string]int{"bad_node": 1})
			expectPastDueRows(pastDueRow{n.Name, "default", "bad_node", "unknown", 0})
			env.Clock.Step(10 * time.Minute)
			expectPastDue(map[string]int{"bad_node": 1})
			expectPastDueRows(pastDueRow{n.Name, "default", "bad_node", "unknown", 10 * time.Minute})
			applyCondition(n, healthyNodeCondition)
			expectPastDue(map[string]int{"bad_node": 0})
			expectPastDueRows(pastDueRow{n.Name, "default", "", "", 0})
			expectRecorded("default", "bad_node", 2, 20*time.Minute)
		})
		It("should keep counting a node when a policy with a longer drain bound becomes eligible later", func() {
			// BadNode's policy has no drain bound, so the node is past due 10m + 15m after its condition starts.
			startRepair(nodeRepair,
				cloudprovider.RepairPolicy{ConditionType: "BadNode", ConditionStatus: corev1.ConditionFalse, TolerationDuration: 10 * time.Minute, Action: cloudprovider.ReplaceNode},
				cloudprovider.RepairPolicy{ConditionType: "BadDisk", ConditionStatus: corev1.ConditionFalse, ReasonRegex: "^Fatal$", TolerationDuration: 50 * time.Minute, TerminationGracePeriod: new(time.Hour), Action: cloudprovider.ReplaceNode},
			)
			n := unhealthyNode(nodePoolNodeClaim(), badNodeCondition)
			applyCondition(n, fatalDiskCondition)
			expectPastDueAfter(25*time.Minute, "bad_node")

			// BadDisk's policy becomes eligible at 50m. Its longer drain bound doesn't move BadNode's deadline.
			env.Clock.Step(25 * time.Minute)
			expectPastDue(map[string]int{"bad_node": 1, "bad_disk": 0})
			expectRecorded("default", "bad_node", 0, 0)
		})
		DescribeTable("should keep the deadline that the first eligible policy sets when another policy is eligible too",
			func(diskToleration time.Duration, diskDrainBound *time.Duration, condition string) {
				disk := fatalDisk
				disk.TolerationDuration = diskToleration
				disk.TerminationGracePeriod = diskDrainBound
				startRepair(nodeRepair, badNode, disk)
				n := unhealthyNode(nodePoolNodeClaim(), badNodeCondition)
				applyCondition(n, fatalDiskCondition)
				// BadNode's policy is eligible from 30m with a 10m drain bound. The deadline uses the bound as of then, so the
				// node is past due from 55m.
				expectPastDueAfter(55*time.Minute, condition)
			},
			// BadDisk's policy alone would make the node past due from 50m.
			Entry("when one with a shorter drain bound becomes eligible later", 35*time.Minute, new(time.Duration(0)), "bad_node"),
			// Policies with the same action, priority and eligibility select the lower condition type.
			Entry("when one without a drain bound becomes eligible at the same time", 30*time.Minute, nil, "bad_disk"),
			Entry("when one without a drain bound becomes eligible later", 35*time.Minute, nil, "bad_node"),
		)
		It("should report 0 for a node while it reboots with a drain limit, and should restart the toleration once the reboot ends", func() {
			nodeClaim := nodePoolNodeClaim()
			n := unhealthyNode(nodeClaim, badNodeCondition)
			env.Clock.Step(40 * time.Minute)
			startReboot(nodeClaim, badNode.TerminationGracePeriod)

			// The reboot runs past when the node would otherwise be past due, but its drain limit lets the reboot controller
			// bound it.
			env.Clock.Step(time.Hour)
			expectPastDue(map[string]int{"bad_node": 0})
			expectPastDueRows(pastDueRow{n.Name, "default", "", "", 0})

			// Once the reboot ends, the node is past due 55m later, not 55m after the condition started.
			finishReboot(nodeClaim)
			expectPastDueAfter(55*time.Minute, "bad_node")
		})
		// transientDisk reboots the node with no drain limit: a node is past due after its 5m toleration and the 15m
		// registration timeout.
		transientDisk := cloudprovider.RepairPolicy{
			ConditionType:      "BadDisk",
			ConditionStatus:    corev1.ConditionFalse,
			ReasonRegex:        "^Transient$",
			TolerationDuration: 5 * time.Minute,
			Action:             cloudprovider.RebootNode,
		}
		transientDiskCondition := corev1.NodeCondition{Type: "BadDisk", Status: corev1.ConditionFalse, Reason: "Transient"}
		It("should count a node while it reboots with no drain limit, since a pod that can't be evicted keeps it waiting", func() {
			startRepair(nodeRepair, badNode, transientDisk)
			nodeClaim := nodePoolNodeClaim()
			n := unhealthyNode(nodeClaim, transientDiskCondition)
			// Repair starts the reboot once the toleration ends at 5m.
			env.Clock.Step(5 * time.Minute)
			startReboot(nodeClaim, nil)
			expectPastDueAfter(lifecycle.RegistrationTimeout, "bad_disk")
			expectPastDueRows(pastDueRow{n.Name, "default", "bad_disk", "rebooting", time.Minute})

			// A day later, the drain still waits, and the node is still past due.
			env.Clock.Step(24 * time.Hour)
			expectPastDue(map[string]int{"bad_disk": 1})
			expectPastDueRows(pastDueRow{n.Name, "default", "bad_disk", "rebooting", 24*time.Hour + time.Minute})

			// Once the reboot ends, the toleration restarts, so the stretch ends.
			finishReboot(nodeClaim)
			expectPastDue(map[string]int{"bad_disk": 0})
			expectRecorded("default", "bad_disk", 1, 24*time.Hour+time.Minute)
		})
		It("should give a second reboot with no drain limit the registration timeout from when it starts", func() {
			startRepair(nodeRepair, badNode, transientDisk)
			nodeClaim := nodePoolNodeClaim()
			unhealthyNode(nodeClaim, transientDiskCondition)
			// The first reboot runs from 5m to 10m. The condition stays, so repair reboots the node again at 15m.
			env.Clock.Step(5 * time.Minute)
			startReboot(nodeClaim, nil)
			env.Clock.Step(5 * time.Minute)
			finishReboot(nodeClaim)
			env.Clock.Step(5 * time.Minute)
			startReboot(nodeClaim, nil)

			// The toleration restarted when the first reboot ended, so the node is past due from 30m, not from 20m.
			expectPastDueAfter(lifecycle.RegistrationTimeout, "bad_disk")
		})
		It("should count a rebooting node once its NodeClaim is being deleted, as after a failed reboot", func() {
			nodeClaim := nodePoolNodeClaim()
			n := unhealthyNode(nodeClaim, badNodeCondition)
			env.Clock.Step(40 * time.Minute)
			startReboot(nodeClaim, badNode.TerminationGracePeriod)
			env.Clock.Step(time.Hour)
			expectPastDue(map[string]int{"bad_node": 0})

			// When a reboot fails, the reboot controller deletes the NodeClaim and leaves the reboot condition as it is.
			ExpectDeletionTimestampSet(repairCtx, env.Client, nodeClaim)
			ExpectReconcileSucceeded(repairCtx, repairNodeClaimController, client.ObjectKeyFromObject(nodeClaim))
			expectPastDue(map[string]int{"bad_node": 1})
			// The reboot held the node back, so its time starts at this pass.
			expectPastDueRows(pastDueRow{n.Name, "default", "bad_node", "deleting", 0})
		})
		DescribeTable("should record how long a node was past due, and report 0 for it or drop its row, once it stops being past due",
			func(stop func(*corev1.Node, *v1.NodeClaim), gone bool) {
				nodeClaim := nodePoolNodeClaim()
				n := unhealthyNode(nodeClaim, badNodeCondition)
				// Another node becomes unhealthy a minute later and stays past due throughout. Stepping the clock first keeps
				// its creation from moving the clock and adding a second to this node's time.
				env.Clock.Step(time.Minute)
				other := unhealthyNode(nodePoolNodeClaim(), badNodeCondition)
				// The node is past due from 55m, and the other node from 56m. Nothing is recorded while they stay past due.
				env.Clock.Step(59 * time.Minute)
				expectPastDue(map[string]int{"bad_node": 2})
				env.Clock.Step(5 * time.Minute)
				expectPastDue(map[string]int{"bad_node": 2})
				expectRecorded("default", "bad_node", 0, 0)
				expectPastDueRows(pastDueRow{n.Name, "default", "bad_node", "unknown", 10 * time.Minute}, pastDueRow{other.Name, "default", "bad_node", "unknown", 9 * time.Minute})

				// It stops being past due at 65m. It reports 0 again unless it is gone, and the other node keeps its row.
				stop(n, nodeClaim)
				expectPastDue(map[string]int{"bad_node": 1})
				expectRecorded("default", "bad_node", 1, 10*time.Minute)
				rows := []pastDueRow{{other.Name, "default", "bad_node", "unknown", 9 * time.Minute}}
				if !gone {
					rows = append(rows, pastDueRow{n.Name, "default", "", "", 0})
				}
				expectPastDueRows(rows...)

				// It's recorded once, not on every pass.
				env.Clock.Step(time.Minute)
				expectPastDue(map[string]int{"bad_node": 1})
				expectRecorded("default", "bad_node", 1, 10*time.Minute)
			},
			Entry("when it recovers", func(n *corev1.Node, _ *v1.NodeClaim) {
				applyCondition(n, healthyNodeCondition)
			}, false),
			Entry("when repair reboots it with a drain limit", func(_ *corev1.Node, nodeClaim *v1.NodeClaim) {
				startReboot(nodeClaim, badNode.TerminationGracePeriod)
			}, false),
			Entry("when it is gone", func(n *corev1.Node, nodeClaim *v1.NodeClaim) {
				ExpectDeleted(repairCtx, env.Client, nodeClaim, n)
				ExpectReconcileSucceeded(repairCtx, repairNodeClaimController, client.ObjectKeyFromObject(nodeClaim))
				ExpectReconcileSucceeded(repairCtx, repairNodeController, client.ObjectKeyFromObject(n))
			}, true),
			Entry("when it gets do-not-repair", func(n *corev1.Node, _ *v1.NodeClaim) {
				setDoNotRepair(n, true)
			}, false),
		)
		It("should not record a negative time when the clock steps back", func() {
			n := unhealthyNode(nodePoolNodeClaim(), badNodeCondition)
			env.Clock.Step(60 * time.Minute)
			expectPastDue(map[string]int{"bad_node": 1})

			// The node became past due at 55m, and the clock steps back to 50m as it recovers.
			env.Clock.Step(-10 * time.Minute)
			applyCondition(n, healthyNodeCondition)
			expectPastDue(map[string]int{"bad_node": 0})
			expectRecorded("default", "bad_node", 1, 0)
		})
		It("should not report a negative time when the clock steps back", func() {
			n := unhealthyNode(nodePoolNodeClaim(), badNodeCondition)
			// do-not-repair holds the node back until 60m, so its stretch starts then, not at 55m.
			setDoNotRepair(n, true)
			env.Clock.Step(60 * time.Minute)
			expectPastDue(map[string]int{"bad_node": 0})
			setDoNotRepair(n, false)
			env.Clock.Step(time.Minute)
			expectPastDue(map[string]int{"bad_node": 1})
			expectPastDueRows(pastDueRow{n.Name, "default", "bad_node", "unknown", time.Minute})

			// The clock steps back to 56m. The node is still past due, but its stretch starts later.
			env.Clock.Step(-5 * time.Minute)
			expectPastDue(map[string]int{"bad_node": 1})
			expectPastDueRows(pastDueRow{n.Name, "default", "bad_node", "unknown", 0})
		})
		It("should report 0 for a node that recovers before it is past due, and record nothing", func() {
			n := unhealthyNode(nodePoolNodeClaim(), badNodeCondition)
			env.Clock.Step(54 * time.Minute)
			expectPastDue(map[string]int{"bad_node": 0})
			expectPastDueRows(pastDueRow{n.Name, "default", "", "", 0})

			applyCondition(n, healthyNodeCondition)
			expectPastDue(map[string]int{"bad_node": 0})
			expectPastDueRows(pastDueRow{n.Name, "default", "", "", 0})
			expectRecorded("default", "bad_node", 0, 0)
		})
		It("should report 0 for a node with do-not-repair", func() {
			overdue := unhealthyNode(nodePoolNodeClaim(), badNodeCondition)
			// Step the clock first, so creating the other node can't move it and add a second to the first node's time.
			env.Clock.Step(time.Minute)
			vetoed := unhealthyNode(nodePoolNodeClaim(), badNodeCondition)
			setDoNotRepair(vetoed, true)

			env.Clock.Step(119 * time.Minute)
			expectPastDue(map[string]int{"bad_node": 1})
			expectPastDueRows(pastDueRow{overdue.Name, "default", "bad_node", "unknown", 65 * time.Minute}, pastDueRow{vetoed.Name, "default", "", "", 0})
		})
		// Repair acts only on a node with a NodeClaim and a NodePool, so no other node gets a row.
		DescribeTable("should not report a node",
			func(addNode func()) {
				managed := unhealthyNode(nodePoolNodeClaim(), badNodeCondition)
				addNode()
				// Cluster state has the other node too, so only repair's rules can keep it from getting a row.
				Expect(repairCluster.DeepCopyNodes()).To(HaveLen(2))

				env.Clock.Step(2 * time.Hour)
				expectPastDue(map[string]int{"bad_node": 1})
				Expect(onlyLabels(pastDueTimeMetric)).To(HaveKeyWithValue("node_name", managed.Name))
			},
			Entry("without a NodePool", func() {
				unhealthyNode(test.NodeClaim(), badNodeCondition)
			}),
			// It has a NodePool label, so only the missing NodeClaim keeps it from getting a row. Cluster state only tracks a
			// node like this once it has a provider ID and is initialized.
			Entry("without a NodeClaim", func() {
				n := test.Node(test.NodeOptions{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{v1.NodePoolLabelKey: "unmanaged"}}, ProviderID: test.RandomProviderID()})
				ExpectApplied(repairCtx, env.Client, n)
				ExpectMakeNodesInitialized(repairCtx, env.Client, env.Clock, n)
				applyCondition(n, badNodeCondition)
			}),
		)
		It("should count a deleting node until it is gone", func() {
			nodeClaim := nodePoolNodeClaim()
			n := unhealthyNode(nodeClaim, badNodeCondition)
			env.Clock.Step(56 * time.Minute)
			ExpectDeletionTimestampSet(repairCtx, env.Client, nodeClaim, n)
			ExpectReconcileSucceeded(repairCtx, repairNodeClaimController, client.ObjectKeyFromObject(nodeClaim))
			ExpectReconcileSucceeded(repairCtx, repairNodeController, client.ObjectKeyFromObject(n))
			expectPastDue(map[string]int{"bad_node": 1})
			// Nothing is recorded while the node is still deleting.
			env.Clock.Step(time.Minute)
			expectPastDue(map[string]int{"bad_node": 1})
			expectRecorded("default", "bad_node", 0, 0)

			ExpectFinalizersRemoved(repairCtx, env.Client, nodeClaim, n)
			ExpectNotFound(repairCtx, env.Client, nodeClaim, n)
			ExpectReconcileSucceeded(repairCtx, repairNodeClaimController, client.ObjectKeyFromObject(nodeClaim))
			ExpectReconcileSucceeded(repairCtx, repairNodeController, client.ObjectKeyFromObject(n))
			ExpectSingletonReconciled(repairCtx, repairMetricsController)
			// Its row is gone with it.
			expectPastDueRows()
			// It was past due from 55m until it was gone at 57m.
			expectRecorded("default", "bad_node", 1, 2*time.Minute)
		})
		It("should report 0 for a deleting node that isn't past due, until it is gone", func() {
			nodeClaim := nodePoolNodeClaim()
			n := unhealthyNode(nodeClaim, badNodeCondition)
			ExpectDeletionTimestampSet(repairCtx, env.Client, nodeClaim, n)
			ExpectReconcileSucceeded(repairCtx, repairNodeClaimController, client.ObjectKeyFromObject(nodeClaim))
			ExpectReconcileSucceeded(repairCtx, repairNodeController, client.ObjectKeyFromObject(n))
			expectPastDue(map[string]int{"bad_node": 0})
			expectPastDueRows(pastDueRow{n.Name, "default", "", "", 0})

			ExpectFinalizersRemoved(repairCtx, env.Client, nodeClaim, n)
			ExpectNotFound(repairCtx, env.Client, nodeClaim, n)
			ExpectReconcileSucceeded(repairCtx, repairNodeClaimController, client.ObjectKeyFromObject(nodeClaim))
			ExpectReconcileSucceeded(repairCtx, repairNodeController, client.ObjectKeyFromObject(n))
			expectPastDue(map[string]int{"bad_node": 0})
			expectPastDueRows()
			expectRecorded("default", "bad_node", 0, 0)
		})
	})

	DescribeTable("should not emit any series while the repair disruption method doesn't run",
		func(fields test.OptionsFields) {
			startRepair(fields, badNode)
			n := unhealthyNode(nodePoolNodeClaim(), badNodeCondition)
			env.Clock.Step(2 * time.Hour)
			expectNoSeries()

			applyCondition(n, healthyNodeCondition)
			expectNoSeries()
		},
		Entry("when node repair is off", test.OptionsFields{FeatureGates: test.FeatureGates{NodeRepair: new(false)}}),
		Entry("with --legacy-node-repair, which runs the legacy controller instead",
			test.OptionsFields{FeatureGates: test.FeatureGates{NodeRepair: new(true)}, LegacyNodeRepair: new(true)}),
	)
})
