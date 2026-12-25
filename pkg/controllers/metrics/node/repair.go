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

package node

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/samber/lo"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"sigs.k8s.io/karpenter/pkg/controllers/disruption"
	"sigs.k8s.io/karpenter/pkg/controllers/node/health"
	"sigs.k8s.io/karpenter/pkg/controllers/state"
	"sigs.k8s.io/karpenter/pkg/metrics"
	"sigs.k8s.io/karpenter/pkg/utils/pretty"
)

// pastDueRepairs reports how long each node has been past due on repair, as disruption.RepairPastDueSince decides, and
// why, as disruption.RepairPastDueReason decides.
type pastDueRepairs struct {
	// pastDue holds each node's stretch from the last pass, by provider ID. It is in memory, so after a restart a stretch
	// is measured again from the node's conditions, and one that ends while Karpenter is down isn't recorded.
	pastDue map[string]pastDueNode
	// lastPass is when the last pass ran, or zero before the first one.
	lastPass time.Time
}

// pastDueNode is a node's current past-due stretch, which began at since.
type pastDueNode struct {
	// histogramLabels are the node's nodepool and condition from the last pass. The stretch is recorded under them, since
	// once it ends the node's row has an empty condition or is gone.
	histogramLabels prometheus.Labels
	since           time.Time
}

// durationAt returns how long the stretch has lasted as of now, or zero if the clock stepped back.
func (p pastDueNode) durationAt(now time.Time) time.Duration {
	return max(now.Sub(p.since), 0)
}

// newPastDueRepairs returns nil when the matcher is nil, since cluster state only has one while the repair disruption
// method runs.
func newPastDueRepairs(matcher *health.RepairPolicyMatcher) *pastDueRepairs {
	if matcher == nil {
		return nil
	}
	return &pastDueRepairs{}
}

// update reports each managed node in a NodePool: how long it has been past due, or 0 while it isn't. It records each
// past-due stretch that ended since the last pass.
func (r *pastDueRepairs) update(nodes state.StateNodes, now time.Time) map[string]*metrics.StoreMetric {
	pastDue := map[string]pastDueNode{}
	res := map[string]*metrics.StoreMetric{}
	for _, n := range nodes {
		// No other node can be past due.
		if !disruption.RepairActsOn(n) {
			continue
		}
		labels := getNodeIdentityLabels(n)
		// Every row needs the condition and blocked reason labels, so they are empty until the node is past due.
		labels[disruption.RepairCondition.Name] = ""
		labels[disruption.RepairBlockedReason.Name] = ""
		var pastDueFor time.Duration
		previous, found := r.pastDue[n.ProviderID()]
		// The stretch goes on, even if the condition that started it has recovered since.
		if result, since, ok := disruption.RepairPastDueSince(n, now, previous.since); ok {
			if !found && !r.lastPass.IsZero() {
				// The node wasn't past due at the last pass, such as while do-not-repair blocked repair, so its stretch can't
				// have started before then.
				since = lo.Latest(since, r.lastPass)
			}
			labels[disruption.RepairCondition.Name] = pretty.ToSnakeCase(string(result.Condition))
			labels[disruption.RepairBlockedReason.Name] = disruption.RepairPastDueReason(n)
			current := pastDueNode{
				histogramLabels: lo.PickByKeys(labels, []string{metrics.NodePoolLabel, disruption.RepairCondition.Name}),
				since:           since,
			}
			pastDue[n.ProviderID()] = current
			pastDueFor = current.durationAt(now)
		}
		res[client.ObjectKeyFromObject(n.Node).String()] = &metrics.StoreMetric{
			GaugeMetric: RepairPastDueTimeSeconds,
			Value:       pastDueFor.Seconds(),
			Labels:      labels,
		}
	}
	for providerID, previous := range r.pastDue {
		if _, found := pastDue[providerID]; !found {
			RepairPastDueDurationSeconds.Observe(previous.durationAt(now).Seconds(), previous.histogramLabels)
		}
	}
	r.pastDue, r.lastPass = pastDue, now
	return res
}
