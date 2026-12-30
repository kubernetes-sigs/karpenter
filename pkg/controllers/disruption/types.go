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
	"context"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/awslabs/operatorpkg/option"
	"github.com/awslabs/operatorpkg/serrors"
	"github.com/google/uuid"
	"github.com/samber/lo"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"
	"k8s.io/utils/clock"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"sigs.k8s.io/karpenter/pkg/utils/pretty"

	v1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	disruptionevents "sigs.k8s.io/karpenter/pkg/controllers/disruption/events"
	"sigs.k8s.io/karpenter/pkg/controllers/node/health"
	pscheduling "sigs.k8s.io/karpenter/pkg/controllers/provisioning/scheduling"
	"sigs.k8s.io/karpenter/pkg/controllers/state"
	"sigs.k8s.io/karpenter/pkg/events"
	"sigs.k8s.io/karpenter/pkg/metrics"
	"sigs.k8s.io/karpenter/pkg/scheduling"
	disruptionutils "sigs.k8s.io/karpenter/pkg/utils/disruption"
	"sigs.k8s.io/karpenter/pkg/utils/pdb"
	"sigs.k8s.io/karpenter/pkg/utils/pod"
)

const (
	GracefulDisruptionClass = metrics.TerminationModeGraceful // graceful disruption always respects blocking pod PDBs and the do-not-disrupt annotation
	EventualDisruptionClass = metrics.TerminationModeEventual // eventual disruption is bounded by a NodePool's TerminationGracePeriod, regardless of blocking pod PDBs and the do-not-disrupt annotation
	// RepairDisruptionClass is voluntary node repair. Like graceful, it drains and honors PDBs; unlike graceful, it
	// ignores the Node-level do-not-disrupt annotation and honors the separate do-not-repair veto. Pod-level
	// do-not-disrupt and PDB blockers are honored until a configured repair drain bound expires; 0 skips the drain.
	RepairDisruptionClass = "repair"
)

type MethodOptions struct {
	validator Validator
}

func WithValidator(v Validator) option.Function[MethodOptions] {
	return func(o *MethodOptions) {
		o.validator = v
	}
}

type Method interface {
	ShouldDisrupt(context.Context, *Candidate) bool
	ComputeCommands(context.Context, map[string]int, ...*Candidate) ([]Command, error)
	Reason() v1.DisruptionReason
	Class() string
	ConsolidationType() string
}

// passObserver is implemented by disruption methods that keep state for one pass, so the controller calls endPass after
// every pass, even one that fails.
type passObserver interface {
	endPass()
}

// candidateSkipper is implemented by disruption methods that can tell, without building candidates, that they have
// nothing to do. Building candidates walks every node, so this saves that work for the pass.
type candidateSkipper interface {
	skipCandidates(context.Context) bool
}

type CandidateFilter func(context.Context, *Candidate) bool

// Candidate is a state.StateNode that we are considering for disruption along with extra information to be used in
// making that determination
type Candidate struct {
	*state.StateNode
	instanceType      *cloudprovider.InstanceType
	NodePool          *v1.NodePool
	zone              string
	capacityType      string
	DisruptionCost    float64
	reschedulablePods []*corev1.Pod
	hasPodBlockers    bool

	// Price is this candidate's hourly price from the NodeClaimPriceProvider, or 0 if it's unknown.
	// Precomputed at creation to avoid repeated offering lookups.
	Price float64
	// RescheduleDisruptionCost is 1.0 (base) + sum of positive pod eviction costs
	// for reschedulable pods. Used by balanced scoring.
	RescheduleDisruptionCost float64
	// TerminationGracePeriod, when set, bounds this candidate's drain. After any required replacements are ready, the
	// queue stamps the absolute termination deadline (now + this) immediately before requesting deletion, so
	// replacement-launch latency doesn't erode the window. nil inherits the NodeClaim's own TerminationGracePeriod.
	// Repair sets it (min(policy, NodeClaim TGP)) in ComputeCommands.
	TerminationGracePeriod *time.Duration
	// RepairPolicyResult is the policy decision for this candidate's current node snapshot. ShouldDisrupt populates it,
	// so a repair pass evaluates each candidate once before sorting and constructing a command.
	RepairPolicyResult health.RepairResult
	// RebootEscalated reports that recent reboot history converted a reboot decision to replacement.
	RebootEscalated bool
}

