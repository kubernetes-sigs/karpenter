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
	"maps"
	"slices"

	"github.com/samber/lo"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/log"

	disruptionevents "sigs.k8s.io/karpenter/pkg/controllers/disruption/events"
	"sigs.k8s.io/karpenter/pkg/controllers/provisioning"
	pscheduling "sigs.k8s.io/karpenter/pkg/controllers/provisioning/scheduling"
	"sigs.k8s.io/karpenter/pkg/scheduling"
	"sigs.k8s.io/karpenter/pkg/utils/resources"
)

// bufferBaseline is where a scheduling simulation with every node in place puts virtual buffer pods. Removals are
// checked against it, so a buffer that can't be placed today doesn't stop nodes hosting other buffers from going.
type bufferBaseline struct {
	// virtualPods is the number of virtual pods on existing nodes
	virtualPods int
	// nodes are the simulation's existing nodes, keyed by node name
	nodes map[string]*pscheduling.ExistingNode
	// labels and available cache each node's label requirements and free resources for hasRoom
	labels    map[string]scheduling.Requirements
	available map[string]corev1.ResourceList
}

// bufferBaseline simulates where virtual buffer pods land with every node in place. It returns nil without an error
// when none land on existing nodes.
func (c *consolidation) bufferBaseline(ctx context.Context) (*bufferBaseline, error) {
	results, err := SimulateScheduling(ctx, c.kubeClient, c.cluster, c.provisioner, c.clock, c.recorder, []pscheduling.Options{pscheduling.IsConsolidationSimulation}, SimulationOptions{})
	if err != nil {
		log.FromContext(ctx).Error(err, "simulating buffer pod placement")
		return nil, err
	}
	virtualPods := virtualPodsOnExistingNodes(results)
	if virtualPods == 0 {
		return nil, nil
	}
	return &bufferBaseline{
		virtualPods: virtualPods,
		nodes:       lo.SliceToMap(results.ExistingNodes, func(n *pscheduling.ExistingNode) (string, *pscheduling.ExistingNode) { return n.Name(), n }),
		labels: lo.SliceToMap(results.ExistingNodes, func(n *pscheduling.ExistingNode) (string, scheduling.Requirements) {
			return n.Name(), scheduling.NewLabelRequirements(n.Labels())
		}),
		available: lo.SliceToMap(results.ExistingNodes, func(n *pscheduling.ExistingNode) (string, corev1.ResourceList) { return n.Name(), n.Available() }),
	}, nil
}

// bufferFitsWithout returns true if a simulation without the candidates keeps as many virtual pods on existing nodes
// as the baseline. It skips the simulation when a virtual pod on a candidate has no room on the nodes that remain.
func (c *consolidation) bufferFitsWithout(ctx context.Context, baseline *bufferBaseline, candidates ...*Candidate) bool {
	if baseline == nil {
		return false
	}
	if !baseline.canMove(candidates...) {
		return false
	}
	results, err := SimulateScheduling(ctx, c.kubeClient, c.cluster, c.provisioner, c.clock, c.recorder, []pscheduling.Options{pscheduling.IsConsolidationSimulation}, SimulationOptions{}, candidates...)
	if err != nil {
		if !errors.Is(err, errCandidateDeleting) {
			log.FromContext(ctx).Error(err, "simulating buffer pod placement")
		}
		return false
	}
	return virtualPodsOnExistingNodes(results) >= baseline.virtualPods
}

// canMove returns false if a virtual pod on one of the candidates has no room on the nodes that remain. It needs no
// simulation.
func (b *bufferBaseline) canMove(candidates ...*Candidate) bool {
	removed := sets.New(lo.Map(candidates, func(cn *Candidate, _ int) string { return cn.Name() })...)
	for name := range removed {
		if n, ok := b.nodes[name]; ok && lo.SomeBy(n.Pods, func(p *corev1.Pod) bool { return provisioning.IsVirtualPod(p) && !b.hasRoom(p, removed) }) {
			return false
		}
	}
	return true
}

