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

package provisioning

import (
	"context"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"

	v1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/controllers/node/termination/terminator"
	"sigs.k8s.io/karpenter/pkg/controllers/nodeclaim/reboot"
	"sigs.k8s.io/karpenter/pkg/controllers/state"
	"sigs.k8s.io/karpenter/pkg/scheduling"
	nodeutils "sigs.k8s.io/karpenter/pkg/utils/node"
	"sigs.k8s.io/karpenter/pkg/utils/pdb"
	podutils "sigs.k8s.io/karpenter/pkg/utils/pod"
)

type rebootDrainCandidate struct {
	node     *state.StateNode
	deadline *time.Time
}

// blockedRebootNodes returns the names of RebootRequested nodes whose graceful drain is currently blocked
// by an active fenced-drainable pod that cannot be evicted due to a PDB or do-not-disrupt annotation.
// Forceful reboots (tgp == 0), issuing reboots (already drained), and drains past their deadline are exempt.
func (p *Provisioner) blockedRebootNodes(ctx context.Context, stateNodes []*state.StateNode) (sets.Set[string], error) {
	now := p.clock.Now()
	var candidates []rebootDrainCandidate
	for _, n := range stateNodes {
		if n.Node == nil || !n.RebootRequested() {
			continue
		}
		// Once pre-bootID is persisted, the drain has already finished and the controller is issuing the reboot.
		if _, issuing := n.NodeClaim.Annotations[v1.RebootPreBootIDAnnotationKey]; issuing {
			continue
		}
		deadline, forceful, err := reboot.DrainDeadline(n.NodeClaim)
		if err != nil || forceful {
			continue
		}
		if deadline != nil && now.After(*deadline) {
			continue
		}
		candidates = append(candidates, rebootDrainCandidate{node: n, deadline: deadline})
	}
	if len(candidates) == 0 {
		return nil, nil
	}

	pdbs, err := pdb.NewLimits(ctx, p.kubeClient)
	if err != nil {
		return nil, fmt.Errorf("tracking PodDisruptionBudgets, %w", err)
	}
	var blocked sets.Set[string]
	for _, c := range candidates {
		pods, err := nodeutils.GetPods(ctx, p.kubeClient, c.node.Node.Name)
		if err != nil {
			return nil, err
		}
		if p.isRebootDrainBlocked(pods, c.deadline, pdbs) {
			if blocked == nil {
				blocked = sets.New[string]()
			}
			blocked.Insert(c.node.Name())
		}
	}
	return blocked, nil
}

func (p *Provisioner) isRebootDrainBlocked(pods []*corev1.Pod, deadline *time.Time, pdbs pdb.Limits) bool {
	for _, po := range pods {
		if !podutils.IsActive(po) || podutils.IsOwnedByNode(po) {
			continue
		}
		// Pods tolerating the reboot fence remain on the node and are not drained.
		if scheduling.Taints([]corev1.Taint{v1.RebootingNoScheduleTaint}).ToleratesPod(po) == nil {
			continue
		}
		if terminator.NeedsDeleteByDeadline(po, deadline, p.clock) {
			continue
		}
		// Pass a nil recorder so scheduling loops do not emit duplicate do-not-disrupt events.
		if podutils.IsDoNotDisruptActive(po, p.clock, nil) || pdbs.IsEvictionBlocked(po) {
			return true
		}
	}
	return false
}