// ScoreResult holds the three values needed to decide whether a move passes.
type ScoreResult struct {
	SavingsFraction    float64
	DisruptionFraction float64
	K                  int32
}

// Score is savings/disruption, guarded for zero denominators and non-positive savings.
func (r ScoreResult) Score() float64 {
	if r.SavingsFraction <= 0 {
		return 0
	}
	if r.DisruptionFraction == 0 {
		return math.Inf(1)
	}
	return r.SavingsFraction / r.DisruptionFraction
}

func (r ScoreResult) Threshold() float64 { return 1.0 / float64(r.K) }
func (r ScoreResult) Approved() bool     { return r.Score() >= r.Threshold() }

// SavingsRatio returns cost per unit disruption (higher = prefer to disrupt).
// Delegates to disruptionutils.SavingsRatio so the balanced-consolidation
// candidate sort and pod-deletion-cost ranking read the same formula.
func (c *Candidate) SavingsRatio() float64 {
	return disruptionutils.SavingsRatio(c.Price, c.RescheduleDisruptionCost)
}

func (c *Candidate) OwnedByStaticNodePool() bool {
	return c.NodePool.Spec.Replicas != nil
}

// IsEmpty reports that the candidate has no reschedulable pods. Emptiness deletes
// without a scheduling simulation, so pods with zero eviction cost must not count.
func (c *Candidate) IsEmpty() bool {
	return len(c.reschedulablePods) == 0
}

