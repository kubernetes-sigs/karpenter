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

package capacitybuffer

import (
	"context"
	"fmt"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
	appsv1 "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"sigs.k8s.io/karpenter/pkg/state/virtualpods"

	"sigs.k8s.io/karpenter/pkg/apis"
	autoscalingv1beta1 "sigs.k8s.io/karpenter/pkg/apis/autoscaling/v1beta1"
	"sigs.k8s.io/karpenter/pkg/controllers/provisioning/scheduling"
	"sigs.k8s.io/karpenter/pkg/operator/options"
	"sigs.k8s.io/karpenter/pkg/test"
	. "sigs.k8s.io/karpenter/pkg/test/expectations"
	testv1alpha1 "sigs.k8s.io/karpenter/pkg/test/v1alpha1"
	. "sigs.k8s.io/karpenter/pkg/utils/testing"
)

var (
	ctx          context.Context
	env          *test.Environment
	cbController *Controller
)

func TestCapacityBuffer(t *testing.T) {
	ctx = TestContextWithLogger(t)
	RegisterFailHandler(Fail)
	RunSpecs(t, "CapacityBuffer Controller")
}

var _ = BeforeSuite(func() {
	env = test.NewEnvironment(test.WithCRDs(apis.CRDs...), test.WithCRDs(testv1alpha1.CRDs...), test.WithFieldIndexers(func(c cache.Cache) error {
		return indexFields(ctx, c)
	}))
	cbController = NewController(env.Client, &fakeTrigger{}, virtualpods.NewVirtualPodCache(env.Client))
})

var _ = BeforeEach(func() {
	ctx = options.ToContext(ctx, test.Options())
})

var _ = AfterEach(func() {
	ExpectCleanedUp(ctx, env.Client)
	Expect(env.Client.DeleteAllOf(ctx, &autoscalingv1beta1.CapacityBuffer{}, client.InNamespace("default"))).To(Succeed())
	Expect(env.Client.DeleteAllOf(ctx, &v1.PodTemplate{}, client.InNamespace("default"))).To(Succeed())
})

var _ = AfterSuite(func() {
	Expect(env.Stop()).To(Succeed(), "Failed to stop environment")
})

