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

package reboot_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/awslabs/operatorpkg/status"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"sigs.k8s.io/karpenter/pkg/apis"
	v1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/cloudprovider/fake"
	"sigs.k8s.io/karpenter/pkg/controllers/node/termination/terminator"
	"sigs.k8s.io/karpenter/pkg/controllers/nodeclaim/reboot"
	"sigs.k8s.io/karpenter/pkg/controllers/state"
	"sigs.k8s.io/karpenter/pkg/events"
	"sigs.k8s.io/karpenter/pkg/operator/options"
	"sigs.k8s.io/karpenter/pkg/test"
	. "sigs.k8s.io/karpenter/pkg/test/expectations"
	"sigs.k8s.io/karpenter/pkg/test/v1alpha1"
	. "sigs.k8s.io/karpenter/pkg/utils/testing"
)

var ctx context.Context
var rebootController *reboot.Controller
var env *test.Environment
var cloudProvider *fake.CloudProvider
var recorder *test.EventRecorder
var queue *terminator.Queue

func TestAPIs(t *testing.T) {
	ctx = TestContextWithLogger(t)
	RegisterFailHandler(Fail)
	RunSpecs(t, "Reboot")
}

var _ = BeforeSuite(func() {
	env = test.NewEnvironment(
		test.WithCRDs(apis.CRDs...),
		test.WithCRDs(v1alpha1.CRDs...),
		test.WithFieldIndexers(test.NodeClaimProviderIDFieldIndexer(ctx), test.NodeProviderIDFieldIndexer(ctx), test.VolumeAttachmentFieldIndexer(ctx)),
	)
	cloudProvider = fake.NewCloudProvider()
	recorder = test.NewEventRecorder()
	queue = terminator.NewQueue(env.Clock, env.Client, recorder)
	rebootController = reboot.NewController(env.Clock, env.Client, cloudProvider, terminator.NewTerminator(env.Clock, env.Client, queue, recorder), recorder)
})

// nodeClaimDeleteErrorClient fails every NodeClaim delete with err.
type nodeClaimDeleteErrorClient struct {
	client.Client
	err error
}

func (c *nodeClaimDeleteErrorClient) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	if _, ok := obj.(*v1.NodeClaim); ok {
		return c.err
	}
	return c.Client.Delete(ctx, obj, opts...)
}

type staleNodeClient struct {
	client.Client
	node *corev1.Node
}

func (c *staleNodeClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if err := c.Client.List(ctx, list, opts...); err != nil {
		return err
	}
	if nodes, ok := list.(*corev1.NodeList); ok {
		for i := range nodes.Items {
			if nodes.Items[i].Name == c.node.Name {
				nodes.Items[i] = *c.node.DeepCopy()
			}
		}
	}
	return nil
}

// podDeleteErrorClient fails every Pod delete with err, if set.
type podDeleteErrorClient struct {
	client.Client
	err error
}

func (c *podDeleteErrorClient) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	if _, ok := obj.(*corev1.Pod); ok && c.err != nil {
		return c.err
	}
	return c.Client.Delete(ctx, obj, opts...)
}

var _ = AfterSuite(func() {
	Expect(env.Stop()).To(Succeed(), "Failed to stop environment")
})

