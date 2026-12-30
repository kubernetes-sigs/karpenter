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
	"errors"
	"fmt"
	"time"

	"github.com/awslabs/operatorpkg/option"
	"github.com/samber/lo"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/log"

	v1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	disruptionevents "sigs.k8s.io/karpenter/pkg/controllers/disruption/events"
	"sigs.k8s.io/karpenter/pkg/controllers/provisioning"
	pscheduling "sigs.k8s.io/karpenter/pkg/controllers/provisioning/scheduling"
	nodeutils "sigs.k8s.io/karpenter/pkg/utils/node"
	"sigs.k8s.io/karpenter/pkg/utils/pod"
)

var BufferEmptinessTimeoutDuration = 1 * time.Minute

// BufferEmptiness deletes empty nodes that host CapacityBuffer virtual pods when the buffer fits on the other nodes.
// Emptiness skips these nodes because removing one needs a scheduling simulation, so this runs after Drift and
// evaluates one node at a time like single-node consolidation. It uses the Empty reason, so the Empty budget applies
// and it runs in WhenEmpty NodePools too.
type BufferEmptiness struct {
	SingleNodeConsolidation
	// possibleCandidates are the nodes skipCandidates last found could be candidates
	possibleCandidates sets.Set[string]
}

var _ candidateSkipper = (*BufferEmptiness)(nil)

func NewBufferEmptiness(c consolidation, opts ...option.Function[MethodOptions]) *BufferEmptiness {
	o := option.Resolve(append([]option.Function[MethodOptions]{WithValidator(NewBufferEmptinessValidator(c))}, opts...)...)
	return &BufferEmptiness{SingleNodeConsolidation: SingleNodeConsolidation{consolidation: c, PreviouslyUnseenNodePools: sets.New[string](), validator: o.validator}, possibleCandidates: sets.New[string]()}
}

// ShouldDisrupt is a predicate used to filter candidates
func (b *BufferEmptiness) ShouldDisrupt(_ context.Context, c *Candidate) bool {
	if c.OwnedByStaticNodePool() || c.NodePool.Spec.Disruption.ConsolidateAfter.Duration == nil {
		return false
	}
	return c.IsEmpty() && b.cluster.HasBufferPods(c.ProviderID()) && c.NodeClaim.StatusConditions().Get(v1.ConditionTypeConsolidatable).IsTrue()
}

// skipCandidates returns true when no node that hosts buffer pods could be a candidate, or nothing changed since the
// last pass found nothing to delete. Building candidates walks every node, so this checks only the nodes that host
// buffer pods: whether they are consolidatable, and whether any of their pods would need to reschedule.
func (b *BufferEmptiness) skipCandidates(ctx context.Context) bool {
	var nodeNames []string
	for n := range b.cluster.Nodes() {
		if n.Node != nil && n.NodeClaim != nil && b.cluster.HasBufferPods(n.ProviderID()) && n.NodeClaim.StatusConditions().Get(v1.ConditionTypeConsolidatable).IsTrue() {
			nodeNames = append(nodeNames, n.Node.Name)
		}
	}
	possible := sets.New(lo.Filter(nodeNames, func(name string, _ int) bool {
		pods, err := nodeutils.GetPods(ctx, b.kubeClient, name)
		return err != nil || !lo.SomeBy(pods, pod.IsReschedulable)
	})...)
	// Becoming consolidatable doesn't mark the cluster unconsolidated, so a new possible candidate is checked anyway
	if !b.possibleCandidates.IsSuperset(possible) {
		b.lastConsolidationState = time.Time{}
	}
	b.possibleCandidates = possible
	return len(possible) == 0 || b.IsConsolidated()
}

// SetNodePoolTotals does nothing, so Balanced NodePools don't score these deletions. Emptiness doesn't either.
func (b *BufferEmptiness) SetNodePoolTotals(map[string]NodePoolTotals) {}

// ComputeCommands generates a disruption command given candidates
func (b *BufferEmptiness) ComputeCommands(ctx context.Context, disruptionBudgetMapping map[string]int, candidates ...*Candidate) ([]Command, error) {
	// Each removal is compared with how many buffer pods fit while every node is in place
	baseline, err := b.virtualPodsPlaced(ctx)
	if err != nil {
		log.FromContext(ctx).Error(err, "simulating buffer pod placement")
		return []Command{}, nil
	}
	compute := func(ctx context.Context, candidates ...*Candidate) (Command, error) {
		return b.computeDeletion(ctx, baseline, candidates...)
	}
	return b.computeCommands(ctx, disruptionBudgetMapping, b.ConsolidationType(), BufferEmptinessTimeoutDuration, compute, candidates...)
}

// computeDeletion returns a command that deletes the candidate if its buffer pods fit on the other nodes.
func (b *BufferEmptiness) computeDeletion(ctx context.Context, baseline int, candidates ...*Candidate) (Command, error) {
	placed, err := b.virtualPodsPlaced(ctx, candidates...)
	if err != nil {
		// if a candidate node is now deleting, just retry
		if errors.Is(err, errCandidateDeleting) {
			return Command{}, nil
		}
		return Command{}, err
	}
	// Removing nodes only takes room away, so fewer virtual pods placed means some lost their place
	if placed < baseline {
		for _, c := range candidates {
			b.recorder.Publish(disruptionevents.Unconsolidatable(c.Node, c.NodeClaim, fmt.Sprintf("Node %q has buffer pods that don't fit on other nodes", c.Node.Name))...)
		}
		return Command{}, nil
	}
	return Command{
		Candidates:          candidates,
		PoolDisruptionCosts: computePoolDisruptionCosts(candidates),
	}, nil
}

// virtualPodsPlaced simulates scheduling without the candidates and counts the virtual pods on initialized existing
// nodes. Comparing it with the count for every node in place ignores pods that aren't virtual, and buffers that can't
// be placed today.
func (c *consolidation) virtualPodsPlaced(ctx context.Context, candidates ...*Candidate) (int, error) {
	results, err := SimulateScheduling(ctx, c.kubeClient, c.cluster, c.provisioner, c.clock, c.recorder, []pscheduling.Options{pscheduling.IsConsolidationSimulation}, SimulationOptions{}, candidates...)
	if err != nil {
		return 0, err
	}
	return lo.SumBy(results.ExistingNodes, func(n *pscheduling.ExistingNode) int {
		return lo.Ternary(n.Initialized(), lo.CountBy(n.Pods, provisioning.IsVirtualPod), 0)
	}), nil
}

// validateBufferCommand checks again, against a fresh baseline, that the candidates' buffer pods fit on the other nodes
func (c *consolidation) validateBufferCommand(ctx context.Context, _ Command, candidates []*Candidate) error {
	baseline, err := c.virtualPodsPlaced(ctx)
	if err != nil {
		return fmt.Errorf("simulating scheduling, %w", err)
	}
	placed, err := c.virtualPodsPlaced(ctx, candidates...)
	if err != nil {
		return fmt.Errorf("simulating scheduling, %w", err)
	}
	if placed < baseline {
		return NewSchedulingValidationError(errors.New("buffer pods no longer fit on other nodes"))
	}
	return nil
}

func (b *BufferEmptiness) Reason() v1.DisruptionReason {
	return v1.DisruptionReasonEmpty
}

func (b *BufferEmptiness) ConsolidationType() string {
	return BufferEmptyConsolidationType.Name
}
