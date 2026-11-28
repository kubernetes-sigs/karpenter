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

package pod_test

import (
	"fmt"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clock "k8s.io/utils/clock/testing"

	v1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/test"
	"sigs.k8s.io/karpenter/pkg/utils/pod"
)

var (
	fakeClock *clock.FakeClock
	recorder  *test.EventRecorder
)

func TestScheduling(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Scheduling")
}

var _ = BeforeEach(func() {
	fakeClock = clock.NewFakeClock(time.Now())
	recorder = test.NewEventRecorder()
})

var _ = Describe("IsDoNotDisruptActive", func() {
	It("should return false when no annotation exists", func() {
		p := &corev1.Pod{
			Status: corev1.PodStatus{
				StartTime: &metav1.Time{Time: fakeClock.Now().Add(-10 * time.Minute)},
			},
		}
		Expect(pod.IsDoNotDisruptActive(p, fakeClock, nil)).To(BeFalse())
	})

	It("should return true for 'true' annotation", func() {
		p := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Annotations: map[string]string{v1.DoNotDisruptAnnotationKey: "true"},
			},
			Status: corev1.PodStatus{
				StartTime: &metav1.Time{Time: fakeClock.Now().Add(-10 * time.Minute)},
			},
		}
		Expect(pod.IsDoNotDisruptActive(p, fakeClock, nil)).To(BeTrue())
	})

	It("should return false and not emit event for 'false' annotation", func() {
		p := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Annotations: map[string]string{v1.DoNotDisruptAnnotationKey: "false"},
			},
			Status: corev1.PodStatus{
				StartTime: &metav1.Time{Time: fakeClock.Now().Add(-10 * time.Minute)},
			},
		}
		Expect(pod.IsDoNotDisruptActive(p, fakeClock, recorder)).To(BeFalse())
		Expect(recorder.DetectedEvent(fmt.Sprintf("Invalid karpenter.sh/do-not-disrupt annotation: failed to parse %q as a duration: time: invalid duration %q, ignoring annotation", "false", "false"))).To(BeFalse())
	})

	It("should return false and emit event for invalid duration format", func() {
		p := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "test-pod",
				Namespace:   "default",
				Annotations: map[string]string{v1.DoNotDisruptAnnotationKey: "invalid-format"},
			},
			Status: corev1.PodStatus{
				StartTime: &metav1.Time{Time: fakeClock.Now().Add(-10 * time.Minute)},
			},
		}
		Expect(pod.IsDoNotDisruptActive(p, fakeClock, recorder)).To(BeFalse())
		Expect(recorder.DetectedEvent(fmt.Sprintf("Invalid karpenter.sh/do-not-disrupt annotation: failed to parse %q as a duration: time: invalid duration %q, ignoring annotation", "invalid-format", "invalid-format"))).To(BeTrue())
	})

	It("should return false and emit event for zero duration", func() {
		p := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "test-pod",
				Namespace:   "default",
				Annotations: map[string]string{v1.DoNotDisruptAnnotationKey: "0s"},
			},
			Status: corev1.PodStatus{
				StartTime: &metav1.Time{Time: fakeClock.Now().Add(-10 * time.Minute)},
			},
		}
		Expect(pod.IsDoNotDisruptActive(p, fakeClock, recorder)).To(BeFalse())
		Expect(recorder.DetectedEvent(fmt.Sprintf("Invalid karpenter.sh/do-not-disrupt annotation: duration %q must be positive, ignoring annotation", "0s"))).To(BeTrue())
	})

	It("should return false and emit event for negative duration", func() {
		p := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "test-pod",
				Namespace:   "default",
				Annotations: map[string]string{v1.DoNotDisruptAnnotationKey: "-5m"},
			},
			Status: corev1.PodStatus{
				StartTime: &metav1.Time{Time: fakeClock.Now().Add(-10 * time.Minute)},
			},
		}
		Expect(pod.IsDoNotDisruptActive(p, fakeClock, recorder)).To(BeFalse())
		Expect(recorder.DetectedEvent(fmt.Sprintf("Invalid karpenter.sh/do-not-disrupt annotation: duration %q must be positive, ignoring annotation", "-5m"))).To(BeTrue())
	})

	It("should return true and emit disruptable-at event when duration has not expired", func() {
		startTime := fakeClock.Now().Add(-10 * time.Minute)
		p := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "test-pod",
				Namespace:   "default",
				Annotations: map[string]string{v1.DoNotDisruptAnnotationKey: "15m"},
			},
			Status: corev1.PodStatus{
				StartTime: &metav1.Time{Time: startTime},
			},
		}
		Expect(pod.IsDoNotDisruptActive(p, fakeClock, recorder)).To(BeTrue())
		expectedTime := startTime.Add(15 * time.Minute).Format(time.RFC3339)
		Expect(recorder.DetectedEvent(fmt.Sprintf("The karpenter.sh/do-not-disrupt grace period will elapse at %s", expectedTime))).To(BeTrue())
	})

	It("should return false and emit grace period elapsed event when duration has expired", func() {
		p := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "test-pod",
				Namespace:   "default",
				Annotations: map[string]string{v1.DoNotDisruptAnnotationKey: "5m"},
			},
			Status: corev1.PodStatus{
				StartTime: &metav1.Time{Time: fakeClock.Now().Add(-10 * time.Minute)},
			},
		}
		Expect(pod.IsDoNotDisruptActive(p, fakeClock, recorder)).To(BeFalse())
		Expect(recorder.DetectedEvent("The karpenter.sh/do-not-disrupt grace period will elapse at")).To(BeFalse())
		Expect(recorder.DetectedEvent("The karpenter.sh/do-not-disrupt grace period has elapsed, pod is now disruptable")).To(BeTrue())
	})

	It("should fail safe when start time is nil", func() {
		p := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Annotations: map[string]string{v1.DoNotDisruptAnnotationKey: "5m"},
			},
			Status: corev1.PodStatus{
				StartTime: nil,
			},
		}
		Expect(pod.IsDoNotDisruptActive(p, fakeClock, nil)).To(BeTrue())
	})

	It("should not emit disruptable-at event for indefinite protection", func() {
		p := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "test-pod",
				Namespace:   "default",
				Annotations: map[string]string{v1.DoNotDisruptAnnotationKey: "true"},
			},
			Status: corev1.PodStatus{
				StartTime: &metav1.Time{Time: fakeClock.Now().Add(-10 * time.Minute)},
			},
		}
		Expect(pod.IsDoNotDisruptActive(p, fakeClock, recorder)).To(BeTrue())
		Expect(recorder.DetectedEvent("The karpenter.sh/do-not-disrupt grace period will elapse at")).To(BeFalse())
	})
})

