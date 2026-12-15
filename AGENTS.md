# Agent Development Guide

A file for [guiding coding agents](https://agents.md/).

## Scope

Before proposing a feature, a new API field, or a new permission, read
[SCOPE.md](SCOPE.md). Karpenter's write permissions in
`kwok/charts/templates/clusterrole.yaml` and `kwok/charts/templates/role.yaml`
are the scope boundary: changing them is a scope change, must update the
"Current Write Permissions" table in SCOPE.md, and is checked by
`hack/validation/write-boundary.sh` during `make verify`.

## Commands

- **Build:** `go build ./...`
  - `make build` builds the KWOK controller image with `ko` — only needed for
    deploying to a cluster, not for checking compilation.
- **Test:** `make test`
  - Tests are Ginkgo suites; the full run is slow. Prefer targeting a package:
    `go test ./pkg/controllers/disruption/... -race`
  - Focus a single spec: `FOCUS="<spec text>" make test` or pass
    `--ginkgo.focus="<spec text>"` to `go test`.
  - Scheduling properties run a pinned seed; explore more cases with
    `go test ./pkg/controllers/provisioning/scheduling/... --ginkgo.focus="Scheduling Properties" -schedulingproperties.checks=5000 -schedulingproperties.seed=0`.
- **Lint/codegen:** `make verify`
  - Runs `go generate`, CRD validation scripts, `go vet`, and golangci-lint.
    Fails if it leaves a diff, so run it after changing APIs in `pkg/apis`.
- **Everything (pre-commit):** `make presubmit`
- **E2E:** `TEST_SUITE=<suite> make e2etests` (needs a cluster with the KWOK
  provider installed: `make install-kwok apply`)

## Directory Structure

- CRD APIs (NodePool, NodeClaim): `pkg/apis/`
- Core controllers (provisioning, disruption, etc.): `pkg/controllers/`
- Cloud provider interface + fake: `pkg/cloudprovider/`
- Scheduling library: `pkg/scheduling/`, cluster state: `pkg/state/`
- Test fixtures and expectation helpers: `pkg/test/`
- KWOK reference provider (local dev): `kwok/`
- E2E suites: `test/suites/`

## Controllers

- Every controller (a type implementing `controller.Controller`, i.e. with a
  `Register(ctx, manager) error` method and registered in
  `pkg/controllers/controllers.go`) exposes its name via:

  ```go
  func (c *Controller) Name() string { return "<literal>" }
  ```

  Use a plain string literal — not a `Sprintf`, a concatenation, or a struct
  field. The literal must match the name passed to `.Named(...)` during
  registration. Controller names are used only for the `controller` dimension
  on metrics and for logging, so a literal is sufficient and keeps the full set
  of names scrapeable directly from source.

## Metric Labels

Metric dimensions and their values are documented in code as
`metrics.Label{Name, Help, Values}` / `metrics.Value{Name, Help}`; the provider's
docs generator turns them into per-dimension help and value tables.

- Describe every dimension with a `Label`; never pass a bare string literal as a
  metric's label name.
- Reuse an existing `Label` when one already fits; reference its `.Name` rather
  than redeclaring the dimension.
- Define a `Label` in the most generic package that fits — shared dimensions in
  `pkg/metrics`, operator-agnostic ones upstream in operatorpkg — and only
  co-locate it in its owning package when an import cycle prevents centralizing.
- Enumerate a dimension's stable values as `metrics.Value`s, listing the
  well-known ones even when the set is not exhaustive. A value's `Name` comes from
  a const, never a magic string; a value that exists only as a metric value should
  be a first-class `metrics.Value` var that its emission site references by `.Name`.

## Well Known Annotations

Karpenter's annotations are documented in code as
`wellknown.Annotation{Name, Example, UsedOn, Help, Values, Stage, InternalOnly}` in
`pkg/apis/v1/labels.go`, so a docs generator can render a reference page from them
mirroring https://kubernetes.io/docs/reference/labels-annotations-taints/.

- Describe every new annotation with a `wellknown.Annotation`, and add it to
  `KarpenterAnnotations`.
- Set `InternalOnly` when only Karpenter should ever set the annotation. Internal
  only annotations are always `docs.Alpha`.
- Enumerate the annotation's well known values as `docs.Value`s. A value's
  `Name` comes from a const, never a magic string.

## Feature Gates

Feature gates are documented in code as `options.FeatureGate{Name, Default, Stage, Help}`
in `pkg/operator/options/options.go`; the `--feature-gates` default, its help text, and
`DefaultFeatureGates` are derived from them.

- Add every new gate as a `FeatureGate` var, list it in `KarpenterFeatureGates`, and
  add its field to `FeatureGates`.
- Reference a gate by its var (e.g. `NodeRepairFeatureGate.Name`), never a string literal.

## Issue and PR Guidelines

- Never create an issue.
- Never create a PR.
- Never create or reply to comments.

## Error Handling

- Use `serrors` everywhere, and only use standard structured keys already
  established in the repository.
- For Kubernetes resources, use Kind keys such as `Node`, `NodeClaim`, and
  `NodePool` with `klog.KObj` or `klog.KRef`.
