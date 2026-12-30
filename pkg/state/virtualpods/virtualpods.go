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
	"maps"
	"sync"

	"github.com/awslabs/operatorpkg/option"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	autoscalingv1beta1 "sigs.k8s.io/karpenter/pkg/apis/autoscaling/v1beta1"
)

// Cache holds the virtual pods materialized for each CapacityBuffer
type Cache struct {
	// kubeClient is used to resolve buffer pod specs when hydrating the cache
	kubeClient client.Client
	// capacityBufferToPods maps a CapacityBuffer's namespace/name -> to a list of
	// virtual pods corresponding to that CapacityBuffer
	capacityBufferToPods map[types.NamespacedName][]*corev1.Pod
	// mutex guards capacityBufferToPods and warmed
	mutex sync.Mutex
	// warmed signals that capacityBufferToPods has been populated from the kube api state
	warmed bool
	// onChange is called after a buffer's virtual pods change
	onChange func()
}

type Options struct {
	onChange func()
}

// WithOnChange sets a function to call after a buffer's virtual pods change: their number or spec, or the buffer's
// removal. Disruption uses it, since a resized buffer can make a node that hosts its pods removable.
func WithOnChange(onChange func()) option.Function[Options] {
	return func(o *Options) {
		o.onChange = onChange
	}
}

func NewVirtualPodCache(kubeClient client.Client, opts ...option.Function[Options]) *Cache {
	o := option.Resolve(opts...)
	return &Cache{
		kubeClient:           kubeClient,
		capacityBufferToPods: map[types.NamespacedName][]*corev1.Pod{},
		onChange:             o.onChange,
	}
}

// UpdateEntry refreshes the cached virtual pods for a buffer using an
// already-resolved pod spec. The caller resolves
// the spec once to compute replicas and status, then passes it here so the cache
// doesn't re-fetch the same PodTemplate/workload
func (v *Cache) UpdateEntry(cb *autoscalingv1beta1.CapacityBuffer, spec corev1.PodTemplateSpec) {
	if !isBufferReadyForProvisioning(cb) {
		v.RemoveEntry(client.ObjectKeyFromObject(cb))
		return
	}
	podCache := BuildVirtualPods(cb, spec)
	key := client.ObjectKeyFromObject(cb)
	v.mutex.Lock()
	changed := !samePods(v.capacityBufferToPods[key], podCache)
	v.capacityBufferToPods[key] = podCache
	v.mutex.Unlock()
	if changed && v.onChange != nil {
		v.onChange()
	}
}

func (v *Cache) RemoveEntry(key types.NamespacedName) {
	v.mutex.Lock()
	_, existed := v.capacityBufferToPods[key]
	delete(v.capacityBufferToPods, key)
	v.mutex.Unlock()
	if existed && v.onChange != nil {
		v.onChange()
	}
}

// samePods returns true if the two sets of a buffer's virtual pods would schedule the same. A buffer's virtual pods
// only differ by name and UID, so comparing the first pod's labels and spec is enough.
func samePods(a, b []*corev1.Pod) bool {
	if len(a) != len(b) {
		return false
	}
	return len(a) == 0 || (maps.Equal(a[0].Labels, b[0].Labels) && equality.Semantic.DeepEqual(a[0].Spec, b[0].Spec))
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
			log.FromContext(ctx).WithValues("CapacityBuffer", klog.KObj(cb)).V(1).Info("skipping buffer", "reason", err.Error())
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
