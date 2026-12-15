# Consolidation Splitting

Let consolidation replace one or more nodes with several cheaper nodes when the pods can't share a single replacement.

## Motivation

Consolidation lowers cluster cost by deleting a node or replacing it with a cheaper one. Today every replacement is M→0 or M→1. If the scheduling simulation needs two or more new NodeClaims to hold a node's pods, consolidation stops and the node emits `Can't remove without creating N candidates` ([consolidation.go](../pkg/controllers/disruption/consolidation.go)). Validation enforces the same rule ([validation.go](../pkg/controllers/disruption/validation.go)).

That leaves expensive, mostly empty nodes running indefinitely whenever their pods need separate hosts. It's one of the most upvoted open issues: [#1442](https://github.com/kubernetes-sigs/karpenter/issues/1442) (2024, 46 reactions), with reports across instance families and capacity types, for example a `c6a.32xlarge` left running for under one requested vCPU. A maintainer reproduced it in November 2026 using pods with *preferred* hostname anti-affinity. Related: [#1962](https://github.com/kubernetes-sigs/karpenter/issues/1962), where users see worse utilization than with a fixed instance type because consolidation can't reshape capacity.

The restriction isn't needed for safety. The disruption queue already launches several replacements per command for drift. Consolidation's real guarantee is cost: an action must never raise the bill, whatever instance type the cloud provider picks at launch. That guarantee extends naturally to N replacements.

### Use Cases

1. **Spike leftovers.** A burst scales a Deployment with hostname anti-affinity onto a large node (the only type with room at the time). After the burst, two replicas remain on a $10/hr node. Two $1/hr nodes would do, but consolidation reports `Can't remove without creating 2 candidates` forever.
2. **Preferred anti-affinity.** Pods prefer separate hosts. At launch the preference was relaxed and they share a node. In the consolidation simulation, opening new nodes always satisfies the preference, so the result is two NodeClaims and the node is never consolidated, even though two smaller nodes would be cheaper *and* honor the preference.
3. **Topology spread across hostnames.** `topologySpreadConstraints` with `topologyKey: kubernetes.io/hostname` and `maxSkew: 1` has the same effect as use case 1 for any replica count above one.

### Non-Goals

