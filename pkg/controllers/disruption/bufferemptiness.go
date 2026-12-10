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
	"k8s.io/apimachinery/pkg/util/sets"

	v1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	disruptionevents "sigs.k8s.io/karpenter/pkg/controllers/disruption/events"
	pscheduling "sigs.k8s.io/karpenter/pkg/controllers/provisioning/scheduling"
)

var BufferEmptinessTimeoutDuration = 1 * time.Minute

// BufferEmptiness deletes empty nodes that host CapacityBuffer virtual pods when the buffer fits on the other nodes.
// Emptiness skips these nodes because removing one needs a scheduling simulation, so this runs after Drift and
// evaluates one node at a time like single-node consolidation. It uses the Empty reason, so the Empty budget applies
// and it runs in WhenEmpty NodePools too.
type BufferEmptiness struct {
	SingleNodeConsolidation
}

var _ candidateSkipper = (*BufferEmptiness)(nil)

func NewBufferEmptiness(c consolidation, opts ...option.Function[MethodOptions]) *BufferEmptiness {
	o := option.Resolve(append([]option.Function[MethodOptions]{WithValidator(NewBufferEmptinessValidator(c))}, opts...)...)
	return &BufferEmptiness{SingleNodeConsolidation{consolidation: c, PreviouslyUnseenNodePools: sets.New[string](), validator: o.validator}}
}

// ShouldDisrupt is a predicate used to filter candidates
func (b *BufferEmptiness) ShouldDisrupt(_ context.Context, c *Candidate) bool {
	if c.OwnedByStaticNodePool() || c.NodePool.Spec.Disruption.ConsolidateAfter.Duration == nil {
		return false
	}
	return c.IsEmpty() && b.cluster.HasBufferPods(c.ProviderID()) && c.NodeClaim.StatusConditions().Get(v1.ConditionTypeConsolidatable).IsTrue()
}

// skipCandidates returns true when no node hosts buffer pods, or nothing changed since the last pass found nothing to
// delete.
func (b *BufferEmptiness) skipCandidates() bool {
	return !b.cluster.HasAnyBufferPods() || b.IsConsolidated()
}

// ComputeCommands generates a disruption command given candidates
func (b *BufferEmptiness) ComputeCommands(ctx context.Context, disruptionBudgetMapping map[string]int, candidates ...*Candidate) ([]Command, error) {
	return b.computeCommands(ctx, disruptionBudgetMapping, b.ConsolidationType(), BufferEmptinessTimeoutDuration, b.computeDeletion, candidates...)
}

// computeDeletion returns a command that deletes the candidate if a scheduling simulation without it needs no new
// nodes. That means its buffer pods fit on the other nodes.
func (b *BufferEmptiness) computeDeletion(ctx context.Context, candidates ...*Candidate) (Command, error) {
	results, err := SimulateScheduling(ctx, b.kubeClient, b.cluster, b.provisioner, b.clock, b.recorder, []pscheduling.Options{pscheduling.IsConsolidationSimulation}, SimulationOptions{}, candidates...)
	if err != nil {
		// if a candidate node is now deleting, just retry
		if errors.Is(err, errCandidateDeleting) {
			return Command{}, nil
		}
		return Command{}, err
	}
	if !results.AllNonPendingPodsScheduled() || len(results.NewNodeClaims) != 0 {
		for _, c := range candidates {
			b.recorder.Publish(disruptionevents.Unconsolidatable(c.Node, c.NodeClaim, fmt.Sprintf("Node %q has buffer pods that don't fit on other nodes", c.Node.Name))...)
		}
		return Command{}, nil
	}
	return Command{
		Candidates:          candidates,
		Results:             results,
		PoolDisruptionCosts: computePoolDisruptionCosts(candidates),
	}, nil
}

func (b *BufferEmptiness) Reason() v1.DisruptionReason {
	return v1.DisruptionReasonEmpty
}

func (b *BufferEmptiness) ConsolidationType() string {
	return BufferEmptyConsolidationType.Name
}