var _ = Describe("Reboot Lifecycle", func() {
	var nodePool *v1.NodePool
	var nodeClaim *v1.NodeClaim
	var node *corev1.Node

	BeforeEach(func() {
		env.Clock.SetTime(time.Now())
		cloudProvider.Reset()
		recorder.Reset()
		reboot.RebootsTotal.Reset()
		reboot.RebootDurationSeconds.Reset()
		reboot.RebootRecoveryDurationSeconds.Reset()

		nodePool = test.NodePool()
		nodeClaim, node = test.NodeClaimAndNode(v1.NodeClaim{ObjectMeta: metav1.ObjectMeta{
			Labels: map[string]string{v1.NodePoolLabelKey: nodePool.Name},
		}})
		node.Labels[v1.NodePoolLabelKey] = nodePool.Name
		node.Labels[v1.NodeInitializedLabelKey] = "true"
		node.Status.NodeInfo.BootID = "boot-1"
		// Default to forceful reboot; individual specs override as needed.
		nodeClaim.Annotations = lo.Assign(nodeClaim.Annotations, map[string]string{v1.RebootTerminationGracePeriodAnnotationKey: "0s"})
		nodeClaim.StatusConditions().SetTrue(v1.ConditionTypeInitialized)
		nodeClaim.StatusConditions(status.WithClock(env.Clock)).SetTrueWithReason(v1.ConditionTypeRebooting, v1.RebootReasonRequested, "reboot requested")
	})

	AfterEach(func() {
		ExpectCleanedUp(ctx, env.Client)
	})

	hasRebootTaint := func(n *corev1.Node) bool {
		return lo.ContainsBy(n.Spec.Taints, func(t corev1.Taint) bool { return t.MatchTaint(&v1.RebootingNoScheduleTaint) })
	}

	expectInvalidRequest := func(nc *v1.NodeClaim) {
		nc = ExpectExists(ctx, env.Client, nc)
		cond := nc.StatusConditions().Get(v1.ConditionTypeRebooting)
		Expect(cond.IsFalse()).To(BeTrue())
		Expect(cond.Reason).To(Equal(v1.RebootReasonFailed))
		Expect(nc.DeletionTimestamp.IsZero()).To(BeTrue())
		Expect(cloudProvider.RebootCalls).To(BeEmpty())
		ExpectMetricCounterValue(reboot.RebootsTotal, 1, map[string]string{"result": "invalid_request"})
	}

	// A failed post-drain reboot should escalate to NodeClaim replacement.
	expectReplaced := func(nc *v1.NodeClaim, result string) {
		Expect(recorder.Calls(events.RebootFailed)).To(Equal(1))
		ExpectMetricCounterValue(reboot.RebootsTotal, 1, map[string]string{"result": result})
		updated := &v1.NodeClaim{}
		if err := env.Client.Get(ctx, client.ObjectKeyFromObject(nc), updated); err == nil {
			Expect(updated.DeletionTimestamp.IsZero()).To(BeFalse())
			Expect(updated.StatusConditions().Get(v1.ConditionTypeRebooting).IsTrue()).To(BeTrue())
		} else {
			Expect(apierrors.IsNotFound(err)).To(BeTrue())
		}
	}

	// Advance past the minimum drain window.
	stepPastDrainFloor := func() { env.Clock.Step(6 * time.Second) }

	DescribeTable("ignores NodeClaims managed by another provider", func(group, kind, reason string) {
		nodeClaim.Spec.NodeClassRef.Group = group
		nodeClaim.Spec.NodeClassRef.Kind = kind
		nodeClaim.StatusConditions().SetTrueWithReason(v1.ConditionTypeRebooting, reason, "reboot requested")
		if reason == v1.RebootReasonIssued {
			nodeClaim.Annotations[v1.RebootIssuedAtAnnotationKey] = env.Clock.Now().Add(-time.Hour).UTC().Format(time.RFC3339Nano)
		}
		ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node)
		storedNodeClaim := ExpectExists(ctx, env.Client, nodeClaim).DeepCopy()
		storedNode := ExpectExists(ctx, env.Client, node).DeepCopy()

		stepPastDrainFloor()
		result := ExpectObjectReconciled(ctx, env.Client, rebootController, nodeClaim)

		Expect(result.IsZero()).To(BeTrue())
		Expect(cloudProvider.RebootCalls).To(BeEmpty())
		Expect(ExpectExists(ctx, env.Client, nodeClaim)).To(Equal(storedNodeClaim))
		Expect(ExpectExists(ctx, env.Client, node)).To(Equal(storedNode))
	},
		Entry("requested reboot with an unsupported kind", "karpenter.test.sh", "UnmanagedNodeClass", v1.RebootReasonRequested),
		Entry("requested reboot with an unsupported group", "other.test.sh", "TestNodeClass", v1.RebootReasonRequested),
		Entry("expired issued reboot with an unsupported kind", "karpenter.test.sh", "UnmanagedNodeClass", v1.RebootReasonIssued),
		Entry("expired issued reboot with an unsupported group", "other.test.sh", "TestNodeClass", v1.RebootReasonIssued),
	)

	Context("RebootRequested", func() {
		It("ignores a rebooting NodeClaim that the cloud provider doesn't manage", func() {
			// Another Karpenter instance in the same cluster manages this NodeClaim.
			nodeClaim.Spec.NodeClassRef = &v1.NodeClassReference{Group: "karpenter.test.sh", Kind: "UnmanagedNodeClass", Name: "default"}
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node)
			ExpectObjectReconciled(ctx, env.Client, rebootController, nodeClaim)

			Expect(cloudProvider.RebootCalls).To(BeEmpty())
			Expect(hasRebootTaint(ExpectExists(ctx, env.Client, node))).To(BeFalse())
			Expect(ExpectExists(ctx, env.Client, nodeClaim).StatusConditions().Get(v1.ConditionTypeRebooting).Reason).To(Equal(v1.RebootReasonRequested))
			Expect(recorder.Events()).To(BeEmpty())
		})

		It("holds a drained reboot for minDrainTime before issuing, even when there is nothing to drain", func() {
			nodeClaim.Annotations = lo.Assign(nodeClaim.Annotations, map[string]string{v1.RebootTerminationGracePeriodAnnotationKey: "1m"})
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node)
			result := ExpectObjectReconciled(ctx, env.Client, rebootController, nodeClaim)
			Expect(cloudProvider.RebootCalls).To(BeEmpty())
			Expect(result.RequeueAfter).To(BeNumerically(">", 0))
			Expect(result.RequeueAfter).To(BeNumerically("<=", 5*time.Second))
			node = ExpectExists(ctx, env.Client, node)
			Expect(hasRebootTaint(node)).To(BeTrue())

			stepPastDrainFloor()
			ExpectObjectReconciled(ctx, env.Client, rebootController, nodeClaim)
			Expect(cloudProvider.RebootCalls).To(HaveLen(1))
		})

		It("keeps a taint added after the cached Node was read when fencing the node", func() {
			otherTaint := corev1.Taint{Key: "example.com/startup", Effect: corev1.TaintEffectPreferNoSchedule}
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node)
			stale := ExpectExists(ctx, env.Client, node).DeepCopy()
			node = ExpectExists(ctx, env.Client, node)
			stored := node.DeepCopy()
			node.Spec.Taints = append(node.Spec.Taints, otherTaint)
			Expect(env.Client.Patch(ctx, node, client.MergeFromWithOptions(stored, client.MergeFromWithOptimisticLock{}))).To(Succeed())

			staleController := reboot.NewController(env.Clock, &staleNodeClient{Client: env.Client, node: stale}, cloudProvider, terminator.NewTerminator(env.Clock, env.Client, queue, recorder), recorder)
			_, _ = staleController.Reconcile(ctx, ExpectExists(ctx, env.Client, nodeClaim))
			Expect(ExpectExists(ctx, env.Client, node).Spec.Taints).To(ContainElement(otherTaint))

			ExpectObjectReconciled(ctx, env.Client, rebootController, nodeClaim)
			node = ExpectExists(ctx, env.Client, node)
			Expect(node.Spec.Taints).To(ContainElement(otherTaint))
			Expect(hasRebootTaint(node)).To(BeTrue())
		})

		It("issues the reboot and transitions to RebootIssued", func() {
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node)
			stepPastDrainFloor()
			ExpectObjectReconciled(ctx, env.Client, rebootController, nodeClaim)

			Expect(cloudProvider.RebootCalls).To(HaveLen(1))

			nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
			cond := nodeClaim.StatusConditions().Get(v1.ConditionTypeRebooting)
			Expect(cond.IsTrue()).To(BeTrue())
			Expect(cond.Reason).To(Equal(v1.RebootReasonIssued))
			Expect(cond.Message).To(Equal("reboot requested")) // driving-fault message carried forward from RebootRequested
			Expect(nodeClaim.Annotations).To(HaveKeyWithValue(v1.RebootPreBootIDAnnotationKey, "boot-1"))
			Expect(nodeClaim.Annotations).To(HaveKeyWithValue(v1.RebootIssuedAtAnnotationKey, env.Clock.Now().UTC().Format(time.RFC3339Nano)))
			Expect(cloudProvider.RebootOperationIDs[0]).ToNot(BeEmpty())
			// A committed reboot invalidates Initialized until the node re-initializes.
			initialized := nodeClaim.StatusConditions().Get(v1.ConditionTypeInitialized)
			Expect(initialized.Status).To(Equal(metav1.ConditionUnknown))
			Expect(initialized.Reason).To(Equal(v1.RebootReasonRebooting))

			node = ExpectExists(ctx, env.Client, node)
			Expect(hasRebootTaint(node)).To(BeTrue())
			Expect(node.Labels).ToNot(HaveKey(v1.NodeInitializedLabelKey))
		})

		DescribeTable("passes the disruption reason that committed the reboot to the provider",
			func(reason v1.DisruptionReason) {
				if reason != "" {
					nodeClaim.StatusConditions().SetTrueWithReason(v1.ConditionTypeDisruptionReason, string(reason), string(reason))
				}
				ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node)
				stepPastDrainFloor()
				ExpectObjectReconciled(ctx, env.Client, rebootController, nodeClaim)

				Expect(cloudProvider.RebootReasons).To(HaveLen(1))
				Expect(cloudProvider.RebootReasons[0]).To(Equal(reason))
			},
			Entry("Drifted", v1.DisruptionReasonDrifted),
			Entry("Unhealthy", v1.DisruptionReasonUnhealthy),
			Entry("no reason", v1.DisruptionReason("")),
		)

		It("passes Drifted to the provider when a disruption pass with stale state clears DisruptionReason during the drain", func() {
			nodeClaim.Annotations = lo.Assign(nodeClaim.Annotations, map[string]string{v1.RebootTerminationGracePeriodAnnotationKey: "1m"})
			nodeClaim.StatusConditions().SetTrueWithReason(v1.ConditionTypeDisruptionReason, string(v1.DisruptionReasonDrifted), string(v1.DisruptionReasonDrifted))
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node)
			ExpectObjectReconciled(ctx, env.Client, rebootController, nodeClaim)
			Expect(cloudProvider.RebootCalls).To(BeEmpty())

			// Cluster state hasn't observed the reboot, so the node looks like an initialized, idle outdated node.
			stale := state.NewNode()
			stale.Node = ExpectExists(ctx, env.Client, node)
			stale.NodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
			_ = stale.NodeClaim.StatusConditions().Clear(v1.ConditionTypeRebooting)
			Expect(stale.Initialized()).To(BeTrue())
			Expect(state.ClearNodeClaimsCondition(ctx, env.Client, env.Clock, v1.ConditionTypeDisruptionReason, stale)).To(Succeed())

			stepPastDrainFloor()
			ExpectObjectReconciled(ctx, env.Client, rebootController, nodeClaim)
			Expect(cloudProvider.RebootReasons).To(Equal([]v1.DisruptionReason{v1.DisruptionReasonDrifted}))
		})

		It("replaces the issuance time a previous successful reboot left", func() {
			// The previous reboot's stamp predates this reboot's request.
			nodeClaim.Annotations[v1.RebootIssuedAtAnnotationKey] = env.Clock.Now().Add(-time.Hour).UTC().Format(time.RFC3339Nano)
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node)
			stepPastDrainFloor()
			ExpectObjectReconciled(ctx, env.Client, rebootController, nodeClaim)

			Expect(cloudProvider.RebootCalls).To(HaveLen(1))
			Expect(ExpectExists(ctx, env.Client, nodeClaim).Annotations).To(HaveKeyWithValue(v1.RebootIssuedAtAnnotationKey, env.Clock.Now().UTC().Format(time.RFC3339Nano)))
		})

		It("bounds recovery from issuance when the node was already uninitialized", func() {
			nodeClaim.StatusConditions().SetUnknown(v1.ConditionTypeInitialized)
			delete(node.Labels, v1.NodeInitializedLabelKey)
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node)
			// Initialized went Unknown well before the reboot.
			env.Clock.Step(30 * time.Minute)
			ExpectObjectReconciled(ctx, env.Client, rebootController, nodeClaim)
			Expect(cloudProvider.RebootCalls).To(HaveLen(1))

			env.Clock.Step(10 * time.Minute)
			ExpectObjectReconciled(ctx, env.Client, rebootController, nodeClaim)
			nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
			Expect(nodeClaim.DeletionTimestamp.IsZero()).To(BeTrue())
			Expect(nodeClaim.StatusConditions().Get(v1.ConditionTypeRebooting).Reason).To(Equal(v1.RebootReasonIssued))

			env.Clock.Step(11 * time.Minute)
			ExpectObjectReconciled(ctx, env.Client, rebootController, nodeClaim)
			expectReplaced(nodeClaim, "recovery_timeout")
		})

		It("issues a committed reboot even when node repair is disabled", func() {
			repairDisabled := options.ToContext(ctx, test.Options(test.OptionsFields{FeatureGates: test.FeatureGates{NodeRepair: new(false)}}))
			ExpectApplied(repairDisabled, env.Client, nodePool, nodeClaim, node)
			stepPastDrainFloor()
			ExpectObjectReconciled(repairDisabled, env.Client, rebootController, nodeClaim)

			Expect(cloudProvider.RebootCalls).To(HaveLen(1))
			Expect(ExpectExists(ctx, env.Client, nodeClaim).StatusConditions().Get(v1.ConditionTypeRebooting).Reason).To(Equal(v1.RebootReasonIssued))
		})

		It("re-issues on a subsequent reboot of the same NodeClaim (no stale-state false success)", func() {
			// Episode 1: issue and succeed.
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node)
			stepPastDrainFloor()
			ExpectObjectReconciled(ctx, env.Client, rebootController, nodeClaim)
			Expect(cloudProvider.RebootCalls).To(HaveLen(1))
			firstID := cloudProvider.RebootOperationIDs[0]

			node = ExpectExists(ctx, env.Client, node)
			node.Status.NodeInfo.BootID = "boot-2"
			node.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}
			ExpectApplied(ctx, env.Client, node)
			nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
			ExpectObjectReconciled(ctx, env.Client, rebootController, nodeClaim)
			nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
			Expect(nodeClaim.StatusConditions().Get(v1.ConditionTypeRebooting).Reason).To(Equal(v1.RebootReasonSucceeded))
			// Episode-scoped state must not leak into the next reboot.
			Expect(nodeClaim.Annotations).ToNot(HaveKey(v1.RebootPreBootIDAnnotationKey))

			// Episode 2: request another reboot on the same NodeClaim.
			node = ExpectExists(ctx, env.Client, node)
			node.Status.NodeInfo.BootID = "boot-2"
			ExpectApplied(ctx, env.Client, node)
			nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
			nodeClaim.StatusConditions().SetTrue(v1.ConditionTypeInitialized)
			nodeClaim.StatusConditions(status.WithClock(env.Clock)).SetTrueWithReason(v1.ConditionTypeRebooting, v1.RebootReasonRequested, "reboot requested again")
			ExpectApplied(ctx, env.Client, nodeClaim)
			stepPastDrainFloor()
			ExpectObjectReconciled(ctx, env.Client, rebootController, nodeClaim)

			// Must issue again rather than treating stale state as a completed reboot.
			Expect(cloudProvider.RebootCalls).To(HaveLen(2))
			Expect(cloudProvider.RebootOperationIDs[1]).ToNot(Equal(firstID)) // distinct per episode
			nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
			Expect(nodeClaim.StatusConditions().Get(v1.ConditionTypeRebooting).Reason).To(Equal(v1.RebootReasonIssued))
			Expect(nodeClaim.Annotations).To(HaveKeyWithValue(v1.RebootPreBootIDAnnotationKey, "boot-2"))
		})

		It("fails with provider_error when the provider does not implement reboot", func() {
			cloudProvider.NextRebootErr = cloudprovider.NewNodeRebootNotImplementedError()
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node)
			stepPastDrainFloor()
			ExpectObjectReconciled(ctx, env.Client, rebootController, nodeClaim)

			node = ExpectExists(ctx, env.Client, node)
			Expect(hasRebootTaint(node)).To(BeTrue())
			expectReplaced(nodeClaim, "provider_error")
		})

		DescribeTable("fails with provider_error on the first attempt when the provider rejects the reboot for good",
			func(err error) {
				cloudProvider.NextRebootErr = err
				ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node)
				stepPastDrainFloor()
				ExpectObjectReconciled(ctx, env.Client, rebootController, nodeClaim)

				Expect(cloudProvider.RebootCalls).To(BeEmpty())
				expectReplaced(nodeClaim, "provider_error")
			},
			Entry("a failed reboot", cloudprovider.NewNodeRebootFailedError(fmt.Errorf("unauthorized"))),
			Entry("an instance that no longer exists", cloudprovider.NewNodeClaimNotFoundError(fmt.Errorf("instance not found"))),
		)

		It("retries on a transient provider error, staying in RebootRequested", func() {
			cloudProvider.NextRebootErr = fmt.Errorf("throttled")
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node)
			stepPastDrainFloor()
			_ = ExpectObjectReconcileFailed(ctx, env.Client, rebootController, nodeClaim)

			Expect(cloudProvider.RebootCalls).To(BeEmpty())
			nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
			cond := nodeClaim.StatusConditions().Get(v1.ConditionTypeRebooting)
			Expect(cond.IsTrue()).To(BeTrue())
			Expect(cond.Reason).To(Equal(v1.RebootReasonRequested))
		})

		It("skips issuing when the boot already changed after recording issuing state (restart safety)", func() {
			nodeClaim.Annotations = lo.Assign(nodeClaim.Annotations, map[string]string{
				v1.RebootPreBootIDAnnotationKey: "boot-1",
			})
			node.Status.NodeInfo.BootID = "boot-2"
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node)
			ExpectObjectReconciled(ctx, env.Client, rebootController, nodeClaim)

			Expect(cloudProvider.RebootCalls).To(BeEmpty())
			nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
			Expect(nodeClaim.StatusConditions().Get(v1.ConditionTypeRebooting).Reason).To(Equal(v1.RebootReasonIssued))
		})

		It("waits to issue while pods still need draining", func() {
			nodeClaim.Annotations = lo.Assign(nodeClaim.Annotations, map[string]string{v1.RebootTerminationGracePeriodAnnotationKey: "10m"})
			pod := test.Pod(test.PodOptions{NodeName: node.Name})
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node, pod)
			result := ExpectObjectReconciled(ctx, env.Client, rebootController, nodeClaim)

			Expect(cloudProvider.RebootCalls).To(BeEmpty())
			Expect(result.RequeueAfter).To(BeNumerically(">", 0))
			nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
			Expect(nodeClaim.StatusConditions().Get(v1.ConditionTypeRebooting).Reason).To(Equal(v1.RebootReasonRequested))
			// The drain's progress is reported on the node, as termination's is.
			Expect(recorder.Calls(events.FailedDraining)).To(Equal(1))
			Expect(recorder.DetectedEvent("Failed to drain node, 1 pods are waiting to be evicted")).To(BeTrue())
		})

		It("drains DaemonSet pods that don't tolerate the reboot fence, in their priority tier, and leaves those that do", func() {
			nodeClaim.Annotations = lo.Assign(nodeClaim.Annotations, map[string]string{v1.RebootTerminationGracePeriodAnnotationKey: "10m"})
			ds := test.DaemonSet()
			ExpectApplied(ctx, env.Client, ds)
			dsPod := test.Pod(test.PodOptions{NodeName: node.Name, Phase: corev1.PodRunning, ObjectMeta: metav1.ObjectMeta{OwnerReferences: []metav1.OwnerReference{{
				APIVersion:         "apps/v1",
				Kind:               "DaemonSet",
				Name:               ds.Name,
				UID:                ds.UID,
				Controller:         new(true),
				BlockOwnerDeletion: new(true),
			}}}})
			dsTolerating := test.Pod(test.PodOptions{NodeName: node.Name, Phase: corev1.PodRunning, ObjectMeta: metav1.ObjectMeta{OwnerReferences: []metav1.OwnerReference{{
				APIVersion:         "apps/v1",
				Kind:               "DaemonSet",
				Name:               ds.Name,
				UID:                ds.UID,
				Controller:         new(true),
				BlockOwnerDeletion: new(true),
			}}},
				Tolerations: []corev1.Toleration{{Operator: corev1.TolerationOpExists}}})
			pod := test.Pod(test.PodOptions{NodeName: node.Name, Phase: corev1.PodRunning})
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node, dsPod, dsTolerating, pod)

			// Non-DaemonSet pods drain first.
			ExpectObjectReconciled(ctx, env.Client, rebootController, nodeClaim)
			Expect(queue.Has(pod)).To(BeTrue())
			Expect(queue.Has(dsPod)).To(BeFalse())
			ExpectDeleted(ctx, env.Client, pod)

			ExpectObjectReconciled(ctx, env.Client, rebootController, nodeClaim)
			Expect(queue.Has(dsPod)).To(BeTrue())
			Expect(queue.Has(dsTolerating)).To(BeFalse())
			ExpectDeleted(ctx, env.Client, dsPod)

			stepPastDrainFloor()
			ExpectObjectReconciled(ctx, env.Client, rebootController, nodeClaim)
			Expect(cloudProvider.RebootCalls).To(HaveLen(1))
			Expect(queue.Has(dsTolerating)).To(BeFalse())
			Expect(ExpectExists(ctx, env.Client, dsTolerating).DeletionTimestamp.IsZero()).To(BeTrue())
		})

		It("deletes pods that can't be evicted as the bounded drain's deadline nears, so none ride the reboot", func() {
			nodeClaim.Annotations = lo.Assign(nodeClaim.Annotations, map[string]string{v1.RebootTerminationGracePeriodAnnotationKey: "1m"})
			labels := map[string]string{test.RandomName(): test.RandomName()}
			pdbBlocked := test.Pod(test.PodOptions{
				NodeName:                      node.Name,
				ObjectMeta:                    metav1.ObjectMeta{Labels: labels},
				Phase:                         corev1.PodRunning,
				TerminationGracePeriodSeconds: lo.ToPtr[int64](30),
			})
			doNotDisrupt := test.Pod(test.PodOptions{
				NodeName:                      node.Name,
				ObjectMeta:                    metav1.ObjectMeta{Annotations: map[string]string{v1.DoNotDisruptAnnotationKey: "true"}},
				Phase:                         corev1.PodRunning,
				TerminationGracePeriodSeconds: lo.ToPtr[int64](30),
			})
			pdb := test.PodDisruptionBudget(test.PDBOptions{Labels: labels, MinAvailable: new(intstr.FromInt32(1))})
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node, pdbBlocked, doNotDisrupt, pdb)
			pods := []*corev1.Pod{pdbBlocked, doNotDisrupt}

			ExpectObjectReconciled(ctx, env.Client, rebootController, nodeClaim)
			for _, pod := range pods {
				ExpectObjectReconciled(ctx, env.Client, queue, pod)
			}
			// Past the deadline minus their grace period, they're deleted so they finish by the deadline.
			env.Clock.Step(45 * time.Second)
			ExpectObjectReconciled(ctx, env.Client, rebootController, nodeClaim)
			for _, pod := range pods {
				ExpectObjectReconciled(ctx, env.Client, queue, pod)
			}
			ExpectDeleting(ctx, env.Client, pdbBlocked, doNotDisrupt)
			Expect(cloudProvider.RebootCalls).To(BeEmpty())

			env.Clock.Step(30 * time.Second)
			ExpectObjectReconciled(ctx, env.Client, rebootController, nodeClaim)
			Expect(cloudProvider.RebootCalls).To(HaveLen(1))
		})

		It("evicts pods that tolerate the disrupted taint but not the reboot fence", func() {
			nodeClaim.Annotations = lo.Assign(nodeClaim.Annotations, map[string]string{v1.RebootTerminationGracePeriodAnnotationKey: "10m"})
			tolerating := test.Pod(test.PodOptions{
				NodeName:    node.Name,
				Phase:       corev1.PodRunning,
				Tolerations: []corev1.Toleration{{Key: v1.DisruptedTaintKey, Operator: corev1.TolerationOpExists}},
			})
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node, tolerating)

			ExpectObjectReconciled(ctx, env.Client, rebootController, nodeClaim)
			Expect(queue.Has(tolerating)).To(BeTrue())
			ExpectObjectReconciled(ctx, env.Client, queue, tolerating)
			ExpectDeleting(ctx, env.Client, tolerating)

			// The reboot waits for it to go.
			stepPastDrainFloor()
			ExpectObjectReconciled(ctx, env.Client, rebootController, nodeClaim)
			Expect(cloudProvider.RebootCalls).To(BeEmpty())
			ExpectFinalizersRemoved(ctx, env.Client, tolerating)
			Expect(env.Client.Delete(ctx, tolerating, client.GracePeriodSeconds(0))).To(Succeed())
			ExpectNotFound(ctx, env.Client, tolerating)
			ExpectObjectReconciled(ctx, env.Client, rebootController, nodeClaim)
			Expect(cloudProvider.RebootCalls).To(HaveLen(1))
		})

		It("leaves pods that tolerate the reboot fence on the node, since their replacements would rebind to it", func() {
			nodeClaim.Annotations = lo.Assign(nodeClaim.Annotations, map[string]string{v1.RebootTerminationGracePeriodAnnotationKey: "10m"})
			rs := test.ReplicaSet()
			ExpectApplied(ctx, env.Client, rs)
			rebinding := test.Pod(test.PodOptions{
				NodeName: node.Name,
				Phase:    corev1.PodRunning,
				ObjectMeta: metav1.ObjectMeta{OwnerReferences: []metav1.OwnerReference{{
					APIVersion: "apps/v1", Kind: "ReplicaSet", Name: rs.Name, UID: rs.UID, Controller: new(true), BlockOwnerDeletion: new(true),
				}}},
				Tolerations: []corev1.Toleration{{Operator: corev1.TolerationOpExists}},
			})
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node, rebinding)

			ExpectObjectReconciled(ctx, env.Client, rebootController, nodeClaim)
			Expect(queue.Has(rebinding)).To(BeFalse())
			stepPastDrainFloor()
			ExpectObjectReconciled(ctx, env.Client, rebootController, nodeClaim)
			Expect(cloudProvider.RebootCalls).To(HaveLen(1))
			Expect(ExpectExists(ctx, env.Client, rebinding).DeletionTimestamp.IsZero()).To(BeTrue())
		})

		It("waits for a backed-up eviction queue to delete pods past the deadline before issuing", func() {
			nodeClaim.Annotations = lo.Assign(nodeClaim.Annotations, map[string]string{v1.RebootTerminationGracePeriodAnnotationKey: "1m"})
			pod := test.Pod(test.PodOptions{NodeName: node.Name, Phase: corev1.PodRunning, TerminationGracePeriodSeconds: lo.ToPtr[int64](30)})
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node, pod)

			// Past the deadline the drain enqueues the pod for deletion, but the queue hasn't run.
			env.Clock.Step(2 * time.Minute)
			ExpectObjectReconciled(ctx, env.Client, rebootController, nodeClaim)
			Expect(queue.Has(pod)).To(BeTrue())
			Expect(cloudProvider.RebootCalls).To(BeEmpty())

			ExpectObjectReconciled(ctx, env.Client, queue, pod)
			ExpectDeleting(ctx, env.Client, pod)
			ExpectObjectReconciled(ctx, env.Client, rebootController, nodeClaim)
			Expect(cloudProvider.RebootCalls).To(HaveLen(1))
		})

		It("gives the queue a chance to delete pods when the drain is first reconciled long past its deadline", func() {
			nodeClaim.Annotations = lo.Assign(nodeClaim.Annotations, map[string]string{v1.RebootTerminationGracePeriodAnnotationKey: "1m"})
			pod := test.Pod(test.PodOptions{NodeName: node.Name, Phase: corev1.PodRunning, TerminationGracePeriodSeconds: lo.ToPtr[int64](30)})
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node, pod)
			// e.g. Karpenter was down, so the first drain runs well past the deadline plus the delete timeout.
			env.Clock.Step(10 * time.Minute)
			ExpectObjectReconciled(ctx, env.Client, rebootController, nodeClaim)
			Expect(cloudProvider.RebootCalls).To(BeEmpty())

			ExpectObjectReconciled(ctx, env.Client, queue, pod)
			ExpectDeleting(ctx, env.Client, pod)
			ExpectObjectReconciled(ctx, env.Client, rebootController, nodeClaim)
			Expect(cloudProvider.RebootCalls).To(HaveLen(1))
			Expect(recorder.Calls(events.PodsNotDeleted)).To(Equal(0))
		})

		Context("when a pod's deletion is forbidden", func() {
			var pod *corev1.Pod
			var forbidding *podDeleteErrorClient
			// Models a controller whose eviction queue can't delete pods, e.g. behind a webhook, until forbidding.err is cleared.
			newForbiddenController := func() (*reboot.Controller, *terminator.Queue) {
				forbidding = &podDeleteErrorClient{Client: env.Client, err: apierrors.NewForbidden(corev1.Resource("pods"), pod.Name, fmt.Errorf("denied by webhook"))}
				q := terminator.NewQueue(env.Clock, forbidding, recorder)
				return reboot.NewController(env.Clock, env.Client, cloudProvider, terminator.NewTerminator(env.Clock, env.Client, q, recorder), recorder), q
			}
			expectWaiting := func(result reconcile.Result) {
				Expect(result.RequeueAfter).To(Equal(time.Second))
				Expect(cloudProvider.RebootCalls).To(BeEmpty())
				Expect(ExpectExists(ctx, env.Client, nodeClaim).StatusConditions().Get(v1.ConditionTypeRebooting).Reason).To(Equal(v1.RebootReasonRequested))
				Expect(recorder.Calls(events.PodsNotDeleted)).To(Equal(0))
			}
			expectIssuedNaming := func(msg string) {
				Expect(cloudProvider.RebootCalls).To(HaveLen(1))
				Expect(ExpectExists(ctx, env.Client, nodeClaim).StatusConditions().Get(v1.ConditionTypeRebooting).Reason).To(Equal(v1.RebootReasonIssued))
				Expect(recorder.Calls(events.PodsNotDeleted)).To(Equal(1))
				Expect(recorder.DetectedEvent(msg)).To(BeTrue())
				Expect(ExpectExists(ctx, env.Client, pod).DeletionTimestamp.IsZero()).To(BeTrue())
			}
			BeforeEach(func() {
				nodeClaim.Annotations = lo.Assign(nodeClaim.Annotations, map[string]string{v1.RebootTerminationGracePeriodAnnotationKey: "1m"})
				pod = test.Pod(test.PodOptions{NodeName: node.Name, Phase: corev1.PodRunning, TerminationGracePeriodSeconds: lo.ToPtr[int64](30)})
			})

			It("reboots with the pod, naming it, once the queue has had the delete timeout to delete it", func() {
				ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node, pod)
				forbidden, forbiddenQueue := newForbiddenController()
				// Past the 1m deadline the drain starts waiting on the queue.
				env.Clock.Step(2 * time.Minute)
				ExpectObjectReconciled(ctx, env.Client, forbidden, nodeClaim)
				Expect(forbiddenQueue.Has(pod)).To(BeTrue())
				_ = ExpectObjectReconcileFailed(ctx, env.Client, forbiddenQueue, pod)

				env.Clock.Step(4*time.Minute + 59*time.Second)
				expectWaiting(ExpectObjectReconciled(ctx, env.Client, forbidden, nodeClaim))

				env.Clock.Step(2 * time.Second)
				ExpectObjectReconciled(ctx, env.Client, forbidden, nodeClaim)
				expectIssuedNaming(fmt.Sprintf("Rebooting with 1 pod that could not be deleted: %s/%s", pod.Namespace, pod.Name))
			})

			It("notes a pod that holds a DRA ResourceClaim", func() {
				if env.Version.Minor() < 34 {
					Skip("DRA is only available in K8s versions >= 1.34.x")
				}
				pod.Spec.ResourceClaims = []corev1.PodResourceClaim{{Name: "gpu", ResourceClaimName: new("gpu-claim")}}
				ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node, pod)
				forbidden, _ := newForbiddenController()
				env.Clock.Step(2 * time.Minute)
				ExpectObjectReconciled(ctx, env.Client, forbidden, nodeClaim)
				env.Clock.Step(5*time.Minute + time.Second)
				ExpectObjectReconciled(ctx, env.Client, forbidden, nodeClaim)
				expectIssuedNaming(fmt.Sprintf("Rebooting with 1 pod that could not be deleted: %s/%s (holds a DRA ResourceClaim and may restart against invalidated node-local state)", pod.Namespace, pod.Name))
			})

			It("gives a restarted controller's queue the full delete timeout to delete the pod", func() {
				ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node, pod)
				forbidden, forbiddenQueue := newForbiddenController()
				env.Clock.Step(2 * time.Minute)
				ExpectObjectReconciled(ctx, env.Client, forbidden, nodeClaim)
				_ = ExpectObjectReconcileFailed(ctx, env.Client, forbiddenQueue, pod)

				// The old process waited 4m; the new queue starts empty, so the wait starts over.
				env.Clock.Step(4 * time.Minute)
				restarted, restartedQueue := newForbiddenController()
				expectWaiting(ExpectObjectReconciled(ctx, env.Client, restarted, nodeClaim))
				Expect(restartedQueue.Has(pod)).To(BeTrue())
				env.Clock.Step(4*time.Minute + 59*time.Second)
				expectWaiting(ExpectObjectReconciled(ctx, env.Client, restarted, nodeClaim))

				env.Clock.Step(2 * time.Second)
				ExpectObjectReconciled(ctx, env.Client, restarted, nodeClaim)
				expectIssuedNaming(fmt.Sprintf("Rebooting with 1 pod that could not be deleted: %s/%s", pod.Namespace, pod.Name))
			})

			// Waits out the 1m deadline and the delete timeout, so the reboot is issued with the pod riding it.
			issueRiding := func(ctrl *reboot.Controller) {
				env.Clock.Step(2 * time.Minute)
				expectWaiting(ExpectObjectReconciled(ctx, env.Client, ctrl, nodeClaim))
				env.Clock.Step(5*time.Minute + time.Second)
				ExpectObjectReconciled(ctx, env.Client, ctrl, nodeClaim)
				Expect(ExpectExists(ctx, env.Client, nodeClaim).StatusConditions().Get(v1.ConditionTypeRebooting).Reason).To(Equal(v1.RebootReasonIssued))
			}
			succeed := func(ctrl *reboot.Controller, bootID string) {
				node = ExpectExists(ctx, env.Client, node)
				node.Status.NodeInfo.BootID = bootID
				node.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}
				ExpectApplied(ctx, env.Client, node)
				ExpectObjectReconciled(ctx, env.Client, ctrl, nodeClaim)
				Expect(ExpectExists(ctx, env.Client, nodeClaim).StatusConditions().Get(v1.ConditionTypeRebooting).Reason).To(Equal(v1.RebootReasonSucceeded))
			}

			It("stops the queue from deleting the pod after it rides the reboot", func() {
				ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node, pod)
				forbidden, forbiddenQueue := newForbiddenController()
				issueRiding(forbidden)
				Expect(forbiddenQueue.Has(pod)).To(BeFalse())
				succeed(forbidden, "boot-2")

				// Deletes are allowed again hours later: the pod stays, and a later drain gets its own deadline, so
				// do-not-disrupt holds instead of the past deadline being kept.
				env.Clock.Step(3 * time.Hour)
				forbidding.err = nil
				ExpectObjectReconciled(ctx, env.Client, forbiddenQueue, pod)
				pod = ExpectExists(ctx, env.Client, pod)
				Expect(pod.DeletionTimestamp.IsZero()).To(BeTrue())
				pod.Annotations = lo.Assign(pod.Annotations, map[string]string{v1.DoNotDisruptAnnotationKey: "true"})
				ExpectApplied(ctx, env.Client, pod)
				forbiddenQueue.Add(new(env.Clock.Now().Add(time.Hour)), pod)
				ExpectObjectReconciled(ctx, env.Client, forbiddenQueue, pod)
				Expect(ExpectExists(ctx, env.Client, pod).DeletionTimestamp.IsZero()).To(BeTrue())
			})

			It("gives a later reboot of the same NodeClaim the full delete timeout", func() {
				ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node, pod)
				forbidden, _ := newForbiddenController()
				issueRiding(forbidden)
				succeed(forbidden, "boot-2")

				cloudProvider.Reset()
				recorder.Reset()
				nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
				nodeClaim.StatusConditions(status.WithClock(env.Clock)).SetTrueWithReason(v1.ConditionTypeRebooting, v1.RebootReasonRequested, "reboot requested again")
				ExpectApplied(ctx, env.Client, nodeClaim)
				issueRiding(forbidden)
				Expect(cloudProvider.RebootCalls).To(HaveLen(1))
			})

			It("names the first 5 pods and counts the rest", func() {
				pods := lo.Times(6, func(_ int) *corev1.Pod {
					return test.Pod(test.PodOptions{NodeName: node.Name, Phase: corev1.PodRunning, TerminationGracePeriodSeconds: lo.ToPtr[int64](30)})
				})
				ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node)
				for _, p := range pods {
					ExpectApplied(ctx, env.Client, p)
				}
				forbidden, _ := newForbiddenController()
				issueRiding(forbidden)
				Expect(recorder.Calls(events.PodsNotDeleted)).To(Equal(1))
				recorder.ForEachEvent(func(evt events.Event) {
					if evt.Reason == events.PodsNotDeleted {
						Expect(evt.Message).To(HavePrefix("Rebooting with 6 pods that could not be deleted: "))
						Expect(evt.Message).To(HaveSuffix(", and 1 more"))
						Expect(strings.Count(evt.Message, pods[0].Namespace+"/")).To(Equal(5))
					}
				})
			})

			It("keeps waiting on an unbounded reboot", func() {
				delete(nodeClaim.Annotations, v1.RebootTerminationGracePeriodAnnotationKey)
				ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node, pod)
				forbidden, _ := newForbiddenController()
				env.Clock.Step(24 * time.Hour)
				Expect(ExpectObjectReconciled(ctx, env.Client, forbidden, nodeClaim).RequeueAfter).To(Equal(15 * time.Second))
				Expect(cloudProvider.RebootCalls).To(BeEmpty())
				Expect(ExpectExists(ctx, env.Client, nodeClaim).StatusConditions().Get(v1.ConditionTypeRebooting).Reason).To(Equal(v1.RebootReasonRequested))
				Expect(recorder.Calls(events.PodsNotDeleted)).To(Equal(0))
			})
		})

		It("issues a forceful (0s) reboot once its pods, including late bindings, are deleted and the minimum drain window passes", func() {
			pod := test.Pod(test.PodOptions{NodeName: node.Name, Phase: corev1.PodRunning})
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node, pod)
			ExpectObjectReconciled(ctx, env.Client, rebootController, nodeClaim)
			Expect(cloudProvider.RebootCalls).To(BeEmpty())
			ExpectObjectReconciled(ctx, env.Client, queue, pod)
			ExpectDeleting(ctx, env.Client, pod)

			// The scheduler's view lagged the fence and bound a pod after the drain started.
			late := test.Pod(test.PodOptions{NodeName: node.Name, Phase: corev1.PodRunning})
			ExpectApplied(ctx, env.Client, late)
			ExpectObjectReconciled(ctx, env.Client, rebootController, nodeClaim)
			Expect(cloudProvider.RebootCalls).To(BeEmpty())
			Expect(queue.Has(late)).To(BeTrue())
			ExpectObjectReconciled(ctx, env.Client, queue, late)
			ExpectDeleting(ctx, env.Client, late)

			stepPastDrainFloor()
			ExpectObjectReconciled(ctx, env.Client, rebootController, nodeClaim)
			Expect(cloudProvider.RebootCalls).To(HaveLen(1))
			nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
			Expect(nodeClaim.StatusConditions().Get(v1.ConditionTypeRebooting).Reason).To(Equal(v1.RebootReasonIssued))
		})

		It("fails with provider_error when issuance does not succeed within the issuance timeout", func() {
			// First reconcile starts the issuance window; a later reconcile enforces the timeout.
			cloudProvider.NextRebootErr = fmt.Errorf("throttled")
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node)
			stepPastDrainFloor()
			_ = ExpectObjectReconcileFailed(ctx, env.Client, rebootController, nodeClaim)
			Expect(cloudProvider.RebootCalls).To(BeEmpty())

			env.Clock.Step(6 * time.Minute)
			ExpectObjectReconciled(ctx, env.Client, rebootController, nodeClaim)

			Expect(cloudProvider.RebootCalls).To(BeEmpty())
			expectReplaced(nodeClaim, "provider_error")
		})

		It("re-seeds the issuance timer on restart and still enforces the timeout", func() {
			// Simulate restart with persisted issuing state but no in-memory timer.
			nodeClaim.Annotations = lo.Assign(nodeClaim.Annotations, map[string]string{
				v1.RebootPreBootIDAnnotationKey: "boot-1",
			})
			node.Status.NodeInfo.BootID = "boot-1"
			cloudProvider.NextRebootErr = fmt.Errorf("throttled")
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node)

			// First reconcile re-seeds the issuance timer.
			_ = ExpectObjectReconcileFailed(ctx, env.Client, rebootController, nodeClaim)
			nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
			Expect(nodeClaim.StatusConditions().Get(v1.ConditionTypeRebooting).Reason).To(Equal(v1.RebootReasonRequested))

			// The re-seeded timer still enforces the timeout.
			env.Clock.Step(6 * time.Minute)
			ExpectObjectReconciled(ctx, env.Client, rebootController, nodeClaim)
			expectReplaced(nodeClaim, "provider_error")
		})

		It("drains without a deadline when the reboot termination grace period is absent", func() {
			// Absent grace period means an unbounded graceful drain.
			delete(nodeClaim.Annotations, v1.RebootTerminationGracePeriodAnnotationKey)
			pod := test.Pod(test.PodOptions{NodeName: node.Name})
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node, pod)
			result := ExpectObjectReconciled(ctx, env.Client, rebootController, nodeClaim)
			Expect(result.RequeueAfter).To(Equal(15 * time.Second))

			env.Clock.Step(24 * time.Hour)
			ExpectObjectReconciled(ctx, env.Client, rebootController, nodeClaim)
			Expect(cloudProvider.RebootCalls).To(BeEmpty())
			ExpectExists(ctx, env.Client, pod)
			nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
			Expect(nodeClaim.StatusConditions().Get(v1.ConditionTypeRebooting).Reason).To(Equal(v1.RebootReasonRequested))
			Expect(recorder.Calls(events.RebootFailed)).To(Equal(0))

			// Once the node is empty, the reboot issues.
			ExpectDeleted(ctx, env.Client, pod)
			ExpectObjectReconciled(ctx, env.Client, rebootController, nodeClaim)
			Expect(cloudProvider.RebootCalls).To(HaveLen(1))
			nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
			Expect(nodeClaim.StatusConditions().Get(v1.ConditionTypeRebooting).Reason).To(Equal(v1.RebootReasonIssued))
		})

		It("fails when the node is gone before the drain and the issuance timeout elapses", func() {
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim) // node intentionally not applied
			result := ExpectObjectReconciled(ctx, env.Client, rebootController, nodeClaim)
			Expect(result.RequeueAfter).To(BeNumerically(">", 0))
			Expect(ExpectExists(ctx, env.Client, nodeClaim).StatusConditions().Get(v1.ConditionTypeRebooting).Reason).To(Equal(v1.RebootReasonRequested))

			env.Clock.Step(6 * time.Minute)
			ExpectObjectReconciled(ctx, env.Client, rebootController, nodeClaim)
			expectReplaced(nodeClaim, "provider_error")
		})

		It("fails with invalid_request when the reboot termination grace period is malformed", func() {
			nodeClaim.Annotations[v1.RebootTerminationGracePeriodAnnotationKey] = "5min"
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node)
			ExpectObjectReconciled(ctx, env.Client, rebootController, nodeClaim)
			expectInvalidRequest(nodeClaim)
		})

		It("fails with invalid_request when the reboot termination grace period is negative", func() {
			nodeClaim.Annotations[v1.RebootTerminationGracePeriodAnnotationKey] = "-5m"
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node)
			ExpectObjectReconciled(ctx, env.Client, rebootController, nodeClaim)
			expectInvalidRequest(nodeClaim)
		})

		It("removes the fence when an invalid_request failure keeps the node", func() {
			// The grace period is edited to an invalid value after the fence was applied.
			nodeClaim.Annotations[v1.RebootTerminationGracePeriodAnnotationKey] = "5min"
			node.Spec.Taints = append(node.Spec.Taints, v1.RebootingNoScheduleTaint)
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node)
			ExpectObjectReconciled(ctx, env.Client, rebootController, nodeClaim)
			expectInvalidRequest(nodeClaim)
			node = ExpectExists(ctx, env.Client, node)
			Expect(hasRebootTaint(node)).To(BeFalse())
		})
	})

	Context("RebootIssued", func() {
		BeforeEach(func() {
			nodeClaim.Annotations = lo.Assign(nodeClaim.Annotations, map[string]string{
				v1.RebootPreBootIDAnnotationKey: "boot-1",
			})
			nodeClaim.StatusConditions().SetTrueWithReason(v1.ConditionTypeRebooting, v1.RebootReasonIssued, "reboot issued")
			// issuedAt is derived from this transition.
			nodeClaim.StatusConditions().SetUnknownWithReason(v1.ConditionTypeInitialized, v1.RebootReasonRebooting, "node is rebooting")
			node.Spec.Taints = append(node.Spec.Taints, v1.RebootingNoScheduleTaint)
		})

		It("clears the initialized label in the Issued phase (self-heals a crash after the transition)", func() {
			// Simulate a crash after status was updated but before the label was cleared.
			node.Labels[v1.NodeInitializedLabelKey] = "true"
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node)
			ExpectObjectReconciled(ctx, env.Client, rebootController, nodeClaim)

			node = ExpectExists(ctx, env.Client, node)
			Expect(node.Labels).ToNot(HaveKey(v1.NodeInitializedLabelKey))
		})

		It("stays issued while the node has not rebooted", func() {
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node)
			result := ExpectObjectReconciled(ctx, env.Client, rebootController, nodeClaim)

			Expect(result.RequeueAfter).To(BeNumerically(">", 0))
			nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
			Expect(nodeClaim.StatusConditions().Get(v1.ConditionTypeRebooting).Reason).To(Equal(v1.RebootReasonIssued))
			node = ExpectExists(ctx, env.Client, node)
			Expect(hasRebootTaint(node)).To(BeTrue())
		})

		It("removes the fence and emits Observed when the boot changes but the node is not yet Ready", func() {
			node.Status.NodeInfo.BootID = "boot-2"
			node.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionFalse}}
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node)
			ExpectObjectReconciled(ctx, env.Client, rebootController, nodeClaim)

			node = ExpectExists(ctx, env.Client, node)
			Expect(hasRebootTaint(node)).To(BeFalse())
			nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
			Expect(nodeClaim.StatusConditions().Get(v1.ConditionTypeRebooting).IsTrue()).To(BeTrue())
			Expect(recorder.Calls(events.RebootObserved)).To(Equal(1))
		})

		It("records a success once when a stale cached NodeClaim is reconciled again", func() {
			node.Status.NodeInfo.BootID = "boot-2"
			node.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node)
			stale := ExpectExists(ctx, env.Client, nodeClaim).DeepCopy()
			ExpectObjectReconciled(ctx, env.Client, rebootController, nodeClaim)

			_, err := rebootController.Reconcile(ctx, stale)
			Expect(err).To(HaveOccurred())
			ExpectMetricCounterValue(reboot.RebootsTotal, 1, map[string]string{"result": "succeeded"})
			ExpectMetricHistogramSampleCountValue("karpenter_nodes_reboot_recovery_duration_seconds", 1, map[string]string{})
		})

		It("succeeds when the boot changed and the node is Ready", func() {
			nodeClaim.Annotations[v1.RebootIssuedAtAnnotationKey] = env.Clock.Now().UTC().Format(time.RFC3339Nano)
			node.Status.NodeInfo.BootID = "boot-2"
			node.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node)
			ExpectObjectReconciled(ctx, env.Client, rebootController, nodeClaim)

			nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
			cond := nodeClaim.StatusConditions().Get(v1.ConditionTypeRebooting)
			Expect(cond.IsFalse()).To(BeTrue())
			Expect(cond.Reason).To(Equal(v1.RebootReasonSucceeded))
			// Re-initialization reads the issuance time, so a successful reboot keeps it.
			Expect(nodeClaim.Annotations).To(HaveKey(v1.RebootIssuedAtAnnotationKey))
			node = ExpectExists(ctx, env.Client, node)
			Expect(hasRebootTaint(node)).To(BeFalse())

			ExpectMetricCounterValue(reboot.RebootsTotal, 1, map[string]string{"result": "succeeded"})
			ExpectMetricHistogramSampleCountValue("karpenter_nodes_reboot_duration_seconds", 1, map[string]string{"result": "succeeded"})
			ExpectMetricHistogramSampleCountValue("karpenter_nodes_reboot_recovery_duration_seconds", 1, map[string]string{})
		})

		It("fails with recovery_timeout when the observation window elapses without recovery", func() {
			env.Clock.Step(21 * time.Minute)
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node)
			ExpectObjectReconciled(ctx, env.Client, rebootController, nodeClaim)

			node = ExpectExists(ctx, env.Client, node)
			Expect(hasRebootTaint(node)).To(BeTrue())
			expectReplaced(nodeClaim, "recovery_timeout")
		})

		It("keeps a Ready node fenced while its NodeClaim is deleted after a failed reboot", func() {
			env.Clock.Step(21 * time.Minute)
			node.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}
			nodeClaim.Finalizers = append(nodeClaim.Finalizers, "test.karpenter.sh/hold")
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node)
			// The apiserver adds the not-ready taint at create; strip it as the node lifecycle controller would once Ready.
			node = ExpectExists(ctx, env.Client, node)
			node.Spec.Taints = []corev1.Taint{v1.RebootingNoScheduleTaint}
			ExpectApplied(ctx, env.Client, node)
			ExpectObjectReconciled(ctx, env.Client, rebootController, nodeClaim)

			expectReplaced(nodeClaim, "recovery_timeout")
			// Termination has not tainted the Node yet, so the reboot fence is the only thing keeping pods off it.
			node = ExpectExists(ctx, env.Client, node)
			Expect(node.DeletionTimestamp.IsZero()).To(BeTrue())
			Expect(node.Spec.Unschedulable).To(BeFalse())
			Expect(node.Spec.Taints).To(ConsistOf(v1.RebootingNoScheduleTaint))
			ExpectFinalizersRemoved(ctx, env.Client, nodeClaim)
		})

		It("retries the replacement delete when it fails, rather than stranding the node", func() {
			env.Clock.Step(21 * time.Minute)
			nodeClaim.Finalizers = append(nodeClaim.Finalizers, "test.karpenter.sh/hold")
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node)

			failingClient := &nodeClaimDeleteErrorClient{Client: env.Client, err: fmt.Errorf("injected delete failure")}
			failing := reboot.NewController(env.Clock, failingClient, cloudProvider, terminator.NewTerminator(env.Clock, env.Client, queue, recorder), recorder)
			_ = ExpectObjectReconcileFailed(ctx, env.Client, failing, nodeClaim)

			// Failed delete leaves the reboot active so replacement can be retried.
			nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
			Expect(nodeClaim.DeletionTimestamp.IsZero()).To(BeTrue())
			Expect(nodeClaim.StatusConditions().Get(v1.ConditionTypeRebooting).IsTrue()).To(BeTrue())
			Expect(recorder.Calls(events.RebootFailed)).To(Equal(0))

			ExpectObjectReconciled(ctx, env.Client, rebootController, nodeClaim)
			expectReplaced(nodeClaim, "recovery_timeout")

			// Once deleting, termination owns the NodeClaim.
			ExpectObjectReconciled(ctx, env.Client, rebootController, nodeClaim)
			Expect(recorder.Calls(events.RebootFailed)).To(Equal(1))
		})

		It("stamps the reboot drain bound as the termination deadline when escalating to replacement", func() {
			nodeClaim.Annotations[v1.RebootTerminationGracePeriodAnnotationKey] = "5m0s"
			nodeClaim.Finalizers = append(nodeClaim.Finalizers, "test.karpenter.sh/hold")
			env.Clock.Step(21 * time.Minute)
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node)
			ExpectObjectReconciled(ctx, env.Client, rebootController, nodeClaim)

			expectReplaced(nodeClaim, "recovery_timeout")
			nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
			Expect(nodeClaim.Annotations).To(HaveKeyWithValue(v1.NodeClaimTerminationTimestampAnnotationKey, env.Clock.Now().Add(5*time.Minute).Format(time.RFC3339)))
			ExpectFinalizersRemoved(ctx, env.Client, nodeClaim)
		})

		It("does not extend an earlier termination deadline when escalating to replacement", func() {
			env.Clock.Step(21 * time.Minute)
			earlier := env.Clock.Now().Add(time.Minute).Format(time.RFC3339)
			nodeClaim.Annotations[v1.RebootTerminationGracePeriodAnnotationKey] = "5m0s"
			nodeClaim.Annotations[v1.NodeClaimTerminationTimestampAnnotationKey] = earlier
			nodeClaim.Finalizers = append(nodeClaim.Finalizers, "test.karpenter.sh/hold")
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node)
			ExpectObjectReconciled(ctx, env.Client, rebootController, nodeClaim)

			expectReplaced(nodeClaim, "recovery_timeout")
			nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
			Expect(nodeClaim.Annotations).To(HaveKeyWithValue(v1.NodeClaimTerminationTimestampAnnotationKey, earlier))
			ExpectFinalizersRemoved(ctx, env.Client, nodeClaim)
		})

		It("stamps no termination deadline when escalating an unbounded reboot", func() {
			delete(nodeClaim.Annotations, v1.RebootTerminationGracePeriodAnnotationKey)
			nodeClaim.Finalizers = append(nodeClaim.Finalizers, "test.karpenter.sh/hold")
			env.Clock.Step(21 * time.Minute)
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node)
			ExpectObjectReconciled(ctx, env.Client, rebootController, nodeClaim)

			expectReplaced(nodeClaim, "recovery_timeout")
			nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
			Expect(nodeClaim.Annotations).ToNot(HaveKey(v1.NodeClaimTerminationTimestampAnnotationKey))
			ExpectFinalizersRemoved(ctx, env.Client, nodeClaim)
		})

		It("fails when the node is gone and the deadline has elapsed", func() {
			env.Clock.Step(21 * time.Minute)
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim)
			ExpectObjectReconciled(ctx, env.Client, rebootController, nodeClaim)

			expectReplaced(nodeClaim, "recovery_timeout")
		})

		It("keeps polling when the node is gone but the deadline has not elapsed", func() {
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim)
			result := ExpectObjectReconciled(ctx, env.Client, rebootController, nodeClaim)

			Expect(result.RequeueAfter).To(BeNumerically(">", 0))
			nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
			Expect(nodeClaim.StatusConditions().Get(v1.ConditionTypeRebooting).Reason).To(Equal(v1.RebootReasonIssued))
		})
	})

	Context("Reason label", func() {
		BeforeEach(func() {
			nodeClaim.StatusConditions().SetTrueWithReason(v1.ConditionTypeRebooting, v1.RebootReasonIssued, "reboot issued")
			nodeClaim.Annotations[v1.RebootPreBootIDAnnotationKey] = "boot-1"
			nodeClaim.Annotations[v1.RebootIssuedAtAnnotationKey] = env.Clock.Now().UTC().Format(time.RFC3339Nano)
		})

		It("labels a successful reboot with the disruption reason that committed it", func() {
			nodeClaim.StatusConditions().SetTrueWithReason(v1.ConditionTypeDisruptionReason, string(v1.DisruptionReasonDrifted), string(v1.DisruptionReasonDrifted))
			node.Status.NodeInfo.BootID = "boot-2"
			node.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node)
			ExpectObjectReconciled(ctx, env.Client, rebootController, nodeClaim)

			Expect(ExpectExists(ctx, env.Client, nodeClaim).StatusConditions().Get(v1.ConditionTypeRebooting).Reason).To(Equal(v1.RebootReasonSucceeded))
			ExpectMetricCounterValue(reboot.RebootsTotal, 1, map[string]string{"result": "succeeded", "reason": "drifted"})
			ExpectMetricHistogramSampleCountValue("karpenter_nodes_reboot_duration_seconds", 1, map[string]string{"result": "succeeded", "reason": "drifted"})
			ExpectMetricHistogramSampleCountValue("karpenter_nodes_reboot_recovery_duration_seconds", 1, map[string]string{"reason": "drifted"})
		})

		It("labels a failed reboot with the disruption reason that committed it", func() {
			nodeClaim.StatusConditions().SetTrueWithReason(v1.ConditionTypeDisruptionReason, string(v1.DisruptionReasonUnhealthy), string(v1.DisruptionReasonUnhealthy))
			env.Clock.Step(21 * time.Minute)
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node)
			ExpectObjectReconciled(ctx, env.Client, rebootController, nodeClaim)

			ExpectMetricCounterValue(reboot.RebootsTotal, 1, map[string]string{"result": "recovery_timeout", "reason": "unhealthy"})
			ExpectMetricHistogramSampleCountValue("karpenter_nodes_reboot_duration_seconds", 1, map[string]string{"result": "recovery_timeout", "reason": "unhealthy"})
		})

		It("leaves the reason empty when the reboot carries no disruption reason", func() {
			node.Status.NodeInfo.BootID = "boot-2"
			node.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node)
			ExpectObjectReconciled(ctx, env.Client, rebootController, nodeClaim)

			ExpectMetricCounterValue(reboot.RebootsTotal, 1, map[string]string{"result": "succeeded", "reason": ""})
		})
	})
})
