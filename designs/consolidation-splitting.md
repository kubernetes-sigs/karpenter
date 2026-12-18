# Consolidation Splitting

## Motivation

Consolidation only replaces nodes with zero or one new node. If the pods need separate hosts (hostname anti-affinity, hostname topology spread, or preferred anti-affinity), the node stays with `Can't remove without creating N candidates`, however expensive it is ([#1442](https://github.com/kubernetes-sigs/karpenter/issues/1442), [#1962](https://github.com/kubernetes-sigs/karpenter/issues/1962)).

## Proposal

An alpha feature gate, `ConsolidationSplitting`, allows N > 1 replacements when the sum of their worst-case launch prices is below the candidates' price:

1. Each replacement's floor is its cheapest price that still satisfies `minValues`.
2. `slack = candidatePrice - Σ floor`. If `slack <= 0`, don't split.
3. Each replacement keeps only types priced below `floor + slack / N`.

Every action still strictly lowers cost, so splits can't oscillate with multi-node consolidation. Validation accepts N > 1 when each replacement matches a distinct simulated NodeClaim. All-spot candidates keep today's behavior.

Example: a $10 node, two pods that need separate hosts, a $1 type that fits each. Today nothing happens; with the gate, two $1 nodes replace it.

## Decisions

- **No cap on replacements.** The price rule already bounds them: each one must fit within the savings.
- **Savings are split evenly.** It keeps the bound simple and every replacement's cap above its floor.
- **No spot-to-spot splitting.** All-spot candidates keep today's single-replacement path and its churn guard.
