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

package scheduling_test

import (
	"time"

	"github.com/awslabs/operatorpkg/status"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/test"
	. "sigs.k8s.io/karpenter/pkg/test/expectations"
)

// The node fits one of these pods but not two, so the replacement for a pod evicted by the reboot's drain only fits
// on the rebooting node once the evicted pod no longer counts against it.
var _ = Describe("Rebooting Nodes", func() {
	var nodePool *v1.NodePool
	var nodeClaim *v1.NodeClaim
	var node *corev1.Node
	var evicted *corev1.Pod
	podOptions := test.PodOptions{ResourceRequirements: corev1.ResourceRequirements{
		Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1500m")},
	}}

	BeforeEach(func() {
		nodePool = test.NodePool()
		nodeClaim, node = test.NodeClaimAndNode(v1.NodeClaim{
			ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{v1.NodePoolLabelKey: nodePool.Name}},
			Status: v1.NodeClaimStatus{
				Allocatable: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("2"),
					corev1.ResourceMemory: resource.MustParse("8Gi"),
					corev1.ResourcePods:   resource.MustParse("110"),
				},
			},
		})
		node.Labels[corev1.LabelHostname] = node.Name
		ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node)
		ExpectMakeNodeClaimsInitialized(ctx, env.Client, env.Clock, nodeClaim)
		ExpectMakeNodesInitialized(ctx, env.Client, env.Clock, node)

		evicted = test.Pod(podOptions)
		ExpectApplied(ctx, env.Client, evicted)
		ExpectManualBinding(ctx, env.Client, evicted, node)
		ExpectReconcileSucceeded(ctx, podStateController, client.ObjectKeyFromObject(evicted))
	})

	rebootNode := func() {
		GinkgoHelper()
		ExpectRebooting(ctx, env.Client, env.Clock, v1.RebootReasonRequested, nodeClaim, node)
	}
	syncState := func() {
		GinkgoHelper()
		ExpectReconcileSucceeded(ctx, nodeClaimStateController, client.ObjectKeyFromObject(nodeClaim))
		ExpectReconcileSucceeded(ctx, nodeStateController, client.ObjectKeyFromObject(node))
		ExpectReconcileSucceeded(ctx, podStateController, client.ObjectKeyFromObject(evicted))
	}

	It("should schedule a pod to a rebooting node that fits once the node's terminating pods are gone", func() {
		rebootNode()
		ExpectDeletionTimestampSet(ctx, env.Client, evicted)
		syncState()

		pod := test.UnschedulablePod(podOptions)
		ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
		Expect(ExpectScheduled(ctx, env.Client, pod).Name).To(Equal(node.Name))
		Expect(cloudProvider.CreateCalls).To(BeEmpty())
	})
	It("should keep excluding a rebooting node's terminating pods after its NodeClaim is updated", func() {
		rebootNode()
		ExpectDeletionTimestampSet(ctx, env.Client, evicted)
		syncState()
		ExpectRebooting(ctx, env.Client, env.Clock, v1.RebootReasonIssued, nodeClaim, node)
		syncState()

		pod := test.UnschedulablePod(podOptions)
		ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
		Expect(ExpectScheduled(ctx, env.Client, pod).Name).To(Equal(node.Name))
		Expect(cloudProvider.CreateCalls).To(BeEmpty())
	})
	It("should ignore the required anti-affinity of a rebooting node's terminating pods", func() {
		antiAffinity := &corev1.Affinity{PodAntiAffinity: &corev1.PodAntiAffinity{RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{{
			LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "ha"}},
			TopologyKey:   corev1.LabelHostname,
		}}}}
		evicted = ExpectExists(ctx, env.Client, evicted)
		ExpectDeleted(ctx, env.Client, evicted)
		ExpectReconcileSucceeded(ctx, podStateController, client.ObjectKeyFromObject(evicted))
		evicted = test.Pod(test.PodOptions{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "ha"}}})
		evicted.Spec.Affinity = antiAffinity
		ExpectApplied(ctx, env.Client, evicted)
		ExpectManualBinding(ctx, env.Client, evicted, node)
		rebootNode()
		ExpectDeletionTimestampSet(ctx, env.Client, evicted)
		syncState()

		pod := test.UnschedulablePod(test.PodOptions{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "ha"}}})
		pod.Spec.Affinity = antiAffinity
		ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
		Expect(ExpectScheduled(ctx, env.Client, pod).Name).To(Equal(node.Name))
		Expect(cloudProvider.CreateCalls).To(BeEmpty())
	})
	It("should keep the required anti-affinity of a pending pod named like a rebooting node's terminating pod", func() {
		antiAffinity := &corev1.Affinity{PodAntiAffinity: &corev1.PodAntiAffinity{RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{{
			LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "ha"}},
			TopologyKey:   corev1.LabelHostname,
		}}}}
		rebootNode()
		ExpectDeletionTimestampSet(ctx, env.Client, evicted)
		syncState()
		// The terminating pod is gone before cluster state sees it, and a replacement with its name (e.g. a StatefulSet
		// pod) is pending.
		ExpectFinalizersRemoved(ctx, env.Client, evicted)
		Expect(env.Client.Delete(ctx, evicted, client.GracePeriodSeconds(0))).To(Succeed())
		ExpectNotFound(ctx, env.Client, evicted)
		replacement := test.UnschedulablePod(test.PodOptions{
			ObjectMeta:           metav1.ObjectMeta{Name: evicted.Name, Namespace: evicted.Namespace, Labels: map[string]string{"app": "ha"}},
			ResourceRequirements: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")}},
		})
		replacement.Spec.Affinity = antiAffinity
		other := test.UnschedulablePod(test.PodOptions{
			ObjectMeta:           metav1.ObjectMeta{Labels: map[string]string{"app": "ha"}},
			ResourceRequirements: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m")}},
		})
		ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, replacement, other)
		Expect(ExpectScheduled(ctx, env.Client, replacement).Name).ToNot(Equal(ExpectScheduled(ctx, env.Client, other).Name))
	})
	It("should keep the required anti-affinity of a terminating pod on a node that isn't rebooting", func() {
		antiAffinity := &corev1.Affinity{PodAntiAffinity: &corev1.PodAntiAffinity{RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{{
			LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "ha"}},
			TopologyKey:   corev1.LabelHostname,
		}}}}
		evicted = ExpectExists(ctx, env.Client, evicted)
		ExpectDeleted(ctx, env.Client, evicted)
		ExpectReconcileSucceeded(ctx, podStateController, client.ObjectKeyFromObject(evicted))
		evicted = test.Pod(test.PodOptions{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "ha"}}})
		evicted.Spec.Affinity = antiAffinity
		ExpectApplied(ctx, env.Client, evicted)
		ExpectManualBinding(ctx, env.Client, evicted, node)
		ExpectDeletionTimestampSet(ctx, env.Client, evicted)
		syncState()

		pod := test.UnschedulablePod(test.PodOptions{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "ha"}}})
		pod.Spec.Affinity = antiAffinity
		ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
		Expect(ExpectScheduled(ctx, env.Client, pod).Name).ToNot(Equal(node.Name))
		Expect(cloudProvider.CreateCalls).To(HaveLen(1))
	})
	It("should keep the zone anti-affinity of a rebooting node's terminating pods", func() {
		antiAffinity := &corev1.Affinity{PodAntiAffinity: &corev1.PodAntiAffinity{RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{{
			LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "ha"}},
			TopologyKey:   corev1.LabelTopologyZone,
		}}}}
		evicted = ExpectExists(ctx, env.Client, evicted)
		ExpectDeleted(ctx, env.Client, evicted)
		ExpectReconcileSucceeded(ctx, podStateController, client.ObjectKeyFromObject(evicted))
		evicted = test.Pod(test.PodOptions{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "ha"}}})
		evicted.Spec.Affinity = antiAffinity
		ExpectApplied(ctx, env.Client, evicted)
		ExpectManualBinding(ctx, env.Client, evicted, node)
		rebootNode()
		ExpectDeletionTimestampSet(ctx, env.Client, evicted)
		syncState()

		zone := node.Labels[corev1.LabelTopologyZone]
		pod := test.UnschedulablePod(test.PodOptions{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "ha"}}})
		pod.Spec.Affinity = antiAffinity
		ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
		scheduled := ExpectScheduled(ctx, env.Client, pod)
		Expect(scheduled.Name).ToNot(Equal(node.Name))
		Expect(scheduled.Labels[corev1.LabelTopologyZone]).ToNot(Equal(zone))
	})
	It("should ignore the host ports of a rebooting node's terminating pods", func() {
		ports := []corev1.ContainerPort{{ContainerPort: 18080, HostPort: 18080, Protocol: corev1.ProtocolTCP}}
		evicted = ExpectExists(ctx, env.Client, evicted)
		ExpectDeleted(ctx, env.Client, evicted)
		ExpectReconcileSucceeded(ctx, podStateController, client.ObjectKeyFromObject(evicted))
		evicted = test.Pod()
		evicted.Spec.Containers[0].Ports = ports
		ExpectApplied(ctx, env.Client, evicted)
		ExpectManualBinding(ctx, env.Client, evicted, node)
		rebootNode()
		ExpectDeletionTimestampSet(ctx, env.Client, evicted)
		syncState()

		pod := test.UnschedulablePod()
		pod.Spec.Containers[0].Ports = ports
		ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
		Expect(ExpectScheduled(ctx, env.Client, pod).Name).To(Equal(node.Name))
		Expect(cloudProvider.CreateCalls).To(BeEmpty())
	})
	It("should keep the host ports of a terminating pod on a node that isn't rebooting", func() {
		ports := []corev1.ContainerPort{{ContainerPort: 18080, HostPort: 18080, Protocol: corev1.ProtocolTCP}}
		evicted = ExpectExists(ctx, env.Client, evicted)
		ExpectDeleted(ctx, env.Client, evicted)
		ExpectReconcileSucceeded(ctx, podStateController, client.ObjectKeyFromObject(evicted))
		evicted = test.Pod()
		evicted.Spec.Containers[0].Ports = ports
		ExpectApplied(ctx, env.Client, evicted)
		ExpectManualBinding(ctx, env.Client, evicted, node)
		ExpectDeletionTimestampSet(ctx, env.Client, evicted)
		syncState()

		pod := test.UnschedulablePod()
		pod.Spec.Containers[0].Ports = ports
		ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
		Expect(ExpectScheduled(ctx, env.Client, pod).Name).ToNot(Equal(node.Name))
		Expect(cloudProvider.CreateCalls).To(HaveLen(1))
	})
	// The node can attach one volume, so a pod with a different volume only fits once the evicted pod's volume is gone.
	bindVolumePod := func() {
		GinkgoHelper()
		ExpectApplied(ctx, env.Client, &storagev1.CSINode{
			ObjectMeta: metav1.ObjectMeta{Name: node.Name},
			Spec: storagev1.CSINodeSpec{Drivers: []storagev1.CSINodeDriver{{
				Name:        csiProvider,
				NodeID:      "fake-node-id",
				Allocatable: &storagev1.VolumeNodeResources{Count: new(int32(1))},
			}}},
		}, test.StorageClass(test.StorageClassOptions{
			ObjectMeta:        metav1.ObjectMeta{Name: "reboot-storage-class"},
			Provisioner:       new(csiProvider),
			VolumeBindingMode: new(storagev1.VolumeBindingWaitForFirstConsumer),
		}))
		ExpectReconcileSucceeded(ctx, nodeStateController, client.ObjectKeyFromObject(node))
		evicted = ExpectExists(ctx, env.Client, evicted)
		ExpectDeleted(ctx, env.Client, evicted)
		ExpectReconcileSucceeded(ctx, podStateController, client.ObjectKeyFromObject(evicted))
		pvc := test.PersistentVolumeClaim(test.PersistentVolumeClaimOptions{StorageClassName: new("reboot-storage-class")})
		ExpectApplied(ctx, env.Client, pvc)
		evicted = test.Pod(test.PodOptions{PersistentVolumeClaims: []string{pvc.Name}})
		ExpectApplied(ctx, env.Client, evicted)
		ExpectManualBinding(ctx, env.Client, evicted, node)
	}
	volumePod := func() *corev1.Pod {
		GinkgoHelper()
		pvc := test.PersistentVolumeClaim(test.PersistentVolumeClaimOptions{StorageClassName: new("reboot-storage-class")})
		ExpectApplied(ctx, env.Client, pvc)
		return test.UnschedulablePod(test.PodOptions{PersistentVolumeClaims: []string{pvc.Name}})
	}
	It("should ignore the volumes of a rebooting node's terminating pods", func() {
		bindVolumePod()
		rebootNode()
		ExpectDeletionTimestampSet(ctx, env.Client, evicted)
		syncState()

		pod := volumePod()
		ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
		Expect(ExpectScheduled(ctx, env.Client, pod).Name).To(Equal(node.Name))
		Expect(cloudProvider.CreateCalls).To(BeEmpty())
	})
	It("should keep the volumes of a terminating pod on a node that isn't rebooting", func() {
		bindVolumePod()
		ExpectDeletionTimestampSet(ctx, env.Client, evicted)
		syncState()

		pod := volumePod()
		ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
		Expect(ExpectScheduled(ctx, env.Client, pod).Name).ToNot(Equal(node.Name))
		Expect(cloudProvider.CreateCalls).To(HaveLen(1))
	})
	It("should count pods that stay on a rebooting node", func() {
		rebootNode()
		syncState()

		pod := test.UnschedulablePod(podOptions)
		ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
		Expect(ExpectScheduled(ctx, env.Client, pod).Name).ToNot(Equal(node.Name))
		Expect(cloudProvider.CreateCalls).To(HaveLen(1))
	})
	It("should count terminating daemonset pods on a rebooting node", func() {
		evicted = ExpectExists(ctx, env.Client, evicted)
		evicted.OwnerReferences = []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "DaemonSet", Name: "ds", UID: "ds-uid", Controller: new(true)}}
		ExpectApplied(ctx, env.Client, evicted)
		rebootNode()
		ExpectDeletionTimestampSet(ctx, env.Client, evicted)
		syncState()

		pod := test.UnschedulablePod(podOptions)
		ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
		Expect(ExpectScheduled(ctx, env.Client, pod).Name).ToNot(Equal(node.Name))
		Expect(cloudProvider.CreateCalls).To(HaveLen(1))
	})
	It("should count terminating pods on a node that isn't rebooting", func() {
		ExpectDeletionTimestampSet(ctx, env.Client, evicted)
		syncState()

		pod := test.UnschedulablePod(podOptions)
		ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pod)
		Expect(ExpectScheduled(ctx, env.Client, pod).Name).ToNot(Equal(node.Name))
		Expect(cloudProvider.CreateCalls).To(HaveLen(1))
	})

	Context("when the reboot drain is blocked", func() {
		var blocker *corev1.Pod
		var pdb *policyv1.PodDisruptionBudget
		dbLabels := map[string]string{"app": "db"}
		dbPodOptions := test.PodOptions{
			ObjectMeta: metav1.ObjectMeta{Labels: dbLabels},
			ResourceRequirements: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("250m")},
			},
		}

		BeforeEach(func() {
			// Replace the 1500m fixture pod with a smaller evicted pod and an active PDB-covered sibling
			// so the node has ample room for both evicted and unrelated pending pods unless treated as blocked.
			evicted = ExpectExists(ctx, env.Client, evicted)
			ExpectFinalizersRemoved(ctx, env.Client, evicted)
			ExpectDeleted(ctx, env.Client, evicted)
			ExpectReconcileSucceeded(ctx, podStateController, client.ObjectKeyFromObject(evicted))

			evicted = test.Pod(dbPodOptions)
			blocker = test.Pod(dbPodOptions)
			pdb = test.PodDisruptionBudget(test.PDBOptions{
				Labels:         dbLabels,
				MaxUnavailable: new(intstr.FromInt32(1)),
				Status: &policyv1.PodDisruptionBudgetStatus{
					ObservedGeneration: 1,
					DisruptionsAllowed: 0,
				},
			})
			ExpectApplied(ctx, env.Client, evicted, blocker, pdb)
			ExpectManualBinding(ctx, env.Client, evicted, node)
			ExpectManualBinding(ctx, env.Client, blocker, node)
			ExpectReconcileSucceeded(ctx, podStateController, client.ObjectKeyFromObject(blocker))
		})

		It("should launch a new node for a pending PDB pod when an unbounded reboot drain is blocked by the PDB", func() {
			rebootNode()
			ExpectDeletionTimestampSet(ctx, env.Client, evicted)
			syncState()

			pending := test.UnschedulablePod(dbPodOptions)
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pending)
			Expect(ExpectScheduled(ctx, env.Client, pending).Name).ToNot(Equal(node.Name))
			Expect(cloudProvider.CreateCalls).To(HaveLen(1))
		})

		It("should launch a new node for an unrelated pending pod while the reboot drain is blocked", func() {
			rebootNode()
			ExpectDeletionTimestampSet(ctx, env.Client, evicted)
			syncState()

			unrelated := test.UnschedulablePod(test.PodOptions{
				ResourceRequirements: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("250m")},
				},
			})
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, unrelated)
			Expect(ExpectScheduled(ctx, env.Client, unrelated).Name).ToNot(Equal(node.Name))
			Expect(cloudProvider.CreateCalls).To(HaveLen(1))
		})

		It("should exclude a drain-blocked RebootRequested node even before the reboot taint reaches the node", func() {
			nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
			nodeClaim.StatusConditions(status.WithClock(env.Clock)).SetTrueWithReason(v1.ConditionTypeRebooting, v1.RebootReasonRequested, "rebooting")
			ExpectApplied(ctx, env.Client, nodeClaim)
			ExpectDeletionTimestampSet(ctx, env.Client, evicted)
			syncState()

			pending := test.UnschedulablePod(dbPodOptions)
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pending)
			Expect(ExpectScheduled(ctx, env.Client, pending).Name).ToNot(Equal(node.Name))
			Expect(cloudProvider.CreateCalls).To(HaveLen(1))
		})

		It("should resume modeling the node as returning once the PDB allows disruptions", func() {
			rebootNode()
			ExpectDeletionTimestampSet(ctx, env.Client, evicted)
			syncState()

			pdb = ExpectExists(ctx, env.Client, pdb)
			pdb.Status.DisruptionsAllowed = 1
			Expect(env.Client.Status().Update(ctx, pdb)).To(Succeed())

			pending := test.UnschedulablePod(dbPodOptions)
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pending)
			Expect(ExpectScheduled(ctx, env.Client, pending).Name).To(Equal(node.Name))
			Expect(cloudProvider.CreateCalls).To(BeEmpty())
		})

		It("should resume modeling the node as returning once the blocking pod is terminating", func() {
			rebootNode()
			ExpectDeletionTimestampSet(ctx, env.Client, evicted)
			ExpectDeletionTimestampSet(ctx, env.Client, blocker)
			syncState()
			ExpectReconcileSucceeded(ctx, podStateController, client.ObjectKeyFromObject(blocker))

			pending := test.UnschedulablePod(dbPodOptions)
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pending)
			Expect(ExpectScheduled(ctx, env.Client, pending).Name).To(Equal(node.Name))
			Expect(cloudProvider.CreateCalls).To(BeEmpty())
		})

		It("should resume modeling the node as returning once RebootIssued is reached", func() {
			rebootNode()
			ExpectDeletionTimestampSet(ctx, env.Client, evicted)
			syncState()
			ExpectRebooting(ctx, env.Client, env.Clock, v1.RebootReasonIssued, nodeClaim, node)
			syncState()

			pending := test.UnschedulablePod(dbPodOptions)
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pending)
			Expect(ExpectScheduled(ctx, env.Client, pending).Name).To(Equal(node.Name))
			Expect(cloudProvider.CreateCalls).To(BeEmpty())
		})

		It("should resume modeling the node as returning once pre-bootID is recorded (issuing after drain)", func() {
			rebootNode()
			nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
			nodeClaim.Annotations = lo.Assign(nodeClaim.Annotations, map[string]string{v1.RebootPreBootIDAnnotationKey: "boot-1"})
			ExpectApplied(ctx, env.Client, nodeClaim)
			ExpectDeletionTimestampSet(ctx, env.Client, evicted)
			syncState()

			pending := test.UnschedulablePod(dbPodOptions)
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pending)
			Expect(ExpectScheduled(ctx, env.Client, pending).Name).To(Equal(node.Name))
			Expect(cloudProvider.CreateCalls).To(BeEmpty())
		})

		It("should treat a RebootRequested node as blocked when an active pod carries do-not-disrupt", func() {
			Expect(env.Client.Delete(ctx, pdb)).To(Succeed())
			blocker = ExpectExists(ctx, env.Client, blocker)
			blocker.Annotations = lo.Assign(blocker.Annotations, map[string]string{v1.DoNotDisruptAnnotationKey: "true"})
			ExpectApplied(ctx, env.Client, blocker)
			rebootNode()
			ExpectDeletionTimestampSet(ctx, env.Client, evicted)
			syncState()

			pending := test.UnschedulablePod(dbPodOptions)
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pending)
			Expect(ExpectScheduled(ctx, env.Client, pending).Name).ToNot(Equal(node.Name))
			Expect(cloudProvider.CreateCalls).To(HaveLen(1))
		})

		It("should block for active duration-based do-not-disrupt and resume returning once elapsed", func() {
			Expect(env.Client.Delete(ctx, pdb)).To(Succeed())
			blocker = ExpectExists(ctx, env.Client, blocker)
			blocker.Annotations = lo.Assign(blocker.Annotations, map[string]string{v1.DoNotDisruptAnnotationKey: "5m"})
			blocker.Status.StartTime = &metav1.Time{Time: env.Clock.Now()}
			ExpectApplied(ctx, env.Client, blocker)
			rebootNode()
			ExpectDeletionTimestampSet(ctx, env.Client, evicted)
			syncState()

			pending := test.UnschedulablePod(dbPodOptions)
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pending)
			Expect(ExpectScheduled(ctx, env.Client, pending).Name).ToNot(Equal(node.Name))
			Expect(cloudProvider.CreateCalls).To(HaveLen(1))

			cloudProvider.Reset()
			env.Clock.Step(6 * time.Minute)
			pendingAfter := test.UnschedulablePod(dbPodOptions)
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pendingAfter)
			Expect(ExpectScheduled(ctx, env.Client, pendingAfter).Name).To(Equal(node.Name))
			Expect(cloudProvider.CreateCalls).To(BeEmpty())
		})

		It("should treat a bounded graceful reboot as blocked before deleteByDeadline and returning inside the window", func() {
			nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
			nodeClaim.Annotations = lo.Assign(nodeClaim.Annotations, map[string]string{v1.RebootTerminationGracePeriodAnnotationKey: "1m"})
			ExpectApplied(ctx, env.Client, nodeClaim)
			blocker = ExpectExists(ctx, env.Client, blocker)
			blocker.Spec.TerminationGracePeriodSeconds = new(int64(30))
			ExpectApplied(ctx, env.Client, blocker)
			rebootNode()
			ExpectDeletionTimestampSet(ctx, env.Client, evicted)
			syncState()

			pending := test.UnschedulablePod(dbPodOptions)
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pending)
			Expect(ExpectScheduled(ctx, env.Client, pending).Name).ToNot(Equal(node.Name))
			Expect(cloudProvider.CreateCalls).To(HaveLen(1))

			// Inside the deleteByDeadline window (deadline 1m - pod grace 30s = 30s), PDB no longer blocks removal.
			cloudProvider.Reset()
			env.Clock.Step(35 * time.Second)
			pendingAfter := test.UnschedulablePod(dbPodOptions)
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pendingAfter)
			Expect(ExpectScheduled(ctx, env.Client, pendingAfter).Name).To(Equal(node.Name))
			Expect(cloudProvider.CreateCalls).To(BeEmpty())
		})

		It("should treat do-not-disrupt as blocked before deleteByDeadline and returning inside the window", func() {
			Expect(env.Client.Delete(ctx, pdb)).To(Succeed())
			nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
			nodeClaim.Annotations = lo.Assign(nodeClaim.Annotations, map[string]string{v1.RebootTerminationGracePeriodAnnotationKey: "1m"})
			ExpectApplied(ctx, env.Client, nodeClaim)
			blocker = ExpectExists(ctx, env.Client, blocker)
			blocker.Annotations = lo.Assign(blocker.Annotations, map[string]string{v1.DoNotDisruptAnnotationKey: "true"})
			blocker.Spec.TerminationGracePeriodSeconds = new(int64(30))
			ExpectApplied(ctx, env.Client, blocker)
			rebootNode()
			ExpectDeletionTimestampSet(ctx, env.Client, evicted)
			syncState()

			pending := test.UnschedulablePod(dbPodOptions)
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pending)
			Expect(ExpectScheduled(ctx, env.Client, pending).Name).ToNot(Equal(node.Name))
			Expect(cloudProvider.CreateCalls).To(HaveLen(1))

			cloudProvider.Reset()
			env.Clock.Step(35 * time.Second)
			pendingAfter := test.UnschedulablePod(dbPodOptions)
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pendingAfter)
			Expect(ExpectScheduled(ctx, env.Client, pendingAfter).Name).To(Equal(node.Name))
			Expect(cloudProvider.CreateCalls).To(BeEmpty())
		})

		It("should exempt a forceful (0s) reboot even when a blocking PDB is present", func() {
			nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
			nodeClaim.Annotations = lo.Assign(nodeClaim.Annotations, map[string]string{v1.RebootTerminationGracePeriodAnnotationKey: "0s"})
			ExpectApplied(ctx, env.Client, nodeClaim)
			rebootNode()
			ExpectDeletionTimestampSet(ctx, env.Client, evicted)
			syncState()

			pending := test.UnschedulablePod(dbPodOptions)
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pending)
			Expect(ExpectScheduled(ctx, env.Client, pending).Name).To(Equal(node.Name))
			Expect(cloudProvider.CreateCalls).To(BeEmpty())
		})

		It("should not treat a fence-tolerating pod's PDB as blocking the drain", func() {
			blocker = ExpectExists(ctx, env.Client, blocker)
			blocker.Spec.Tolerations = []corev1.Toleration{{
				Key:      v1.RebootingNoScheduleTaint.Key,
				Operator: corev1.TolerationOpEqual,
				Value:    v1.RebootingNoScheduleTaint.Value,
				Effect:   v1.RebootingNoScheduleTaint.Effect,
			}}
			ExpectApplied(ctx, env.Client, blocker)
			rebootNode()
			ExpectDeletionTimestampSet(ctx, env.Client, evicted)
			syncState()

			pending := test.UnschedulablePod(dbPodOptions)
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pending)
			Expect(ExpectScheduled(ctx, env.Client, pending).Name).To(Equal(node.Name))
			Expect(cloudProvider.CreateCalls).To(BeEmpty())
		})

		It("should allow a fence-tolerating pending pod onto real current capacity only, not terminating pod capacity", func() {
			// Replace evicted with a 1500m terminating pod so 2000m allocatable leaves 250m free currently
			// (blocker uses 250m, evicted uses 1500m), enough for 200m but not for 1000m.
			evicted = ExpectExists(ctx, env.Client, evicted)
			ExpectFinalizersRemoved(ctx, env.Client, evicted)
			ExpectDeleted(ctx, env.Client, evicted)
			ExpectReconcileSucceeded(ctx, podStateController, client.ObjectKeyFromObject(evicted))
			evicted = test.Pod(test.PodOptions{
				ResourceRequirements: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1500m")},
				},
			})
			ExpectApplied(ctx, env.Client, evicted)
			ExpectManualBinding(ctx, env.Client, evicted, node)
			rebootNode()
			ExpectDeletionTimestampSet(ctx, env.Client, evicted)
			syncState()

			fenceToleration := []corev1.Toleration{{
				Key:      v1.RebootingNoScheduleTaint.Key,
				Operator: corev1.TolerationOpEqual,
				Value:    v1.RebootingNoScheduleTaint.Value,
				Effect:   v1.RebootingNoScheduleTaint.Effect,
			}}
			tooLarge := test.UnschedulablePod(test.PodOptions{
				Tolerations: fenceToleration,
				ResourceRequirements: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1000m")},
				},
			})
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, tooLarge)
			Expect(ExpectScheduled(ctx, env.Client, tooLarge).Name).ToNot(Equal(node.Name))
			Expect(cloudProvider.CreateCalls).To(HaveLen(1))

			cloudProvider.Reset()
			fitsNow := test.UnschedulablePod(test.PodOptions{
				Tolerations: fenceToleration,
				ResourceRequirements: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("200m")},
				},
			})
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, fitsNow)
			Expect(ExpectScheduled(ctx, env.Client, fitsNow).Name).To(Equal(node.Name))
			Expect(cloudProvider.CreateCalls).To(BeEmpty())
		})

		It("should treat PDB-blocked DaemonSet and disruption-taint-tolerating pods as blocking the drain", func() {
			blocker = ExpectExists(ctx, env.Client, blocker)
			blocker.OwnerReferences = []metav1.OwnerReference{{
				APIVersion: "apps/v1", Kind: "DaemonSet", Name: "ds", UID: "ds-uid", Controller: new(true),
			}}
			blocker.Spec.Tolerations = []corev1.Toleration{{
				Key:      v1.DisruptedNoScheduleTaint.Key,
				Operator: corev1.TolerationOpEqual,
				Value:    v1.DisruptedNoScheduleTaint.Value,
				Effect:   v1.DisruptedNoScheduleTaint.Effect,
			}}
			ExpectApplied(ctx, env.Client, blocker)
			rebootNode()
			ExpectDeletionTimestampSet(ctx, env.Client, evicted)
			syncState()

			pending := test.UnschedulablePod(dbPodOptions)
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pending)
			Expect(ExpectScheduled(ctx, env.Client, pending).Name).ToNot(Equal(node.Name))
			Expect(cloudProvider.CreateCalls).To(HaveLen(1))
		})

		It("should respect UnhealthyPodEvictionPolicy AlwaysAllow on unhealthy blocking pods", func() {
			if env.Version.Minor() < 27 {
				Skip("PDB UnhealthyPodEvictionPolicy is only supported in 1.27+")
			}
			pdb = ExpectExists(ctx, env.Client, pdb)
			pdb.Spec.UnhealthyPodEvictionPolicy = new(policyv1.AlwaysAllow)
			ExpectApplied(ctx, env.Client, pdb)
			blocker = ExpectExists(ctx, env.Client, blocker)
			blocker.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse}}
			Expect(env.Client.Status().Update(ctx, blocker)).To(Succeed())
			rebootNode()
			ExpectDeletionTimestampSet(ctx, env.Client, evicted)
			syncState()

			pending := test.UnschedulablePod(dbPodOptions)
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pending)
			Expect(ExpectScheduled(ctx, env.Client, pending).Name).To(Equal(node.Name))
			Expect(cloudProvider.CreateCalls).To(BeEmpty())
		})

		It("should treat multiple matching PDBs as blocking even when each allows disruptions", func() {
			pdb = ExpectExists(ctx, env.Client, pdb)
			pdb.Status.DisruptionsAllowed = 1
			Expect(env.Client.Status().Update(ctx, pdb)).To(Succeed())
			pdb2 := test.PodDisruptionBudget(test.PDBOptions{
				Labels:         dbLabels,
				MaxUnavailable: new(intstr.FromInt32(1)),
				Status:         &policyv1.PodDisruptionBudgetStatus{ObservedGeneration: 1, DisruptionsAllowed: 1},
			})
			ExpectApplied(ctx, env.Client, pdb2)
			rebootNode()
			ExpectDeletionTimestampSet(ctx, env.Client, evicted)
			syncState()

			pending := test.UnschedulablePod(dbPodOptions)
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pending)
			Expect(ExpectScheduled(ctx, env.Client, pending).Name).ToNot(Equal(node.Name))
			Expect(cloudProvider.CreateCalls).To(HaveLen(1))
		})

		It("should keep hostname anti-affinity of a terminating pod on a drain-blocked node", func() {
			antiAffinity := &corev1.Affinity{PodAntiAffinity: &corev1.PodAntiAffinity{RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{{
				LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "ha"}},
				TopologyKey:   corev1.LabelHostname,
			}}}}
			evicted = ExpectExists(ctx, env.Client, evicted)
			ExpectFinalizersRemoved(ctx, env.Client, evicted)
			ExpectDeleted(ctx, env.Client, evicted)
			ExpectReconcileSucceeded(ctx, podStateController, client.ObjectKeyFromObject(evicted))
			evicted = test.Pod(test.PodOptions{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "ha"}},
				ResourceRequirements: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("250m")},
				},
			})
			evicted.Spec.Affinity = antiAffinity
			ExpectApplied(ctx, env.Client, evicted)
			ExpectManualBinding(ctx, env.Client, evicted, node)
			rebootNode()
			ExpectDeletionTimestampSet(ctx, env.Client, evicted)
			syncState()

			pending := test.UnschedulablePod(test.PodOptions{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "ha"}},
				Tolerations: []corev1.Toleration{{
					Key:      v1.RebootingNoScheduleTaint.Key,
					Operator: corev1.TolerationOpEqual,
					Value:    v1.RebootingNoScheduleTaint.Value,
					Effect:   v1.RebootingNoScheduleTaint.Effect,
				}},
				ResourceRequirements: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("250m")},
				},
			})
			pending.Spec.Affinity = antiAffinity
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pending)
			Expect(ExpectScheduled(ctx, env.Client, pending).Name).ToNot(Equal(node.Name))
			Expect(cloudProvider.CreateCalls).To(HaveLen(1))
		})

		It("should keep host ports of a terminating pod on a drain-blocked node", func() {
			ports := []corev1.ContainerPort{{ContainerPort: 18080, HostPort: 18080, Protocol: corev1.ProtocolTCP}}
			evicted = ExpectExists(ctx, env.Client, evicted)
			ExpectFinalizersRemoved(ctx, env.Client, evicted)
			ExpectDeleted(ctx, env.Client, evicted)
			ExpectReconcileSucceeded(ctx, podStateController, client.ObjectKeyFromObject(evicted))
			evicted = test.Pod(test.PodOptions{
				ResourceRequirements: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("250m")},
				},
			})
			evicted.Spec.Containers[0].Ports = ports
			ExpectApplied(ctx, env.Client, evicted)
			ExpectManualBinding(ctx, env.Client, evicted, node)
			rebootNode()
			ExpectDeletionTimestampSet(ctx, env.Client, evicted)
			syncState()

			pending := test.UnschedulablePod(test.PodOptions{
				Tolerations: []corev1.Toleration{{
					Key:      v1.RebootingNoScheduleTaint.Key,
					Operator: corev1.TolerationOpEqual,
					Value:    v1.RebootingNoScheduleTaint.Value,
					Effect:   v1.RebootingNoScheduleTaint.Effect,
				}},
				ResourceRequirements: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("250m")},
				},
			})
			pending.Spec.Containers[0].Ports = ports
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pending)
			Expect(ExpectScheduled(ctx, env.Client, pending).Name).ToNot(Equal(node.Name))
			Expect(cloudProvider.CreateCalls).To(HaveLen(1))
		})

		It("should keep volumes of a terminating pod on a drain-blocked node", func() {
			bindVolumePod()
			rebootNode()
			ExpectDeletionTimestampSet(ctx, env.Client, evicted)
			syncState()

			pending := volumePod()
			pending.Spec.Tolerations = []corev1.Toleration{{
				Key:      v1.RebootingNoScheduleTaint.Key,
				Operator: corev1.TolerationOpEqual,
				Value:    v1.RebootingNoScheduleTaint.Value,
				Effect:   v1.RebootingNoScheduleTaint.Effect,
			}}
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pending)
			Expect(ExpectScheduled(ctx, env.Client, pending).Name).ToNot(Equal(node.Name))
			Expect(cloudProvider.CreateCalls).To(HaveLen(1))
		})

		It("should continue counting a drain-blocked rebooting node against NodePool limits", func() {
			node = ExpectExists(ctx, env.Client, node)
			node.Status.Capacity = corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("2"),
				corev1.ResourceMemory: resource.MustParse("8Gi"),
				corev1.ResourcePods:   resource.MustParse("110"),
			}
			Expect(env.Client.Status().Update(ctx, node)).To(Succeed())
			nodePool = ExpectExists(ctx, env.Client, nodePool)
			nodePool.Spec.Limits = v1.Limits{corev1.ResourceCPU: resource.MustParse("2")}
			ExpectApplied(ctx, env.Client, nodePool)
			rebootNode()
			ExpectDeletionTimestampSet(ctx, env.Client, evicted)
			syncState()

			pending := test.UnschedulablePod(dbPodOptions)
			ExpectProvisioned(ctx, env.Client, cluster, cloudProvider, prov, pending)
			Expect(cloudProvider.CreateCalls).To(BeEmpty())
			Expect(ExpectExists(ctx, env.Client, pending).Spec.NodeName).To(BeEmpty())
		})
	})
})
