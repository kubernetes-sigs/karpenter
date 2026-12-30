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

package disruption

import (
	opmetrics "github.com/awslabs/operatorpkg/metrics"
	"github.com/prometheus/client_golang/prometheus"
	crmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	"sigs.k8s.io/karpenter/pkg/metrics"
)

const (
	voluntaryDisruptionSubsystem = "voluntary_disruption"
	decisionLabel                = "decision"
	ConsolidationTypeLabel       = "consolidation_type"
	CandidatesIneligible         = "candidates_ineligible"
	PolicyLabel                  = "policy"
	terminateFirstReasonLabel    = "terminate_first_reason"
	TimeoutScopeLabel            = "timeout_scope"
)

var (
	MultiNodeConsolidationType = opmetrics.Value{
		Name: "multi",
		Help: "Consolidation that considers removing multiple nodes at once.",
	}
	SingleNodeConsolidationType = opmetrics.Value{
		Name: "single",
		Help: "Consolidation that considers removing a single node.",
	}
	EmptyConsolidationType = opmetrics.Value{
		Name: "empty",
		Help: "Consolidation that removes empty nodes.",
	}
	BufferEmptyConsolidationType = opmetrics.Value{
		Name: "buffer-empty",
		Help: "Consolidation that removes empty nodes hosting CapacityBuffer virtual pods that fit on other nodes.",
	}
)

var (
	CandidateLoopTimeoutScope = opmetrics.Value{
		Name: "candidate_loop",
		Help: "The algorithm's overall wall-clock budget was exhausted between candidates, so the remaining candidates were not evaluated.",
	}
	SchedulingSimulationTimeoutScope = opmetrics.Value{
		Name: "scheduling_simulation",
		Help: "A single candidate's scheduling simulation hit its own deadline before finishing, so that candidate was not evaluated.",
	}
)

var (
	ConsolidationType = opmetrics.Label{
		Name:   ConsolidationTypeLabel,
		Help:   "The consolidation algorithm that produced the decision.",
		Values: []opmetrics.Value{MultiNodeConsolidationType, SingleNodeConsolidationType, EmptyConsolidationType, BufferEmptyConsolidationType},
	}
	TimeoutScope = opmetrics.Label{
		Name:   TimeoutScopeLabel,
		Help:   "Which timeout the consolidation algorithm hit.",
		Values: []opmetrics.Value{CandidateLoopTimeoutScope, SchedulingSimulationTimeoutScope},
	}
	// DecisionDim is the `decision` dimension for the voluntary-disruption decision
	// counters, whose value is the command's action.
	DecisionDim = opmetrics.Label{
		Name: decisionLabel,
		Help: "The disruption decision taken for the candidate(s).",
		Values: []opmetrics.Value{
			{
				Name: string(NoOpDecision),
				Help: "No disruption action was taken.",
			},
			{
				Name: string(ReplaceDecision),
				Help: "The candidate(s) were replaced with more efficient capacity.",
			},
			{
				Name: string(DeleteDecision),
				Help: "The candidate(s) were deleted without replacement.",
			},
			{
				Name: string(TerminateFirstDecision),
				Help: "The candidate(s) were deleted without staging a replacement first; reactive provisioning refills afterward.",
			},
			{
				Name: string(RebootDecision),
				Help: "The candidate(s) were rebooted in place.",
			},
		},
	}
	// ApprovalDim is the `decision` dimension for the balanced-consolidation move
	// metrics, which score each candidate move and record whether it was approved or
	// rejected — a disjoint value set from DecisionDim, so it is a separate Label.
	ApprovalDim = opmetrics.Label{
		Name: decisionLabel,
		Help: "Whether a scored balanced-consolidation move was approved or rejected.",
		Values: []opmetrics.Value{
			{
				Name: string(ApprovedDecision),
				Help: "The move's cost savings justified the pod disruption; it was approved.",
			},
			{
				Name: string(RejectedDecision),
				Help: "The move's cost savings did not justify the pod disruption; it was rejected.",
			},
		},
	}
	Policy = opmetrics.Label{
		Name: PolicyLabel,
		Help: "The NodePool consolidation policy in effect for the move.",
	}
	TerminateFirstReasonDim = opmetrics.Label{
		Name: terminateFirstReasonLabel,
		Help: "Why the terminate-first command couldn't stage its replacement before terminating the node.",
		Values: []opmetrics.Value{
			{
				Name: string(TerminateFirstNoReservedCapacity),
				Help: "The replacement has no reserved capacity to launch into except the slot the node holds in a full capacity reservation.",
			},
			{
				Name: string(TerminateFirstStaticAtLimit),
				Help: "The node's static NodePool is at its node limit, so the replacement can't launch alongside it.",
			},
		},
	}
)

