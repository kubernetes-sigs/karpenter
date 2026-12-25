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

package volume

import (
	"context"
	"fmt"

	"github.com/awslabs/operatorpkg/serrors"
	"github.com/samber/lo"
	v1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1beta1 "sigs.k8s.io/karpenter/pkg/apis/autoscaling/v1beta1"
)

const (
	isDefaultStorageClassAnnotation     = "storageclass.kubernetes.io/is-default-class"
	betaIsDefaultStorageClassAnnotation = "storageclass.beta.kubernetes.io/is-default-class"
)

func GetPersistentVolumeClaim(ctx context.Context, kubeClient client.Client, pod *v1.Pod, volume v1.Volume) (*v1.PersistentVolumeClaim, error) {
	var pvcName string
	switch {
	case volume.PersistentVolumeClaim != nil:
		pvcName = volume.PersistentVolumeClaim.ClaimName
	case volume.Ephemeral != nil:
		// generated name per https://kubernetes.io/docs/concepts/storage/ephemeral-volumes/#persistentvolumeclaim-naming
		pvcName = fmt.Sprintf("%s-%s", pod.Name, volume.Name)
		if IsVirtualPodEphemeralVolume(pod, volume) {
			return virtualPodEphemeralPVC(pod, volume, pvcName), nil
		}
	default:
		return nil, nil
	}

	pvc := &v1.PersistentVolumeClaim{}
	if err := kubeClient.Get(ctx, types.NamespacedName{Namespace: pod.Namespace, Name: pvcName}, pvc); err != nil {
		return nil, serrors.Wrap(fmt.Errorf("getting persistent volume claim, %w", err), "PersistentVolumeClaim", klog.KRef("", pvcName))
	}
	return pvc, nil
}

// IsVirtualPodEphemeralVolume returns true if the volume is an ephemeral volume of a CapacityBuffer virtual pod, whose
// PVC is never created because virtual pods never reach the API server.
func IsVirtualPodEphemeralVolume(pod *v1.Pod, volume v1.Volume) bool {
	return volume.Ephemeral != nil && pod.Annotations[autoscalingv1beta1.FakePodAnnotationKey] == autoscalingv1beta1.FakePodAnnotationValue
}

// virtualPodEphemeralPVC builds the unbound PVC that the ephemeral volume controller would create for a virtual pod's
// ephemeral volume. The storage class is the template's, which DefaultEphemeralStorageClasses fills in when the buffer
// is resolved.
func virtualPodEphemeralPVC(pod *v1.Pod, volume v1.Volume, name string) *v1.PersistentVolumeClaim {
	template := volume.Ephemeral.VolumeClaimTemplate
	if template == nil {
		return nil
	}
	return &v1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:   pod.Namespace,
			Name:        name,
			Labels:      template.Labels,
			Annotations: template.Annotations,
		},
		Spec: template.Spec,
	}
}

// DefaultEphemeralStorageClasses sets the storage class of each ephemeral volume template in the spec that doesn't name
// one, as the DefaultStorageClass admission plugin does when the PVC is created. It leaves them unset if no StorageClass
// is marked as default.
func DefaultEphemeralStorageClasses(ctx context.Context, kubeClient client.Client, spec *v1.PodSpec) error {
	templates := lo.FilterMap(spec.Volumes, func(vol v1.Volume, _ int) (*v1.PersistentVolumeClaimTemplate, bool) {
		if vol.Ephemeral == nil || vol.Ephemeral.VolumeClaimTemplate == nil {
			return nil, false
		}
		return vol.Ephemeral.VolumeClaimTemplate, vol.Ephemeral.VolumeClaimTemplate.Spec.StorageClassName == nil
	})
	if len(templates) == 0 {
		return nil
	}
	storageClassName, err := defaultStorageClassName(ctx, kubeClient)
	if err != nil || storageClassName == "" {
		return err
	}
	for _, template := range templates {
		template.Spec.StorageClassName = &storageClassName
	}
	return nil
}

// defaultStorageClassName returns the StorageClass the DefaultStorageClass admission plugin assigns to a PVC that doesn't
// name one: the newest StorageClass marked as default, by name if they were created at the same time. Returns "" if no
// StorageClass is marked as default.
func defaultStorageClassName(ctx context.Context, kubeClient client.Client) (string, error) {
	storageClasses := &storagev1.StorageClassList{}
	if err := kubeClient.List(ctx, storageClasses); err != nil {
		return "", fmt.Errorf("listing storage classes, %w", err)
	}
	defaults := lo.Filter(storageClasses.Items, func(sc storagev1.StorageClass, _ int) bool {
		return sc.Annotations[isDefaultStorageClassAnnotation] == "true" || sc.Annotations[betaIsDefaultStorageClassAnnotation] == "true"
	})
	if len(defaults) == 0 {
		return "", nil
	}
	return lo.MaxBy(defaults, func(a, b storagev1.StorageClass) bool {
		if a.CreationTimestamp.Equal(&b.CreationTimestamp) {
			return a.Name < b.Name
		}
		return a.CreationTimestamp.After(b.CreationTimestamp.Time)
	}).Name, nil
}
