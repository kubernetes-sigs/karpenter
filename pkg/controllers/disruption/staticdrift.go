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

	"github.com/samber/lo"
	"k8s.io/klog/v2"
	"k8s.io/utils/clock"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	v1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	disruptionevents "sigs.k8s.io/karpenter/pkg/controllers/disruption/events"
	"sigs.k8s.io/karpenter/pkg/controllers/provisioning"
	"sigs.k8s.io/karpenter/pkg/controllers/provisioning/scheduling"
	"sigs.k8s.io/karpenter/pkg/controllers/state"
	"sigs.k8s.io/karpenter/pkg/events"
	"sigs.k8s.io/karpenter/pkg/operator/options"
	"sigs.k8s.io/karpenter/pkg/state/nodepoolbackoff"

	"sigs.k8s.io/karpenter/pkg/utils/resources"
)

// StaticDrift is a subreconciler that replaces drifted static candidates, or reboots them in place when the cloud
// provider resolves their drift that way.
type StaticDrift struct {
	kubeClient    client.Client
	cluster       *state.Cluster
	provisioner   *provisioning.Provisioner
	cloudprovider cloudprovider.CloudProvider
	recorder      events.Recorder
	clock         clock.Clock
	backoff       *nodepoolbackoff.State
}

func NewStaticDrift(kubeClient client.Client, cluster *state.Cluster, provisioner *provisioning.Provisioner, cloudprovider cloudprovider.CloudProvider,
	recorder events.Recorder, clk clock.Clock, backoff *nodepoolbackoff.State) *StaticDrift {
	return &StaticDrift{
		kubeClient:    kubeClient,
		cluster:       cluster,
		provisioner:   provisioner,
		cloudprovider: cloudprovider,
		recorder:      recorder,
		clock:         clk,
		backoff:       backoff,
	}
}

// ShouldDisrupt is a predicate used to filter candidates
func (d *StaticDrift) ShouldDisrupt(_ context.Context, c *Candidate) bool {
	return c.OwnedByStaticNodePool() && c.NodeClaim.StatusConditions().Get(v1.ConditionTypeDrifted).IsTrue()
}