func init() {
	// Initialize the consolidation_type series that can time out to 0. Only the
	// multi-node, single-node, and buffer-empty algorithms run a bounded search that
	// can hit a timeout; empty-node consolidation does not, so it is not pre-initialized here.
	// Multi-node has no between-candidates budget, so it has no candidate_loop series.
	for _, ct := range []opmetrics.Value{SingleNodeConsolidationType, BufferEmptyConsolidationType} {
		for _, ts := range []opmetrics.Value{CandidateLoopTimeoutScope, SchedulingSimulationTimeoutScope} {
			ConsolidationTimeoutsTotal.Add(0, map[string]string{
				ConsolidationTypeLabel: ct.Name,
				TimeoutScopeLabel:      ts.Name,
			})
		}
	}
	ConsolidationTimeoutsTotal.Add(0, map[string]string{
		ConsolidationTypeLabel: MultiNodeConsolidationType.Name,
		TimeoutScopeLabel:      SchedulingSimulationTimeoutScope.Name,
	})
}

var (
	EvaluationDurationSeconds = opmetrics.NewPrometheusHistogram(
		crmetrics.Registry,
		prometheus.HistogramOpts{
			Namespace: metrics.Namespace,
			Subsystem: voluntaryDisruptionSubsystem,
			Name:      "decision_evaluation_duration_seconds",
			Help:      "Duration of the disruption decision evaluation process in seconds. Labeled by reason and consolidation type.",
			Buckets:   metrics.DurationBuckets(),
		},
		[]opmetrics.Label{metrics.DisruptionReason, ConsolidationType},
		opmetrics.Beta,
	)
	DecisionsPerformedTotal = opmetrics.NewPrometheusCounter(
		crmetrics.Registry,
		prometheus.CounterOpts{
			Namespace: metrics.Namespace,
			Subsystem: voluntaryDisruptionSubsystem,
			Name:      "decisions_total",
			Help:      "Number of disruption decisions performed. Labeled by disruption decision, reason, and consolidation type.",
		},
		[]opmetrics.Label{DecisionDim, metrics.DisruptionReason, ConsolidationType},
		opmetrics.GA,
	)
	NodepoolDecisionsPerformed = opmetrics.NewPrometheusCounter(
		crmetrics.Registry,
		prometheus.CounterOpts{
			Namespace: metrics.Namespace,
			Subsystem: voluntaryDisruptionSubsystem,
			Name:      "decisions_by_nodepool_total",
			Help:      "Number of disruption decisions performed by nodepool. Labeled by nodepool name, disruption decision, reason, and consolidation type.",
		},
		[]opmetrics.Label{metrics.NodePool, DecisionDim, metrics.DisruptionReason, ConsolidationType},
		opmetrics.Alpha,
	)
	TerminateFirstDecisionsTotal = opmetrics.NewPrometheusCounter(
		crmetrics.Registry,
		prometheus.CounterOpts{
			Namespace: metrics.Namespace,
			Subsystem: voluntaryDisruptionSubsystem,
			Name:      "terminate_first_decisions_total",
			Help:      "Number of terminate-first disruption decisions performed. Labeled by nodepool name, reason, and why the replacement couldn't be staged first.",
		},
		[]opmetrics.Label{metrics.NodePool, metrics.DisruptionReason, TerminateFirstReasonDim},
		opmetrics.Alpha,
	)
	EligibleNodes = opmetrics.NewPrometheusGauge(
		crmetrics.Registry,
		prometheus.GaugeOpts{
			Namespace: metrics.Namespace,
			Subsystem: voluntaryDisruptionSubsystem,
			Name:      "eligible_nodes",
			Help:      "Number of nodes eligible for disruption by Karpenter. Labeled by disruption reason.",
		},
		[]opmetrics.Label{metrics.DisruptionReason},
		opmetrics.Beta,
	)
	ConsolidationTimeoutsTotal = opmetrics.NewPrometheusCounter(
		crmetrics.Registry,
		prometheus.CounterOpts{
			Namespace: metrics.Namespace,
			Subsystem: voluntaryDisruptionSubsystem,
			Name:      "consolidation_timeouts_total",
			Help:      "Number of times the Consolidation algorithm has reached a timeout. Labeled by consolidation type and which timeout was hit.",
		},
		[]opmetrics.Label{ConsolidationType, TimeoutScope},
		opmetrics.Beta,
	)
	FailedValidationsTotal = opmetrics.NewPrometheusCounter(
		crmetrics.Registry,
		prometheus.CounterOpts{
			Namespace: metrics.Namespace,
			Subsystem: voluntaryDisruptionSubsystem,
			Name:      "failed_validations_total",
			Help:      "Number of candidates that were selected for disruption but failed validation. Labeled by consolidation type.",
		},
		[]opmetrics.Label{ConsolidationType},
		opmetrics.Alpha,
	)
	NodePoolFailedValidationsTotal = opmetrics.NewPrometheusCounter(
		crmetrics.Registry,
		prometheus.CounterOpts{
			Namespace: metrics.Namespace,
			Subsystem: voluntaryDisruptionSubsystem,
			Name:      "failed_validations_by_nodepool_total",
			Help:      "Number of candidates that were selected for disruption but failed validation, by nodepool. Labeled by nodepool name, consolidation policy, and consolidation type. Summing without the nodepool and policy labels gives failed_validations_total.",
		},
		[]opmetrics.Label{metrics.NodePool, Policy, ConsolidationType},
		opmetrics.Alpha,
	)
	NodePoolAllowedDisruptions = opmetrics.NewPrometheusGauge(
		crmetrics.Registry,
		prometheus.GaugeOpts{
			Namespace: metrics.Namespace,
			Subsystem: metrics.NodePoolSubsystem,
			Name:      "allowed_disruptions",
			Help:      "The number of nodes for a given NodePool that can be concurrently disrupting at a point in time. Labeled by NodePool. Note that allowed disruptions can change very rapidly, as new nodes may be created and others may be deleted at any point.",
		},
		[]opmetrics.Label{metrics.NodePool, metrics.DisruptionReason},
		opmetrics.GA,
	)
	NodePoolNodesConsumingBudgets = opmetrics.NewPrometheusGauge(
		crmetrics.Registry,
		prometheus.GaugeOpts{
			Namespace: metrics.Namespace,
			Subsystem: metrics.NodePoolSubsystem,
			Name:      "nodes_consuming_budgets",
			Help:      "The number of nodes consuming the budget of a nodepool at a point in time. Labeled by NodePool.",
		},
		[]opmetrics.Label{metrics.NodePool, metrics.DisruptionReason},
		opmetrics.Alpha,
	)
	DisruptionQueueFailuresTotal = opmetrics.NewPrometheusCounter(
		crmetrics.Registry,
		prometheus.CounterOpts{
			Namespace: metrics.Namespace,
			Subsystem: voluntaryDisruptionSubsystem,
			Name:      "queue_failures_total",
			Help:      "The number of times that an enqueued disruption decision failed. Labeled by disruption method.",
		},
		[]opmetrics.Label{DecisionDim, metrics.DisruptionReason, ConsolidationType},
		opmetrics.Beta,
	)
	ConsolidationScoreHistogram = opmetrics.NewPrometheusHistogram(
		crmetrics.Registry,
		prometheus.HistogramOpts{
			Namespace: metrics.Namespace,
			Name:      "consolidation_score",
			Help:      "Score of balanced consolidation moves. Labeled by decision, NodePool, and policy.",
			Buckets:   []float64{0.1, 0.25, 0.33, 0.5, 1.0, 2.0, 5.0, 10.0},
		},
		[]opmetrics.Label{ApprovalDim, metrics.NodePool, Policy},
		opmetrics.Alpha,
	)
	ConsolidationMovesTotal = opmetrics.NewPrometheusCounter(
		crmetrics.Registry,
		prometheus.CounterOpts{
			Namespace: metrics.Namespace,
			Name:      "consolidation_moves_total",
			Help:      "Number of balanced consolidation moves. Labeled by decision, NodePool, and policy.",
		},
		[]opmetrics.Label{ApprovalDim, metrics.NodePool, Policy},
		opmetrics.Alpha,
	)
	// NodeClaimsUnhealthyDisruptedTotal preserves the per-condition/per-image breakdown the retired node.health
	// controller emitted, which the reason-labeled karpenter_nodeclaims_disrupted_total loses. Labeled by the repair
	// condition, the owning NodePool, the capacity type, and the image ID.
	NodeClaimsUnhealthyDisruptedTotal = opmetrics.NewPrometheusCounter(
		crmetrics.Registry,
		prometheus.CounterOpts{
			Namespace: metrics.Namespace,
			Subsystem: metrics.NodeClaimSubsystem,
			Name:      "unhealthy_disrupted_total",
			Help:      "Number of unhealthy nodeclaims disrupted in total by node repair. Labeled by the condition the node was disrupted on, the owning nodepool, the capacity type, the image ID, and the termination mode.",
		},
		[]opmetrics.Label{RepairCondition, metrics.NodePool, metrics.CapacityType, ImageID, metrics.TerminationMode},
		opmetrics.Alpha,
	)
	DriftBackoffsTotal = opmetrics.NewPrometheusCounter(
		crmetrics.Registry,
		prometheus.CounterOpts{
			Namespace: metrics.Namespace,
			Subsystem: voluntaryDisruptionSubsystem,
			Name:      "drift_backoffs_total",
			Help:      "The number of times a NodePool entered or escalated drift replacement back-off after an unrecoverable failure. Labeled by NodePool.",
		},
		[]opmetrics.Label{metrics.NodePool},
		opmetrics.Alpha,
	)
)