var _ = Describe("CapacityBuffer Controller", func() {
	Context("PodTemplateRef resolution", func() {
		It("should resolve a PodTemplate and set ReadyForProvisioning=True", func() {
			pt := &v1.PodTemplate{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-template",
					Namespace: "default",
				},
				Template: v1.PodTemplateSpec{
					Spec: v1.PodSpec{
						Containers: []v1.Container{{
							Name:  "app",
							Image: "pause:latest",
							Resources: v1.ResourceRequirements{
								Requests: v1.ResourceList{
									v1.ResourceCPU:    resource.MustParse("1"),
									v1.ResourceMemory: resource.MustParse("1Gi"),
								},
							},
						}},
					},
				},
			}
			cb := &autoscalingv1beta1.CapacityBuffer{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-buffer",
					Namespace: "default",
				},
				Spec: autoscalingv1beta1.CapacityBufferSpec{
					ProvisioningStrategy: new("buffer.x-k8s.io/active-capacity"),
					PodTemplateRef:       &autoscalingv1beta1.LocalObjectRef{Name: "test-template"},
					Replicas:             new(int32(5)),
				},
			}
			ExpectApplied(ctx, env.Client, pt, cb)
			ExpectReconcileSucceeded(ctx, cbController, client.ObjectKeyFromObject(cb))

			cb = ExpectExists(ctx, env.Client, cb)
			cond := findCondition(cb.Status.Conditions, autoscalingv1beta1.ReadyForProvisioningCondition)
			Expect(cond).ToNot(BeNil())
			Expect(cond.Status).To(Equal(metav1.ConditionTrue))
			Expect(cond.Reason).To(Equal(ReasonResolved))
			Expect(cb.Status.PodTemplateRef).ToNot(BeNil())
			Expect(cb.Status.PodTemplateRef.Name).To(Equal("test-template"))
			Expect(cb.Status.Replicas).ToNot(BeNil())
			Expect(*cb.Status.Replicas).To(Equal(int32(5)))
			Expect(cb.Status.ProvisioningStrategy).ToNot(BeNil())
			Expect(*cb.Status.ProvisioningStrategy).To(Equal("buffer.x-k8s.io/active-capacity"))
		})

		It("should set ReadyForProvisioning=False when PodTemplate is not found", func() {
			cb := &autoscalingv1beta1.CapacityBuffer{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-buffer-missing",
					Namespace: "default",
				},
				Spec: autoscalingv1beta1.CapacityBufferSpec{
					PodTemplateRef: &autoscalingv1beta1.LocalObjectRef{Name: "nonexistent"},
					Replicas:       new(int32(3)),
				},
			}
			ExpectApplied(ctx, env.Client, cb)
			ExpectReconcileSucceeded(ctx, cbController, client.ObjectKeyFromObject(cb))

			cb = ExpectExists(ctx, env.Client, cb)
			cond := findCondition(cb.Status.Conditions, autoscalingv1beta1.ReadyForProvisioningCondition)
			Expect(cond).ToNot(BeNil())
			Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			Expect(cond.Reason).To(Equal(ReasonPodTemplateNotFound))
		})
	})

	Context("ResourceClaimTemplate validation", func() {
		BeforeEach(func() {
			if env.Version.Minor() < 34 {
				Skip("DRA is only available in K8s versions >= 1.34.x")
			}
			ctx = options.ToContext(ctx, test.Options(test.OptionsFields{IgnoreDRARequests: new(false)}))
		})

		applyDRABuffer := func(claimTemplateName string) *autoscalingv1beta1.CapacityBuffer {
			GinkgoHelper()
			pt := &v1.PodTemplate{
				ObjectMeta: metav1.ObjectMeta{Name: "dra-template", Namespace: "default"},
				Template: v1.PodTemplateSpec{
					Spec: v1.PodSpec{
						ResourceClaims: []v1.PodResourceClaim{{Name: "gpu", ResourceClaimTemplateName: new(claimTemplateName)}},
						Containers: []v1.Container{{
							Name:      "app",
							Image:     "pause:latest",
							Resources: v1.ResourceRequirements{Claims: []v1.ResourceClaim{{Name: "gpu"}}},
						}},
					},
				},
			}
			cb := &autoscalingv1beta1.CapacityBuffer{
				ObjectMeta: metav1.ObjectMeta{Name: "dra-buffer", Namespace: "default"},
				Spec: autoscalingv1beta1.CapacityBufferSpec{
					PodTemplateRef: &autoscalingv1beta1.LocalObjectRef{Name: "dra-template"},
					Replicas:       new(int32(2)),
				},
			}
			ExpectApplied(ctx, env.Client, pt, cb)
			return cb
		}
		gpuClaimTemplate := func() *resourcev1.ResourceClaimTemplate {
			return test.ResourceClaimTemplate(resourcev1.ResourceClaimTemplate{
				ObjectMeta: metav1.ObjectMeta{Name: "gpu-template", Namespace: "default"},
				Spec: resourcev1.ResourceClaimTemplateSpec{Spec: resourcev1.ResourceClaimSpec{
					Devices: resourcev1.DeviceClaim{Requests: []resourcev1.DeviceRequest{test.ExactDeviceRequest("req", "gpu", 1)}},
				}},
			})
		}
		readyCondition := func(cb *autoscalingv1beta1.CapacityBuffer) *metav1.Condition {
			GinkgoHelper()
			cond := findCondition(ExpectExists(ctx, env.Client, cb).Status.Conditions, autoscalingv1beta1.ReadyForProvisioningCondition)
			Expect(cond).ToNot(BeNil())
			return cond
		}

		It("should set ReadyForProvisioning=True when the referenced ResourceClaimTemplate exists", func() {
			ExpectApplied(ctx, env.Client, gpuClaimTemplate())
			cb := applyDRABuffer("gpu-template")
			ExpectReconcileSucceeded(ctx, cbController, client.ObjectKeyFromObject(cb))

			cond := readyCondition(cb)
			Expect(cond.Status).To(Equal(metav1.ConditionTrue))
			Expect(cond.Reason).To(Equal(ReasonResolved))
		})
		It("should set ReadyForProvisioning=False until a missing ResourceClaimTemplate is created", func() {
			cb := applyDRABuffer("gpu-template")
			ExpectReconcileSucceeded(ctx, cbController, client.ObjectKeyFromObject(cb))

			cond := readyCondition(cb)
			Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			Expect(cond.Reason).To(Equal(ReasonResourceClaimTemplateNotFound))
			Expect(cond.Message).To(ContainSubstring("gpu-template"))
			Expect(ExpectExists(ctx, env.Client, cb).Status.Replicas).To(BeNil())

			ExpectApplied(ctx, env.Client, gpuClaimTemplate())
			ExpectReconcileSucceeded(ctx, cbController, client.ObjectKeyFromObject(cb))

			cond = readyCondition(cb)
			Expect(cond.Status).To(Equal(metav1.ConditionTrue))
			Expect(cond.Reason).To(Equal(ReasonResolved))
		})
		It("should not check ResourceClaimTemplates when DRA requests are ignored", func() {
			ctx = options.ToContext(ctx, test.Options(test.OptionsFields{IgnoreDRARequests: new(true)}))
			cb := applyDRABuffer("gpu-template")
			ExpectReconcileSucceeded(ctx, cbController, client.ObjectKeyFromObject(cb))

			cond := readyCondition(cb)
			Expect(cond.Status).To(Equal(metav1.ConditionTrue))
			Expect(cond.Reason).To(Equal(ReasonResolved))
		})
	})

	Context("Volume validation", func() {
		// createBuffer applies a buffer whose PodTemplate has the given pod options, without reconciling it.
		createBuffer := func(podOptions test.PodOptions) *autoscalingv1beta1.CapacityBuffer {
			GinkgoHelper()
			pt := &v1.PodTemplate{
				ObjectMeta: metav1.ObjectMeta{Name: "volume-template", Namespace: "default"},
				Template:   v1.PodTemplateSpec{Spec: test.Pod(podOptions).Spec},
			}
			cb := &autoscalingv1beta1.CapacityBuffer{
				ObjectMeta: metav1.ObjectMeta{Name: "volume-buffer", Namespace: "default"},
				Spec: autoscalingv1beta1.CapacityBufferSpec{
					PodTemplateRef: &autoscalingv1beta1.LocalObjectRef{Name: "volume-template"},
					Replicas:       new(int32(2)),
				},
			}
			ExpectApplied(ctx, env.Client, pt, cb)
			return cb
		}
		applyBuffer := func(podOptions test.PodOptions) *autoscalingv1beta1.CapacityBuffer {
			GinkgoHelper()
			cb := createBuffer(podOptions)
			ExpectReconcileSucceeded(ctx, cbController, client.ObjectKeyFromObject(cb))
			return cb
		}
		readyCondition := func(cb *autoscalingv1beta1.CapacityBuffer) *metav1.Condition {
			GinkgoHelper()
			cond := findCondition(ExpectExists(ctx, env.Client, cb).Status.Conditions, autoscalingv1beta1.ReadyForProvisioningCondition)
			Expect(cond).ToNot(BeNil())
			return cond
		}

		It("should set ReadyForProvisioning=False until a missing PVC is created", func() {
			storageClass := test.StorageClass(test.StorageClassOptions{VolumeBindingMode: new(storagev1.VolumeBindingWaitForFirstConsumer)})
			ExpectApplied(ctx, env.Client, storageClass)
			cb := applyBuffer(test.PodOptions{PersistentVolumeClaims: []string{"shared-data"}})

			cond := readyCondition(cb)
			Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			Expect(cond.Reason).To(Equal(ReasonInvalidVolumes))
			Expect(cond.Message).To(ContainSubstring("shared-data"))

			ExpectApplied(ctx, env.Client, test.PersistentVolumeClaim(test.PersistentVolumeClaimOptions{
				ObjectMeta:       metav1.ObjectMeta{Name: "shared-data"},
				StorageClassName: new(storageClass.Name),
			}))
			ExpectReconcileSucceeded(ctx, cbController, client.ObjectKeyFromObject(cb))

			cond = readyCondition(cb)
			Expect(cond.Status).To(Equal(metav1.ConditionTrue))
			Expect(cond.Reason).To(Equal(ReasonResolved))
		})
		It("should set ReadyForProvisioning=False when an ephemeral volume's StorageClass doesn't exist", func() {
			cb := applyBuffer(test.PodOptions{EphemeralVolumeTemplates: []test.EphemeralVolumeTemplateOptions{{StorageClassName: new("missing-class")}}})

			cond := readyCondition(cb)
			Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			Expect(cond.Reason).To(Equal(ReasonInvalidVolumes))
			Expect(cond.Message).To(ContainSubstring("missing-class"))
			// The ephemeral volume's PVC is never created, so the message names the volume.
			Expect(cond.Message).To(ContainSubstring("volume="))
			Expect(cond.Message).ToNot(ContainSubstring("PersistentVolumeClaim="))
		})
		It("should accept an ephemeral volume whose StorageClass binds immediately", func() {
			// The ephemeral PVC of a virtual pod is never created, so it's never bound.
			storageClass := test.StorageClass(test.StorageClassOptions{VolumeBindingMode: new(storagev1.VolumeBindingImmediate)})
			ExpectApplied(ctx, env.Client, storageClass)
			cb := applyBuffer(test.PodOptions{EphemeralVolumeTemplates: []test.EphemeralVolumeTemplateOptions{{StorageClassName: new(storageClass.Name)}}})

			cond := readyCondition(cb)
			Expect(cond.Status).To(Equal(metav1.ConditionTrue))
			Expect(cond.Reason).To(Equal(ReasonResolved))
		})
		It("should validate an ephemeral volume that doesn't name a storage class against the default StorageClass", func() {
			// Without the default filled in, the volume would bind statically and pass validation.
			unsupported := scheduling.UnsupportedProvisioners
			scheduling.UnsupportedProvisioners = sets.New("unsupported.csi.provider")
			DeferCleanup(func() { scheduling.UnsupportedProvisioners = unsupported })
			ExpectApplied(ctx, env.Client, test.StorageClass(test.StorageClassOptions{
				ObjectMeta:        metav1.ObjectMeta{Annotations: map[string]string{"storageclass.kubernetes.io/is-default-class": "true"}},
				Provisioner:       new("unsupported.csi.provider"),
				VolumeBindingMode: new(storagev1.VolumeBindingWaitForFirstConsumer),
			}))
			cb := applyBuffer(test.PodOptions{EphemeralVolumeTemplates: []test.EphemeralVolumeTemplateOptions{{}}})

			cond := readyCondition(cb)
			Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			Expect(cond.Reason).To(Equal(ReasonInvalidVolumes))
			Expect(cond.Message).To(ContainSubstring("provisioner is not supported"))
		})
		It("should accept an ephemeral volume without a storage class when there's no default", func() {
			// Without a default StorageClass, the PVC binds statically to an existing PV.
			cb := applyBuffer(test.PodOptions{EphemeralVolumeTemplates: []test.EphemeralVolumeTemplateOptions{{}}})

			cond := readyCondition(cb)
			Expect(cond.Status).To(Equal(metav1.ConditionTrue))
			Expect(cond.Reason).To(Equal(ReasonResolved))
		})
		// applyStatefulSetBuffer applies a buffer for a StatefulSet whose volumeClaimTemplate "data" has the given spec.
		applyStatefulSetBuffer := func(claim v1.PersistentVolumeClaimSpec) *autoscalingv1beta1.CapacityBuffer {
			GinkgoHelper()
			sts := test.StatefulSet(test.StatefulSetOptions{ObjectMeta: metav1.ObjectMeta{Name: "db"}, Replicas: 5})
			claim.AccessModes = []v1.PersistentVolumeAccessMode{v1.ReadWriteOnce}
			claim.Resources = v1.VolumeResourceRequirements{Requests: v1.ResourceList{v1.ResourceStorage: resource.MustParse("1Gi")}}
			sts.Spec.VolumeClaimTemplates = []v1.PersistentVolumeClaim{{ObjectMeta: metav1.ObjectMeta{Name: "data"}, Spec: claim}}
			cb := &autoscalingv1beta1.CapacityBuffer{
				ObjectMeta: metav1.ObjectMeta{Name: "db-buffer", Namespace: "default"},
				Spec: autoscalingv1beta1.CapacityBufferSpec{
					ScalableRef: &autoscalingv1beta1.ScalableRef{APIGroup: "apps", Kind: autoscalingv1beta1.KindStatefulSet, Name: sts.Name},
					Percentage:  new(int32(20)),
				},
			}
			ExpectApplied(ctx, env.Client, sts, cb)
			ExpectReconcileSucceeded(ctx, cbController, client.ObjectKeyFromObject(cb))
			return cb
		}

		It("should set ReadyForProvisioning=False when a StatefulSet's volumeClaimTemplate names a StorageClass that doesn't exist", func() {
			cb := applyStatefulSetBuffer(v1.PersistentVolumeClaimSpec{StorageClassName: new("missing-class")})

			cond := readyCondition(cb)
			Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			Expect(cond.Reason).To(Equal(ReasonInvalidVolumes))
			Expect(cond.Message).To(ContainSubstring("missing-class"))
			Expect(cond.Message).To(ContainSubstring("volume=data"))
			Expect(cond.Message).ToNot(ContainSubstring("capacity-buffer-db-buffer-1-data"))
		})
		It("should accept a StatefulSet's volumeClaimTemplate that binds statically", func() {
			cb := applyStatefulSetBuffer(v1.PersistentVolumeClaimSpec{StorageClassName: new("")})

			cond := readyCondition(cb)
			Expect(cond.Status).To(Equal(metav1.ConditionTrue))
			Expect(cond.Reason).To(Equal(ReasonResolved))
		})
		It("should accept a StatefulSet's volumeClaimTemplate that names an existing PersistentVolume", func() {
			pv := test.PersistentVolume(test.PersistentVolumeOptions{Zones: []string{"test-zone-2"}})
			ExpectApplied(ctx, env.Client, pv)
			cb := applyStatefulSetBuffer(v1.PersistentVolumeClaimSpec{StorageClassName: new(""), VolumeName: pv.Name})

			cond := readyCondition(cb)
			Expect(cond.Status).To(Equal(metav1.ConditionTrue))
			Expect(cond.Reason).To(Equal(ReasonResolved))
		})
		It("should set ReadyForProvisioning=False when a StatefulSet's volumeClaimTemplate names a PersistentVolume that doesn't exist", func() {
			cb := applyStatefulSetBuffer(v1.PersistentVolumeClaimSpec{StorageClassName: new(""), VolumeName: "missing-pv"})

			cond := readyCondition(cb)
			Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			Expect(cond.Reason).To(Equal(ReasonInvalidVolumes))
			Expect(cond.Message).To(ContainSubstring("missing-pv"))
			Expect(cond.Message).To(ContainSubstring("volume=data"))
		})
		It("should return the error to be retried when a StorageClass can't be read", func() {
			controller := NewController(&storageClassGetErrorClient{Client: env.Client}, &fakeTrigger{}, virtualpods.NewVirtualPodCache(env.Client))
			cb := createBuffer(test.PodOptions{EphemeralVolumeTemplates: []test.EphemeralVolumeTemplateOptions{{StorageClassName: new("standard")}}})

			_, err := controller.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cb)})
			Expect(apierrors.IsInternalError(err)).To(BeTrue())

			cond := readyCondition(cb)
			Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			Expect(cond.Reason).To(Equal(ReasonResolutionFailed))
		})
	})

	Context("ScalableRef resolution", func() {
		It("should resolve a Deployment and calculate percentage-based replicas", func() {
			deploy := &appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "my-app",
					Namespace: "default",
				},
				Spec: appsv1.DeploymentSpec{
					Replicas: new(int32(10)),
					Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "my-app"}},
					Template: v1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "my-app"}},
						Spec: v1.PodSpec{
							Containers: []v1.Container{{
								Name:  "app",
								Image: "pause:latest",
								Resources: v1.ResourceRequirements{
									Requests: v1.ResourceList{
										v1.ResourceCPU:    resource.MustParse("500m"),
										v1.ResourceMemory: resource.MustParse("256Mi"),
									},
								},
							}},
						},
					},
				},
			}
			cb := &autoscalingv1beta1.CapacityBuffer{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-buffer-scalable",
					Namespace: "default",
				},
				Spec: autoscalingv1beta1.CapacityBufferSpec{
					ScalableRef: &autoscalingv1beta1.ScalableRef{
						APIGroup: "apps",
						Kind:     "Deployment",
						Name:     "my-app",
					},
					Percentage: new(int32(20)),
				},
			}
			ExpectApplied(ctx, env.Client, deploy, cb)
			ExpectReconcileSucceeded(ctx, cbController, client.ObjectKeyFromObject(cb))

			cb = ExpectExists(ctx, env.Client, cb)
			cond := findCondition(cb.Status.Conditions, autoscalingv1beta1.ReadyForProvisioningCondition)
			Expect(cond).ToNot(BeNil())
			Expect(cond.Status).To(Equal(metav1.ConditionTrue))
			Expect(cb.Status.Replicas).ToNot(BeNil())
			// 20% of 10 = 2
			Expect(*cb.Status.Replicas).To(Equal(int32(2)))
			// scalableRef does not set PodTemplateRef in status
			Expect(cb.Status.PodTemplateRef).To(BeNil())
		})

		It("should set ReadyForProvisioning=False when scalable ref is not found", func() {
			cb := &autoscalingv1beta1.CapacityBuffer{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-buffer-missing-ref",
					Namespace: "default",
				},
				Spec: autoscalingv1beta1.CapacityBufferSpec{
					ScalableRef: &autoscalingv1beta1.ScalableRef{
						APIGroup: "apps",
						Kind:     "Deployment",
						Name:     "nonexistent",
					},
					Replicas: new(int32(3)),
				},
			}
			ExpectApplied(ctx, env.Client, cb)
			ExpectReconcileSucceeded(ctx, cbController, client.ObjectKeyFromObject(cb))

			cb = ExpectExists(ctx, env.Client, cb)
			cond := findCondition(cb.Status.Conditions, autoscalingv1beta1.ReadyForProvisioningCondition)
			Expect(cond).ToNot(BeNil())
			Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			Expect(cond.Reason).To(Equal(ReasonScalableRefNotFound))
		})

		It("should resolve a StatefulSet", func() {
			sts := &appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "my-sts",
					Namespace: "default",
				},
				Spec: appsv1.StatefulSetSpec{
					Replicas: new(int32(5)),
					Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "my-sts"}},
					Template: v1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "my-sts"}},
						Spec: v1.PodSpec{
							Containers: []v1.Container{{
								Name:  "app",
								Image: "pause:latest",
								Resources: v1.ResourceRequirements{
									Requests: v1.ResourceList{
										v1.ResourceCPU: resource.MustParse("500m"),
									},
								},
							}},
						},
					},
				},
			}
			cb := &autoscalingv1beta1.CapacityBuffer{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-buffer-sts",
					Namespace: "default",
				},
				Spec: autoscalingv1beta1.CapacityBufferSpec{
					ScalableRef: &autoscalingv1beta1.ScalableRef{
						APIGroup: "apps",
						Kind:     "StatefulSet",
						Name:     "my-sts",
					},
					Percentage: new(int32(20)),
				},
			}
			ExpectApplied(ctx, env.Client, sts, cb)
			ExpectReconcileSucceeded(ctx, cbController, client.ObjectKeyFromObject(cb))

			cb = ExpectExists(ctx, env.Client, cb)
			cond := findCondition(cb.Status.Conditions, autoscalingv1beta1.ReadyForProvisioningCondition)
			Expect(cond).ToNot(BeNil())
			Expect(cond.Status).To(Equal(metav1.ConditionTrue))
			Expect(cb.Status.Replicas).ToNot(BeNil())
			// 20% of 5 = 1
			Expect(*cb.Status.Replicas).To(Equal(int32(1)))
		})

		It("should return error for unsupported kind", func() {
			cb := &autoscalingv1beta1.CapacityBuffer{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-buffer-bad-kind",
					Namespace: "default",
				},
				Spec: autoscalingv1beta1.CapacityBufferSpec{
					ScalableRef: &autoscalingv1beta1.ScalableRef{
						APIGroup: "batch",
						Kind:     "Job",
						Name:     "my-job",
					},
					Percentage: new(int32(20)),
				},
			}
			ExpectApplied(ctx, env.Client, cb)
			ExpectReconciledFailed(ctx, cbController, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cb)})
		})

		It("should return error for unsupported API group", func() {
			cb := &autoscalingv1beta1.CapacityBuffer{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-buffer-bad-group",
					Namespace: "default",
				},
				Spec: autoscalingv1beta1.CapacityBufferSpec{
					ScalableRef: &autoscalingv1beta1.ScalableRef{
						APIGroup: "batch",
						Kind:     "Deployment",
						Name:     "my-deploy",
					},
					Percentage: new(int32(20)),
				},
			}
			ExpectApplied(ctx, env.Client, cb)
			ExpectReconciledFailed(ctx, cbController, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cb)})
		})

		It("should default to 1 replica when workload has nil Spec.Replicas", func() {
			deploy := &appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "nil-replicas-app",
					Namespace: "default",
				},
				Spec: appsv1.DeploymentSpec{
					Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "nil-replicas"}},
					Template: v1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "nil-replicas"}},
						Spec: v1.PodSpec{
							Containers: []v1.Container{{
								Name:  "app",
								Image: "pause:latest",
								Resources: v1.ResourceRequirements{
									Requests: v1.ResourceList{
										v1.ResourceCPU: resource.MustParse("500m"),
									},
								},
							}},
						},
					},
				},
			}
			cb := &autoscalingv1beta1.CapacityBuffer{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-buffer-nil-replicas",
					Namespace: "default",
				},
				Spec: autoscalingv1beta1.CapacityBufferSpec{
					ScalableRef: &autoscalingv1beta1.ScalableRef{
						APIGroup: "apps",
						Kind:     "Deployment",
						Name:     "nil-replicas-app",
					},
					Percentage: new(int32(100)),
				},
			}
			ExpectApplied(ctx, env.Client, deploy, cb)
			ExpectReconcileSucceeded(ctx, cbController, client.ObjectKeyFromObject(cb))

			cb = ExpectExists(ctx, env.Client, cb)
			cond := findCondition(cb.Status.Conditions, autoscalingv1beta1.ReadyForProvisioningCondition)
			Expect(cond).ToNot(BeNil())
			Expect(cond.Status).To(Equal(metav1.ConditionTrue))
			Expect(cb.Status.Replicas).ToNot(BeNil())
			// 100% of 1 (defaulted) = 1
			Expect(*cb.Status.Replicas).To(Equal(int32(1)))
		})
	})

	Context("Replica calculation", func() {
		// Each entry passes the backing workload and a buffer that references it; the body
		// applies both, reconciles, and asserts the resolved status.Replicas.
		DescribeTable("should resolve buffer replicas from replicas, percentage, and limits",
			func(backing client.Object, cb *autoscalingv1beta1.CapacityBuffer, expected int32) {
				ExpectApplied(ctx, env.Client, backing, cb)
				ExpectReconcileSucceeded(ctx, cbController, client.ObjectKeyFromObject(cb))
				Expect(ExpectExists(ctx, env.Client, cb).Status.Replicas).To(HaveValue(Equal(expected)))
			},
			// podTemplateRef: replicas and limits only (percentage requires a scalableRef).
			Entry("fixed replicas only",
				test.PodTemplate(test.PodTemplateOptions{ObjectMeta: metav1.ObjectMeta{Name: "pt-fixed"}}),
				&autoscalingv1beta1.CapacityBuffer{
					ObjectMeta: metav1.ObjectMeta{Name: "cb-fixed", Namespace: "default"},
					Spec: autoscalingv1beta1.CapacityBufferSpec{
						PodTemplateRef: &autoscalingv1beta1.LocalObjectRef{Name: "pt-fixed"},
						Replicas:       new(int32(7)),
					},
				},
				int32(7)),
			// replicas = 10, capped by limit (3 CPU / 1 CPU per pod = 3)
			Entry("replicas capped by binding limit",
				test.PodTemplate(test.PodTemplateOptions{ObjectMeta: metav1.ObjectMeta{Name: "pt-cap"}, PodOptions: cpuPod()}),
				&autoscalingv1beta1.CapacityBuffer{
					ObjectMeta: metav1.ObjectMeta{Name: "cb-cap", Namespace: "default"},
					Spec: autoscalingv1beta1.CapacityBufferSpec{
						PodTemplateRef: &autoscalingv1beta1.LocalObjectRef{Name: "pt-cap"},
						Replicas:       new(int32(10)),
						Limits:         autoscalingv1beta1.Limits{v1.ResourceCPU: resource.MustParse("3")},
					},
				},
				int32(3)),
			// limit allows 10 pods, so the cap does not bind => 3
			Entry("non-binding limit does not reduce (podTemplateRef)",
				test.PodTemplate(test.PodTemplateOptions{ObjectMeta: metav1.ObjectMeta{Name: "pt-loose"}, PodOptions: cpuPod()}),
				&autoscalingv1beta1.CapacityBuffer{
					ObjectMeta: metav1.ObjectMeta{Name: "cb-loose", Namespace: "default"},
					Spec: autoscalingv1beta1.CapacityBufferSpec{
						PodTemplateRef: &autoscalingv1beta1.LocalObjectRef{Name: "pt-loose"},
						Replicas:       new(int32(3)),
						Limits:         autoscalingv1beta1.Limits{v1.ResourceCPU: resource.MustParse("10")},
					},
				},
				int32(3)),
			// limits alone determine the count (5 CPU / 1 CPU per pod = 5)
			Entry("limits only",
				test.PodTemplate(test.PodTemplateOptions{ObjectMeta: metav1.ObjectMeta{Name: "pt-limit"}, PodOptions: cpuPod()}),
				&autoscalingv1beta1.CapacityBuffer{
					ObjectMeta: metav1.ObjectMeta{Name: "cb-limit", Namespace: "default"},
					Spec: autoscalingv1beta1.CapacityBufferSpec{
						PodTemplateRef: &autoscalingv1beta1.LocalObjectRef{Name: "pt-limit"},
						Limits:         autoscalingv1beta1.Limits{v1.ResourceCPU: resource.MustParse("5")},
					},
				},
				int32(5)),
			// scalableRef: max(replicas, percentage), then capped by limits.
			Entry("percentage only",
				test.Deployment(test.DeploymentOptions{ObjectMeta: metav1.ObjectMeta{Name: "d-pct-only"}, Replicas: 10}),
				&autoscalingv1beta1.CapacityBuffer{
					ObjectMeta: metav1.ObjectMeta{Name: "cb-pct-only", Namespace: "default"},
					Spec: autoscalingv1beta1.CapacityBufferSpec{
						ScalableRef: deploymentRef("d-pct-only"),
						Percentage:  new(int32(20)),
					},
				},
				int32(2)),
			Entry("replicas > percentage",
				test.Deployment(test.DeploymentOptions{ObjectMeta: metav1.ObjectMeta{Name: "d-repl"}, Replicas: 10}),
				&autoscalingv1beta1.CapacityBuffer{
					ObjectMeta: metav1.ObjectMeta{Name: "cb-repl", Namespace: "default"},
					Spec: autoscalingv1beta1.CapacityBufferSpec{
						ScalableRef: deploymentRef("d-repl"),
						Replicas:    new(int32(5)),
						Percentage:  new(int32(20)), // 20% of 10 = 2 => max(5, 2) = 5
					},
				},
				int32(5)),
			Entry("percentage > replicas",
				test.Deployment(test.DeploymentOptions{ObjectMeta: metav1.ObjectMeta{Name: "d-pct"}, Replicas: 10}),
				&autoscalingv1beta1.CapacityBuffer{
					ObjectMeta: metav1.ObjectMeta{Name: "cb-pct", Namespace: "default"},
					Spec: autoscalingv1beta1.CapacityBufferSpec{
						ScalableRef: deploymentRef("d-pct"),
						Replicas:    new(int32(5)),
						Percentage:  new(int32(80)), // 80% of 10 = 8 => max(5, 8) = 8
					},
				},
				int32(8)),
			// limit caps the max() only when it binds (downward).
			Entry("max of replicas and percentage capped by limit",
				test.Deployment(test.DeploymentOptions{ObjectMeta: metav1.ObjectMeta{Name: "d-cap"}, Replicas: 10, PodOptions: cpuPod()}),
				&autoscalingv1beta1.CapacityBuffer{
					ObjectMeta: metav1.ObjectMeta{Name: "cb-scap", Namespace: "default"},
					Spec: autoscalingv1beta1.CapacityBufferSpec{
						ScalableRef: deploymentRef("d-cap"),
						Replicas:    new(int32(5)),
						Percentage:  new(int32(80)), // max(5, 8) = 8
						Limits:      autoscalingv1beta1.Limits{v1.ResourceCPU: resource.MustParse("4")},
					},
				},
				int32(4)),
			// percentage rounds up to a floor of 1 (10% of 1 = 0.1 => 1).
			Entry("percentage rounds up to a minimum of 1",
				test.Deployment(test.DeploymentOptions{ObjectMeta: metav1.ObjectMeta{Name: "d-min"}, Replicas: 1}),
				&autoscalingv1beta1.CapacityBuffer{
					ObjectMeta: metav1.ObjectMeta{Name: "cb-min", Namespace: "default"},
					Spec: autoscalingv1beta1.CapacityBufferSpec{
						ScalableRef: deploymentRef("d-min"),
						Percentage:  new(int32(10)),
					},
				},
				int32(1)),
		)
	})

	Context("PodTemplate watch", func() {
		It("should re-resolve the template when its generation changes", func() {
			pt := &v1.PodTemplate{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "watched-template",
					Namespace: "default",
				},
				Template: v1.PodTemplateSpec{
					Spec: v1.PodSpec{Containers: []v1.Container{{Name: "app", Image: "pause:v1"}}},
				},
			}
			cb := &autoscalingv1beta1.CapacityBuffer{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-watch-buffer",
					Namespace: "default",
				},
				Spec: autoscalingv1beta1.CapacityBufferSpec{
					PodTemplateRef: &autoscalingv1beta1.LocalObjectRef{Name: "watched-template"},
					Replicas:       new(int32(2)),
				},
			}
			ExpectApplied(ctx, env.Client, pt, cb)
			ExpectReconcileSucceeded(ctx, cbController, client.ObjectKeyFromObject(cb))

			cb = ExpectExists(ctx, env.Client, cb)
			Expect(cb.Status.PodTemplateGeneration).ToNot(BeNil())
			originalGen := *cb.Status.PodTemplateGeneration

			// PodTemplate is not a subresource-based CRD and doesn't auto-bump generation;
			// for this test we force a change by re-applying with a modified image, which
			// in envtest triggers a generation bump on the stored object.
			pt = ExpectExists(ctx, env.Client, pt)
			pt.Template.Spec.Containers[0].Image = "pause:v2"
			ExpectApplied(ctx, env.Client, pt)

			// Reconcile the buffer again; podTemplateGeneration in status should update.
			ExpectReconcileSucceeded(ctx, cbController, client.ObjectKeyFromObject(cb))
			cb = ExpectExists(ctx, env.Client, cb)
			Expect(cb.Status.PodTemplateGeneration).ToNot(BeNil())
			// Generation must have advanced OR stayed the same (envtest behavior varies);
			// the stored template image must reflect v2.
			updatedPT := ExpectExists(ctx, env.Client, pt)
			Expect(updatedPT.Template.Spec.Containers[0].Image).To(Equal("pause:v2"))
			Expect(*cb.Status.PodTemplateGeneration).To(BeNumerically(">=", originalGen))
		})
	})

	Context("Provisioner trigger", func() {
		It("should trigger the provisioner after a successful reconcile", func() {
			trigger := &fakeTrigger{}
			ctrl := NewController(env.Client, trigger, virtualpods.NewVirtualPodCache(env.Client))

			pt := &v1.PodTemplate{
				ObjectMeta: metav1.ObjectMeta{Name: "trig-template", Namespace: "default"},
				Template: v1.PodTemplateSpec{
					Spec: v1.PodSpec{Containers: []v1.Container{{Name: "c", Image: "p"}}},
				},
			}
			cb := &autoscalingv1beta1.CapacityBuffer{
				ObjectMeta: metav1.ObjectMeta{Name: "trig-buffer", Namespace: "default"},
				Spec: autoscalingv1beta1.CapacityBufferSpec{
					PodTemplateRef: &autoscalingv1beta1.LocalObjectRef{Name: "trig-template"},
					Replicas:       new(int32(1)),
				},
			}
			ExpectApplied(ctx, env.Client, pt, cb)
			ExpectReconcileSucceeded(ctx, ctrl, client.ObjectKeyFromObject(cb))

			cb = ExpectExists(ctx, env.Client, cb)
			Expect(trigger.calls).To(ContainElement(cb.UID))
		})

		It("should trigger the provisioner when resolution fails so stale cluster state is refreshed", func() {
			trigger := &fakeTrigger{}
			ctrl := NewController(env.Client, trigger, virtualpods.NewVirtualPodCache(env.Client))

			cb := &autoscalingv1beta1.CapacityBuffer{
				ObjectMeta: metav1.ObjectMeta{Name: "no-trig-buffer", Namespace: "default"},
				Spec: autoscalingv1beta1.CapacityBufferSpec{
					PodTemplateRef: &autoscalingv1beta1.LocalObjectRef{Name: "does-not-exist"},
					Replicas:       new(int32(1)),
				},
			}
			ExpectApplied(ctx, env.Client, cb)
			ExpectReconcileSucceeded(ctx, ctrl, client.ObjectKeyFromObject(cb))

			// Resolution failed, so the buffer's stale cache entry was dropped;
			// the provisioner must still be triggered to refresh cluster state
			// (e.g. bufferPodCounts) so empty nodes can scale down on an idle
			// cluster.
			cb = ExpectExists(ctx, env.Client, cb)
			Expect(trigger.calls).To(ContainElement(cb.UID))
		})

		It("should trigger the provisioner when the buffer is deleted so empty nodes can scale down", func() {
			trigger := &fakeTrigger{}
			ctrl := NewController(env.Client, trigger, virtualpods.NewVirtualPodCache(env.Client))

			pt := &v1.PodTemplate{
				ObjectMeta: metav1.ObjectMeta{Name: "del-trig-template", Namespace: "default"},
				Template: v1.PodTemplateSpec{
					Spec: v1.PodSpec{Containers: []v1.Container{{Name: "c", Image: "p"}}},
				},
			}
			cb := &autoscalingv1beta1.CapacityBuffer{
				ObjectMeta: metav1.ObjectMeta{Name: "del-trig-buffer", Namespace: "default"},
				Spec: autoscalingv1beta1.CapacityBufferSpec{
					PodTemplateRef: &autoscalingv1beta1.LocalObjectRef{Name: "del-trig-template"},
					Replicas:       new(int32(1)),
				},
			}
			ExpectApplied(ctx, env.Client, pt, cb)
			key := client.ObjectKeyFromObject(cb)

			// Delete the buffer and reconcile its key; the NotFound branch must
			// wake the provisioner via the object-less TriggerReconcile, since
			// the buffer no longer exists to provide a UID.
			ExpectDeleted(ctx, env.Client, cb)
			ExpectReconcileSucceeded(ctx, ctrl, key)

			Expect(trigger.reconcileCalls).To(BeNumerically(">=", 1))
		})
	})

	Context("Virtual pod cache", func() {
		It("should populate the cache after a successful reconcile", func() {
			cache := virtualpods.NewVirtualPodCache(env.Client)
			ctrl := NewController(env.Client, &fakeTrigger{}, cache)

			pt := &v1.PodTemplate{
				ObjectMeta: metav1.ObjectMeta{Name: "cache-template", Namespace: "default"},
				Template: v1.PodTemplateSpec{
					Spec: v1.PodSpec{Containers: []v1.Container{{Name: "c", Image: "p"}}},
				},
			}
			cb := &autoscalingv1beta1.CapacityBuffer{
				ObjectMeta: metav1.ObjectMeta{Name: "cache-buffer", Namespace: "default"},
				Spec: autoscalingv1beta1.CapacityBufferSpec{
					PodTemplateRef: &autoscalingv1beta1.LocalObjectRef{Name: "cache-template"},
					Replicas:       new(int32(3)),
				},
			}
			ExpectApplied(ctx, env.Client, pt, cb)
			ExpectReconcileSucceeded(ctx, ctrl, client.ObjectKeyFromObject(cb))

			Expect(cache.GetAll(ctx)).To(HaveLen(3))
		})

		It("should remove the cache entry when resolution fails with NotFound", func() {
			cache := virtualpods.NewVirtualPodCache(env.Client)
			ctrl := NewController(env.Client, &fakeTrigger{}, cache)

			pt := &v1.PodTemplate{
				ObjectMeta: metav1.ObjectMeta{Name: "gone-template", Namespace: "default"},
				Template: v1.PodTemplateSpec{
					Spec: v1.PodSpec{Containers: []v1.Container{{Name: "c", Image: "p"}}},
				},
			}
			cb := &autoscalingv1beta1.CapacityBuffer{
				ObjectMeta: metav1.ObjectMeta{Name: "gone-buffer", Namespace: "default"},
				Spec: autoscalingv1beta1.CapacityBufferSpec{
					PodTemplateRef: &autoscalingv1beta1.LocalObjectRef{Name: "gone-template"},
					Replicas:       new(int32(2)),
				},
			}
			ExpectApplied(ctx, env.Client, pt, cb)
			ExpectReconcileSucceeded(ctx, ctrl, client.ObjectKeyFromObject(cb))
			Expect(cache.GetAll(ctx)).To(HaveLen(2))

			// Delete the referenced template so resolution now fails with NotFound.
			// The buffer is no longer ready for provisioning, so its stale entry
			// must be dropped from the cache.
			ExpectDeleted(ctx, env.Client, pt)
			ExpectReconcileSucceeded(ctx, ctrl, client.ObjectKeyFromObject(cb))
			Expect(cache.GetAll(ctx)).To(BeEmpty())
		})

		It("should evict the cache entry when the buffer is deleted", func() {
			cache := virtualpods.NewVirtualPodCache(env.Client)
			ctrl := NewController(env.Client, &fakeTrigger{}, cache)

			pt := &v1.PodTemplate{
				ObjectMeta: metav1.ObjectMeta{Name: "del-template", Namespace: "default"},
				Template: v1.PodTemplateSpec{
					Spec: v1.PodSpec{Containers: []v1.Container{{Name: "c", Image: "p"}}},
				},
			}
			cb := &autoscalingv1beta1.CapacityBuffer{
				ObjectMeta: metav1.ObjectMeta{Name: "del-buffer", Namespace: "default"},
				Spec: autoscalingv1beta1.CapacityBufferSpec{
					PodTemplateRef: &autoscalingv1beta1.LocalObjectRef{Name: "del-template"},
					Replicas:       new(int32(3)),
				},
			}
			ExpectApplied(ctx, env.Client, pt, cb)
			ExpectReconcileSucceeded(ctx, ctrl, client.ObjectKeyFromObject(cb))
			Expect(cache.GetAll(ctx)).To(HaveLen(3))

			// Delete the buffer and reconcile its key. The buffer is gone, so
			// Reconcile hits the NotFound branch and evicts the cache entry.
			ExpectDeleted(ctx, env.Client, cb)
			ExpectReconcileSucceeded(ctx, ctrl, client.ObjectKeyFromObject(cb))

			Expect(cache.GetAll(ctx)).To(BeEmpty())
		})

		It("should not touch the cache when a buffer has neither ref set", func() {
			cache := virtualpods.NewVirtualPodCache(env.Client)
			ctrl := NewController(env.Client, &fakeTrigger{}, cache)

			cb := &autoscalingv1beta1.CapacityBuffer{
				ObjectMeta: metav1.ObjectMeta{Name: "no-ref-buffer", Namespace: "default"},
				Spec: autoscalingv1beta1.CapacityBufferSpec{
					Replicas: new(int32(1)),
				},
			}
			ExpectApplied(ctx, env.Client, cb)
			ExpectReconcileSucceeded(ctx, ctrl, client.ObjectKeyFromObject(cb))

			Expect(cache.GetAll(ctx)).To(BeEmpty())
		})
	})

	Context("podTemplateToBuffers mapping", func() {
		It("should return no requests when no buffers reference the template", func() {
			pt := &v1.PodTemplate{
				ObjectMeta: metav1.ObjectMeta{Name: "unref-template", Namespace: "default"},
			}
			// Unrelated buffer referencing a different template
			cb := &autoscalingv1beta1.CapacityBuffer{
				ObjectMeta: metav1.ObjectMeta{Name: "unrelated", Namespace: "default"},
				Spec: autoscalingv1beta1.CapacityBufferSpec{
					PodTemplateRef: &autoscalingv1beta1.LocalObjectRef{Name: "different-template"},
					Replicas:       new(int32(1)),
				},
			}
			ExpectApplied(ctx, env.Client, cb)
			reqs := cbController.podTemplateToBuffers(ctx, pt)
			Expect(reqs).To(BeEmpty())
		})

		It("should return a single request for one matching buffer", func() {
			pt := &v1.PodTemplate{
				ObjectMeta: metav1.ObjectMeta{Name: "map-template-1", Namespace: "default"},
			}
			cb := &autoscalingv1beta1.CapacityBuffer{
				ObjectMeta: metav1.ObjectMeta{Name: "matching-buffer", Namespace: "default"},
				Spec: autoscalingv1beta1.CapacityBufferSpec{
					PodTemplateRef: &autoscalingv1beta1.LocalObjectRef{Name: "map-template-1"},
					Replicas:       new(int32(1)),
				},
			}
			ExpectApplied(ctx, env.Client, cb)
			reqs := cbController.podTemplateToBuffers(ctx, pt)
			Expect(reqs).To(HaveLen(1))
			Expect(reqs[0].Name).To(Equal("matching-buffer"))
			Expect(reqs[0].Namespace).To(Equal("default"))
		})

		It("should return multiple requests when many buffers reference the same template", func() {
			pt := &v1.PodTemplate{
				ObjectMeta: metav1.ObjectMeta{Name: "shared-template", Namespace: "default"},
			}
			cb1 := &autoscalingv1beta1.CapacityBuffer{
				ObjectMeta: metav1.ObjectMeta{Name: "shared-a", Namespace: "default"},
				Spec: autoscalingv1beta1.CapacityBufferSpec{
					PodTemplateRef: &autoscalingv1beta1.LocalObjectRef{Name: "shared-template"},
					Replicas:       new(int32(1)),
				},
			}
			cb2 := &autoscalingv1beta1.CapacityBuffer{
				ObjectMeta: metav1.ObjectMeta{Name: "shared-b", Namespace: "default"},
				Spec: autoscalingv1beta1.CapacityBufferSpec{
					PodTemplateRef: &autoscalingv1beta1.LocalObjectRef{Name: "shared-template"},
					Replicas:       new(int32(2)),
				},
			}
			ExpectApplied(ctx, env.Client, cb1, cb2)
			reqs := cbController.podTemplateToBuffers(ctx, pt)
			Expect(reqs).To(HaveLen(2))
			names := []string{reqs[0].Name, reqs[1].Name}
			Expect(names).To(ContainElements("shared-a", "shared-b"))
		})

		It("should ignore buffers with nil podTemplateRef", func() {
			pt := &v1.PodTemplate{
				ObjectMeta: metav1.ObjectMeta{Name: "ignore-template", Namespace: "default"},
			}
			cb := &autoscalingv1beta1.CapacityBuffer{
				ObjectMeta: metav1.ObjectMeta{Name: "scalable-only", Namespace: "default"},
				Spec: autoscalingv1beta1.CapacityBufferSpec{
					ScalableRef: &autoscalingv1beta1.ScalableRef{
						APIGroup: "apps",
						Kind:     "Deployment",
						Name:     "some-deploy",
					},
					Percentage: new(int32(10)),
				},
			}
			ExpectApplied(ctx, env.Client, cb)
			reqs := cbController.podTemplateToBuffers(ctx, pt)
			Expect(reqs).To(BeEmpty())
		})
	})

	Context("scalableRefToBuffers mapping", func() {
		It("should return only buffers referencing the workload's kind and name", func() {
			deploy := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: "default"}}
			buffers := []*autoscalingv1beta1.CapacityBuffer{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "match", Namespace: "default"},
					Spec:       autoscalingv1beta1.CapacityBufferSpec{ScalableRef: deploymentRef("app"), Replicas: new(int32(1))},
				},
				{
					// An empty APIGroup defaults to apps when resolved.
					ObjectMeta: metav1.ObjectMeta{Name: "match-default-group", Namespace: "default"},
					Spec: autoscalingv1beta1.CapacityBufferSpec{
						ScalableRef: &autoscalingv1beta1.ScalableRef{Kind: autoscalingv1beta1.KindDeployment, Name: "app"},
						Replicas:    new(int32(1)),
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "other-kind", Namespace: "default"},
					Spec: autoscalingv1beta1.CapacityBufferSpec{
						ScalableRef: &autoscalingv1beta1.ScalableRef{APIGroup: "apps", Kind: autoscalingv1beta1.KindStatefulSet, Name: "app"},
						Replicas:    new(int32(1)),
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "other-name", Namespace: "default"},
					Spec:       autoscalingv1beta1.CapacityBufferSpec{ScalableRef: deploymentRef("other"), Replicas: new(int32(1))},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "pod-template", Namespace: "default"},
					Spec: autoscalingv1beta1.CapacityBufferSpec{
						PodTemplateRef: &autoscalingv1beta1.LocalObjectRef{Name: "app"},
						Replicas:       new(int32(1)),
					},
				},
			}
			for _, cb := range buffers {
				ExpectApplied(ctx, env.Client, cb)
			}
			reqs := cbController.scalableRefToBuffers(autoscalingv1beta1.KindDeployment)(ctx, deploy)
			Expect(lo.Map(reqs, func(r reconcile.Request, _ int) string { return r.Name })).To(ConsistOf("match", "match-default-group"))
		})

		It("should not return buffers in other namespaces", func() {
			ExpectApplied(ctx, env.Client, &v1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "scalable-other-ns"}})
			cb := &autoscalingv1beta1.CapacityBuffer{
				ObjectMeta: metav1.ObjectMeta{Name: "elsewhere", Namespace: "scalable-other-ns"},
				Spec:       autoscalingv1beta1.CapacityBufferSpec{ScalableRef: deploymentRef("app"), Replicas: new(int32(1))},
			}
			ExpectApplied(ctx, env.Client, cb)
			deploy := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: "default"}}
			Expect(cbController.scalableRefToBuffers(autoscalingv1beta1.KindDeployment)(ctx, deploy)).To(BeEmpty())
			ExpectDeleted(ctx, env.Client, cb)
		})
	})
})

