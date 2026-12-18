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

package volume_test

import (
	"context"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	autoscalingv1beta1 "sigs.k8s.io/karpenter/pkg/apis/autoscaling/v1beta1"
	"sigs.k8s.io/karpenter/pkg/utils/volume"
)

func TestVolume(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Volume")
}

func ephemeralVolume(name string, storageClassName *string) corev1.Volume {
	return corev1.Volume{Name: name, VolumeSource: corev1.VolumeSource{Ephemeral: &corev1.EphemeralVolumeSource{
		VolumeClaimTemplate: &corev1.PersistentVolumeClaimTemplate{
			ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "web"}},
			Spec:       corev1.PersistentVolumeClaimSpec{StorageClassName: storageClassName},
		},
	}}}
}

var _ = Describe("GetPersistentVolumeClaim", func() {
	virtualPod := func() *corev1.Pod {
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
			Name:        "capacity-buffer-web-1",
			Namespace:   "default",
			Annotations: map[string]string{autoscalingv1beta1.FakePodAnnotationKey: autoscalingv1beta1.FakePodAnnotationValue},
		}}
	}
	getPVC := func(pod *corev1.Pod, vol corev1.Volume) (*corev1.PersistentVolumeClaim, error) {
		return volume.GetPersistentVolumeClaim(context.Background(), fake.NewClientBuilder().Build(), pod, vol)
	}

	It("should build a virtual pod's ephemeral PVC from the volume's template", func() {
		pvc, err := getPVC(virtualPod(), ephemeralVolume("scratch", new("gp3")))
		Expect(err).ToNot(HaveOccurred())
		Expect(pvc.Namespace).To(Equal("default"))
		Expect(pvc.Name).To(Equal("capacity-buffer-web-1-scratch"))
		Expect(pvc.Labels).To(HaveKeyWithValue("app", "web"))
		Expect(pvc.Spec.StorageClassName).To(Equal(new("gp3")))
		Expect(pvc.Spec.VolumeName).To(BeEmpty())
	})
	It("should keep a virtual pod's ephemeral PVC without a storage class unset", func() {
		pvc, err := getPVC(virtualPod(), ephemeralVolume("scratch", nil))
		Expect(err).ToNot(HaveOccurred())
		Expect(pvc.Spec.StorageClassName).To(BeNil())
	})
	It("should look up a real pod's ephemeral PVC", func() {
		pod := virtualPod()
		pod.Annotations = nil
		_, err := getPVC(pod, ephemeralVolume("scratch", new("gp3")))
		Expect(errors.IsNotFound(err)).To(BeTrue())
	})
})

var _ = Describe("DefaultEphemeralStorageClasses", func() {
	storageClass := func(name string, created time.Time, annotations map[string]string) *storagev1.StorageClass {
		return &storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: name, CreationTimestamp: metav1.NewTime(created), Annotations: annotations}}
	}
	isDefault := map[string]string{"storageclass.kubernetes.io/is-default-class": "true"}
	betaIsDefault := map[string]string{"storageclass.beta.kubernetes.io/is-default-class": "true"}
	now := time.Now().Truncate(time.Second)
	var lists int

	defaultClasses := func(spec *corev1.PodSpec, objs ...client.Object) error {
		lists = 0
		kubeClient := fake.NewClientBuilder().WithObjects(objs...).WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				lists++
				return c.List(ctx, list, opts...)
			},
		}).Build()
		return volume.DefaultEphemeralStorageClasses(context.Background(), kubeClient, spec)
	}
	storageClassName := func(spec *corev1.PodSpec, i int) *string {
		return spec.Volumes[i].Ephemeral.VolumeClaimTemplate.Spec.StorageClassName
	}

	It("should use the newest default StorageClass", func() {
		spec := &corev1.PodSpec{Volumes: []corev1.Volume{ephemeralVolume("a", nil), ephemeralVolume("b", nil)}}
		Expect(defaultClasses(spec,
			storageClass("old-default", now.Add(-time.Hour), isDefault),
			storageClass("new-default", now, betaIsDefault),
			storageClass("newest-not-default", now.Add(time.Hour), nil),
		)).To(Succeed())
		Expect(storageClassName(spec, 0)).To(Equal(new("new-default")))
		Expect(storageClassName(spec, 1)).To(Equal(new("new-default")))
		Expect(lists).To(Equal(1))
	})
	It("should break ties between default StorageClasses by name", func() {
		spec := &corev1.PodSpec{Volumes: []corev1.Volume{ephemeralVolume("a", nil)}}
		Expect(defaultClasses(spec, storageClass("b-default", now, isDefault), storageClass("a-default", now, isDefault))).To(Succeed())
		Expect(storageClassName(spec, 0)).To(Equal(new("a-default")))
	})
	It("should leave the storage class unset when there is no default StorageClass", func() {
		spec := &corev1.PodSpec{Volumes: []corev1.Volume{ephemeralVolume("a", nil)}}
		Expect(defaultClasses(spec, storageClass("not-default", now, nil))).To(Succeed())
		Expect(storageClassName(spec, 0)).To(BeNil())
	})
	It("should keep named and explicitly empty storage classes without listing StorageClasses", func() {
		spec := &corev1.PodSpec{Volumes: []corev1.Volume{
			ephemeralVolume("named", new("gp3")),
			ephemeralVolume("empty", new("")),
			{Name: "data", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "pvc"}}},
		}}
		Expect(defaultClasses(spec, storageClass("default", now, isDefault))).To(Succeed())
		Expect(storageClassName(spec, 0)).To(Equal(new("gp3")))
		Expect(storageClassName(spec, 1)).To(Equal(new("")))
		Expect(lists).To(Equal(0))
	})
})