func (d *StaticDrift) ComputeCommands(ctx context.Context, disruptionBudgetMapping map[string]int, candidates ...*Candidate) ([]Command, error) {
	// Group candidates by nodepool name
	candidatesByNodePool := lo.GroupBy(candidates, func(candidate *Candidate) string {
		return candidate.NodePool.Name
	})
	initDriftBackoffMetrics(ctx, d.backoff, lo.Keys(candidatesByNodePool)...)
	var cmds []Command
	for npName, npCandidates := range candidatesByNodePool {
		np := npCandidates[0].NodePool

		budget := disruptionBudgetMapping[npName]
		if budget == 0 {
			continue
		}
		if isDriftBackedOff(ctx, d.backoff, d.recorder, np) {
			continue
		}

		limit, ok := np.Spec.Limits[resources.Node]
		nodeLimit := lo.Ternary(ok, limit.Value(), int64(math.MaxInt64))
		// Current nodes (includes in‑flight per your cluster state)
		runningNodes, _, nodesPendingDisruptionCount := d.cluster.NodePoolState.GetNodeCount(npName)

		// We dont want to disrupt nodes until scale down is complete. This holds reboots too, since scale-down may remove
		// the node anyway.
		if int64(runningNodes+nodesPendingDisruptionCount) > lo.FromPtr(np.Spec.Replicas) {
			continue
		}

		// Full reservations are checked before asking the cloud provider so candidates holding a slot in a still-offered
		// reservation, the only ones that free a slot the refill can use, are asked first. Checked only with
		// terminate-first enabled, since without it there's nothing to do but replace first.
		nct := scheduling.NewNodeClaimTemplate(np)
		reservationsFull := false
		holdsSlot := func(*Candidate) bool { return false }
		if options.FromContext(ctx).FeatureGates.TerminateFirstDrift {
			full, offered, err := staticReservations(ctx, d.cloudprovider, np, nct)
			// Other NodePools don't depend on this one, and returning here would discard their commands while keeping the
			// limits.nodes slots they reserved.
			if err != nil {
				log.FromContext(ctx).Error(err, "skipping static nodepool, failed checking capacity reservations")
				continue
			}
			if full {
				reservationsFull = true
				holdsSlot = func(c *Candidate) bool { return holdsOfferedReservation(c, offered) }
				eligible, rest := lo.FilterReject(npCandidates, func(c *Candidate, _ int) bool { return holdsSlot(c) })
				npCandidates = append(eligible, rest...)
			}
		}

		// A reboot keeps the node, so the limits.nodes and terminate-first gates below don't apply to it. Reboots use the
		// budget first and the candidates the provider replaces get what is left.
		if options.FromContext(ctx).FeatureGates.InPlaceDrift {
			atLimit := d.cluster.NodePoolState.RemainingNodeCount(npName, nodeLimit) == 0
			// Whether the replace path below can only report the candidate blocked: with full reservations, unless it may
			// terminate first; otherwise, at the node limit without terminate-first.
			replaceBlocked := func(c *Candidate) bool {
				if reservationsFull {
					return !terminateFirstAllowed(ctx, np) || !holdsSlot(c)
				}
				return atLimit && !terminateFirstAllowed(ctx, np)
			}
			rebootCmds, replaceCandidates := d.commitReboots(ctx, npCandidates, budget, replaceBlocked, !canRefill(np))
			cmds = append(cmds, rebootCmds...)
			budget -= len(rebootCmds)
			if len(replaceCandidates) == 0 || budget == 0 {
				continue
			}
			npCandidates = replaceCandidates
		}

		maxDrifts := lo.Min([]int64{
			int64(budget),
			int64(len(npCandidates)),
		})

		// Full reservations are handled before reserving limits.nodes so the delete-only path never takes a slot. Only the
		// reservation holders, which come first, can terminate first; the rest can't be replaced either way.
		if reservationsFull {
			cmds = append(cmds, d.unreplaceableCommands(ctx, np, npCandidates[:maxDrifts], holdsSlot, TerminateFirstNoReservedCapacity,
				"static NodePool's capacity reservations are full and cannot stage a replacement")...)
			continue
		}

		// Acquire limits from cluster state without bursting over. maxAllowedDrifts is how many candidates we can drift
		// while staging a replacement for each without exceeding the NodePool's node limit; 0 means the pool is at its
		// limit and can't stage any replacement.
		maxAllowedDrifts := d.cluster.NodePoolState.ReserveNodeCount(npName, nodeLimit, maxDrifts)

		// Terminate-first (RFC #3203): when the NodePool is at its node limit it can't stage a replacement first — a
		// pre-spun replacement would be an (N+1)th node the operator capped out. Issue budget-paced delete-only commands;
		// once the freed slot is released the static.provisioning controller refills the pool back to Spec.Replicas. The
		// drain still honors PDBs and is bounded by TGP. When the pool has room under its limit, fall through to the
		// normal replace-first path below. No replacement is reserved for terminate-first, so the reservation above is a
		// no-op in that case (it reserved nothing).
		// We will not get a negative value here
		if maxAllowedDrifts == 0 {
			cmds = append(cmds, d.unreplaceableCommands(ctx, np, npCandidates[:maxDrifts], func(*Candidate) bool { return true }, TerminateFirstStaticAtLimit,
				"static NodePool is at its node limit and cannot stage a replacement")...)
			continue
		}

		// Select candidates up to maxAllowedDrifts
		for _, c := range npCandidates[:maxAllowedDrifts] {
			result := scheduling.Results{
				NewNodeClaims: []*scheduling.NodeClaim{{NodeClaimTemplate: *nct}},
			}
			cmds = append(cmds, Command{
				Candidates:          []*Candidate{c},
				Replacements:        replacementsFromNodeClaims(result.NewNodeClaims...),
				Results:             result,
				PoolDisruptionCosts: computePoolDisruptionCosts([]*Candidate{c}),
			})
		}
	}
	return cmds, nil
}