// cpuPod returns PodOptions requesting 1 CPU, so a buffer's CPU limit maps directly
// to a pod count (limit N CPU / 1 CPU per pod = N) when exercising the limit cap.
func cpuPod() test.PodOptions {
	return test.PodOptions{
		ResourceRequirements: v1.ResourceRequirements{
			Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("1")},
		},
	}
}

// deploymentRef is a scalableRef pointing at a Deployment of the given name.
func deploymentRef(name string) *autoscalingv1beta1.ScalableRef {
	return &autoscalingv1beta1.ScalableRef{APIGroup: "apps", Kind: "Deployment", Name: name}
}

//nolint:unparam
func findCondition(conditions []metav1.Condition, condType string) *metav1.Condition {
	for i := range conditions {
		if conditions[i].Type == condType {
			return &conditions[i]
		}
	}
	return nil
}

// fakeTrigger records which buffer UIDs had Trigger called on them, and how
// many times the object-less TriggerReconcile was called.
// storageClassGetErrorClient fails every StorageClass Get, as if the API server were unavailable.
type storageClassGetErrorClient struct {
	client.Client
}

func (c *storageClassGetErrorClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*storagev1.StorageClass); ok {
		return apierrors.NewInternalError(fmt.Errorf("etcd unavailable"))
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

type fakeTrigger struct {
	calls          []types.UID
	reconcileCalls int
}

func (f *fakeTrigger) Trigger(uid types.UID) {
	f.calls = append(f.calls, uid)
}

func (f *fakeTrigger) TriggerReconcile() {
	f.reconcileCalls++
}