func NewCandidate(ctx context.Context, kubeClient client.Client, recorder events.Recorder, clk clock.Clock, node *state.StateNode, pdbs pdb.Limits,
	nodePoolMap map[string]*v1.NodePool, nodePoolToInstanceTypesMap map[string]map[string]*cloudprovider.InstanceType, queue *Queue, disruptionClass string,
) (*Candidate, error) {
	// If the orchestration queue is already considering a candidate we want to disrupt, don't consider it a candidate.
	if queue.HasAny(node.ProviderID()) {
		return nil, fmt.Errorf("candidate is already being disrupted")
	}
	if disruptionClass == RepairDisruptionClass && node.NodeClaim != nil && node.Labels()[v1.NodePoolLabelKey] == "" {
		recorder.Publish(disruptionevents.Blocked(node.Node, node.NodeClaim,
			"repair requires a NodePool to construct and budget a safe replacement")...)
		return nil, serrors.Wrap(fmt.Errorf("repair requires a nodepool"), "NodeClaim", klog.KObj(node.NodeClaim))
	}

	err := node.ValidateNodeDisruptable(clk)
	if err != nil {
		// Repair is voluntary but is NOT discretionary: do-not-disrupt was never intended to strand a broken node.
		// Nor is a node that never initializes left stranded, since nothing else replaces it.
		if disruptionClass == RepairDisruptionClass {
			err = state.IgnoreNodeUninitializedError(state.IgnoreNodeDoNotDisruptError(err))
		}
		if err != nil {
			// Only emit an event for Karpenter-managed nodes.
			if node.NodeClaim != nil {
				recorder.Publish(disruptionevents.Blocked(node.Node, node.NodeClaim, pretty.Sentence(err.Error()))...)
			}
			err = fmt.Errorf("validating node for disruption, %w", err)
			if node.Node == nil || !node.Registered() {
				return nil, serrors.Wrap(err, "NodeClaim", klog.KObj(node.NodeClaim))
			}
			return nil, serrors.Wrap(err, "Node", klog.KObj(node.Node))
		}
	}
	// We know that the node will have the label key because of the node.IsDisruptable check above
	nodePoolName := node.Labels()[v1.NodePoolLabelKey]
	// nodePool is a shared cache-backed pointer; treat as read-only. DeepCopy before mutating.
	nodePool := nodePoolMap[nodePoolName]
	instanceTypeMap := nodePoolToInstanceTypesMap[nodePoolName]
	// skip any candidates where we can't determine the nodePool
	if nodePool == nil || instanceTypeMap == nil {
		recorder.Publish(disruptionevents.Blocked(node.Node, node.NodeClaim, fmt.Sprintf("NodePool not found (NodePool=%s)", nodePoolName))...)
		return nil, serrors.Wrap(fmt.Errorf("nodepool not found"), "NodePool", klog.KRef("", nodePoolName))
	}
	// We only care if instanceType in non-empty consolidation to do price-comparison.
	instanceType := instanceTypeMap[node.Labels()[corev1.LabelInstanceTypeStable]]
	// Read the node's pods without the informer cache's per-pod deep copy. Candidates are constructed for every node
	// in the cluster on every disruption pass, so this copy is paid cluster-pods times per pass, and most of those
	// pods are DaemonSet-owned and get discarded by the IsReschedulable filter below. Everything this function does
	// with `pods` only reads them: ValidatePodsDisruptable (do-not-disrupt annotations, PDBs), IsReschedulable, and
	// the two disruption-cost sums. The pods that outlive this function are deep-copied immediately below, because
	// they reach the scheduler through SimulateScheduling and the scheduler relaxes pod preferences in place.
	// DO NOT mutate `pods` here, and DO NOT store any element of it on the Candidate without copying it first.
	pods, err := node.ValidatePodsDisruptable(ctx, kubeClient, pdbs, clk, recorder, client.UnsafeDisableDeepCopy)
	hasPodBlockers := false
	if err != nil {
		// Repair resolves its policy deadline after candidate construction, so retain whether pod blockers were ignored
		// and let Repair reject an unbounded candidate. Eventual disruption already knows its NodeClaim drain bound.
		validationErr := err
		switch {
		case disruptionClass == RepairDisruptionClass:
			validationErr = state.IgnorePodBlockEvictionError(err)
			hasPodBlockers = validationErr == nil
		case disruptionClass == EventualDisruptionClass && node.NodeClaim.Spec.TerminationGracePeriod != nil:
			validationErr = state.IgnorePodBlockEvictionError(err)
		}
		if validationErr != nil {
			recorder.Publish(disruptionevents.Blocked(node.Node, node.NodeClaim, pretty.Sentence(err.Error()))...)
			return nil, serrors.Wrap(fmt.Errorf("validating pod disruption, %w", err), "Node", klog.KObj(node.Node))
		}
	}
	// Deep-copy on the way onto the Candidate: reschedulablePods are handed to the scheduler by SimulateScheduling,
	// and both the default-topology-spread injection and per-pod preference relaxation mutate what they are given.
	reschedulable := lo.FilterMap(pods, func(p *corev1.Pod, _ int) (*corev1.Pod, bool) {
		if !pod.IsReschedulable(p) {
			return nil, false
		}
		return p.DeepCopy(), true
	})
	price, _ := cloudprovider.PriceNodeClaim(ctx, node.NodeClaim, instanceType)
	return &Candidate{
		StateNode:         node,
		instanceType:      instanceType,
		NodePool:          nodePool,
		capacityType:      node.Labels()[v1.CapacityTypeLabelKey],
		zone:              node.Labels()[corev1.LabelTopologyZone],
		reschedulablePods: reschedulable,
		hasPodBlockers:    hasPodBlockers,
		// We get the disruption cost from all pods in the candidate, not just the reschedulable pods
		DisruptionCost:           disruptionutils.ReschedulingCost(ctx, pods) * disruptionutils.LifetimeRemaining(clk, nodePool, node.NodeClaim),
		Price:                    price,
		RescheduleDisruptionCost: disruptionutils.ComputeRescheduleDisruptionCost(ctx, reschedulable),
	}, nil
}

