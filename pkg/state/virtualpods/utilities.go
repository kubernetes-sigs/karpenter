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
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1beta1 "sigs.k8s.io/karpenter/pkg/apis/autoscaling/v1beta1"
	"sigs.k8s.io/karpenter/pkg/utils/apps"
)

// listBuffersReadyForProvisioning returns all CapacityBuffers whose
// ReadyForProvisioning condition is True and whose desired replica count is > 0.
func listBuffersReadyForProvisioning(ctx context.Context, kubeClient client.Client) ([]*autoscalingv1beta1.CapacityBuffer, error) {
	list := &autoscalingv1beta1.CapacityBufferList{}
	if err := kubeClient.List(ctx, list); err != nil {
		return nil, err
	}
	out := make([]*autoscalingv1beta1.CapacityBuffer, 0, len(list.Items))
	for i := range list.Items {
		cb := &list.Items[i]
		if isBufferReadyForProvisioning(cb) {
			out = append(out, cb)
		}
	}
	return out, nil
}

func isBufferReadyForProvisioning(cb *autoscalingv1beta1.CapacityBuffer) bool {
	if !apimeta.IsStatusConditionTrue(cb.Status.Conditions, autoscalingv1beta1.ReadyForProvisioningCondition) {
		return false
	}
	if cb.Status.Replicas == nil || *cb.Status.Replicas <= 0 {
		return false
	}
	if cb.Spec.PodTemplateRef == nil && cb.Spec.ScalableRef == nil {
		return false
	}
	return true
}

// resolveVirtualPodSpec fetches the pod spec for a buffer using the shared
// workload resolution utilities. Reads from spec (not status) to avoid stale
// references when users switch between podTemplateRef and scalableRef.
func resolveVirtualPodSpec(ctx context.Context, kubeClient client.Client, cb *autoscalingv1beta1.CapacityBuffer) (corev1.PodTemplateSpec, error) {
	result, err := apps.ResolveCapacityBuffer(ctx, kubeClient, cb)
	if err != nil {
		return corev1.PodTemplateSpec{}, err
	}
	return result.PodTemplateSpec, nil
}

// BuildVirtualPods materializes N identical placeholder pods for a buffer using
// the given pod template spec. Template labels are propagated to virtual pods so that
// topology spread constraints and affinity rules are evaluated correctly.
// Deterministic names and UIDs let downstream components associate results back
// to the owning buffer without additional bookkeeping.
func BuildVirtualPods(cb *autoscalingv1beta1.CapacityBuffer, spec corev1.PodTemplateSpec) []*corev1.Pod {
	if cb.Status.Replicas == nil || *cb.Status.Replicas <= 0 {
		return nil
	}
	count := int(*cb.Status.Replicas)
	out := make([]*corev1.Pod, 0, count)
	podSpec := virtualPodSpec(spec.Spec)
	for i := 1; i <= count; i++ {
		out = append(out, newVirtualPod(cb, spec, podSpec, i))
	}
	return out
}

// BuildVirtualPod builds a single virtual pod for a buffer, as BuildVirtualPods builds each of its replicas, for
// checking a buffer's pod spec before its replica count is known.
func BuildVirtualPod(cb *autoscalingv1beta1.CapacityBuffer, spec corev1.PodTemplateSpec) *corev1.Pod {
	return newVirtualPod(cb, spec, virtualPodSpec(spec.Spec), 1)
}

// virtualPodSpec returns the pod spec virtual pods share: the template's, sanitized, at the virtual pod priority.
func virtualPodSpec(spec corev1.PodSpec) corev1.PodSpec {
	podSpec := sanitizeVirtualPodSpec(spec)
	podSpec.Priority = new(autoscalingv1beta1.VirtualPodPriority)
	return podSpec
}

func newVirtualPod(cb *autoscalingv1beta1.CapacityBuffer, spec corev1.PodTemplateSpec, podSpec corev1.PodSpec, i int) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      fmt.Sprintf("capacity-buffer-%s-%d", cb.Name, i),
			Namespace: cb.Namespace,
			UID:       types.UID(fmt.Sprintf("%s-%d", cb.UID, i)),
			Labels:    spec.Labels,

			Annotations: map[string]string{
				autoscalingv1beta1.FakePodAnnotationKey:      autoscalingv1beta1.FakePodAnnotationValue,
				autoscalingv1beta1.BufferNameAnnotation:      cb.Name,
				autoscalingv1beta1.BufferNamespaceAnnotation: cb.Namespace,
			},
			CreationTimestamp: metav1.NewTime(time.Now()),
		},
		Spec: podSpec,
		Status: corev1.PodStatus{
			// Virtual pods must appear unschedulable so any code path that
			// re-checks IsProvisionable accepts them.
			Conditions: []corev1.PodCondition{{
				Type:   corev1.PodScheduled,
				Status: corev1.ConditionFalse,
				Reason: corev1.PodReasonUnschedulable,
			}},
		},
	}
}

// sanitizeVirtualPodSpec clears fields a virtual pod shouldn't inherit from its template, such as a nodeName. Volumes
// are kept so the scheduler accounts for their topology and attachment limits.
func sanitizeVirtualPodSpec(spec corev1.PodSpec) corev1.PodSpec {
	spec = *spec.DeepCopy()
	spec.NodeName = ""
	return spec
}
