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
	"sync/atomic"

	"github.com/samber/lo"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	resourcehelper "k8s.io/component-helpers/resource"

	"sigs.k8s.io/karpenter/pkg/operator/options"
)

// TEMPORARY: compatibility shim for https://github.com/kubernetes/kubernetes/issues/143257.
//
// As described in that issue, with InPlacePodLevelResourcesVerticalScaling enabled (Beta, on by default since
// Kubernetes 1.36), the kubelet writes pod-level status.allocatedResources / status.resources that already include
// spec.overhead, and component-helpers PodRequests (used by kube-scheduler and kubelet admission) then adds
// spec.overhead again. The scheduler and kubelet therefore count RuntimeClass overhead twice, while Karpenter counts
// it once (which is what the API specifies). Karpenter then nominates existing nodes the scheduler rejects and packs
// new nodes tighter than kubelet admission accepts. The --pod-overhead-accounting option
// (options.PodOverheadAccounting) lets Karpenter mirror the affected accounting:
//   - Kubernetes 1.36: only overhead resources that are also pod-level spec.resources.requests and supported
//     pod-level resources are counted twice (options.PodOverheadAccountingDoubleCountPodLevel).
//   - Kubernetes 1.37: all overhead resources, including extended resources, are counted twice
//     (options.PodOverheadAccountingDoubleCount).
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
// Enabling a non-Standard mode on a cluster that isn't affected overprovisions nodes.
//
// Ceiling reads pod status resources with UseStatusResources but must not set
// InPlacePodLevelResourcesVerticalScalingEnabled: pod-level status resources already include spec.overhead on
// affected clusters, so reading them here would count overhead three times. Remove this shim before setting it.
//
// Remove this file (and the --pod-overhead-accounting option) once the affected Kubernetes versions (1.36 and 1.37
// releases without kubernetes/kubernetes#144295) are no longer supported.

// podOverheadAccounting is process-wide because the resource helpers are called from many places that don't have a
// context. It's set once at operator startup (operator.NewOperator); tests set it directly. nil means Standard.
var podOverheadAccounting atomic.Pointer[options.PodOverheadAccounting]

// SetPodOverheadAccounting sets the process-wide pod overhead accounting mode. An empty value resets it to Standard,
// so tests can reset the setting with the zero value. It panics on any other value that isn't a valid
// PodOverheadAccounting; option parsing already rejects those.
func SetPodOverheadAccounting(mode options.PodOverheadAccounting) {
	if mode == "" {
		podOverheadAccounting.Store(nil)
		return
	}
	if !mode.Valid() {
		panic(fmt.Sprintf("invalid pod overhead accounting %q", mode))
	}
	podOverheadAccounting.Store(&mode)
}

// GetPodOverheadAccounting returns the process-wide pod overhead accounting mode, defaulting to Standard.
func GetPodOverheadAccounting() options.PodOverheadAccounting {
	if mode := podOverheadAccounting.Load(); mode != nil {
		return *mode
	}
	return options.PodOverheadAccountingStandard
}

// duplicatedOverhead returns the overhead that the current accounting mode counts a second time on top of
// spec.overhead, or nil if none. The result may alias spec.overhead and must only be read.
func duplicatedOverhead(spec *v1.PodSpec) v1.ResourceList {
	if len(spec.Overhead) == 0 {
		return nil
	}
	switch GetPodOverheadAccounting() {
	case options.PodOverheadAccountingDoubleCount:
		return spec.Overhead
	case options.PodOverheadAccountingDoubleCountPodLevel:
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