type Replacement struct {
	*pscheduling.NodeClaim

	Name string
	// Use a bool track if a node has already been initialized so we can fire metrics for initialization once.
	// This intentionally does not capture nodes that go initialized then go NotReady after as other pods can
	// schedule to this node as well.
	Initialized bool
}

func replacementsFromNodeClaims(newNodeClaims ...*pscheduling.NodeClaim) []*Replacement {
	return lo.Map(newNodeClaims, func(n *pscheduling.NodeClaim, _ int) *Replacement { return &Replacement{NodeClaim: n} })
}

type Command struct {
	Method

	Succeeded bool

	CreationTimestamp time.Time
	ID                uuid.UUID

	Results             pscheduling.Results
	Candidates          []*Candidate
	Replacements        []*Replacement
	PoolDisruptionCosts map[string]float64
	// TerminateFirstReason marks a delete-only terminate-first command (RFC #3203) with why its replacement couldn't be
	// staged first; Decision() surfaces it as TerminateFirstDecision.
	TerminateFirstReason TerminateFirstReason
	// Reboot is already handed off to its controller, so the queue only records the decision.
	Reboot bool
}

// Reason returns the disruption reason for this command.
func (c Command) Reason() v1.DisruptionReason {
	if c.Method == nil {
		return ""
	}
	return c.Method.Reason()
}

type Decision string

var (
	NoOpDecision    Decision = "no-op"
	ReplaceDecision Decision = "replace"
	DeleteDecision  Decision = "delete"
	// TerminateFirstDecision is a delete-only decision distinguished from DeleteDecision for terminate-first (RFC #3203).
	TerminateFirstDecision Decision = "terminate-first"
	RebootDecision         Decision = "reboot"
	// ApprovedDecision and RejectedDecision are the decision label values emitted
	// by the Balanced consolidation move metrics (consolidation_moves_total and
	// consolidation_score).
	ApprovedDecision Decision = "approved"
	RejectedDecision Decision = "rejected"
)

// TerminateFirstReason is why a terminate-first command couldn't stage its replacement first.
type TerminateFirstReason string

const (
	// TerminateFirstNoReservedCapacity means the replacement has no reserved capacity to launch into except the slot the
	// node holds in a full capacity reservation.
	TerminateFirstNoReservedCapacity TerminateFirstReason = "no-reserved-capacity"
	// TerminateFirstStaticAtLimit means a static NodePool at its node limit can't launch the replacement alongside the node.
	TerminateFirstStaticAtLimit TerminateFirstReason = "static-at-limit"
)

// Explanation says in plain words why the node goes before its replacement, and is empty when it doesn't.
func (r TerminateFirstReason) Explanation() string {
	switch r {
	case TerminateFirstNoReservedCapacity:
		return "its capacity reservation is full"
	case TerminateFirstStaticAtLimit:
		return "its NodePool is at its node limit"
	default:
		return string(r)
	}
}

func (c Command) Decision() Decision {
	switch {
	case len(c.Candidates) > 0 && c.Reboot:
		return RebootDecision
	case len(c.Candidates) > 0 && len(c.Replacements) > 0:
		return ReplaceDecision
	case len(c.Candidates) > 0 && len(c.Replacements) == 0:
		if c.TerminateFirstReason != "" {
			return TerminateFirstDecision
		}
		return DeleteDecision
	default:
		return NoOpDecision
	}
}

