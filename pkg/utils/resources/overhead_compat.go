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
	utilversion "k8s.io/apimachinery/pkg/util/version"
	"k8s.io/apimachinery/pkg/version"
	resourcehelper "k8s.io/component-helpers/resource"
)

// TEMPORARY workaround for https://github.com/kubernetes/kubernetes/issues/143257, fixed in Kubernetes 1.38 by
// kubernetes/kubernetes#144295. This is a short-term workaround: remove this file and the PodOverheadDoubleCounting
// feature gate in an upcoming Karpenter release.
//
// Bug summary: Kubernetes 1.36 and 1.37 double count some pods' resource overhead. The kubelet writes pod-level
// status.allocatedResources with spec.overhead already included, and kube-scheduler and kubelet admission then add
// spec.overhead again, so a running pod's overhead counts twice. Because Karpenter correctly counts it once, it
// nominates nodes the scheduler rejects and packs nodes tighter than the kubelet admits.
//
// With the gate on, Karpenter adds the overhead a second time to match:
//   - 1.36: only for pods with pod-level spec.resources, and only for overhead resources that are also pod-level
//     requests (cpu, memory, hugepages-*).
//   - 1.37: for every pod, on every overhead resource, extended resources included.
//   - other versions: never.
//
// Caveats:
//   - The version comes from the API server, once at startup. Restart Karpenter after a minor upgrade. Nodes on an
//     older kubelet than the API server get the API server's rule.
//   - Pending pods are counted at the doubled value too, so new nodes are sized for what they hold once pods run.
//   - The doubled value shows up everywhere pod requests are used: consolidation, metrics, prediction, buffers.
//   - Ceiling must not set InPlacePodLevelResourcesVerticalScalingEnabled, or overhead counts three times.
//     It max-merges the pod-level status lists itself, subtracting spec.overhead from them first, so
//     overhead is still counted exactly as many times as the mode requires.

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
	v, err := parseServerVersion(serverVersion)
	if err != nil {
		return PodOverheadAccountingStandard, fmt.Errorf("parsing Kubernetes version, %w", err)
	}
	major, minor := v.Major(), v.Minor()
	switch {
	case major == 1 && minor == 36:
		return PodOverheadAccountingDoubleCountPodLevel, nil
	case major == 1 && minor == 37:
		return PodOverheadAccountingDoubleCount, nil
	default:
		return PodOverheadAccountingStandard, nil
	}
}

// parseServerVersion parses the major and minor version of a version.Info. It prefers the Major and Minor fields,
// which some distributions suffix (e.g. "37+"), and falls back to GitVersion (e.g. "v1.37.1") when either is empty.
func parseServerVersion(serverVersion *version.Info) (*utilversion.Version, error) {
	if serverVersion.Major != "" && serverVersion.Minor != "" {
		return utilversion.ParseGeneric(serverVersion.Major + "." + serverVersion.Minor)
	}
	return utilversion.ParseGeneric(serverVersion.GitVersion)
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