- **Changing which candidates are tried.** Candidate selection, ordering and the multi-node binary search stay the same. A better multi-node heuristic (#1962) is separate work.
- **Relaxing preferences in the simulation.** Use case 2 could also be addressed by ignoring preferences when consolidating. That changes placement semantics and is out of scope here (see Alternatives).
- **Spot-to-spot splitting.** Spot-to-spot consolidation relies on truncating the launch list to avoid repeated consolidation. Extending that to N replacements is left for later; all-spot candidates keep today's behavior.

## Proposal

A new alpha feature gate, `ConsolidationSplitting`, off by default. With it enabled, a consolidation command may have more than one replacement when the sum of the replacements' worst-case launch prices is lower than the price of the nodes being removed.

### Proposed Spec

No API change. One feature gate:

```
--feature-gates ConsolidationSplitting=true
```

or `settings.featureGates.consolidationSplitting: true` in the Helm chart.

### How It Works

When the simulation for a consolidation returns N > 1 new NodeClaims:

1. **Skip all-spot candidates.** If every candidate is spot, keep today's behavior (see Non-Goals).
2. **Find each replacement's floor.** For each NodeClaim, sort its instance types by worst-case launch price (`Offerings.Launchable().WorstLaunchPrice`, the same price the existing filter uses) and take the lowest price at which the types can still satisfy `minValues`. Call it `floor_i`.
3. **Check there's something to save.** `slack = candidatePrice - Σ floor_i`. If `slack <= 0`, splitting can't be cheaper, so emit `Can't replace with N cheaper nodes` and stop.
4. **Share the savings.** Each replacement may cost up to `cap_i = floor_i + slack / N`. Remove instance types whose worst-case launch price is `>= cap_i` (with `RemoveInstanceTypeOptionsByPriceAndMinValues`, unchanged). Because each surviving type is priced below `cap_i`, `Σ worst-case price < Σ cap_i = candidatePrice`, whatever the provider launches.
5. **Keep the spot guard.** As for a single replacement, if a replacement was priced against a spot offering but also allows on-demand, require spot so the launch can't fall back to a more expensive on-demand type.

**Validation** (re-simulation before acting) accepts N > 1 when the command has the same number of replacements and each one can be paired with a distinct simulated NodeClaim offering all of its instance types (bipartite matching; N is small). Otherwise it fails as today and the command is recomputed.

**Multi-node consolidation** applies its existing same-instance-type filter to every replacement, not just the first.

**Why it can't oscillate.** Every consolidation action, split or not, strictly lowers total cluster cost at static prices. A sequence that splits a node and later merges the replacements back is only possible if the merge is cheaper still, so there's no cycle. This is the same argument the existing M→1 path relies on.

#### Worked example

A node costing $10/hr runs two pods that need separate hosts. Types that fit one pod: small $1, medium $3, xlarge $4.50, xxlarge $6.

- floors: $1 + $1 = $2, so slack = $8 and each replacement is capped at $1 + $4 = $5.
- Each replacement keeps small, medium and xlarge. xxlarge goes.
- Worst case: 2 × $4.50 = $9 < $10. The likely case (two smalls) saves $8/hr.

### Interaction with Existing Features

- **Disruption budgets:** unchanged. Budgets limit how many nodes are disrupted; replacements don't consume budget, as today.
- **PDBs and do-not-disrupt:** unchanged. Candidates are filtered the same way.
- **NodePool limits:** the scheduling simulation already filters instance types by remaining NodePool resources, so N replacements can't be planned past `limits`.
- **Balanced consolidation:** `Command.EstimatedSavings` already sums every new NodeClaim, so the evaluator scores a split like any other move.
- **Launch:** the queue already launches every replacement and waits for all of them to initialize before draining the candidates.

### Observability

- Commands log as today, e.g. `Underutilized/<id>: replace: nodepools=[default]: [node-a] -> [2 replacements] (savings: $8.00)`.
- New `Unconsolidatable` message: `Can't replace with N cheaper nodes`. `Can't remove without creating N candidates` remains when the gate is off.
- Possible addition: a replacement-count dimension on the existing consolidation decision metrics, so operators can see how often splits happen (open question 4).

### Edge Cases

- **One replacement fails to launch.** Same as drift with several replacements today: the command fails, candidates are untainted and stay, and any replacement that did launch is empty and is later removed by emptiness.
- **`minValues`.** The floor is the price at which `minValues` is first satisfiable, and filtering still enforces `minValues`, so a split never narrows flexibility below what the NodePool requires.
- **Mixed spot and on-demand candidates.** Allowed. Worst-case pricing already uses the launchable offering's price, and the spot guard in step 5 applies per replacement.
- **Unknown prices.** A candidate with no price contributes $0. That only lowers the slack, so an unknown price can make a split less likely but never more likely.

## Alternatives Considered

### Alternative 1: Relax preferences during consolidation simulation

Ignore preferred affinity and spread in the consolidation simulation so the result is a single NodeClaim. This only helps use case 2, and it trades a cheaper node for silently dropping a preference the user expressed. Splitting honors the preference and is still cheaper.

### Alternative 2: Compare total cheapest price only

Accept a split when the cheapest options sum to less than the candidates. This is simpler, but the provider may launch a more expensive option in the list, so it can raise cost and invite churn. The worst-case cap keeps Karpenter's existing guarantee.

### Alternative 3: Allocate savings by floor price instead of evenly

Give each replacement a share proportional to its floor. That favors larger replacements. Even shares are simpler to reason about and were enough in testing. Left as open question 2.

## Backward Compatibility

The gate is off by default, and with it off behavior is unchanged. The multi-node change only loops over replacements that already exist; with one replacement it does exactly what it does today. No API or YAML changes.

## Graduation Criteria

- **Alpha:** gated, off by default. Unit and integration tests for split, no-split and price-guarantee cases.
- **Beta (on by default):** e2e coverage in the KWOK suites; data from alpha users on how often splits happen and whether launch failures rise; a decision on spot-to-spot splitting and on a cap for N.
- **GA:** remove the gate after a release on by default without regressions.

## Open Questions

1. Should N be capped (for example at 3) to bound launch risk per command, or is the price check enough?
2. Even split of savings, or proportional to each replacement's floor?
3. Should a split require a minimum savings margin, since it moves pods onto more nodes than a 1→1 replacement?
4. Is a replacement-count metric dimension worth adding?
5. How should this relate to the ongoing investigation of preferred anti-affinity in consolidation on #1442?

## Implementation

Implemented behind the gate in `pkg/controllers/disruption/splitconsolidation.go`, with tests in `splitconsolidation_test.go` and `splitconsolidation_internal_test.go`. The tests cover:
- no split with the gate off
- 1→2 with required and with preferred hostname anti-affinity
- no split when it wouldn't be cheaper
- the worst-case price guarantee
- all-spot candidates unchanged
- the validation matching
