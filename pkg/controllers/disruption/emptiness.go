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
	"time"

	"github.com/awslabs/operatorpkg/option"
	"github.com/samber/lo"
	"sigs.k8s.io/controller-runtime/pkg/log"

	v1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	disruptionevents "sigs.k8s.io/karpenter/pkg/controllers/disruption/events"
)

// EmptinessBufferTimeoutDuration bounds how long one Emptiness pass spends checking nodes that host CapacityBuffer
// virtual pods. Each check that passes the cheap pre-check is a full scheduling simulation.
var EmptinessBufferTimeoutDuration = 1 * time.Minute

// Emptiness is a subreconciler that deletes empty candidates.
type Emptiness struct {
	consolidation
	validator Validator
}

func NewEmptiness(c consolidation, opts ...option.Function[MethodOptions]) *Emptiness {
	o := option.Resolve(append([]option.Function[MethodOptions]{WithValidator(NewEmptinessValidator(c))}, opts...)...)
	return &Emptiness{consolidation: c, validator: o.validator}
}

// ShouldDisrupt is a predicate used to filter candidates
func (e *Emptiness) ShouldDisrupt(_ context.Context, c *Candidate) bool {
	if c.OwnedByStaticNodePool() {
		return false
	}
	// If consolidation is disabled, don't do anything. This emptiness should run for both WhenEmpty and WhenEmptyOrUnderutilized
	if c.NodePool.Spec.Disruption.ConsolidateAfter.Duration == nil {
		e.recorder.Publish(disruptionevents.Unconsolidatable(c.Node, c.NodeClaim, fmt.Sprintf("NodePool %q has consolidation disabled", c.NodePool.Name))...)
		return false
	}
	return c.IsEmpty() && c.NodeClaim.StatusConditions().Get(v1.ConditionTypeConsolidatable).IsTrue()
}

// ComputeCommand generates a disruption command given candidates
func (e *Emptiness) ComputeCommands(ctx context.Context, disruptionBudgetMapping map[string]int, candidates ...*Candidate) ([]Command, error) {
	if e.IsConsolidated() {
		return []Command{}, nil
	}
	candidates = e.sortCandidates(ctx, candidates)
	hostsBufferPods := func(c *Candidate) bool { return e.cluster.HasBufferPods(c.ProviderID()) }
	// A node that hosts virtual buffer pods is only removed if its buffer fits on the nodes that remain. Nodes without
	// buffer pods go first, so that check accounts for every other node this command removes.
	withoutBuffer, withBuffer := lo.FilterReject(candidates, func(c *Candidate, _ int) bool { return !hostsBufferPods(c) })
	candidates = append(withoutBuffer, withBuffer...)

	empty := make([]*Candidate, 0, len(candidates))
	var bufferCandidates []*Candidate
	constrainedByBudgets := false
	for _, candidate := range candidates {
		if !candidate.IsEmpty() {
			continue
		}
		if disruptionBudgetMapping[candidate.NodePool.Name] == 0 {
			// set constrainedByBudgets to true if any node was a candidate but was constrained by a budget
			constrainedByBudgets = true
			continue
		}
		if hostsBufferPods(candidate) {
			bufferCandidates = append(bufferCandidates, candidate)
			continue
		}
		// If there's disruptions allowed for the candidate's nodepool,
		// add it to the list of candidates, and decrement the budget.
		empty = append(empty, candidate)
		disruptionBudgetMapping[candidate.NodePool.Name]--
	}
	// Only nodes hosting buffer pods that the budgets allow need the baseline simulation. Without a baseline the buffer
	// can't be checked, so skip those nodes and try again on the next pass.
	var baseline *bufferBaseline
	var baselineErr error
	timedOut := false
	if len(bufferCandidates) > 0 {
		if baseline, baselineErr = e.bufferBaseline(ctx); baselineErr == nil {
			var removable []*Candidate
			removable, timedOut = e.removableBufferNodes(ctx, baseline, empty, bufferCandidates, disruptionBudgetMapping)
			empty = append(empty, removable...)
		}
	}
	// none empty, so do nothing
	if len(empty) == 0 {
		// if there are no candidates, but a nodepool had a fully blocking budget or we couldn't finish
		// checking buffer pods, don't mark the cluster as consolidated, as it's possible this nodepool
		// should be consolidated the next time we try to disrupt.
		if !constrainedByBudgets && !timedOut && baselineErr == nil {
			e.markConsolidated()
		}
		return []Command{}, nil
	}

	cmd := Command{
		Candidates:          empty,
		PoolDisruptionCosts: computePoolDisruptionCosts(empty),
	}
	validCmd, err := e.validator.Validate(ctx, cmd, commandValidationDelay)
	if err != nil {
		if IsValidationError(err) {
			log.FromContext(ctx).V(1).WithValues(cmd.LogValues()...).Info("abandoning empty node consolidation attempt due to pod churn, command is no longer valid")
			return []Command{}, nil
		}
		return []Command{}, err
	}
	// The validator doesn't check buffer pods, so check them again against the current cluster state. If they no
	// longer fit, drop every candidate that hosts buffer pods and keep the rest.
	withoutBuffer, withBuffer = lo.FilterReject(validCmd.Candidates, func(c *Candidate, _ int) bool { return !hostsBufferPods(c) })
	if len(withBuffer) > 0 && !e.bufferFitsWithout(ctx, baseline, validCmd.Candidates...) {
		log.FromContext(ctx).V(1).WithValues(validCmd.LogValues()...).Info("dropping empty node candidates whose buffer pods no longer fit on other nodes", "dropped_candidates", len(withBuffer))
		if len(withoutBuffer) == 0 {
			return []Command{}, nil
		}
		validCmd.Candidates = withoutBuffer
		validCmd.PoolDisruptionCosts = computePoolDisruptionCosts(withoutBuffer)
	}
	return []Command{validCmd}, nil
}

func (e *Emptiness) Reason() v1.DisruptionReason {
	return v1.DisruptionReasonEmpty
}

func (e *Emptiness) Class() string {
	return GracefulDisruptionClass
}

func (e *Emptiness) ConsolidationType() string {
	return EmptyConsolidationType.Name
}
