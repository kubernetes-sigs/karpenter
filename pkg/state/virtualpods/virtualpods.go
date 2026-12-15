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

package virtualpods

import (
	"context"
	"sync"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	autoscalingv1beta1 "sigs.k8s.io/karpenter/pkg/apis/autoscaling/v1beta1"
)

// SatisfiabilityResult is whether a buffer's pods can't be launched even if every Compatible offering were Available,
// and the hash of the NodePools and NodeClasses that was checked against
type SatisfiabilityResult struct {
	Unsatisfiable bool
	// Unknown is set when the check couldn't tell, e.g. a NodePool's instance types couldn't be loaded
	Unknown       bool
	NodePoolsHash string
}

// Cache holds the virtual pods materialized for each CapacityBuffer
type Cache struct {
	// kubeClient is used to resolve buffer pod specs when hydrating the cache
	kubeClient client.Client
	// capacityBufferToPods maps a CapacityBuffer's namespace/name -> to a list of
	// virtual pods corresponding to that CapacityBuffer
	capacityBufferToPods map[types.NamespacedName][]*corev1.Pod
	// satisfiability holds the latest satisfiability result of each buffer's pods
	satisfiability map[types.NamespacedName]SatisfiabilityResult
	// specs holds the pod spec each buffer's satisfiability result was computed for
	specs map[types.NamespacedName]corev1.PodTemplateSpec
	// mutex guards capacityBufferToPods, satisfiability, specs and warmed
	mutex sync.Mutex
	// warmed signals that capacityBufferToPods has been populated from the kube api state
	warmed bool
}

func NewVirtualPodCache(kubeClient client.Client) *Cache {
	return &Cache{
		kubeClient:           kubeClient,
		capacityBufferToPods: map[types.NamespacedName][]*corev1.Pod{},
		satisfiability:       map[types.NamespacedName]SatisfiabilityResult{},
		specs:                map[types.NamespacedName]corev1.PodTemplateSpec{},
	}
}

// UpdateEntry refreshes the cached virtual pods for a buffer using an
// already-resolved pod spec. The caller resolves
// the spec once to compute replicas and status, then passes it here so the cache
// doesn't re-fetch the same PodTemplate/workload. It clears the buffer's
// satisfiability result if the spec changed, and returns the cached pods, or nil
// if the buffer isn't ready for provisioning.
func (v *Cache) UpdateEntry(cb *autoscalingv1beta1.CapacityBuffer, spec corev1.PodTemplateSpec) []*corev1.Pod {
	if !isBufferReadyForProvisioning(cb) {
		v.RemoveEntry(client.ObjectKeyFromObject(cb))
		return nil
	}
	podCache := BuildVirtualPods(cb, spec)
	v.mutex.Lock()
	defer v.mutex.Unlock()
	key := client.ObjectKeyFromObject(cb)
	v.capacityBufferToPods[key] = podCache
	if !equality.Semantic.DeepEqual(v.specs[key], spec) {
		delete(v.satisfiability, key)
	}
	v.specs[key] = spec
	return podCache
}

func (v *Cache) RemoveEntry(key types.NamespacedName) {
	v.mutex.Lock()
	defer v.mutex.Unlock()
	delete(v.capacityBufferToPods, key)
	delete(v.satisfiability, key)
	delete(v.specs, key)
}

// SetSatisfiability stores a buffer's satisfiability result, or forgets it if result is nil
func (v *Cache) SetSatisfiability(key types.NamespacedName, result *SatisfiabilityResult) {
	v.mutex.Lock()
	defer v.mutex.Unlock()
	if result == nil {
		delete(v.satisfiability, key)
		return
	}
	v.satisfiability[key] = *result
}

func (v *Cache) Satisfiability(key types.NamespacedName) (SatisfiabilityResult, bool) {
	v.mutex.Lock()
	defer v.mutex.Unlock()
	result, ok := v.satisfiability[key]
	return result, ok
}

// hydrateCache performs the one-time lazy hydration of the cache. The caller
// MUST hold v.mutex.
func (v *Cache) hydrateCache(ctx context.Context) error {
	buffers, err := listBuffersReadyForProvisioning(ctx, v.kubeClient)
	if err != nil {
		return err
	}

	newMap := make(map[types.NamespacedName][]*corev1.Pod)
	for _, cb := range buffers {
		spec, err := resolveVirtualPodSpec(ctx, v.kubeClient, cb)
		if err != nil {
			log.FromContext(ctx).WithValues("capacitybuffer", client.ObjectKeyFromObject(cb)).V(1).Info("skipping buffer", "reason", err.Error())
			continue
		}
		newMap[client.ObjectKeyFromObject(cb)] = BuildVirtualPods(cb, spec)
	}
	v.capacityBufferToPods = newMap
	return nil
}

// GetAll returns a snapshot of every cached virtual pod, hydrating the cache on
// first use. The pod objects are NOT deep copied, for performance
// Callers MUST treat the returned pods as read-only
func (v *Cache) GetAll(ctx context.Context) []*corev1.Pod {
	v.mutex.Lock()
	defer v.mutex.Unlock()
	if !v.warmed {
		if err := v.hydrateCache(ctx); err != nil {
			log.FromContext(ctx).Error(err, "failed to hydrate virtual pod cache")
			return nil
		}
		// Only mark warmed after the cache is populated so a failed hydration
		// retries on the next call rather than serving an empty cache forever
		v.warmed = true
	}
	ans := make([]*corev1.Pod, 0)
	for _, pods := range v.capacityBufferToPods {
		ans = append(ans, pods...)
	}
	return ans
}
