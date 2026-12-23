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

package resources

import (
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"
	"unicode"

	"github.com/samber/lo"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/version"
	resourcehelper "k8s.io/component-helpers/resource"
)

// TEMPORARY: compatibility shim for https://github.com/kubernetes/kubernetes/issues/143257.
//
// As described in that issue, with InPlacePodLevelResourcesVerticalScaling enabled (Beta, on by default since
// Kubernetes 1.36), the kubelet writes pod-level status.allocatedResources / status.resources that already include
// spec.overhead, and component-helpers PodRequests (used by kube-scheduler and kubelet admission) then adds
// spec.overhead again. The scheduler and kubelet therefore count RuntimeClass overhead twice, while Karpenter counts
// it once (which is what the API specifies). Karpenter then nominates existing nodes the scheduler rejects and packs
// new nodes tighter than kubelet admission accepts. When the PodOverheadDoubleCounting feature gate is enabled,
// operator.NewOperator picks a PodOverheadAccounting mode from the cluster's Kubernetes version
// (PodOverheadAccountingFor) so Karpenter mirrors the affected accounting:
//   - Kubernetes 1.36: only overhead resources that are also pod-level spec.resources.requests and supported
//     pod-level resources are counted twice (PodOverheadAccountingDoubleCountPodLevel).
//   - Kubernetes 1.37: all overhead resources, including extended resources, are counted twice
//     (PodOverheadAccountingDoubleCount).
//   - Any other version: overhead is counted once (PodOverheadAccountingStandard), so the gate has no effect.
//
// The mode is computed once at startup from the API server version. After a control plane minor version upgrade,
// Karpenter keeps the previous version's rule until it restarts. The API server version also only approximates the
// kubelet version: during an upgrade, nodes may still run an older kubelet (e.g. 1.35, which counts overhead once)
// while Karpenter already double counts, or the other way around.
//
// The duplicated overhead is computed from the spec, so it also applies to pending pods: once they're running,
// kubelet admission and kube-scheduler count them with the duplicated overhead, so new nodes must leave room for it.
// This is intentionally conservative for the incoming pod itself: kube-scheduler and kubelet admission count an
// incoming pod's overhead once, while Karpenter counts it twice. This can
// occasionally make Karpenter launch a node where the incoming pod would still have fit.
//
// Side effects in non-Standard modes: the duplicated overhead is part of every pod's requests as computed by
// Ceiling and RequestsForSpec. This includes StateNode.PodRequests() and DaemonSetRequests(), so the
// karpenter_nodes_total_pod_requests metric and the node utilization used by consolidation include it, as do
// prediction-based requests (pkg/state/prediction) and capacity buffer replica limits (pkg/controllers/capacitybuffer).
// On a 1.36/1.37 release that already includes kubernetes/kubernetes#144295, enabling the gate overprovisions nodes.
//
// Ceiling reads pod status resources with UseStatusResources but must not set
// InPlacePodLevelResourcesVerticalScalingEnabled: pod-level status resources already include spec.overhead on
// affected clusters, so reading them here would count overhead three times. Remove this shim before setting it.
//
// Remove this file (and the PodOverheadDoubleCounting feature gate) once the affected Kubernetes versions (1.36 and
// 1.37 releases without kubernetes/kubernetes#144295) are no longer supported.

// PodOverheadAccounting is how Karpenter counts RuntimeClass pod overhead (spec.overhead) in pod requests.
type PodOverheadAccounting int32

const (
	// PodOverheadAccountingStandard counts spec.overhead once, as the API specifies.
	PodOverheadAccountingStandard PodOverheadAccounting = iota
	// PodOverheadAccountingDoubleCountPodLevel mirrors affected Kubernetes 1.36 releases: overhead is counted twice
	// only for pods that set pod-level spec.resources, and only for overhead resources that are also pod-level
	// requests and are supported pod-level resources (cpu, memory, hugepages-*).
	PodOverheadAccountingDoubleCountPodLevel
	// PodOverheadAccountingDoubleCount mirrors affected Kubernetes 1.37 releases: every resource in spec.overhead,
	// including extended resources, is counted twice for every pod that sets it.
	PodOverheadAccountingDoubleCount
)