const (
	conditionLabel           = "condition"
	imageIDLabel             = "image_id"
	repairBlockedReasonLabel = "blocked_reason"
)

var (
	RepairCondition = opmetrics.Label{
		Name: conditionLabel,
		Help: "The node condition type that node repair acts on, in snake case, e.g. `ready` for `Ready`.",
	}
	ImageID = opmetrics.Label{
		Name: imageIDLabel,
		Help: "The image ID of the node that was disrupted.",
	}
)

var (
	RepairBlockedBlockingPods = opmetrics.Value{
		Name: "blocking-pods",
		Help: "The node has pods that block eviction, such as pods with the do-not-disrupt annotation or pods whose PodDisruptionBudget allows no disruptions right now. Neither its NodeClaim nor its eligible repair policies set a termination grace period.",
	}
	RepairBlockedBreaker = opmetrics.Value{
		Name: "breaker",
		Help: "Repair is paused for the NodePool because more than " + repairUnhealthyThreshold + " of its nodes, rounded up, have a condition that matches a repair policy. A node counts even while it is initializing, and even before the policy is eligible.",
	}
	RepairBlockedBudget = opmetrics.Value{
		Name: "budget",
		Help: "The NodePool's disruption budgets allow no more Unhealthy disruptions right now, because a budget that applies to Unhealthy is zero or used up, or any of its budgets is misconfigured.",
	}
	RepairBlockedNoReplacement = opmetrics.Value{
		Name: "no-replacement",
		Help: "Repair can't launch a replacement or terminate the node first. Some pods, on this node or another node being deleted, can't be scheduled elsewhere. Or the node's static NodePool is at its node limit or its capacity reservations are full.",
	}
	RepairBlockedWaitingOnInitialization = opmetrics.Value{
		Name: "waiting-on-initialization",
		Help: "Some of the node's pods would move to a node that is still initializing, so repair waits for it. A long wait means the other node is stuck initializing.",
	}
	RepairBlockedReplacing = opmetrics.Value{
		Name: "replacing",
		Help: "A disruption, usually repair's, will delete the node once its replacement, if any, has initialized. If that fails or takes too long, repair checks the node again.",
	}
	RepairBlockedRebooting = opmetrics.Value{
		Name: "rebooting",
		Help: "Repair is rebooting the node with no time limit on the drain, since neither its NodeClaim nor its eligible repair policies set a termination grace period. The reboot can wait forever on a pod that can't be evicted.",
	}
	RepairBlockedDeleting = opmetrics.Value{
		Name: "deleting",
		Help: "The node is being deleted for any reason, including a failed reboot.",
	}
	RepairBlockedUnknown = opmetrics.Value{
		Name: "unknown",
		Help: "Repair gave no reason for the node the last time it ran. For example, it acted on another node first, hit an error, or skipped the node for a reason it doesn't report.",
	}
	RepairBlockedReason = opmetrics.Label{
		Name: repairBlockedReasonLabel,
		Help: "Why node repair hasn't finished with a past-due node. Values other than `replacing`, `rebooting` and `deleting` are as of the last time repair ran.",
		Values: []opmetrics.Value{
			RepairBlockedBlockingPods,
			RepairBlockedBreaker,
			RepairBlockedBudget,
			RepairBlockedNoReplacement,
			RepairBlockedWaitingOnInitialization,
			RepairBlockedReplacing,
			RepairBlockedRebooting,
			RepairBlockedDeleting,
			RepairBlockedUnknown,
		},
	}
)
