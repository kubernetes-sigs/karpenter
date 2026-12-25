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

package lifecycle_test

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	cloudproviderapi "k8s.io/cloud-provider/api"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider/fake"
	"sigs.k8s.io/karpenter/pkg/events"
	"sigs.k8s.io/karpenter/pkg/test"
	. "sigs.k8s.io/karpenter/pkg/test/expectations"
)

var _ = Describe("Initialization", func() {
	var nodePool *v1.NodePool

	BeforeEach(func() {
		nodePool = test.NodePool()
	})
	DescribeTable(
		"Initialization",
		func(isNodeClaimManaged bool) {
			nodeClaimOpts := []v1.NodeClaim{{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						v1.NodePoolLabelKey: nodePool.Name,
					},
				},
				Spec: v1.NodeClaimSpec{
					Resources: v1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("2"),
							corev1.ResourceMemory: resource.MustParse("50Mi"),
							corev1.ResourcePods:   resource.MustParse("5"),
						},
					},
				},
			}}
			if !isNodeClaimManaged {
				nodeClaimOpts = append(nodeClaimOpts, v1.NodeClaim{
					Spec: v1.NodeClaimSpec{
						NodeClassRef: &v1.NodeClassReference{
							Group: "karpenter.test.sh",
							Kind:  "UnmanagedNodeClass",
							Name:  "default",
						},
					},
				})
			}
			nodeClaim := test.NodeClaim(nodeClaimOpts...)
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim)
			ExpectObjectReconciled(ctx, env.Client, nodeClaimController, nodeClaim)
			nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)

			node := test.Node(test.NodeOptions{
				ProviderID: nodeClaim.Status.ProviderID,
				Taints:     []corev1.Taint{v1.UnregisteredNoExecuteTaint},
			})
			ExpectApplied(ctx, env.Client, node)

			ExpectObjectReconciled(ctx, env.Client, nodeClaimController, nodeClaim)
			ExpectMakeNodesReady(ctx, env.Client, env.Clock, node) // Remove the not-ready taint

			// If we're testing that Karpenter correctly ignores unmanaged NodeClaims, we must set the registered
			// status condition manually since the registration sub-reconciler should also ignore it.
			if !isNodeClaimManaged {
				nodeClaim.StatusConditions().SetTrue(v1.ConditionTypeRegistered)
				ExpectApplied(ctx, env.Client, nodeClaim)
			}

			nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
			Expect(nodeClaim.StatusConditions().Get(v1.ConditionTypeRegistered).IsTrue()).To(BeTrue())
			Expect(nodeClaim.StatusConditions().Get(v1.ConditionTypeInitialized).IsUnknown()).To(BeTrue())

			node = ExpectExists(ctx, env.Client, node)
			node.Status.Capacity = corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("10"),
				corev1.ResourceMemory: resource.MustParse("100Mi"),
				corev1.ResourcePods:   resource.MustParse("110"),
			}
			node.Status.Allocatable = corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("8"),
				corev1.ResourceMemory: resource.MustParse("80Mi"),
				corev1.ResourcePods:   resource.MustParse("110"),
			}
			ExpectApplied(ctx, env.Client, node)
			ExpectObjectReconciled(ctx, env.Client, nodeClaimController, nodeClaim)

			nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
			Expect(nodeClaim.StatusConditions().Get(v1.ConditionTypeRegistered).IsTrue()).To(BeTrue())
			Expect(nodeClaim.StatusConditions().Get(v1.ConditionTypeInitialized).IsTrue()).To(Equal(isNodeClaimManaged))
		},
		Entry("should consider the NodeClaim initialized when all initialization conditions are met", true),
		Entry("should ignore NodeClaims which aren't managed by this Karpenter instance", false),
	)
	It("shouldn't consider the nodeClaim initialized when it has not registered", func() {
		nodeClaim := test.NodeClaim()
		ExpectApplied(ctx, env.Client, nodePool, nodeClaim)
		ExpectObjectReconciled(ctx, env.Client, nodeClaimController, nodeClaim)
		nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)

		node1 := test.Node(test.NodeOptions{
			ProviderID: nodeClaim.Status.ProviderID,
		})
		node2 := test.Node(test.NodeOptions{
			ProviderID: nodeClaim.Status.ProviderID,
		})
		ExpectApplied(ctx, env.Client, node1, node2)

		// does not error but will not be registered because this reconcile returned multiple nodes
		ExpectObjectReconciled(ctx, env.Client, nodeClaimController, nodeClaim)
		ExpectMakeNodesReady(ctx, env.Client, env.Clock, node1, node2) // Remove the not-ready taint

		nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
		Expect(ExpectStatusConditionExists(nodeClaim, v1.ConditionTypeRegistered).Status).To(Equal(metav1.ConditionFalse))
		Expect(ExpectStatusConditionExists(nodeClaim, v1.ConditionTypeInitialized).Status).To(Equal(metav1.ConditionUnknown))

		node1 = ExpectExists(ctx, env.Client, node1)
		node1.Status.Capacity = corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("10"),
			corev1.ResourceMemory: resource.MustParse("100Mi"),
			corev1.ResourcePods:   resource.MustParse("110"),
		}
		node1.Status.Allocatable = corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("8"),
			corev1.ResourceMemory: resource.MustParse("80Mi"),
			corev1.ResourcePods:   resource.MustParse("110"),
		}
		node2 = ExpectExists(ctx, env.Client, node2)
		node2.Status.Capacity = corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("10"),
			corev1.ResourceMemory: resource.MustParse("100Mi"),
			corev1.ResourcePods:   resource.MustParse("110"),
		}
		node2.Status.Allocatable = corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("8"),
			corev1.ResourceMemory: resource.MustParse("80Mi"),
			corev1.ResourcePods:   resource.MustParse("110"),
		}
		ExpectApplied(ctx, env.Client, node1, node2)
		ExpectObjectReconciled(ctx, env.Client, nodeClaimController, nodeClaim)

		nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
		Expect(ExpectStatusConditionExists(nodeClaim, v1.ConditionTypeRegistered).Status).To(Equal(metav1.ConditionFalse))
		Expect(ExpectStatusConditionExists(nodeClaim, v1.ConditionTypeInitialized).Status).To(Equal(metav1.ConditionUnknown))
	})
	It("should add the initialization label to the node when the nodeClaim is initialized", func() {
		nodeClaim := test.NodeClaim(v1.NodeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Labels: map[string]string{
					v1.NodePoolLabelKey: nodePool.Name,
				},
			},
			Spec: v1.NodeClaimSpec{
				Resources: v1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("2"),
						corev1.ResourceMemory: resource.MustParse("50Mi"),
						corev1.ResourcePods:   resource.MustParse("5"),
					},
				},
			},
		})
		ExpectApplied(ctx, env.Client, nodePool, nodeClaim)
		ExpectObjectReconciled(ctx, env.Client, nodeClaimController, nodeClaim)
		nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)

		node := test.Node(test.NodeOptions{
			ProviderID: nodeClaim.Status.ProviderID,
			Capacity: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("10"),
				corev1.ResourceMemory: resource.MustParse("100Mi"),
				corev1.ResourcePods:   resource.MustParse("110"),
			},
			Allocatable: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("8"),
				corev1.ResourceMemory: resource.MustParse("80Mi"),
				corev1.ResourcePods:   resource.MustParse("110"),
			},
			Taints: []corev1.Taint{v1.UnregisteredNoExecuteTaint},
		})
		ExpectApplied(ctx, env.Client, node)
		ExpectObjectReconciled(ctx, env.Client, nodeClaimController, nodeClaim)
		ExpectMakeNodesReady(ctx, env.Client, env.Clock, node) // Remove the not-ready taint
		ExpectObjectReconciled(ctx, env.Client, nodeClaimController, nodeClaim)

		node = ExpectExists(ctx, env.Client, node)
		Expect(node.Labels).To(HaveKeyWithValue(v1.NodeInitializedLabelKey, "true"))
	})
	It("should not initialize a node while its NodeClaim is rebooting", func() {
		nodeClaim := test.NodeClaim(v1.NodeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Labels: map[string]string{
					v1.NodePoolLabelKey: nodePool.Name,
				},
			},
			Spec: v1.NodeClaimSpec{
				Resources: v1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("2"),
						corev1.ResourceMemory: resource.MustParse("50Mi"),
						corev1.ResourcePods:   resource.MustParse("5"),
					},
				},
			},
		})
		// Commit a reboot before the node would otherwise initialize.
		nodeClaim.StatusConditions().SetTrueWithReason(v1.ConditionTypeRebooting, v1.RebootReasonRequested, "reboot requested")
		ExpectApplied(ctx, env.Client, nodePool, nodeClaim)
		ExpectObjectReconciled(ctx, env.Client, nodeClaimController, nodeClaim)
		nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)

		node := test.Node(test.NodeOptions{
			ProviderID: nodeClaim.Status.ProviderID,
			Capacity: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("10"),
				corev1.ResourceMemory: resource.MustParse("100Mi"),
				corev1.ResourcePods:   resource.MustParse("110"),
			},
			Allocatable: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("8"),
				corev1.ResourceMemory: resource.MustParse("80Mi"),
				corev1.ResourcePods:   resource.MustParse("110"),
			},
			Taints: []corev1.Taint{v1.UnregisteredNoExecuteTaint},
		})
		ExpectApplied(ctx, env.Client, node)
		ExpectObjectReconciled(ctx, env.Client, nodeClaimController, nodeClaim)
		ExpectMakeNodesReady(ctx, env.Client, env.Clock, node) // Remove the not-ready taint
		ExpectObjectReconciled(ctx, env.Client, nodeClaimController, nodeClaim)

		// The reboot guard blocks initialization even though the node is ready and registered.
		node = ExpectExists(ctx, env.Client, node)
		Expect(node.Labels).ToNot(HaveKeyWithValue(v1.NodeInitializedLabelKey, "true"))
		nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
		Expect(nodeClaim.StatusConditions().Get(v1.ConditionTypeInitialized).IsTrue()).To(BeFalse())
	})
	It("should not re-initialize a rebooted node until the pods its reboot deleted finish terminating", func() {
		nodeClaim, node := test.NodeClaimAndNode(v1.NodeClaim{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{v1.NodePoolLabelKey: nodePool.Name}}})
		nodeClaim.StatusConditions().SetTrue(v1.ConditionTypeLaunched)
		nodeClaim.StatusConditions().SetTrue(v1.ConditionTypeRegistered)
		pod := test.Pod(test.PodOptions{NodeName: node.Name, Phase: corev1.PodRunning})
		other := test.Pod(test.PodOptions{NodeName: node.Name, Phase: corev1.PodRunning})
		ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node, pod, other)
		ExpectMakeNodesReady(ctx, env.Client, env.Clock, node)
		// The reboot deleted the pods, and then succeeded.
		ExpectDeletionTimestampSet(ctx, env.Client, pod, other)
		env.Clock.Step(time.Minute)
		ExpectRebootSucceeded(ctx, env.Client, env.Clock, nodeClaim, node)

		ExpectObjectReconciled(ctx, env.Client, nodeClaimController, nodeClaim)
		nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
		Expect(nodeClaim.StatusConditions().Get(v1.ConditionTypeInitialized).Reason).To(Equal("RebootDepartingPodsTerminating"))
		// It keeps waiting however long the pod takes.
		env.Clock.Step(24 * time.Hour)
		ExpectObjectReconciled(ctx, env.Client, nodeClaimController, nodeClaim)
		Expect(ExpectExists(ctx, env.Client, nodeClaim).StatusConditions().Get(v1.ConditionTypeInitialized).Reason).To(Equal("RebootDepartingPodsTerminating"))
		Expect(ExpectExists(ctx, env.Client, node).Labels).ToNot(HaveKey(v1.NodeInitializedLabelKey))
		Expect(ExpectExists(ctx, env.Client, nodeClaim).StatusConditions().Get(v1.ConditionTypeInitialized).Message).To(And(
			ContainSubstring("2 pod(s) deleted before the reboot are still terminating"),
			ContainSubstring(client.ObjectKeyFromObject(pod).String()),
			ContainSubstring(client.ObjectKeyFromObject(other).String()),
		))
		nodeClaimEvents := lo.Filter(recorder.Events(), func(e events.Event, _ int) bool { _, ok := e.InvolvedObject.(*v1.NodeClaim); return ok })
		Expect(lo.Map(nodeClaimEvents, func(e events.Event, _ int) string { return e.Message })).To(ContainElement(ContainSubstring("Waiting to re-initialize after reboot: 2 pod(s)")))
		// The blocking pods' owners see why on the pods themselves.
		podEvents := lo.Filter(recorder.Events(), func(e events.Event, _ int) bool {
			_, ok := e.InvolvedObject.(*corev1.Pod)
			return ok && e.Reason == events.RebootDepartingPodsTerminating
		})
		Expect(lo.Uniq(lo.Map(podEvents, func(e events.Event, _ int) string { return e.InvolvedObject.(*corev1.Pod).Name }))).To(ConsistOf(pod.Name, other.Name))
		Expect(podEvents[0].Message).To(ContainSubstring("Pod deleted before node " + node.Name + " rebooted is still terminating, pending finalizers testing/finalizer, blocking the node from re-initializing"))

		// Kubelet finishes terminating the pods.
		for _, p := range []*corev1.Pod{pod, other} {
			ExpectFinalizersRemoved(ctx, env.Client, p)
			Expect(env.Client.Delete(ctx, p, client.GracePeriodSeconds(0))).To(Succeed())
			ExpectNotFound(ctx, env.Client, p)
		}
		ExpectObjectReconciled(ctx, env.Client, nodeClaimController, nodeClaim)
		Expect(ExpectExists(ctx, env.Client, nodeClaim).StatusConditions().Get(v1.ConditionTypeInitialized).IsTrue()).To(BeTrue())
	})
	It("should re-initialize a rebooted node without waiting on a pod deleted after the reboot succeeded", func() {
		nodeClaim, node := test.NodeClaimAndNode(v1.NodeClaim{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{v1.NodePoolLabelKey: nodePool.Name}}})
		nodeClaim.StatusConditions().SetTrue(v1.ConditionTypeLaunched)
		nodeClaim.StatusConditions().SetTrue(v1.ConditionTypeRegistered)
		// The pod predates the reboot but is deleted only after it succeeded, so it isn't the reboot's.
		pod := test.Pod(test.PodOptions{NodeName: node.Name, Phase: corev1.PodRunning})
		ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node, pod)
		ExpectMakeNodesReady(ctx, env.Client, env.Clock, node)
		// Timestamps are second-granular and the API server stamps the pod with real time, so the reboot succeeds a
		// second after the pod's creation, and the pod is deleted once real time has passed that.
		succeeded := ExpectExists(ctx, env.Client, pod).CreationTimestamp.Add(time.Second)
		env.Clock.SetTime(succeeded)
		ExpectRebootSucceeded(ctx, env.Client, env.Clock, nodeClaim, node)
		Eventually(func() bool { return time.Now().After(succeeded.Add(time.Second)) }).WithTimeout(5 * time.Second).Should(BeTrue())
		ExpectDeletionTimestampSet(ctx, env.Client, pod)

		ExpectObjectReconciled(ctx, env.Client, nodeClaimController, nodeClaim)
		Expect(ExpectExists(ctx, env.Client, nodeClaim).StatusConditions().Get(v1.ConditionTypeInitialized).IsTrue()).To(BeTrue())
	})
	It("should not consider the Node to be initialized when the status of the Node is NotReady", func() {
		nodeClaim := test.NodeClaim(v1.NodeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Labels: map[string]string{
					v1.NodePoolLabelKey: nodePool.Name,
				},
			},
			Spec: v1.NodeClaimSpec{
				Resources: v1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("2"),
						corev1.ResourceMemory: resource.MustParse("50Mi"),
						corev1.ResourcePods:   resource.MustParse("5"),
					},
				},
			},
		})
		ExpectApplied(ctx, env.Client, nodePool, nodeClaim)
		ExpectObjectReconciled(ctx, env.Client, nodeClaimController, nodeClaim)
		nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)

		node := test.Node(test.NodeOptions{
			ProviderID: nodeClaim.Status.ProviderID,
			Capacity: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("10"),
				corev1.ResourceMemory: resource.MustParse("100Mi"),
				corev1.ResourcePods:   resource.MustParse("110"),
			},
			Allocatable: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("8"),
				corev1.ResourceMemory: resource.MustParse("80Mi"),
				corev1.ResourcePods:   resource.MustParse("110"),
			},
			ReadyStatus: corev1.ConditionFalse,
			Taints:      []corev1.Taint{v1.UnregisteredNoExecuteTaint},
		})
		ExpectObjectReconciled(ctx, env.Client, nodeClaimController, nodeClaim)
		ExpectApplied(ctx, env.Client, node)
		ExpectObjectReconciled(ctx, env.Client, nodeClaimController, nodeClaim)

		nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
		Expect(ExpectStatusConditionExists(nodeClaim, v1.ConditionTypeRegistered).Status).To(Equal(metav1.ConditionTrue))
		Expect(ExpectStatusConditionExists(nodeClaim, v1.ConditionTypeInitialized).Status).To(Equal(metav1.ConditionUnknown))
	})
	It("should not consider the Node to be initialized when all requested resources aren't registered", func() {
		nodeClaim := test.NodeClaim(v1.NodeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Labels: map[string]string{
					v1.NodePoolLabelKey: nodePool.Name,
				},
			},
			Spec: v1.NodeClaimSpec{
				Resources: v1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:      resource.MustParse("2"),
						corev1.ResourceMemory:   resource.MustParse("50Mi"),
						corev1.ResourcePods:     resource.MustParse("5"),
						fake.ResourceGPUVendorA: resource.MustParse("1"),
					},
				},
			},
		})
		ExpectApplied(ctx, env.Client, nodePool, nodeClaim)
		ExpectObjectReconciled(ctx, env.Client, nodeClaimController, nodeClaim)
		nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)

		// Update the nodeClaim to add mock the instance type having an extended resource
		nodeClaim.Status.Capacity[fake.ResourceGPUVendorA] = resource.MustParse("2")
		nodeClaim.Status.Allocatable[fake.ResourceGPUVendorA] = resource.MustParse("2")
		ExpectApplied(ctx, env.Client, nodeClaim)

		// Extended resource hasn't registered yet by the daemonset
		node := test.Node(test.NodeOptions{
			ProviderID: nodeClaim.Status.ProviderID,
			Capacity: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("10"),
				corev1.ResourceMemory: resource.MustParse("100Mi"),
				corev1.ResourcePods:   resource.MustParse("110"),
			},
			Allocatable: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("8"),
				corev1.ResourceMemory: resource.MustParse("80Mi"),
				corev1.ResourcePods:   resource.MustParse("110"),
			},
			Taints: []corev1.Taint{v1.UnregisteredNoExecuteTaint},
		})
		ExpectApplied(ctx, env.Client, node)
		ExpectObjectReconciled(ctx, env.Client, nodeClaimController, nodeClaim)
		ExpectMakeNodesReady(ctx, env.Client, env.Clock, node) // Remove the not-ready taint
		ExpectObjectReconciled(ctx, env.Client, nodeClaimController, nodeClaim)

		nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
		Expect(ExpectStatusConditionExists(nodeClaim, v1.ConditionTypeRegistered).Status).To(Equal(metav1.ConditionTrue))
		Expect(ExpectStatusConditionExists(nodeClaim, v1.ConditionTypeInitialized).Status).To(Equal(metav1.ConditionUnknown))
	})
	It("should consider the node to be initialized once all the resources are registered", func() {
		nodeClaim := test.NodeClaim(v1.NodeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Labels: map[string]string{
					v1.NodePoolLabelKey: nodePool.Name,
				},
			},
			Spec: v1.NodeClaimSpec{
				Resources: v1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:      resource.MustParse("2"),
						corev1.ResourceMemory:   resource.MustParse("50Mi"),
						corev1.ResourcePods:     resource.MustParse("5"),
						fake.ResourceGPUVendorA: resource.MustParse("1"),
					},
				},
			},
		})
		ExpectApplied(ctx, env.Client, nodePool, nodeClaim)
		ExpectObjectReconciled(ctx, env.Client, nodeClaimController, nodeClaim)
		nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)

		// Update the nodeClaim to add mock the instance type having an extended resource
		nodeClaim.Status.Capacity[fake.ResourceGPUVendorA] = resource.MustParse("2")
		nodeClaim.Status.Allocatable[fake.ResourceGPUVendorA] = resource.MustParse("2")
		ExpectApplied(ctx, env.Client, nodeClaim)

		// Extended resource hasn't registered yet by the daemonset
		node := test.Node(test.NodeOptions{
			ProviderID: nodeClaim.Status.ProviderID,
			Capacity: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("10"),
				corev1.ResourceMemory: resource.MustParse("100Mi"),
				corev1.ResourcePods:   resource.MustParse("110"),
			},
			Allocatable: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("8"),
				corev1.ResourceMemory: resource.MustParse("80Mi"),
				corev1.ResourcePods:   resource.MustParse("110"),
			},
			Taints: []corev1.Taint{v1.UnregisteredNoExecuteTaint},
		})
		ExpectApplied(ctx, env.Client, node)
		ExpectObjectReconciled(ctx, env.Client, nodeClaimController, nodeClaim)
		ExpectMakeNodesReady(ctx, env.Client, env.Clock, node) // Remove the not-ready taint

		ExpectObjectReconciled(ctx, env.Client, nodeClaimController, nodeClaim)

		nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
		Expect(ExpectStatusConditionExists(nodeClaim, v1.ConditionTypeRegistered).Status).To(Equal(metav1.ConditionTrue))
		Expect(ExpectStatusConditionExists(nodeClaim, v1.ConditionTypeInitialized).Status).To(Equal(metav1.ConditionUnknown))

		// Node now registers the resource
		node = ExpectExists(ctx, env.Client, node)
		node.Status.Capacity[fake.ResourceGPUVendorA] = resource.MustParse("2")
		node.Status.Allocatable[fake.ResourceGPUVendorA] = resource.MustParse("2")
		ExpectApplied(ctx, env.Client, node)

		// Reconcile the nodeClaim and the nodeClaim/Node should now be initialized
		ExpectObjectReconciled(ctx, env.Client, nodeClaimController, nodeClaim)
		nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
		Expect(ExpectStatusConditionExists(nodeClaim, v1.ConditionTypeRegistered).Status).To(Equal(metav1.ConditionTrue))
		Expect(ExpectStatusConditionExists(nodeClaim, v1.ConditionTypeInitialized).Status).To(Equal(metav1.ConditionTrue))
	})
	It("should not consider the Node to be initialized when all startupTaints aren't removed", func() {
		nodeClaim := test.NodeClaim(v1.NodeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Labels: map[string]string{
					v1.NodePoolLabelKey: nodePool.Name,
				},
			},
			Spec: v1.NodeClaimSpec{
				Resources: v1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("2"),
						corev1.ResourceMemory: resource.MustParse("50Mi"),
						corev1.ResourcePods:   resource.MustParse("5"),
					},
				},
				StartupTaints: []corev1.Taint{
					{
						Key:    "custom-startup-taint",
						Effect: corev1.TaintEffectNoSchedule,
						Value:  "custom-startup-value",
					},
					{
						Key:    "other-custom-startup-taint",
						Effect: corev1.TaintEffectNoExecute,
						Value:  "other-custom-startup-value",
					},
				},
			},
		})
		ExpectApplied(ctx, env.Client, nodePool, nodeClaim)
		ExpectObjectReconciled(ctx, env.Client, nodeClaimController, nodeClaim)
		nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)

		node := test.Node(test.NodeOptions{
			ProviderID: nodeClaim.Status.ProviderID,
			Capacity: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("10"),
				corev1.ResourceMemory: resource.MustParse("100Mi"),
				corev1.ResourcePods:   resource.MustParse("110"),
			},
			Allocatable: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("8"),
				corev1.ResourceMemory: resource.MustParse("80Mi"),
				corev1.ResourcePods:   resource.MustParse("110"),
			},
			Taints: []corev1.Taint{v1.UnregisteredNoExecuteTaint},
		})
		ExpectApplied(ctx, env.Client, node)
		ExpectObjectReconciled(ctx, env.Client, nodeClaimController, nodeClaim)
		ExpectMakeNodesReady(ctx, env.Client, env.Clock, node) // Remove the not-ready taint

		// Should add the startup taints to the node
		ExpectObjectReconciled(ctx, env.Client, nodeClaimController, nodeClaim)
		node = ExpectExists(ctx, env.Client, node)
		Expect(node.Spec.Taints).To(ContainElements(
			corev1.Taint{
				Key:    "custom-startup-taint",
				Effect: corev1.TaintEffectNoSchedule,
				Value:  "custom-startup-value",
			},
			corev1.Taint{
				Key:    "other-custom-startup-taint",
				Effect: corev1.TaintEffectNoExecute,
				Value:  "other-custom-startup-value",
			},
		))

		// Shouldn't consider the node ready since the startup taints still exist
		ExpectObjectReconciled(ctx, env.Client, nodeClaimController, nodeClaim)
		nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
		Expect(ExpectStatusConditionExists(nodeClaim, v1.ConditionTypeRegistered).Status).To(Equal(metav1.ConditionTrue))
		Expect(ExpectStatusConditionExists(nodeClaim, v1.ConditionTypeInitialized).Status).To(Equal(metav1.ConditionUnknown))
	})
	It("should consider the Node to be initialized once the startupTaints are removed", func() {
		nodeClaim := test.NodeClaim(v1.NodeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Labels: map[string]string{
					v1.NodePoolLabelKey: nodePool.Name,
				},
			},
			Spec: v1.NodeClaimSpec{
				Resources: v1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("2"),
						corev1.ResourceMemory: resource.MustParse("50Mi"),
						corev1.ResourcePods:   resource.MustParse("5"),
					},
				},
				StartupTaints: []corev1.Taint{
					{
						Key:    "custom-startup-taint",
						Effect: corev1.TaintEffectNoSchedule,
						Value:  "custom-startup-value",
					},
					{
						Key:    "other-custom-startup-taint",
						Effect: corev1.TaintEffectNoExecute,
						Value:  "other-custom-startup-value",
					},
				},
			},
		})
		ExpectApplied(ctx, env.Client, nodePool, nodeClaim)
		ExpectObjectReconciled(ctx, env.Client, nodeClaimController, nodeClaim)
		nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)

		node := test.Node(test.NodeOptions{
			ProviderID: nodeClaim.Status.ProviderID,
			Capacity: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("10"),
				corev1.ResourceMemory: resource.MustParse("100Mi"),
				corev1.ResourcePods:   resource.MustParse("110"),
			},
			Allocatable: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("8"),
				corev1.ResourceMemory: resource.MustParse("80Mi"),
				corev1.ResourcePods:   resource.MustParse("110"),
			},
			Taints: []corev1.Taint{v1.UnregisteredNoExecuteTaint},
		})
		ExpectApplied(ctx, env.Client, node)
		ExpectObjectReconciled(ctx, env.Client, nodeClaimController, nodeClaim)
		ExpectMakeNodesReady(ctx, env.Client, env.Clock, node) // Remove the not-ready taint

		// Shouldn't consider the node ready since the startup taints still exist
		ExpectObjectReconciled(ctx, env.Client, nodeClaimController, nodeClaim)
		nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
		Expect(ExpectStatusConditionExists(nodeClaim, v1.ConditionTypeRegistered).Status).To(Equal(metav1.ConditionTrue))
		Expect(ExpectStatusConditionExists(nodeClaim, v1.ConditionTypeInitialized).Status).To(Equal(metav1.ConditionUnknown))

		node = ExpectExists(ctx, env.Client, node)
		node.Spec.Taints = []corev1.Taint{}
		ExpectApplied(ctx, env.Client, node)

		// nodeClaim should now be ready since all startup taints are removed
		ExpectObjectReconciled(ctx, env.Client, nodeClaimController, nodeClaim)
		nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
		Expect(ExpectStatusConditionExists(nodeClaim, v1.ConditionTypeRegistered).Status).To(Equal(metav1.ConditionTrue))
		Expect(ExpectStatusConditionExists(nodeClaim, v1.ConditionTypeInitialized).Status).To(Equal(metav1.ConditionTrue))
	})
	It("should not consider the Node to be initialized when all ephemeralTaints aren't removed", func() {
		nodeClaim := test.NodeClaim(v1.NodeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Labels: map[string]string{
					v1.NodePoolLabelKey: nodePool.Name,
				},
			},
			Spec: v1.NodeClaimSpec{
				Resources: v1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("2"),
						corev1.ResourceMemory: resource.MustParse("50Mi"),
						corev1.ResourcePods:   resource.MustParse("5"),
					},
				},
				StartupTaints: []corev1.Taint{
					{
						Key:    "custom-startup-taint",
						Effect: corev1.TaintEffectNoSchedule,
						Value:  "custom-startup-value",
					},
					{
						Key:    "other-custom-startup-taint",
						Effect: corev1.TaintEffectNoExecute,
						Value:  "other-custom-startup-value",
					},
				},
			},
		})
		ExpectApplied(ctx, env.Client, nodePool, nodeClaim)
		ExpectObjectReconciled(ctx, env.Client, nodeClaimController, nodeClaim)
		nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)

		node := test.Node(test.NodeOptions{
			ProviderID: nodeClaim.Status.ProviderID,
			Capacity: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("10"),
				corev1.ResourceMemory: resource.MustParse("100Mi"),
				corev1.ResourcePods:   resource.MustParse("110"),
			},
			Allocatable: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("8"),
				corev1.ResourceMemory: resource.MustParse("80Mi"),
				corev1.ResourcePods:   resource.MustParse("110"),
			},
			Taints: []corev1.Taint{
				{
					Key:    corev1.TaintNodeNotReady,
					Effect: corev1.TaintEffectNoSchedule,
				},
				{
					Key:    corev1.TaintNodeUnreachable,
					Effect: corev1.TaintEffectNoSchedule,
				},
				{
					Key:    cloudproviderapi.TaintExternalCloudProvider,
					Effect: corev1.TaintEffectNoSchedule,
					Value:  "true",
				},
				v1.UnregisteredNoExecuteTaint,
			},
		})
		ExpectApplied(ctx, env.Client, node)

		// Shouldn't consider the node ready since the ephemeral taints still exist
		ExpectObjectReconciled(ctx, env.Client, nodeClaimController, nodeClaim)
		nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
		Expect(ExpectStatusConditionExists(nodeClaim, v1.ConditionTypeRegistered).Status).To(Equal(metav1.ConditionTrue))
		Expect(ExpectStatusConditionExists(nodeClaim, v1.ConditionTypeInitialized).Status).To(Equal(metav1.ConditionUnknown))
	})
	It("should consider the Node to be initialized once the ephemeralTaints are removed", func() {
		nodeClaim := test.NodeClaim(v1.NodeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Labels: map[string]string{
					v1.NodePoolLabelKey: nodePool.Name,
				},
			},
			Spec: v1.NodeClaimSpec{
				Resources: v1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("2"),
						corev1.ResourceMemory: resource.MustParse("50Mi"),
						corev1.ResourcePods:   resource.MustParse("5"),
					},
				},
				StartupTaints: []corev1.Taint{
					{
						Key:    "custom-startup-taint",
						Effect: corev1.TaintEffectNoSchedule,
						Value:  "custom-startup-value",
					},
					{
						Key:    "other-custom-startup-taint",
						Effect: corev1.TaintEffectNoExecute,
						Value:  "other-custom-startup-value",
					},
				},
			},
		})
		ExpectApplied(ctx, env.Client, nodePool, nodeClaim)
		ExpectObjectReconciled(ctx, env.Client, nodeClaimController, nodeClaim)
		nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)

		node := test.Node(test.NodeOptions{
			ProviderID: nodeClaim.Status.ProviderID,
			Capacity: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("10"),
				corev1.ResourceMemory: resource.MustParse("100Mi"),
				corev1.ResourcePods:   resource.MustParse("110"),
			},
			Allocatable: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("8"),
				corev1.ResourceMemory: resource.MustParse("80Mi"),
				corev1.ResourcePods:   resource.MustParse("110"),
			},
			Taints: []corev1.Taint{
				{
					Key:    corev1.TaintNodeNotReady,
					Effect: corev1.TaintEffectNoSchedule,
				},
				{
					Key:    corev1.TaintNodeUnreachable,
					Effect: corev1.TaintEffectNoSchedule,
				},
				{
					Key:    cloudproviderapi.TaintExternalCloudProvider,
					Effect: corev1.TaintEffectNoSchedule,
					Value:  "true",
				},
				v1.UnregisteredNoExecuteTaint,
			},
		})
		ExpectApplied(ctx, env.Client, node)

		// Shouldn't consider the node ready since the ephemeral taints still exist
		ExpectObjectReconciled(ctx, env.Client, nodeClaimController, nodeClaim)
		nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
		Expect(ExpectStatusConditionExists(nodeClaim, v1.ConditionTypeRegistered).Status).To(Equal(metav1.ConditionTrue))
		Expect(ExpectStatusConditionExists(nodeClaim, v1.ConditionTypeInitialized).Status).To(Equal(metav1.ConditionUnknown))

		node = ExpectExists(ctx, env.Client, node)
		node.Spec.Taints = []corev1.Taint{}
		ExpectApplied(ctx, env.Client, node)

		// nodeClaim should now be ready since all startup taints are removed
		ExpectObjectReconciled(ctx, env.Client, nodeClaimController, nodeClaim)
		nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
		Expect(ExpectStatusConditionExists(nodeClaim, v1.ConditionTypeRegistered).Status).To(Equal(metav1.ConditionTrue))
		Expect(ExpectStatusConditionExists(nodeClaim, v1.ConditionTypeInitialized).Status).To(Equal(metav1.ConditionTrue))
	})
	It("should not consider the Node to be initialized while a readiness.k8s.io/ taint is present, and initialize once it is removed", func() {
		nodeClaim, node := test.NodeClaimAndNode(v1.NodeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Labels: map[string]string{v1.NodePoolLabelKey: nodePool.Name},
			},
		})
		// NRC independently applies its taint after the node joins.
		node.Spec.Taints = append(node.Spec.Taints, corev1.Taint{
			Key:    "readiness.k8s.io/some-rule",
			Effect: corev1.TaintEffectNoSchedule,
		})

		ExpectApplied(ctx, env.Client, nodePool, nodeClaim)
		ExpectObjectReconciled(ctx, env.Client, nodeClaimController, nodeClaim)
		// Launch reassigns the providerID; sync the node to the post-launch value.
		nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
		node.Spec.ProviderID = nodeClaim.Status.ProviderID
		ExpectApplied(ctx, env.Client, node)
		ExpectObjectReconciled(ctx, env.Client, nodeClaimController, nodeClaim)
		ExpectMakeNodesReady(ctx, env.Client, env.Clock, node) // Remove the not-ready taint

		// Shouldn't consider the node initialized while the NRC taint is present
		ExpectObjectReconciled(ctx, env.Client, nodeClaimController, nodeClaim)
		nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
		Expect(ExpectStatusConditionExists(nodeClaim, v1.ConditionTypeRegistered).Status).To(Equal(metav1.ConditionTrue))
		Expect(ExpectStatusConditionExists(nodeClaim, v1.ConditionTypeInitialized).Status).To(Equal(metav1.ConditionUnknown))

		node = ExpectExists(ctx, env.Client, node)
		node.Spec.Taints = []corev1.Taint{}
		ExpectApplied(ctx, env.Client, node)

		// nodeClaim should now be initialized once the NRC taint is removed
		ExpectObjectReconciled(ctx, env.Client, nodeClaimController, nodeClaim)
		nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
		Expect(ExpectStatusConditionExists(nodeClaim, v1.ConditionTypeRegistered).Status).To(Equal(metav1.ConditionTrue))
		Expect(ExpectStatusConditionExists(nodeClaim, v1.ConditionTypeInitialized).Status).To(Equal(metav1.ConditionTrue))
	})
})