// PoolDisruptionCost returns the disruption cost for a given pool. If the
// pre-computed map is populated, it reads from there; otherwise it falls back
// to computing from candidates (for backwards compat in tests).
func (c Command) PoolDisruptionCost(poolName string) float64 {
	if c.PoolDisruptionCosts != nil {
		return c.PoolDisruptionCosts[poolName]
	}
	// Fallback: compute from candidates directly.
	var cost float64
	for _, cand := range c.Candidates {
		if cand.NodePool.Name == poolName {
			cost += cand.RescheduleDisruptionCost
		}
	}
	return cost
}

// computePoolDisruptionCosts groups candidates by NodePool name and sums
// RescheduleDisruptionCost per group.
func computePoolDisruptionCosts(candidates []*Candidate) map[string]float64 {
	if len(candidates) == 0 {
		return nil
	}
	costs := make(map[string]float64, len(candidates))
	for _, c := range candidates {
		costs[c.NodePool.Name] += c.RescheduleDisruptionCost
	}
	return costs
}

// SourceNodeNames returns the names of all candidate nodes
func (c Command) SourceNodeNames() []string {
	return lo.Map(c.Candidates, func(candidate *Candidate, _ int) string {
		return candidate.Name()
	})
}

// String returns a human-readable representation of the command
func (c Command) String() string {
	sources := strings.Join(c.SourceNodeNames(), ", ")
	nodePools := strings.Join(lo.Uniq(lo.FilterMap(c.Candidates, func(candidate *Candidate, _ int) (string, bool) {
		if candidate.NodePool == nil {
			return "", false
		}
		return candidate.NodePool.Name, true
	})), ",")

	// For test commands without Method/ID set, use simple format
	if c.Method == nil {
		if len(c.Replacements) > 0 {
			plural := "replacements"
			if len(c.Replacements) == 1 {
				plural = "replacement"
			}
			return fmt.Sprintf("%s: [%s] -> [%d %s]", c.Decision(), sources, len(c.Replacements), plural)
		}
		return fmt.Sprintf("%s: [%s]", c.Decision(), sources)
	}

	// Full format with reason, ID, nodepools, and savings
	if len(c.Replacements) > 0 {
		plural := "replacements"
		if len(c.Replacements) == 1 {
			plural = "replacement"
		}
		return fmt.Sprintf("%s/%s: %s: nodepools=[%s]: [%s] -> [%d %s] (savings: $%.2f)", c.Reason(), c.ID, c.Decision(), nodePools, sources, len(c.Replacements), plural, c.EstimatedSavings())
	}
	return fmt.Sprintf("%s/%s: %s: nodepools=[%s]: [%s] (savings: $%.2f)", c.Reason(), c.ID, c.Decision(), nodePools, sources, c.EstimatedSavings())
}

// StringForNode returns a string representation of the command from the perspective of a single source candidate node.
// For single-node commands, returns the full command string. For multi-node commands, returns a per-node
// string with context to avoid listing all nodes.
//
// Note: This method only works for source nodes (Candidates being removed). Consolidation destinations can be
// either new nodes (Replacements) or existing nodes (ExistingNodes in scheduling.Results), but only Replacements
// are tracked in the Command. Events are currently only emitted for source nodes, not destinations.
func (c Command) StringForNode(candidate *Candidate) string {
	if len(c.Candidates) == 1 {
		return c.String()
	}
	// Multi-node: show only this node with context
	return fmt.Sprintf("%s: [%s] (part of %d-node consolidation)", c.Decision(), candidate.Name(), len(c.Candidates))
}

// SourceCost sums Price across all candidates in this command.
func (c Command) SourceCost() float64 {
	return lo.SumBy(c.Candidates, func(cd *Candidate) float64 { return cd.Price })
}

