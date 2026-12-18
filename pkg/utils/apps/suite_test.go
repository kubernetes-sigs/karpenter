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

package apps_test

import (
	"context"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	autoscalingv1beta1 "sigs.k8s.io/karpenter/pkg/apis/autoscaling/v1beta1"
	"sigs.k8s.io/karpenter/pkg/utils/apps"
)

func TestApps(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Apps")
}

var _ = Describe("ResolveCapacityBuffer", func() {
	claimTemplate := func(name string, storageClassName *string) corev1.PersistentVolumeClaim {
		return corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{"claim": name}},
			Spec:       corev1.PersistentVolumeClaimSpec{StorageClassName: storageClassName},
		}
	}
	statefulSetBuffer := func(volumes []corev1.Volume, claims []corev1.PersistentVolumeClaim, objs ...client.Object) (*apps.BufferResolution, error) {
		sts := &appsv1.StatefulSet{
			ObjectMeta: metav1.ObjectMeta{Name: "db", Namespace: "default"},
			Spec: appsv1.StatefulSetSpec{
				Replicas:             new(int32(3)),
				Template:             corev1.PodTemplateSpec{Spec: corev1.PodSpec{Volumes: volumes}},
				VolumeClaimTemplates: claims,
			},
		}
		cb := &autoscalingv1beta1.CapacityBuffer{
			ObjectMeta: metav1.ObjectMeta{Name: "buffer", Namespace: "default"},
			Spec: autoscalingv1beta1.CapacityBufferSpec{ScalableRef: &autoscalingv1beta1.ScalableRef{
				APIGroup: "apps", Kind: autoscalingv1beta1.KindStatefulSet, Name: "db",
			}},
		}
		kubeClient := fake.NewClientBuilder().WithObjects(append(objs, sts)...).Build()
		return apps.ResolveCapacityBuffer(context.Background(), kubeClient, cb)
	}
	volumeNamed := func(spec corev1.PodSpec, name string) *corev1.Volume {
		for i := range spec.Volumes {
			if spec.Volumes[i].Name == name {
				return &spec.Volumes[i]
			}
		}
		return nil
	}

	It("should give a StatefulSet buffer an ephemeral volume for each volumeClaimTemplate", func() {
		config := corev1.Volume{Name: "config", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: "cfg"}}}}
		resolution, err := statefulSetBuffer([]corev1.Volume{config}, []corev1.PersistentVolumeClaim{claimTemplate("data", new("gp3"))})
		Expect(err).ToNot(HaveOccurred())

		spec := resolution.PodTemplateSpec.Spec
		Expect(spec.Volumes).To(HaveLen(2))
		Expect(volumeNamed(spec, "config")).To(Equal(&config))
		data := volumeNamed(spec, "data")
		Expect(data).ToNot(BeNil())
		Expect(data.Ephemeral).ToNot(BeNil())
		Expect(data.Ephemeral.VolumeClaimTemplate.Labels).To(HaveKeyWithValue("claim", "data"))
		Expect(data.Ephemeral.VolumeClaimTemplate.Spec.StorageClassName).To(Equal(new("gp3")))
		Expect(resolution.ScalableReplicas).To(Equal(int32(3)))
	})
	It("should replace a pod template volume with the same name as a volumeClaimTemplate", func() {
		scratch := corev1.Volume{Name: "data", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}
		resolution, err := statefulSetBuffer([]corev1.Volume{scratch}, []corev1.PersistentVolumeClaim{claimTemplate("data", new("gp3"))})
		Expect(err).ToNot(HaveOccurred())

		spec := resolution.PodTemplateSpec.Spec
		Expect(spec.Volumes).To(HaveLen(1))
		Expect(spec.Volumes[0].EmptyDir).To(BeNil())
		Expect(spec.Volumes[0].Ephemeral).ToNot(BeNil())
	})
	It("should give a volumeClaimTemplate without a storage class the default StorageClass", func() {
		defaultClass := &storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{
			Name:        "standard",
			Annotations: map[string]string{"storageclass.kubernetes.io/is-default-class": "true"},
		}}
		resolution, err := statefulSetBuffer(nil, []corev1.PersistentVolumeClaim{claimTemplate("data", nil)}, defaultClass)
		Expect(err).ToNot(HaveOccurred())

		data := volumeNamed(resolution.PodTemplateSpec.Spec, "data")
		Expect(data).ToNot(BeNil())
		Expect(data.Ephemeral.VolumeClaimTemplate.Spec.StorageClassName).To(Equal(new("standard")))
	})
	It("should leave a StatefulSet without volumeClaimTemplates unchanged", func() {
		config := corev1.Volume{Name: "config", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: "cfg"}}}}
		resolution, err := statefulSetBuffer([]corev1.Volume{config}, nil)
		Expect(err).ToNot(HaveOccurred())
		Expect(resolution.PodTemplateSpec.Spec.Volumes).To(Equal([]corev1.Volume{config}))
	})
})
