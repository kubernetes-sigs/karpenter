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
	"sort"

	"github.com/samber/lo"
	corev1 "k8s.io/api/core/v1"

	v1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	disruptionevents "sigs.k8s.io/karpenter/pkg/controllers/disruption/events"
	pscheduling "sigs.k8s.io/karpenter/pkg/controllers/provisioning/scheduling"
	"sigs.k8s.io/karpenter/pkg/scheduling"
)

// computeSplitConsolidation handles a scheduling simulation that needs more than one new NodeClaim to replace the
// candidates, for example a large node whose pods have hostname anti-affinity or topology spread and can't share a
// single smaller node.
//
// Consolidation's guarantee is that every action strictly lowers cluster cost, whatever the cloud provider picks at
// launch. With one replacement that is enforced by keeping only instance types whose worst-case launch price is below
// the candidates' price. With N replacements the same guarantee needs the sum of the replacements' worst-case prices
// to be below the candidates' price. We compute each replacement's cheapest feasible price (its floor, honoring
// minValues), split the remaining savings evenly between the replacements, and keep only the instance types priced
// below floor + share. The sum of the most expensive types that survive is then below the candidates' price.
//
// Because every action strictly lowers total cost, splitting can't oscillate with multi-node consolidation: a later
// merge of the replacements is only possible if it is cheaper still.
func (c *consolidation) computeSplitConsolidation(_ context.Context, candidates []*Candidate, results pscheduling.Results) (Command, error) {
	candidatePrice := sumCandidatePrices(candidates)
	publish := func(msg string) {
		if len(candidates) == 1 {
			c.recorder.Publish(disruptionevents.Unconsolidatable(candidates[0].Node, candidates[0].NodeClaim, msg)...)
		}
	}

	// Spot-to-spot consolidation relies on truncating the launch list to avoid repeated consolidation. Splitting
	// doesn't implement that yet, so leave all-spot candidates to the existing single-replacement path.
	if lo.EveryBy(candidates, func(cn *Candidate) bool { return cn.capacityType == v1.CapacityTypeSpot }) {
		publish(fmt.Sprintf("Can't remove without creating %d candidates", len(results.NewNodeClaims)))
		return Command{}, nil
	}

	floors := make([]float64, len(results.NewNodeClaims))
	floorSum := 0.0
	for i, nc := range results.NewNodeClaims {
		floor, ok := cheapestFeasiblePrice(nc.InstanceTypeOptions, nc.Requirements)
		if !ok {
			publish(fmt.Sprintf("Can't remove without creating %d candidates", len(results.NewNodeClaims)))
			return Command{}, nil
		}
		floors[i] = floor
		floorSum += floor
	}
	slack := candidatePrice - floorSum
	if slack <= 0 {
		publish(fmt.Sprintf("Can't replace with %d cheaper nodes", len(results.NewNodeClaims)))
		return Command{}, nil
	}
	share := slack / float64(len(results.NewNodeClaims))

	for i := range results.NewNodeClaims {
		nc := results.NewNodeClaims[i]
		nc.InstanceTypeOptions = nc.InstanceTypeOptions.OrderByPrice(nc.Requirements)
		filtered, err := nc.RemoveInstanceTypeOptionsByPriceAndMinValues(nc.Requirements, floors[i]+share)
		if err != nil {
			publish(fmt.Sprintf("Filtering by price: %v", err))
			return Command{}, nil
		}
		if len(filtered.InstanceTypeOptions) == 0 {
			publish(fmt.Sprintf("Can't replace with %d cheaper nodes", len(results.NewNodeClaims)))
			return Command{}, nil
		}
		// Same as the single-replacement path: if we priced against a spot offering, don't let the launch fall back
		// to a more expensive on-demand one.
		ctReq := filtered.Requirements.Get(v1.CapacityTypeLabelKey)
		if cloudprovider.HasCapacityTypeClass(ctReq, cloudprovider.CapacityTypeClassSpot) &&
			cloudprovider.HasCapacityTypeClass(ctReq, cloudprovider.CapacityTypeClassOnDemand) && hasSpotOffering(filtered) {
			filtered.Requirements.Add(scheduling.NewRequirement(v1.CapacityTypeLabelKey, corev1.NodeSelectorOpIn, v1.CapacityTypeSpot))
		}
		results.NewNodeClaims[i] = filtered
	}

	cmd := Command{
		Candidates:          candidates,
		Replacements:        replacementsFromNodeClaims(results.NewNodeClaims...),
		Results:             results,
		PoolDisruptionCosts: computePoolDisruptionCosts(candidates),
	}
	cmd.EmitCandidateEvents(c.recorder)
	return cmd, nil
}

// cheapestFeasiblePrice returns the lowest price at which the instance types can still satisfy the requirements'
// minValues, using each type's worst-case launch price.
func cheapestFeasiblePrice(its cloudprovider.InstanceTypes, reqs scheduling.Requirements) (float64, bool) {
	type priced struct {
		it    *cloudprovider.InstanceType
		price float64
	}
	ps := make([]priced, 0, len(its))
	for _, it := range its {
		p := it.Offerings.Launchable().WorstLaunchPrice(reqs)
		if p < math.MaxFloat64 {
			ps = append(ps, priced{it: it, price: p})
		}
	}
	if len(ps) == 0 {
		return 0, false
	}
	sort.SliceStable(ps, func(i, j int) bool { return ps[i].price < ps[j].price })
	if !reqs.HasMinValues() {
		return ps[0].price, true
	}
	for k := 1; k <= len(ps); k++ {
		prefix := make(cloudprovider.InstanceTypes, k)
		for i := range prefix {
			prefix[i] = ps[i].it
		}
		if _, _, err := prefix.SatisfiesMinValues(reqs); err == nil {
			return ps[k-1].price, true
		}
	}
	return 0, false
}