func (p PodOverheadAccounting) String() string {
	switch p {
	case PodOverheadAccountingDoubleCountPodLevel:
		return "DoubleCountPodLevel"
	case PodOverheadAccountingDoubleCount:
		return "DoubleCount"
	default:
		return "Standard"
	}
}

// PodOverheadAccountingFor returns the pod overhead accounting mode for the PodOverheadDoubleCounting feature gate
// and the cluster's Kubernetes version: Standard when the gate is disabled, DoubleCountPodLevel for 1.36,
// DoubleCount for 1.37 and Standard for any other version. It returns Standard and an error when the gate is enabled
// and the version can't be parsed.
func PodOverheadAccountingFor(gateEnabled bool, serverVersion *version.Info) (PodOverheadAccounting, error) {
	if !gateEnabled {
		return PodOverheadAccountingStandard, nil
	}
	if serverVersion == nil {
		return PodOverheadAccountingStandard, fmt.Errorf("unknown Kubernetes version")
	}
	major, err := parseVersionNumber(serverVersion.Major)
	if err != nil {
		return PodOverheadAccountingStandard, fmt.Errorf("parsing Kubernetes major version %q, %w", serverVersion.Major, err)
	}
	minor, err := parseVersionNumber(serverVersion.Minor)
	if err != nil {
		return PodOverheadAccountingStandard, fmt.Errorf("parsing Kubernetes minor version %q, %w", serverVersion.Minor, err)
	}
	switch {
	case major == 1 && minor == 36:
		return PodOverheadAccountingDoubleCountPodLevel, nil
	case major == 1 && minor == 37:
		return PodOverheadAccountingDoubleCount, nil
	default:
		return PodOverheadAccountingStandard, nil
	}
}

// parseVersionNumber parses the leading digits of a version.Info major or minor version, which some distributions
// suffix, e.g. "37+".
func parseVersionNumber(s string) (int, error) {
	digits := s[:len(s)-len(strings.TrimLeftFunc(s, unicode.IsDigit))]
	if digits == "" {
		return 0, fmt.Errorf("no version number")
	}
	return strconv.Atoi(digits)
}

// podOverheadAccounting is process-wide because the resource helpers are called from many places that don't have a
// context. It's set once at operator startup (operator.NewOperator); tests set it directly. The zero value is
// Standard.
var podOverheadAccounting atomic.Int32

// SetPodOverheadAccounting sets the process-wide pod overhead accounting mode.
func SetPodOverheadAccounting(mode PodOverheadAccounting) {
	podOverheadAccounting.Store(int32(mode))
}

// GetPodOverheadAccounting returns the process-wide pod overhead accounting mode, defaulting to Standard.
func GetPodOverheadAccounting() PodOverheadAccounting {
	return PodOverheadAccounting(podOverheadAccounting.Load())
}

// duplicatedOverhead returns the overhead that the current accounting mode counts a second time on top of
// spec.overhead, or nil if none. The result may alias spec.overhead and must only be read.
func duplicatedOverhead(spec *v1.PodSpec) v1.ResourceList {
	if len(spec.Overhead) == 0 {
		return nil
	}
	switch GetPodOverheadAccounting() {
	case PodOverheadAccountingDoubleCount:
		return spec.Overhead
	case PodOverheadAccountingDoubleCountPodLevel:
		if spec.Resources == nil {
			return nil
		}
		return lo.PickBy(spec.Overhead, func(name v1.ResourceName, _ resource.Quantity) bool {
			_, ok := spec.Resources.Requests[name]
			return ok && resourcehelper.IsSupportedPodLevelResource(name)
		})
	default:
		// Standard: count overhead once.
		return nil
	}
}
