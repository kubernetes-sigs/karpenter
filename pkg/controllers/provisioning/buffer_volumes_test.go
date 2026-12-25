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

package provisioning_test

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1beta1 "sigs.k8s.io/karpenter/pkg/apis/autoscaling/v1beta1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/cloudprovider/fake"
	"sigs.k8s.io/karpenter/pkg/controllers/dynamicresources/deviceallocation"
	"sigs.k8s.io/karpenter/pkg/controllers/provisioning"
	"sigs.k8s.io/karpenter/pkg/events"
	"sigs.k8s.io/karpenter/pkg/operator/options"
	"sigs.k8s.io/karpenter/pkg/scheduling"
	"sigs.k8s.io/karpenter/pkg/state/virtualpods"
	"sigs.k8s.io/karpenter/pkg/test"
	. "sigs.k8s.io/karpenter/pkg/test/expectations"
)

var _ = Describe("CapacityBuffer virtual pod volumes", func() {
	const csiProvider = "fake.csi.provider"
	var bufferProvisioner *provisioning.Provisioner

	BeforeEach(func() {
		ctx = options.ToContext(ctx, test.Options(test.OptionsFields{FeatureGates: test.FeatureGates{CapacityBuffer: new(true)}}))
		// A fresh virtual pod cache, so it loads the buffer each spec applies.
		bufferProvisioner = provisioning.NewProvisioner(env.Client, events.NewRecorder(&record.FakeRecorder{}), cloudProvider, cluster, env.Clock, deviceallocation.NewController(env.Client), virtualpods.NewVirtualPodCache(env.Client), nil)
		ExpectApplied(ctx, env.Client, test.NodePool())
	})
	AfterEach(func() {
		// ExpectCleanedUp doesn't remove CapacityBuffers or PodTemplates.
		Expect(env.Client.DeleteAllOf(ctx, &autoscalingv1beta1.CapacityBuffer{}, client.InNamespace("default"))).To(Succeed())
		Expect(env.Client.DeleteAllOf(ctx, &corev1.PodTemplate{}, client.InNamespace("default"))).To(Succeed())
	})

	applyBuffer := func(replicas int32, podOptions test.PodOptions) {
		GinkgoHelper()
		cb := test.ReadyBuffer("volume-buffer", replicas)
		// The API server assigns the UID and requires a transition time on each condition.
		cb.UID = ""
		cb.Status.Conditions[0].LastTransitionTime = metav1.Now()
		podTemplate := &corev1.PodTemplate{
			ObjectMeta: metav1.ObjectMeta{Name: cb.Spec.PodTemplateRef.Name, Namespace: cb.Namespace},
			Template:   corev1.PodTemplateSpec{Spec: test.Pod(podOptions).Spec},
		}
		ExpectApplied(ctx, env.Client, podTemplate, cb)
	}
	// applyStatefulSetBuffer applies a ready scalableRef buffer for a StatefulSet whose volumeClaimTemplate "data" has the
	// given spec, and whose pod template has the given volumes.
	applyStatefulSetBuffer := func(replicas int32, claim corev1.PersistentVolumeClaimSpec, templateVolumes ...corev1.Volume) {
		GinkgoHelper()
		sts := test.StatefulSet(test.StatefulSetOptions{ObjectMeta: metav1.ObjectMeta{Name: "db"}, Replicas: 10})
		sts.Spec.Template.Spec.Volumes = append(sts.Spec.Template.Spec.Volumes, templateVolumes...)
		claim.AccessModes = []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}
		claim.Resources = corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")}}
		sts.Spec.VolumeClaimTemplates = []corev1.PersistentVolumeClaim{{ObjectMeta: metav1.ObjectMeta{Name: "data"}, Spec: claim}}
		cb := test.ReadyScalableRefBuffer("db-buffer", replicas)
		cb.Spec.ScalableRef.Kind = autoscalingv1beta1.KindStatefulSet
		cb.Spec.ScalableRef.Name = sts.Name
		cb.UID = ""
		cb.Status.Conditions[0].LastTransitionTime = metav1.Now()
		ExpectApplied(ctx, env.Client, sts, cb)
	}
	expectOneNodeClaimInZone := func(zone string) {
		GinkgoHelper()
		nodeClaims := ExpectNodeClaims(ctx, env.Client)
		Expect(nodeClaims).To(HaveLen(1))
		Expect(nodeClaims[0].Labels).To(HaveKeyWithValue(corev1.LabelTopologyZone, zone))
	}

	It("should place virtual pods in the zones their ephemeral volume's StorageClass allows", func() {
		storageClass := test.StorageClass(test.StorageClassOptions{
			Zones:             []string{"test-zone-2"},
			VolumeBindingMode: new(storagev1.VolumeBindingWaitForFirstConsumer),
		})
		ExpectApplied(ctx, env.Client, storageClass)
		applyBuffer(2, test.PodOptions{EphemeralVolumeTemplates: []test.EphemeralVolumeTemplateOptions{{StorageClassName: new(storageClass.Name)}}})

		ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, bufferProvisioner)

		expectOneNodeClaimInZone("test-zone-2")
	})
	It("should use the default StorageClass for an ephemeral volume that doesn't name one", func() {
		storageClass := test.StorageClass(test.StorageClassOptions{
			ObjectMeta:        metav1.ObjectMeta{Annotations: map[string]string{"storageclass.kubernetes.io/is-default-class": "true"}},
			Zones:             []string{"test-zone-3"},
			VolumeBindingMode: new(storagev1.VolumeBindingWaitForFirstConsumer),
		})
		ExpectApplied(ctx, env.Client, storageClass)
		applyBuffer(2, test.PodOptions{EphemeralVolumeTemplates: []test.EphemeralVolumeTemplateOptions{{}}})

		ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, bufferProvisioner)

		expectOneNodeClaimInZone("test-zone-3")
	})
	It("should use the newest default StorageClass when more than one is marked as default", func() {
		isDefault := map[string]string{"storageclass.kubernetes.io/is-default-class": "true"}
		older := test.StorageClass(test.StorageClassOptions{
			ObjectMeta:        metav1.ObjectMeta{Annotations: isDefault},
			Zones:             []string{"test-zone-1"},
			VolumeBindingMode: new(storagev1.VolumeBindingWaitForFirstConsumer),
		})
		ExpectApplied(ctx, env.Client, older)
		// Creation timestamps have second precision, so wait for the next second.
		older = ExpectExists(ctx, env.Client, older)
		time.Sleep(time.Until(older.CreationTimestamp.Add(time.Second)))
		// Kubernetes still honors the beta annotation.
		ExpectApplied(ctx, env.Client, test.StorageClass(test.StorageClassOptions{
			ObjectMeta:        metav1.ObjectMeta{Annotations: map[string]string{"storageclass.beta.kubernetes.io/is-default-class": "true"}},
			Zones:             []string{"test-zone-3"},
			VolumeBindingMode: new(storagev1.VolumeBindingWaitForFirstConsumer),
		}))
		applyBuffer(2, test.PodOptions{EphemeralVolumeTemplates: []test.EphemeralVolumeTemplateOptions{{}}})

		ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, bufferProvisioner)

		expectOneNodeClaimInZone("test-zone-3")
	})
	It("should count each virtual pod's ephemeral volume against instance type attachment limits", func() {
		cloudProvider.InstanceTypes = []*cloudprovider.InstanceType{
			fake.NewInstanceType("limited-instance-type",
				fake.WithResources(map[corev1.ResourceName]resource.Quantity{
					corev1.ResourceCPU:  resource.MustParse("16"),
					corev1.ResourcePods: resource.MustParse("110"),
				}),
				fake.WithVolumeAttachmentLimits(map[string]int{csiProvider: 2}),
			),
		}
		storageClass := test.StorageClass(test.StorageClassOptions{
			Provisioner:       new(csiProvider),
			VolumeBindingMode: new(storagev1.VolumeBindingWaitForFirstConsumer),
		})
		ExpectApplied(ctx, env.Client, storageClass)
		applyBuffer(5, test.PodOptions{EphemeralVolumeTemplates: []test.EphemeralVolumeTemplateOptions{{StorageClassName: new(storageClass.Name)}}})

		ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, bufferProvisioner)

		// Each node attaches at most 2 volumes, so 5 replicas need 3 nodes.
		Expect(ExpectNodeClaims(ctx, env.Client)).To(HaveLen(3))
	})
	It("should place virtual pods in the zone of a shared PVC's bound volume", func() {
		storageClass := test.StorageClass(test.StorageClassOptions{VolumeBindingMode: new(storagev1.VolumeBindingWaitForFirstConsumer)})
		pv := test.PersistentVolume(test.PersistentVolumeOptions{Zones: []string{"test-zone-2"}, StorageClassName: storageClass.Name})
		pvc := test.PersistentVolumeClaim(test.PersistentVolumeClaimOptions{StorageClassName: new(storageClass.Name), VolumeName: pv.Name})
		ExpectApplied(ctx, env.Client, storageClass, pv, pvc)
		applyBuffer(2, test.PodOptions{PersistentVolumeClaims: []string{pvc.Name}})

		ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, bufferProvisioner)

		expectOneNodeClaimInZone("test-zone-2")
	})
	It("should place a StatefulSet buffer's virtual pods in the zones its volumeClaimTemplate's StorageClass allows", func() {
		storageClass := test.StorageClass(test.StorageClassOptions{
			Zones:             []string{"test-zone-2"},
			VolumeBindingMode: new(storagev1.VolumeBindingWaitForFirstConsumer),
		})
		ExpectApplied(ctx, env.Client, storageClass)
		applyStatefulSetBuffer(2, corev1.PersistentVolumeClaimSpec{StorageClassName: new(storageClass.Name)})

		ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, bufferProvisioner)

		expectOneNodeClaimInZone("test-zone-2")
	})
	It("should count each StatefulSet buffer replica's volumeClaimTemplate against instance type attachment limits", func() {
		cloudProvider.InstanceTypes = []*cloudprovider.InstanceType{
			fake.NewInstanceType("limited-instance-type",
				fake.WithResources(map[corev1.ResourceName]resource.Quantity{
					corev1.ResourceCPU:  resource.MustParse("16"),
					corev1.ResourcePods: resource.MustParse("110"),
				}),
				fake.WithVolumeAttachmentLimits(map[string]int{csiProvider: 2}),
			),
		}
		storageClass := test.StorageClass(test.StorageClassOptions{
			Provisioner:       new(csiProvider),
			VolumeBindingMode: new(storagev1.VolumeBindingWaitForFirstConsumer),
		})
		ExpectApplied(ctx, env.Client, storageClass)
		applyStatefulSetBuffer(5, corev1.PersistentVolumeClaimSpec{StorageClassName: new(storageClass.Name)})

		ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, bufferProvisioner)

		// Each node attaches at most 2 volumes, so 5 replicas need 3 nodes.
		Expect(ExpectNodeClaims(ctx, env.Client)).To(HaveLen(3))
	})
	It("should use a StatefulSet's volumeClaimTemplate in place of a pod template volume with the same name", func() {
		storageClass := test.StorageClass(test.StorageClassOptions{
			Zones:             []string{"test-zone-2"},
			VolumeBindingMode: new(storagev1.VolumeBindingWaitForFirstConsumer),
		})
		ExpectApplied(ctx, env.Client, storageClass)
		applyStatefulSetBuffer(2, corev1.PersistentVolumeClaimSpec{StorageClassName: new(storageClass.Name)},
			corev1.Volume{Name: "data", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}})

		ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, bufferProvisioner)

		expectOneNodeClaimInZone("test-zone-2")
	})
	It("should place a StatefulSet buffer's virtual pods in the zone of the PersistentVolume its volumeClaimTemplate names", func() {
		pv := test.PersistentVolume(test.PersistentVolumeOptions{Zones: []string{"test-zone-2"}})
		ExpectApplied(ctx, env.Client, pv)
		applyStatefulSetBuffer(2, corev1.PersistentVolumeClaimSpec{StorageClassName: new(""), VolumeName: pv.Name})

		ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, bufferProvisioner)

		expectOneNodeClaimInZone("test-zone-2")
	})
	It("should not restrict the zones of a StatefulSet buffer whose volumeClaimTemplate binds statically", func() {
		// The PV a statically bound PVC gets is unknown until the real PVC is created.
		applyStatefulSetBuffer(2, corev1.PersistentVolumeClaimSpec{StorageClassName: new("")})

		ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, bufferProvisioner)

		nodeClaims := ExpectNodeClaims(ctx, env.Client)
		Expect(nodeClaims).To(HaveLen(1))
		requirements := scheduling.NewNodeSelectorRequirementsWithMinValues(nodeClaims[0].Spec.Requirements...)
		Expect(requirements.Get(corev1.LabelTopologyZone).Len()).To(BeNumerically(">", 1))
	})

	// Each entry applies pods whose volumes can't be resolved. Buffers are applied as ready, as if a volume's StorageClass
	// or PVC was deleted after the CapacityBuffer controller resolved them. Healthy pods in the same scheduling loop must
	// still schedule. The buffer's virtual pods are still placed, without their volume constraints, until the controller
	// marks the buffer not ready: Provisioner.NewScheduler leaves pods whose volume topology lookup fails out of the
	// topology it builds, but Schedule still passes them to Solve.
	DescribeTable("should schedule the other pods in the loop when a pod's volumes can't be resolved",
		func(applyFailingPods func() []*corev1.Pod) {
			storageClass := test.StorageClass(test.StorageClassOptions{VolumeBindingMode: new(storagev1.VolumeBindingWaitForFirstConsumer)})
			pvc := test.PersistentVolumeClaim(test.PersistentVolumeClaimOptions{StorageClassName: new(storageClass.Name)})
			ExpectApplied(ctx, env.Client, storageClass, pvc)
			failingPods := applyFailingPods()
			withVolume := test.UnschedulablePod(test.PodOptions{PersistentVolumeClaims: []string{pvc.Name}})
			plain := test.UnschedulablePod()

			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, bufferProvisioner, withVolume, plain)

			ExpectScheduled(ctx, env.Client, withVolume)
			ExpectScheduled(ctx, env.Client, plain)
			for _, pod := range failingPods {
				ExpectNotScheduled(ctx, env.Client, pod)
			}
		},
		Entry("a buffer whose ephemeral volume's StorageClass doesn't exist", func() []*corev1.Pod {
			applyBuffer(2, test.PodOptions{EphemeralVolumeTemplates: []test.EphemeralVolumeTemplateOptions{{StorageClassName: new("missing-class")}}})
			return nil
		}),
		Entry("a buffer whose PVC doesn't exist", func() []*corev1.Pod {
			applyBuffer(2, test.PodOptions{PersistentVolumeClaims: []string{"missing-pvc"}})
			return nil
		}),
		Entry("a pod whose PVC doesn't exist", func() []*corev1.Pod {
			pod := test.UnschedulablePod(test.PodOptions{PersistentVolumeClaims: []string{"missing-pvc"}})
			ExpectApplied(ctx, env.Client, pod)
			return []*corev1.Pod{pod}
		}),
	)
})