// EstimatedSavings returns the estimated cost savings from this consolidation.
// Unknown prices degrade silently: an unpriceable source node carries Price 0
// (see disruptionutils.ResolveOfferingPrice) and deflates savings, while a
// replacement with no available compatible offering contributes 0 to
// destination cost and inflates them.
func (c Command) EstimatedSavings() float64 {
	// A reboot keeps the instance, so it saves nothing.
	if c.Reboot {
		return 0
	}
	sourcePrice := c.SourceCost()

	// For delete consolidation, all source cost is savings
	if len(c.Replacements) == 0 {
		return sourcePrice
	}

	// For replace consolidation, sum destination costs from all replacement NodeClaims.
	destPrice := 0.0
	for _, nodeClaim := range c.Results.NewNodeClaims {
		if len(nodeClaim.InstanceTypeOptions) > 0 {
			launchable := nodeClaim.InstanceTypeOptions[0].Offerings.
				Launchable().                      // Launchable (not just Available): a full reservation is Available at ~0 price but launches at OD/spot, which would overstate savings.
				Compatible(nodeClaim.Requirements) // Filter to only consider allowed offerings
			if len(launchable) > 0 {
				destPrice += launchable.Cheapest().Price
			}
		}
	}

	return sourcePrice - destPrice
}

// EmitCandidateEvents emits ConsolidationCandidate events for all candidates in this command
func (c Command) EmitCandidateEvents(recorder events.Recorder) {
	for _, candidate := range c.Candidates {
		recorder.Publish(disruptionevents.ConsolidationCandidate(candidate.Node, candidate.NodeClaim, c.StringForNode(candidate), c.EstimatedSavings())...)
	}
}

// EmitRejectedEvents emits ConsolidationRejected events for all candidates in this command
func (c Command) EmitRejectedEvents(recorder events.Recorder, reason string) {
	for _, candidate := range c.Candidates {
		recorder.Publish(disruptionevents.ConsolidationRejected(candidate.Node, candidate.NodeClaim, c.StringForNode(candidate), reason, c.EstimatedSavings())...)
	}
}

func (c Command) LogValues() []any {
	podCount := lo.Reduce(c.Candidates, func(acc int, cd *Candidate, _ int) int { return acc + len(cd.reschedulablePods) }, 0)

	candidateNodes := lo.Map(c.Candidates, func(candidate *Candidate, _ int) any {
		m := map[string]any{
			"Node":          klog.KObj(candidate.Node),
			"NodeClaim":     klog.KObj(candidate.NodeClaim),
			"instance-type": candidate.Labels()[corev1.LabelInstanceTypeStable],
			"capacity-type": candidate.Labels()[v1.CapacityTypeLabelKey],
		}
		// Logged with the command rather than at resolution, so it appears once when the escalated replacement runs.
		if candidate.RebootEscalated {
			m["reboot-escalated"] = true
		}
		return m
	})
	replacementNodes := lo.Map(c.Replacements, func(replacement *Replacement, _ int) any {
		ct := replacement.Requirements.Get(v1.CapacityTypeLabelKey)
		m := map[string]any{"capacity-type": launchCapacityType(ct)}
		if len(c.Replacements) == 1 {
			m["instance-types"] = pscheduling.InstanceTypeList(replacement.InstanceTypeOptions)
		}
		return m
	})

	return []any{
		"decision", c.Decision(),
		"disrupted-node-count", len(candidateNodes),
		"replacement-node-count", len(replacementNodes),
		"pod-count", podCount,
		"disrupted-nodes", candidateNodes,
		"replacement-nodes", replacementNodes,
	}
}

// launchCapacityType returns the capacity type a replacement launches with: the first class in precedence order that
// the requirement allows, reported as its capacity type when only one is allowed, otherwise as the class.
func launchCapacityType(requirement *scheduling.Requirement) string {
	for _, class := range cloudprovider.CapacityTypeClassPrecedence {
		allowed := lo.Filter(cloudprovider.CapacityTypesOf(class), func(ct string, _ int) bool { return requirement.Has(ct) })
		if len(allowed) == 1 {
			return allowed[0]
		}
		if len(allowed) > 1 {
			return string(class)
		}
	}
	return v1.CapacityTypeOnDemand
}
