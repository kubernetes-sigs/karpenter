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

func (c *consolidation) computeSplitConsolidation(_ context.Context, candidates []*Candidate, results pscheduling.Results) (Command, error) {
	candidatePrice := sumCandidatePrices(candidates)
	publish := func(msg string) {
		if len(candidates) == 1 {
			c.recorder.Publish(disruptionevents.Unconsolidatable(candidates[0].Node, candidates[0].NodeClaim, msg)...)
		}
	}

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