var _ = Describe("IsDisruptable", func() {
	It("should be disruptable for active pod without annotation", func() {
		p := &corev1.Pod{
			Status: corev1.PodStatus{
				Phase:     corev1.PodRunning,
				StartTime: &metav1.Time{Time: fakeClock.Now().Add(-10 * time.Minute)},
			},
		}
		Expect(pod.IsDisruptable(p, fakeClock, nil)).To(BeTrue())
	})

	It("should not be disruptable for active pod with 'true' annotation and not emit invalid annotation event", func() {
		p := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "test-pod",
				Namespace:   "default",
				Annotations: map[string]string{v1.DoNotDisruptAnnotationKey: "true"},
			},
			Status: corev1.PodStatus{
				Phase:     corev1.PodRunning,
				StartTime: &metav1.Time{Time: fakeClock.Now().Add(-10 * time.Minute)},
			},
		}
		Expect(pod.IsDisruptable(p, fakeClock, recorder)).To(BeFalse())
		Expect(recorder.DetectedEvent("Invalid karpenter.sh/do-not-disrupt annotation")).To(BeFalse())
	})

	It("should be disruptable for active pod with expired duration and not emit invalid annotation event", func() {
		p := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "test-pod",
				Namespace:   "default",
				Annotations: map[string]string{v1.DoNotDisruptAnnotationKey: "5m"},
			},
			Status: corev1.PodStatus{
				Phase:     corev1.PodRunning,
				StartTime: &metav1.Time{Time: fakeClock.Now().Add(-10 * time.Minute)},
			},
		}
		Expect(pod.IsDisruptable(p, fakeClock, recorder)).To(BeTrue())
		Expect(recorder.DetectedEvent("Invalid karpenter.sh/do-not-disrupt annotation")).To(BeFalse())
	})

	It("should not be disruptable for active pod with non-expired duration", func() {
		p := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Annotations: map[string]string{v1.DoNotDisruptAnnotationKey: "15m"},
			},
			Status: corev1.PodStatus{
				Phase:     corev1.PodRunning,
				StartTime: &metav1.Time{Time: fakeClock.Now().Add(-10 * time.Minute)},
			},
		}
		Expect(pod.IsDisruptable(p, fakeClock, nil)).To(BeFalse())
	})

	It("should be disruptable for terminal pod even with annotation", func() {
		p := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Annotations: map[string]string{v1.DoNotDisruptAnnotationKey: "true"},
			},
			Status: corev1.PodStatus{
				Phase:     corev1.PodSucceeded,
				StartTime: &metav1.Time{Time: fakeClock.Now().Add(-10 * time.Minute)},
			},
		}
		Expect(pod.IsDisruptable(p, fakeClock, nil)).To(BeTrue())
	})
})

