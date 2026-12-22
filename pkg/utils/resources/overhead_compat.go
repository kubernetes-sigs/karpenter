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
	"sync/atomic"

	v1 "k8s.io/api/core/v1"
	resourcehelper "k8s.io/component-helpers/resource"

	"sigs.k8s.io/karpenter/pkg/operator/options"
)

// TEMPORARY: compatibility shim for https://github.com/kubernetes/kubernetes/issues/143257.
//
// With InPlacePodLevelResourcesVerticalScaling enabled (Beta, on by default since Kubernetes 1.36), the kubelet
// writes pod-level status.allocatedResources / status.resources that already include spec.overhead, and
// component-helpers PodRequests (used by kube-scheduler and kubelet admission) then adds spec.overhead again. The
// scheduler and kubelet therefore count RuntimeClass overhead twice, while Karpenter counts it once (which is what
// the API specifies). Karpenter then nominates existing nodes the scheduler rejects and packs new nodes tighter than
// kubelet admission accepts. The --pod-overhead-accounting option (options.PodOverheadAccounting) lets Karpenter
// mirror the affected accounting:
//   - Kubernetes 1.36: only overhead resources that are also pod-level spec.resources.requests and supported
//     pod-level resources are counted twice (options.PodOverheadAccountingDoubleCountPodLevel).
//   - Kubernetes 1.37: all overhead resources, including extended resources, are counted twice
//     (options.PodOverheadAccountingDoubleCount).
//
// Side effects in non-Standard modes: the duplicated overhead is part of every pod's requests as computed by
// Ceiling and RequestsForSpec. This includes StateNode.PodRequests(), so the karpenter_nodes_total_pod_requests
// metric and the node utilization used by consolidation include it too. Enabling a non-Standard mode on a cluster
// that isn't affected overprovisions nodes.
//
// Remove this file (and the --pod-overhead-accounting option) once Kubernetes versions affected by the bug
// (1.36 and 1.37 without kubernetes/kubernetes#144295 or its backports) are no longer supported.

// podOverheadAccounting is process-wide because the resource helpers are called from many places that don't have a
// context. It's set once at operator startup (operator.NewOperator); tests set it directly.
var podOverheadAccounting atomic.Pointer[options.PodOverheadAccounting]

// SetPodOverheadAccounting sets the process-wide pod overhead accounting mode. An empty value is treated as Standard,
// so tests can reset the setting with the zero value. Option parsing rejects other invalid values; if one is set
// anyway, it's stored as is and duplicatedOverhead treats it as Standard.
func SetPodOverheadAccounting(mode options.PodOverheadAccounting) {
	if mode == "" {
		mode = options.PodOverheadAccountingStandard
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
// spec.overhead, or nil if none. It's computed from the spec, so it also applies to pending pods: once they're
// running, kubelet admission and kube-scheduler count them with the duplicated overhead, so new nodes must leave room
// for it.
func duplicatedOverhead(spec *v1.PodSpec) v1.ResourceList {
	if len(spec.Overhead) == 0 {
		return nil
	}
	switch GetPodOverheadAccounting() {
	case options.PodOverheadAccountingDoubleCount:
		out := make(v1.ResourceList, len(spec.Overhead))
		for name, quantity := range spec.Overhead {
			out[name] = quantity.DeepCopy()
		}
		return out
	case options.PodOverheadAccountingDoubleCountPodLevel:
		if spec.Resources == nil || len(spec.Resources.Requests) == 0 {
			return nil
		}
		var out v1.ResourceList
		for name, quantity := range spec.Overhead {
			if _, ok := spec.Resources.Requests[name]; !ok || !resourcehelper.IsSupportedPodLevelResource(name) {
				continue
			}
			if out == nil {
				out = v1.ResourceList{}
			}
			out[name] = quantity.DeepCopy()
		}
		return out
	default:
		// Standard, or an unknown value: count overhead once.
		return nil
	}
}
