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

package scenarios

import (
	"fmt"
	"time"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"

	v1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/test"
	"sigs.k8s.io/karpenter/test/suites/performancev2/perf"
)

const topologyTaintsLabel = "perf.example.com/topology-taints"

var (
	TopologyTaintRejection = topologyTaintScenario("topologyTaintRejection",
		"Zonally spread pods that only tolerate one of 20 NodePools.", true)
	TopologyTaintControl = topologyTaintScenario("topologyTaintControl",
		"The same zonal spread workload and NodePools with the dedicated taints removed.", false)
)

func topologyTaintScenario(name, summary string, tainted bool) perf.Scenario {
	return perf.Scenario{
		Name:     name,
		Group:    "topology",
		Question: "How does honoring NodePool taints affect zonal spread during scale-out?",
		Summary:  summary,
		Vectors:  map[perf.Vector]int{perf.VectorNodePools: 20, perf.VectorPods: 1000},
		Phases: []perf.PhaseSpec{
			{Name: "scaleOut", Summary: "Create zonally spread pods with NodeTaintsPolicy Honor and wait until all are Ready."},
		},
		Requires: func(p *perf.Provider) error {
			if len(topologyTaintZones(p.Catalog)) < 2 {
				return fmt.Errorf("requires at least two distinct catalog zones")
			}
			return nil
		},
		Run: func(r *perf.Run) {
			zones := topologyTaintZones(r.Provider.Catalog)
			first, rest := zones[0], zones[1:]
			pools := make([]*v1.NodePool, 0, r.Size(perf.VectorNodePools))
			for i := range r.Size(perf.VectorNodePools) {
				np := r.NodePool.DeepCopy()
				np.Name = fmt.Sprintf("%s-%d", r.NodePool.Name, i)
				if np.Spec.Template.Labels == nil {
					np.Spec.Template.Labels = map[string]string{}
				}
				np.Spec.Template.Labels[topologyTaintsLabel] = r.Scenario.Name
				zone := first
				if i > 0 {
					// An untainted pool in the same zone would replace the taint sets for that
					// domain, bypassing the rejection path in TopologyDomainGroup.Insert.
					zone = rest[(i-1)%len(rest)]
					if tainted {
						np.Spec.Template.Spec.Taints = append(np.Spec.Template.Spec.Taints, corev1.Taint{
							Key: "perf.example.com/dedicated", Value: np.Name, Effect: corev1.TaintEffectNoSchedule,
						})
					}
				}
				test.ReplaceRequirements(np, v1.NodeSelectorRequirementWithMinValues{
					Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpIn, Values: []string{zone},
				})
				pools = append(pools, np)
			}

			r.Create(r.NodeClass)
			r.CreateParallel(objects(pools))
			r.AwaitNodePoolsReady(5 * time.Minute)
			app := r.Deployment("app", r.Size(perf.VectorPods), "50m", "128Mi",
				test.WithNodeSelector(map[string]string{topologyTaintsLabel: r.Scenario.Name}),
				func(opts *test.DeploymentOptions) {
					zoneSpread()(opts)
					opts.PodOptions.TopologySpreadConstraints[0].NodeTaintsPolicy = new(corev1.NodeInclusionPolicyHonor)
				},
			)
			scaleOut := r.StartPhase("scaleOut")
			r.Create(app)
			if scaleOut.AwaitScaleOut(r.Replicas(), 10*time.Minute) == nil || !tainted {
				return
			}
			eligibleNodes := sets.New[string]()
			for _, node := range r.Nodes() {
				if node.Labels[v1.NodePoolLabelKey] == pools[0].Name {
					eligibleNodes.Insert(node.Name)
				}
			}
			for _, pod := range r.Pods() {
				Expect(eligibleNodes.Has(pod.Spec.NodeName)).To(BeTrue(),
					"pod %s must be placed on the eligible NodePool %s, got node %s", pod.Name, pools[0].Name, pod.Spec.NodeName)
			}
		},
	}
}

func topologyTaintZones(c perf.Catalog) []string {
	zones := sets.New[string]()
	for _, group := range c.Zones {
		zones.Insert(group...)
	}
	return sets.List(zones)
}