var _ = Describe("HasDRARequirements", func() {
	It("should return false when the pod references no ResourceClaims", func() {
		p := &corev1.Pod{
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: "app"}},
			},
		}
		Expect(pod.HasDRARequirements(p)).To(BeFalse())
	})

	It("should return true when a pod-level ResourceClaim is referenced", func() {
		p := &corev1.Pod{
			Spec: corev1.PodSpec{
				ResourceClaims: []corev1.PodResourceClaim{{Name: "gpu-claim"}},
				Containers:     []corev1.Container{{Name: "app"}},
			},
		}
		Expect(pod.HasDRARequirements(p)).To(BeTrue())
	})

	It("should return true when a container consumes a ResourceClaim", func() {
		p := &corev1.Pod{
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{{
					Name: "app",
					Resources: corev1.ResourceRequirements{
						Claims: []corev1.ResourceClaim{{Name: "gpu-claim"}},
					},
				}},
			},
		}
		Expect(pod.HasDRARequirements(p)).To(BeTrue())
	})

	It("should return true when an init container consumes a ResourceClaim", func() {
		p := &corev1.Pod{
			Spec: corev1.PodSpec{
				InitContainers: []corev1.Container{{
					Name: "init",
					Resources: corev1.ResourceRequirements{
						Claims: []corev1.ResourceClaim{{Name: "gpu-claim"}},
					},
				}},
				Containers: []corev1.Container{{Name: "app"}},
			},
		}
		Expect(pod.HasDRARequirements(p)).To(BeTrue())
	})
})

var _ = Describe("IsControlledBy", func() {
	replicaSet := []schema.GroupVersionKind{{Group: "apps", Version: "v1", Kind: "ReplicaSet"}}
	podWithOwners := func(refs ...metav1.OwnerReference) *corev1.Pod {
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{OwnerReferences: refs}}
	}
	rsRef := func(controller bool) metav1.OwnerReference {
		return metav1.OwnerReference{
			APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "rs", UID: "rs-uid",
			Controller: new(controller),
		}
	}

	It("should return false for a pod with no owner references", func() {
		Expect(pod.IsControlledBy(podWithOwners(), replicaSet)).To(BeFalse())
	})

	It("should return true when the controller reference matches", func() {
		Expect(pod.IsControlledBy(podWithOwners(rsRef(true)), replicaSet)).To(BeTrue())
	})

	It("should return false when the only matching reference is not the controller", func() {
		p := podWithOwners(rsRef(false))
		Expect(pod.IsControlledBy(p, replicaSet)).To(BeFalse())
		// The difference from IsOwnedBy, which accepts any owner reference, is the
		// whole reason both exist.
		Expect(pod.IsOwnedBy(p, replicaSet)).To(BeTrue())
	})

	It("should return false when the controller reference is absent from every reference", func() {
		Expect(pod.IsControlledBy(podWithOwners(
			metav1.OwnerReference{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "rs", UID: "rs-uid"},
			metav1.OwnerReference{APIVersion: "apps/v1", Kind: "StatefulSet", Name: "sts", UID: "sts-uid"},
		), replicaSet)).To(BeFalse())
	})

	It("should return false when the controller is a different kind", func() {
		Expect(pod.IsControlledBy(podWithOwners(metav1.OwnerReference{
			APIVersion: "apps/v1", Kind: "StatefulSet", Name: "sts", UID: "sts-uid",
			Controller: new(true),
		}), replicaSet)).To(BeFalse())
	})

	// A CRD is free to define its own ReplicaSet kind under its own group. Matching
	// on the Kind string alone would mistake it for apps/v1.
	It("should return false when the kind matches under a different APIVersion", func() {
		Expect(pod.IsControlledBy(podWithOwners(metav1.OwnerReference{
			APIVersion: "example.com/v1", Kind: "ReplicaSet", Name: "rs", UID: "rs-uid",
			Controller: new(true),
		}), replicaSet)).To(BeFalse())
	})

	It("should match the controller against any GVK in the set", func() {
		gvks := []schema.GroupVersionKind{
			{Group: "apps", Version: "v1", Kind: "ReplicaSet"},
			{Group: "batch", Version: "v1", Kind: "Job"},
			{Group: "apps", Version: "v1", Kind: "DaemonSet"},
		}
		Expect(pod.IsControlledBy(podWithOwners(metav1.OwnerReference{
			APIVersion: "batch/v1", Kind: "Job", Name: "job", UID: "job-uid",
			Controller: new(true),
		}), gvks)).To(BeTrue())
		Expect(pod.IsControlledBy(podWithOwners(metav1.OwnerReference{
			APIVersion: "apps/v1", Kind: "StatefulSet", Name: "sts", UID: "sts-uid",
			Controller: new(true),
		}), gvks)).To(BeFalse())
	})

	It("should back IsControlledByReplicaSet", func() {
		Expect(pod.IsControlledByReplicaSet(podWithOwners(rsRef(true)))).To(BeTrue())
		Expect(pod.IsControlledByReplicaSet(podWithOwners(rsRef(false)))).To(BeFalse())
		Expect(pod.IsControlledByReplicaSet(podWithOwners())).To(BeFalse())
	})
})
