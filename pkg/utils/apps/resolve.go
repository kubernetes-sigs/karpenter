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

package apps

import (
	"context"
	"fmt"

	"github.com/samber/lo"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1beta1 "sigs.k8s.io/karpenter/pkg/apis/autoscaling/v1beta1"
	volumeutil "sigs.k8s.io/karpenter/pkg/utils/volume"
)

// PodTemplateResult holds the resolved data from a PodTemplate lookup.
type PodTemplateResult struct {
	PodTemplateSpec corev1.PodTemplateSpec
	Name            string
	Generation      int64
}

// ResolvePodTemplateRef fetches a PodTemplate by name and namespace.
func ResolvePodTemplateRef(ctx context.Context, c client.Client, name, namespace string) (*PodTemplateResult, error) {
	pt := &corev1.PodTemplate{}
	if err := c.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, pt); err != nil {
		return nil, err
	}
	return &PodTemplateResult{
		PodTemplateSpec: pt.Template,
		Name:            pt.Name,
		Generation:      pt.Generation,
	}, nil
}

// ScalableRefResult holds the resolved data from a scalableRef lookup.
type ScalableRefResult struct {
	PodTemplateSpec  corev1.PodTemplateSpec
	ScalableReplicas int32
}

// BufferResolution holds the pod spec and ref-specific metadata resolved from a
// CapacityBuffer's spec. UsesPodTemplate distinguishes which fields are set:
// PodTemplateName/PodTemplateGeneration for podTemplateRef, ScalableReplicas for
// scalableRef.
type BufferResolution struct {
	PodTemplateSpec       corev1.PodTemplateSpec
	UsesPodTemplate       bool
	PodTemplateName       string
	PodTemplateGeneration int64
	ScalableReplicas      int32
}

// ResolveCapacityBuffer resolves a CapacityBuffer's pod spec from whichever ref
// its spec declares (podTemplateRef or scalableRef). It centralizes the dispatch
// shared by the buffer controller (which also reads the returned metadata to
// update status) and the virtual pod cache (which only needs the pod spec).
// Ephemeral volumes without a storage class get the default StorageClass, as
// they would when a real pod's PVC is created.
func ResolveCapacityBuffer(ctx context.Context, c client.Client, cb *autoscalingv1beta1.CapacityBuffer) (*BufferResolution, error) {
	var resolution *BufferResolution
	switch {
	case cb.Spec.PodTemplateRef != nil:
		result, err := ResolvePodTemplateRef(ctx, c, cb.Spec.PodTemplateRef.Name, cb.Namespace)
		if err != nil {
			return nil, err
		}
		resolution = &BufferResolution{
			PodTemplateSpec:       result.PodTemplateSpec,
			UsesPodTemplate:       true,
			PodTemplateName:       result.Name,
			PodTemplateGeneration: result.Generation,
		}
	case cb.Spec.ScalableRef != nil:
		result, err := ResolveScalableRef(ctx, c, cb.Spec.ScalableRef, cb.Namespace)
		if err != nil {
			return nil, err
		}
		resolution = &BufferResolution{
			PodTemplateSpec:  result.PodTemplateSpec,
			ScalableReplicas: result.ScalableReplicas,
		}
	default:
		return nil, fmt.Errorf("buffer %q has neither podTemplateRef nor scalableRef in spec", cb.Name)
	}
	if err := volumeutil.DefaultEphemeralStorageClasses(ctx, c, &resolution.PodTemplateSpec.Spec); err != nil {
		return nil, err
	}
	return resolution, nil
}

// ResolveScalableRef fetches the workload referenced by a ScalableRef and returns
// its pod spec and replica count. A StatefulSet's pod spec includes the volumes
// its volumeClaimTemplates give each replica.
func ResolveScalableRef(ctx context.Context, c client.Client, ref *autoscalingv1beta1.ScalableRef, namespace string) (*ScalableRefResult, error) {
	group := ref.APIGroup
	if group == "" {
		group = "apps"
	}
	if group != "apps" {
		return nil, fmt.Errorf("unsupported scalableRef API group %q", ref.APIGroup)
	}
	key := types.NamespacedName{Name: ref.Name, Namespace: namespace}

	switch ref.Kind {
	case autoscalingv1beta1.KindDeployment:
		obj := &appsv1.Deployment{}
		if err := c.Get(ctx, key, obj); err != nil {
			return nil, err
		}
		return &ScalableRefResult{PodTemplateSpec: obj.Spec.Template, ScalableReplicas: lo.FromPtrOr(obj.Spec.Replicas, 1)}, nil
	case autoscalingv1beta1.KindStatefulSet:
		obj := &appsv1.StatefulSet{}
		if err := c.Get(ctx, key, obj); err != nil {
			return nil, err
		}
		return &ScalableRefResult{PodTemplateSpec: withVolumeClaimTemplates(obj.Spec.Template, obj.Spec.VolumeClaimTemplates), ScalableReplicas: lo.FromPtrOr(obj.Spec.Replicas, 1)}, nil
	case autoscalingv1beta1.KindReplicaSet:
		obj := &appsv1.ReplicaSet{}
		if err := c.Get(ctx, key, obj); err != nil {
			return nil, err
		}
		return &ScalableRefResult{PodTemplateSpec: obj.Spec.Template, ScalableReplicas: lo.FromPtrOr(obj.Spec.Replicas, 1)}, nil
	default:
		return nil, fmt.Errorf("unsupported kind %q", ref.Kind)
	}
}

// withVolumeClaimTemplates adds a volume to the pod template for each of a StatefulSet's volumeClaimTemplates, as the
// StatefulSet controller does for each of its pods, replacing a pod template volume of the same name. Each replica gets
// its own PVC, so each template becomes an ephemeral volume.
func withVolumeClaimTemplates(template corev1.PodTemplateSpec, claims []corev1.PersistentVolumeClaim) corev1.PodTemplateSpec {
	if len(claims) == 0 {
		return template
	}
	volumes := lo.Reject(template.Spec.Volumes, func(vol corev1.Volume, _ int) bool {
		return lo.ContainsBy(claims, func(claim corev1.PersistentVolumeClaim) bool { return claim.Name == vol.Name })
	})
	for _, claim := range claims {
		volumes = append(volumes, corev1.Volume{Name: claim.Name, VolumeSource: corev1.VolumeSource{Ephemeral: &corev1.EphemeralVolumeSource{
			VolumeClaimTemplate: &corev1.PersistentVolumeClaimTemplate{
				ObjectMeta: metav1.ObjectMeta{Labels: claim.Labels, Annotations: claim.Annotations},
				Spec:       claim.Spec,
			},
		}}})
	}
	template.Spec.Volumes = volumes
	return template
}