// commitReboots asks the cloud provider how to resolve each candidate's drift, in order, commits the reboots it asks
// for and returns them with the candidates to replace. It stops once budget answers count or after 2*budget calls. A
// ReplaceNode answer doesn't count when replaceBlocked reports the replace path can only report its candidate blocked,
// so it can't hold back the reboots behind it. When rebootBlocked, a RebootNode answer is skipped without counting: a
// failed reboot deletes the node, and static provisioning won't refill a NodePool that is NotReady or deleting. Since
// those answers don't count, the 2*budget bound keeps a NodePool full of them from costing a synchronous cloud provider
// call per candidate every pass. A failed commit only skips its candidate, so the reboots already committed are still
// returned.
func (d *StaticDrift) commitReboots(ctx context.Context, candidates []*Candidate, budget int, replaceBlocked func(*Candidate) bool, rebootBlocked bool) ([]Command, []*Candidate) {
	var cmds []Command
	var replace []*Candidate
	counted, calls := 0, 0
	for _, c := range candidates {
		if counted == budget || calls == 2*budget {
			break
		}
		calls++
		driftStatus, ok := resolveDriftStatus(ctx, d.cloudprovider, c)
		if !ok {
			counted++
			continue
		}
		if driftStatus.Action != cloudprovider.RebootNode {
			replace = append(replace, c)
			if !replaceBlocked(c) {
				counted++
			}
			continue
		}
		if rebootBlocked {
			log.FromContext(ctx).WithValues("NodeClaim", klog.KObj(c.NodeClaim)).V(1).Info("skipping static drift candidate, NodePool can't refill a failed reboot while it is NotReady or deleting")
			continue
		}
		counted++
		committed, err := commitReboot(ctx, d.kubeClient, d.cluster, d.clock, c, d.Reason(),
			fmt.Sprintf("rebooting to resolve drift (%s)", driftStatus.Reason))
		if err != nil {
			log.FromContext(ctx).WithValues("NodeClaim", klog.KObj(c.NodeClaim)).Error(err, "skipping static drift candidate, failed committing reboot")
			continue
		}
		if committed {
			cmds = append(cmds, rebootCommand(c))
		}
	}
	return cmds, replace
}

// unreplaceableCommands handles a NodePool's candidates when it can't stage a replacement: with TerminateFirstDrift, each
// candidate that canTerminateFirst gets a delete-only command; every other candidate is reported blocked.
func (d *StaticDrift) unreplaceableCommands(ctx context.Context, np *v1.NodePool, candidates []*Candidate, canTerminateFirst func(*Candidate) bool,
	reason TerminateFirstReason, blockedReason string) []Command {
	terminateFirst := terminateFirstAllowed(ctx, np)
	var cmds []Command
	for _, c := range candidates {
		if terminateFirst && canTerminateFirst(c) {
			cmds = append(cmds, Command{
				Candidates:           []*Candidate{c},
				PoolDisruptionCosts:  computePoolDisruptionCosts([]*Candidate{c}),
				TerminateFirstReason: reason,
			})
			continue
		}
		d.recorder.Publish(disruptionevents.Blocked(c.Node, c.NodeClaim, blockedReason)...)
	}
	return cmds
}

// terminateFirstAllowed reports whether a static NodePool that can't stage a replacement may delete a candidate first,
// which would strand the workload unless static provisioning refills the pool.
func terminateFirstAllowed(ctx context.Context, np *v1.NodePool) bool {
	return options.FromContext(ctx).FeatureGates.TerminateFirstDrift && canRefill(np)
}

// canRefill reports whether static provisioning would refill a static NodePool after one of its nodes is deleted.
func canRefill(np *v1.NodePool) bool {
	return np.StatusConditions().Root().IsTrue() && np.DeletionTimestamp.IsZero()
}

func (d *StaticDrift) Reason() v1.DisruptionReason {
	return v1.DisruptionReasonDrifted
}

func (d *StaticDrift) Class() string {
	return EventualDisruptionClass
}

func (d *StaticDrift) ConsolidationType() string {
	return ""
}