// hasRoom returns false if no node outside removed could take the pod, using the node's free resources and the
// scheduler's taint and node affinity checks. Pods the simulation put on the node that are smaller than this one count
// as free, since the scheduler places larger pods first. It ignores everything else, so it only rules out impossible
// moves.
func (b *bufferBaseline) hasRoom(pod *corev1.Pod, removed sets.Set[string]) bool {
	requests := resources.RequestsForPods(pod)
	podRequirements := scheduling.NewStrictPodRequirements(pod)
	for name, n := range b.nodes {
		if removed.Has(name) {
			continue
		}
		// Resources come first: they're the cheapest check and rule out the most nodes
		room := b.available[name]
		if len(n.Pods) > 0 {
			// The scheduler places larger pods first, by CPU and then memory, so smaller ones could move off the node
			used := lo.FilterMap(n.Pods, func(p *corev1.Pod, _ int) (corev1.ResourceList, bool) {
				r := resources.RequestsForPods(p)
				if c := resources.Cmp(r[corev1.ResourceCPU], requests[corev1.ResourceCPU]); c != 0 {
					return r, c > 0
				}
				return r, resources.Cmp(r[corev1.ResourceMemory], requests[corev1.ResourceMemory]) >= 0
			})
			room = resources.Subtract(room, resources.Merge(used...))
		}
		if resources.Fits(requests, room) && scheduling.Taints(n.Taints()).ToleratesPod(pod) == nil && b.labels[name].Compatible(podRequirements) == nil {
			return true
		}
	}
	return false
}

// removableBufferNodes returns the candidates hosting buffer pods that can be removed along with the empty nodes, within
// budget. Candidates that pass the pre-check are first tried together in one simulation, and one at a time only if
// they don't all fit. timedOut reports whether the one-at-a-time checks hit EmptinessBufferTimeoutDuration.
func (e *Emptiness) removableBufferNodes(ctx context.Context, baseline *bufferBaseline, empty, candidates []*Candidate, budgets map[string]int) (removable []*Candidate, timedOut bool) {
	notFit := func(c *Candidate) {
		e.recorder.Publish(disruptionevents.Unconsolidatable(c.Node, c.NodeClaim, fmt.Sprintf("Node %q has buffer pods that don't fit on other nodes", c.Node.Name))...)
	}
	movable := lo.Filter(candidates, func(c *Candidate, _ int) bool {
		if baseline == nil || !baseline.canMove(append(slices.Clone(empty), c)...) {
			notFit(c)
			return false
		}
		return true
	})
	remaining := maps.Clone(budgets)
	batch := lo.Filter(movable, func(c *Candidate, _ int) bool {
		if remaining[c.NodePool.Name] == 0 {
			return false
		}
		remaining[c.NodePool.Name]--
		return true
	})
	if len(batch) > 1 && e.bufferFitsWithout(ctx, baseline, append(slices.Clone(empty), batch...)...) {
		maps.Copy(budgets, remaining)
		return batch, false
	}
	timeout := e.clock.Now().Add(EmptinessBufferTimeoutDuration)
	for _, c := range movable {
		if budgets[c.NodePool.Name] == 0 {
			continue
		}
		if e.clock.Now().After(timeout) {
			ConsolidationTimeoutsTotal.Inc(map[string]string{ConsolidationTypeLabel: e.ConsolidationType()})
			log.FromContext(ctx).V(1).Info("abandoning buffer pod checks for empty nodes due to timeout", "accepted_candidates", len(removable))
			return removable, true
		}
		if !e.bufferFitsWithout(ctx, baseline, append(append(slices.Clone(empty), removable...), c)...) {
			notFit(c)
			continue
		}
		removable = append(removable, c)
		budgets[c.NodePool.Name]--
	}
	return removable, false
}

func virtualPodsOnExistingNodes(results pscheduling.Results) int {
	return lo.SumBy(results.ExistingNodes, func(n *pscheduling.ExistingNode) int { return lo.CountBy(n.Pods, provisioning.IsVirtualPod) })
}
