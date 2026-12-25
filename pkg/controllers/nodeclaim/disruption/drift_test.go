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

package disruption_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/go-logr/logr/funcr"
	"github.com/imdario/mergo"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/log"

	v1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/cloudprovider/fake"
	cloudprovideroverlay "sigs.k8s.io/karpenter/pkg/cloudprovider/overlay"
	"sigs.k8s.io/karpenter/pkg/controllers/nodeclaim/disruption"
	"sigs.k8s.io/karpenter/pkg/controllers/nodepool/hash"
	"sigs.k8s.io/karpenter/pkg/scheduling"
	"sigs.k8s.io/karpenter/pkg/test"
	. "sigs.k8s.io/karpenter/pkg/test/expectations"
)

type erroringCloudProvider struct {
	cloudprovider.CloudProvider
	err error
}

func (e *erroringCloudProvider) GetDriftStatus(context.Context, *v1.NodeClaim) (cloudprovider.DriftStatus, error) {
	return cloudprovider.DriftStatus{}, e.err
}

var _ = Describe("Drift", func() {
	var nodePool *v1.NodePool
	var nodeClaim *v1.NodeClaim
	var node *corev1.Node
	BeforeEach(func() {
		nodePool = test.NodePool()
		nodeClaim, node = test.NodeClaimAndNode(v1.NodeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Labels: map[string]string{
					v1.NodePoolLabelKey:            nodePool.Name,
					corev1.LabelInstanceTypeStable: it.Name,
					corev1.LabelTopologyZone:       "test-zone-1a",
					v1.CapacityTypeLabelKey:        v1.CapacityTypeSpot,
				},
				Annotations: map[string]string{
					v1.NodePoolHashAnnotationKey: nodePool.Hash(),
				},
			},
		})
		// NodeClaims are required to be launched before they can be evaluated for drift
		nodeClaim.StatusConditions().SetTrue(v1.ConditionTypeLaunched)
		Expect(nodeClaim.StatusConditions().Clear(v1.ConditionTypeDrifted)).To(Succeed())
	})
	DescribeTable(
		"Drift",
		func(isNodeClaimManaged bool) {
			cp.Drifted = "drifted"
			if !isNodeClaimManaged {
				nodeClaim.Spec.NodeClassRef = &v1.NodeClassReference{
					Group: "karpenter.test.sh",
					Kind:  "UnmanagedNodeClass",
					Name:  "default",
				}
			}
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim)
			ExpectObjectReconciled(ctx, env.Client, nodeClaimDisruptionController, nodeClaim)

			nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
			if isNodeClaimManaged {
				Expect(nodeClaim.StatusConditions().Get(v1.ConditionTypeDrifted).IsTrue()).To(BeTrue())
			} else {
				Expect(nodeClaim.StatusConditions().Get(v1.ConditionTypeDrifted).IsUnknown()).To(BeTrue())
			}
		},
		Entry("should detect drift", true),
		Entry("should ignore drift for NodeClaims not managed by this instance of Karpenter", false),
	)
	DescribeTable("should read the cloud provider drift status",
		func(driftStatus cloudprovider.DriftStatus, expectedReason string) {
			// The NodeClaim is already drifted with a stale reason, so the provider's reason must replace it.
			nodeClaim.StatusConditions().SetTrueWithReason(v1.ConditionTypeDrifted, "Stale", "Stale")
			cp.DriftStatuses[nodeClaim.Name] = driftStatus
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim)
			ExpectObjectReconciled(ctx, env.Client, nodeClaimDisruptionController, nodeClaim)

			nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
			Expect(nodeClaim.StatusConditions().Get(v1.ConditionTypeDrifted).IsTrue()).To(BeTrue())
			Expect(nodeClaim.StatusConditions().Get(v1.ConditionTypeDrifted).Reason).To(Equal(expectedReason))
		},
		Entry("RebootNode is drift", cloudprovider.DriftStatus{Action: cloudprovider.RebootNode, Reason: "AMIDrift"}, "AMIDrift"),
		Entry("ReplaceNode is drift", cloudprovider.DriftStatus{Action: cloudprovider.ReplaceNode, Reason: "AMIDrift"}, "AMIDrift"),
	)
	DescribeTable("should keep the drift state as it is when the cloud provider drift status is invalid",
		func(driftStatus cloudprovider.DriftStatus, drifted bool) {
			if drifted {
				nodeClaim.StatusConditions().SetTrueWithReason(v1.ConditionTypeDrifted, "AMIDrift", "AMIDrift")
			}
			cp.DriftStatuses[nodeClaim.Name] = driftStatus
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim)
			result := ExpectObjectReconciled(ctx, env.Client, nodeClaimDisruptionController, nodeClaim)
			Expect(result.RequeueAfter).To(Equal(5 * time.Minute))

			nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
			if !drifted {
				Expect(nodeClaim.StatusConditions().Get(v1.ConditionTypeDrifted)).To(BeNil())
				return
			}
			Expect(nodeClaim.StatusConditions().Get(v1.ConditionTypeDrifted).IsTrue()).To(BeTrue())
			Expect(nodeClaim.StatusConditions().Get(v1.ConditionTypeDrifted).Reason).To(Equal("AMIDrift"))
		},
		Entry("an empty status, drifted", cloudprovider.DriftStatus{}, true),
		Entry("an empty status, not drifted", cloudprovider.DriftStatus{}, false),
		Entry("RebootNode without a reason, drifted", cloudprovider.DriftStatus{Action: cloudprovider.RebootNode}, true),
		Entry("an unknown action, drifted", cloudprovider.DriftStatus{Action: "Teleport", Reason: "AMIDrift"}, true),
	)
	It("should log an invalid cloud provider drift status as an error on every drift check", func() {
		var lines []string
		logCtx := log.IntoContext(ctx, funcr.NewJSON(func(obj string) { lines = append(lines, obj) }, funcr.Options{}))
		errorLines := func() int {
			return lo.CountBy(lines, func(l string) bool {
				return strings.Contains(l, "ignoring invalid cloud provider drift status") && strings.Contains(l, `"error":`)
			})
		}
		nodeClaim.StatusConditions().SetTrueWithReason(v1.ConditionTypeDrifted, "AMIDrift", "AMIDrift")
		cp.DriftStatuses[nodeClaim.Name] = cloudprovider.DriftStatus{Action: "Teleport", Reason: "AMIDrift"}
		ExpectApplied(ctx, env.Client, nodePool, nodeClaim)

		ExpectObjectReconciled(logCtx, env.Client, nodeClaimDisruptionController, nodeClaim)
		ExpectObjectReconciled(logCtx, env.Client, nodeClaimDisruptionController, nodeClaim)
		Expect(errorLines()).To(Equal(2))
	})
	DescribeTable("should keep the drift state as it is while an in-place operation is in progress",
		func(drifted bool) {
			if drifted {
				nodeClaim.StatusConditions().SetTrueWithReason(v1.ConditionTypeDrifted, "AMIDrift", "AMIDrift")
			}
			cp.DriftOperationsInProgress.Insert(nodeClaim.Name)
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim)
			result := ExpectObjectReconciled(ctx, env.Client, nodeClaimDisruptionController, nodeClaim)
			Expect(result.RequeueAfter).To(Equal(time.Minute))

			nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
			if !drifted {
				Expect(nodeClaim.StatusConditions().Get(v1.ConditionTypeDrifted)).To(BeNil())
				return
			}
			Expect(nodeClaim.StatusConditions().Get(v1.ConditionTypeDrifted).IsTrue()).To(BeTrue())
			Expect(nodeClaim.StatusConditions().Get(v1.ConditionTypeDrifted).Reason).To(Equal("AMIDrift"))
		},
		Entry("drifted", true),
		Entry("not drifted", false),
	)
	It("should recognize an in-place operation in progress the cloud provider wraps", func() {
		nodeClaim.StatusConditions().SetTrueWithReason(v1.ConditionTypeDrifted, "AMIDrift", "AMIDrift")
		cp.DriftStatusErrors[nodeClaim.Name] = fmt.Errorf("describing instance, %w",
			cloudprovider.NewDriftOperationInProgressError(errors.New("root volume replacement task is running")))
		ExpectApplied(ctx, env.Client, nodePool, nodeClaim)
		result := ExpectObjectReconciled(ctx, env.Client, nodeClaimDisruptionController, nodeClaim)
		Expect(result.RequeueAfter).To(Equal(time.Minute))

		nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
		Expect(nodeClaim.StatusConditions().Get(v1.ConditionTypeDrifted).Reason).To(Equal("AMIDrift"))
	})
	It("should keep the Drifted condition and return the error when the cloud provider fails", func() {
		nodeClaim.StatusConditions().SetTrueWithReason(v1.ConditionTypeDrifted, "AMIDrift", "AMIDrift")
		cp.DriftStatusErrors[nodeClaim.Name] = errors.New("cloud API is unavailable")
		ExpectApplied(ctx, env.Client, nodePool, nodeClaim)
		_ = ExpectObjectReconcileFailed(ctx, env.Client, nodeClaimDisruptionController, nodeClaim)

		nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
		Expect(nodeClaim.StatusConditions().Get(v1.ConditionTypeDrifted).IsTrue()).To(BeTrue())
		Expect(nodeClaim.StatusConditions().Get(v1.ConditionTypeDrifted).Reason).To(Equal("AMIDrift"))
	})
	It("should detect stale instance type drift if the instance type label doesn't exist", func() {
		delete(nodeClaim.Labels, corev1.LabelInstanceTypeStable)
		ExpectApplied(ctx, env.Client, nodePool, nodeClaim)
		env.Clock.Step(time.Hour * 2) // To move 2h past the creationTimestamp
		ExpectObjectReconciled(ctx, env.Client, nodeClaimDisruptionController, nodeClaim)

		nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
		Expect(nodeClaim.StatusConditions().Get(v1.ConditionTypeDrifted).IsTrue()).To(BeTrue())
	})
	It("should add resource context to instance type errors", func() {
		providerErr := errors.New("provider unavailable")
		cp.ErrorsForNodePool[nodePool.Name] = providerErr
		controller := disruption.NewController(env.Clock, env.Client, cloudprovideroverlay.Decorate(cp, nil, nil))
		ExpectApplied(ctx, env.Client, nodePool, nodeClaim)
		env.Clock.Step(time.Hour * 2)

		_, err := controller.Reconcile(ctx, nodeClaim)
		Expect(err).To(MatchError(fmt.Sprintf(
			"getting drift, checking instance type drift, getting cloud provider instance types, %s (NodePool=%s) (NodeClaim=%s)",
			providerErr,
			nodePool.Name,
			nodeClaim.Name,
		)))
		Expect(errors.Is(err, providerErr)).To(BeTrue())
	})
	It("should add NodeClaim context to drift errors", func() {
		providerErr := errors.New("provider unavailable")
		controller := disruption.NewController(env.Clock, env.Client, &erroringCloudProvider{
			CloudProvider: cp,
			err:           providerErr,
		})
		ExpectApplied(ctx, env.Client, nodePool, nodeClaim)

		_, err := controller.Reconcile(ctx, nodeClaim)
		Expect(err).To(MatchError(fmt.Sprintf(
			"getting drift, checking cloud provider drift, %s (NodeClaim=%s)",
			providerErr,
			nodeClaim.Name,
		)))
		Expect(errors.Is(err, providerErr)).To(BeTrue())
	})
	It("should detect stale instance type drift if the instance type doesn't exist", func() {
		cp.InstanceTypes = nil
		ExpectApplied(ctx, env.Client, nodePool, nodeClaim)
		env.Clock.Step(time.Hour * 2) // To move 2h past the creationTimestamp
		ExpectObjectReconciled(ctx, env.Client, nodeClaimDisruptionController, nodeClaim)

		nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
		Expect(nodeClaim.StatusConditions().Get(v1.ConditionTypeDrifted).IsTrue()).To(BeTrue())
	})
	It("should detect stale instance type drift if the instance type offerings doesn't exist", func() {
		cp.InstanceTypes = lo.Map(cp.InstanceTypes, func(it *cloudprovider.InstanceType, _ int) *cloudprovider.InstanceType {
			it.Offerings = cloudprovider.Offerings{}
			return it
		})
		ExpectApplied(ctx, env.Client, nodePool, nodeClaim)
		env.Clock.Step(time.Hour * 2) // To move 2h past the creationTimestamp
		ExpectObjectReconciled(ctx, env.Client, nodeClaimDisruptionController, nodeClaim)

		nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
		Expect(nodeClaim.StatusConditions().Get(v1.ConditionTypeDrifted).IsTrue()).To(BeTrue())
	})
	It("should detect stale instance type drift if the instance type offerings aren't compatible with the nodeclaim", func() {
		cp.InstanceTypes = lo.Map(cp.InstanceTypes, func(it *cloudprovider.InstanceType, _ int) *cloudprovider.InstanceType {
			if it.Name == nodeClaim.Labels[corev1.LabelInstanceTypeStable] {
				for i := range it.Offerings {
					it.Offerings[i].Requirements = scheduling.NewLabelRequirements(map[string]string{
						corev1.LabelTopologyZone: test.RandomName(),
					})
				}
			}
			return it
		})
		ExpectApplied(ctx, env.Client, nodePool, nodeClaim)
		env.Clock.Step(time.Hour * 2) // To move 2h past the creationTimestamp
		ExpectObjectReconciled(ctx, env.Client, nodeClaimDisruptionController, nodeClaim)

		nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
		Expect(nodeClaim.StatusConditions().Get(v1.ConditionTypeDrifted).IsTrue()).To(BeTrue())
	})
	It("should detect static drift before cloud provider drift", func() {
		cp.Drifted = "drifted"
		nodePool.Annotations = lo.Assign(nodePool.Annotations, map[string]string{
			v1.NodePoolHashAnnotationKey:        "test-123456789",
			v1.NodePoolHashVersionAnnotationKey: v1.NodePoolHashVersion,
		})
		nodeClaim.Annotations = lo.Assign(nodeClaim.Annotations, map[string]string{
			v1.NodePoolHashAnnotationKey:        "test-123",
			v1.NodePoolHashVersionAnnotationKey: v1.NodePoolHashVersion,
		})
		ExpectApplied(ctx, env.Client, nodePool, nodeClaim)
		ExpectObjectReconciled(ctx, env.Client, nodeClaimDisruptionController, nodeClaim)

		nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
		Expect(nodeClaim.StatusConditions().Get(v1.ConditionTypeDrifted).IsTrue()).To(BeTrue())
		Expect(nodeClaim.StatusConditions().Get(v1.ConditionTypeDrifted).Reason).To(Equal(string(disruption.NodePoolDrifted)))
	})
	It("should detect node requirement drift before cloud provider drift", func() {
		cp.Drifted = "drifted"
		nodePool.Spec.Template.Spec.Requirements = []v1.NodeSelectorRequirementWithMinValues{
			{
				Key:      corev1.LabelInstanceTypeStable,
				Operator: corev1.NodeSelectorOpDoesNotExist,
			},
		}
		ExpectApplied(ctx, env.Client, nodePool, nodeClaim)
		ExpectObjectReconciled(ctx, env.Client, nodeClaimDisruptionController, nodeClaim)

		nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
		Expect(nodeClaim.StatusConditions().Get(v1.ConditionTypeDrifted).IsTrue()).To(BeTrue())
		Expect(nodeClaim.StatusConditions().Get(v1.ConditionTypeDrifted).Reason).To(Equal(string(disruption.RequirementsDrifted)))
	})
	It("should remove the status condition from the nodeClaim when the nodeClaim launch condition is unknown", func() {
		cp.Drifted = "drifted"
		nodeClaim.StatusConditions().SetTrue(v1.ConditionTypeDrifted)
		ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node)
		nodeClaim.StatusConditions().SetUnknown(v1.ConditionTypeLaunched)
		ExpectApplied(ctx, env.Client, nodeClaim)

		ExpectObjectReconciled(ctx, env.Client, nodeClaimDisruptionController, nodeClaim)

		nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
		Expect(nodeClaim.StatusConditions().Get(v1.ConditionTypeDrifted)).To(BeNil())
	})
	It("should remove the status condition from the nodeClaim when the nodeClaim launch condition is false", func() {
		cp.Drifted = "drifted"
		nodeClaim.StatusConditions().SetTrue(v1.ConditionTypeDrifted)
		ExpectApplied(ctx, env.Client, nodePool, nodeClaim, node)
		nodeClaim.StatusConditions().SetFalse(v1.ConditionTypeLaunched, "LaunchFailed", "LaunchFailed")
		ExpectApplied(ctx, env.Client, nodeClaim)

		ExpectObjectReconciled(ctx, env.Client, nodeClaimDisruptionController, nodeClaim)

		nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
		Expect(nodeClaim.StatusConditions().Get(v1.ConditionTypeDrifted)).To(BeNil())
	})
	It("should not detect drift if the nodePool does not exist", func() {
		cp.Drifted = "drifted"
		ExpectApplied(ctx, env.Client, nodeClaim)
		ExpectObjectReconciled(ctx, env.Client, nodeClaimDisruptionController, nodeClaim)

		nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
		Expect(nodeClaim.StatusConditions().Get(v1.ConditionTypeDrifted)).To(BeNil())
	})
	It("should remove the status condition from the nodeClaim if the nodeClaim is no longer drifted", func() {
		nodeClaim.StatusConditions().SetTrue(v1.ConditionTypeDrifted)
		ExpectApplied(ctx, env.Client, nodePool, nodeClaim)

		ExpectObjectReconciled(ctx, env.Client, nodeClaimDisruptionController, nodeClaim)

		nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
		Expect(nodeClaim.StatusConditions().Get(v1.ConditionTypeDrifted)).To(BeNil())
	})
	Context("NodeRequirement Drift", func() {
		DescribeTable("",
			func(oldNodePoolReq []v1.NodeSelectorRequirementWithMinValues, newNodePoolReq []v1.NodeSelectorRequirementWithMinValues, labels map[string]string, drifted bool) {
				nodePool.Spec.Template.Spec.Requirements = oldNodePoolReq
				nodeClaim.Labels = lo.Assign(nodeClaim.Labels, labels)

				ExpectApplied(ctx, env.Client, nodePool, nodeClaim)
				ExpectObjectReconciled(ctx, env.Client, nodeClaimDisruptionController, nodeClaim)
				nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
				Expect(nodeClaim.StatusConditions().Get(v1.ConditionTypeDrifted)).To(BeNil())

				nodePool.Spec.Template.Spec.Requirements = newNodePoolReq
				ExpectApplied(ctx, env.Client, nodePool)
				ExpectObjectReconciled(ctx, env.Client, nodeClaimDisruptionController, nodeClaim)
				nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
				if drifted {
					Expect(nodeClaim.StatusConditions().Get(v1.ConditionTypeDrifted).IsTrue()).To(BeTrue())
				} else {
					Expect(nodeClaim.StatusConditions().Get(v1.ConditionTypeDrifted)).To(BeNil())
				}
			},
			Entry(
				"should return drifted if the nodePool node requirement is updated",
				[]v1.NodeSelectorRequirementWithMinValues{
					{Key: v1.CapacityTypeLabelKey, Operator: corev1.NodeSelectorOpIn, Values: []string{v1.CapacityTypeOnDemand}},
					{Key: corev1.LabelArchStable, Operator: corev1.NodeSelectorOpIn, Values: []string{v1.ArchitectureAmd64}},
					{Key: corev1.LabelOSStable, Operator: corev1.NodeSelectorOpIn, Values: []string{string(corev1.Linux)}},
				},
				[]v1.NodeSelectorRequirementWithMinValues{
					{Key: v1.CapacityTypeLabelKey, Operator: corev1.NodeSelectorOpIn, Values: []string{v1.CapacityTypeSpot}},
				},
				map[string]string{
					v1.CapacityTypeLabelKey: v1.CapacityTypeOnDemand,
					corev1.LabelArchStable:  v1.ArchitectureAmd64,
					corev1.LabelOSStable:    string(corev1.Linux),
				},
				true),
			Entry(
				"should return drifted if a new node requirement is added",
				[]v1.NodeSelectorRequirementWithMinValues{
					{Key: v1.CapacityTypeLabelKey, Operator: corev1.NodeSelectorOpIn, Values: []string{v1.CapacityTypeOnDemand}},
					{Key: corev1.LabelOSStable, Operator: corev1.NodeSelectorOpIn, Values: []string{string(corev1.Linux)}},
				},
				[]v1.NodeSelectorRequirementWithMinValues{
					{Key: v1.CapacityTypeLabelKey, Operator: corev1.NodeSelectorOpIn, Values: []string{v1.CapacityTypeOnDemand}},
					{Key: corev1.LabelOSStable, Operator: corev1.NodeSelectorOpIn, Values: []string{string(corev1.Linux)}},
					{Key: corev1.LabelArchStable, Operator: corev1.NodeSelectorOpIn, Values: []string{v1.ArchitectureAmd64}},
				},
				map[string]string{
					v1.CapacityTypeLabelKey: v1.CapacityTypeOnDemand,
					corev1.LabelOSStable:    string(corev1.Linux),
				},
				true,
			),
			Entry(
				"should return drifted if a node requirement is reduced",
				[]v1.NodeSelectorRequirementWithMinValues{
					{Key: v1.CapacityTypeLabelKey, Operator: corev1.NodeSelectorOpIn, Values: []string{v1.CapacityTypeOnDemand}},
					{Key: corev1.LabelOSStable, Operator: corev1.NodeSelectorOpIn, Values: []string{string(corev1.Linux), string(corev1.Windows)}},
				},
				[]v1.NodeSelectorRequirementWithMinValues{
					{Key: v1.CapacityTypeLabelKey, Operator: corev1.NodeSelectorOpIn, Values: []string{v1.CapacityTypeOnDemand}},
					{Key: corev1.LabelOSStable, Operator: corev1.NodeSelectorOpIn, Values: []string{string(corev1.Windows)}},
				},
				map[string]string{
					v1.CapacityTypeLabelKey: v1.CapacityTypeOnDemand,
					corev1.LabelOSStable:    string(corev1.Linux),
				},
				true,
			),
			Entry(
				"should not return drifted if a node requirement is expanded",
				[]v1.NodeSelectorRequirementWithMinValues{
					{Key: v1.CapacityTypeLabelKey, Operator: corev1.NodeSelectorOpIn, Values: []string{v1.CapacityTypeOnDemand}},
					{Key: corev1.LabelOSStable, Operator: corev1.NodeSelectorOpIn, Values: []string{string(corev1.Linux)}},
				},
				[]v1.NodeSelectorRequirementWithMinValues{
					{Key: v1.CapacityTypeLabelKey, Operator: corev1.NodeSelectorOpIn, Values: []string{v1.CapacityTypeOnDemand}},
					{Key: corev1.LabelOSStable, Operator: corev1.NodeSelectorOpIn, Values: []string{string(corev1.Linux), string(corev1.Windows)}},
				},
				map[string]string{
					v1.CapacityTypeLabelKey: v1.CapacityTypeOnDemand,
					corev1.LabelOSStable:    string(corev1.Linux),
				},
				false,
			),
			Entry(
				"should not return drifted if a node requirement set to Exists",
				[]v1.NodeSelectorRequirementWithMinValues{
					{Key: v1.CapacityTypeLabelKey, Operator: corev1.NodeSelectorOpIn, Values: []string{v1.CapacityTypeOnDemand}},
					{Key: corev1.LabelOSStable, Operator: corev1.NodeSelectorOpIn, Values: []string{string(corev1.Linux)}},
				},
				[]v1.NodeSelectorRequirementWithMinValues{
					{Key: v1.CapacityTypeLabelKey, Operator: corev1.NodeSelectorOpIn, Values: []string{v1.CapacityTypeOnDemand}},
					{Key: corev1.LabelOSStable, Operator: corev1.NodeSelectorOpExists, Values: []string{}},
				},
				map[string]string{
					v1.CapacityTypeLabelKey: v1.CapacityTypeOnDemand,
					corev1.LabelOSStable:    string(corev1.Linux),
				},
				false,
			),
			Entry(
				"should return drifted if a node requirement set to DoesNotExists",
				[]v1.NodeSelectorRequirementWithMinValues{
					{Key: v1.CapacityTypeLabelKey, Operator: corev1.NodeSelectorOpIn, Values: []string{v1.CapacityTypeOnDemand}},
					{Key: corev1.LabelOSStable, Operator: corev1.NodeSelectorOpIn, Values: []string{string(corev1.Linux)}},
				},
				[]v1.NodeSelectorRequirementWithMinValues{
					{Key: v1.CapacityTypeLabelKey, Operator: corev1.NodeSelectorOpIn, Values: []string{v1.CapacityTypeOnDemand}},
					{Key: corev1.LabelOSStable, Operator: corev1.NodeSelectorOpDoesNotExist, Values: []string{}},
				},
				map[string]string{
					v1.CapacityTypeLabelKey: v1.CapacityTypeOnDemand,
					corev1.LabelOSStable:    string(corev1.Linux),
				},
				true,
			),
			Entry(
				"should not return drifted if a nodeClaim is greater then node requirement",
				[]v1.NodeSelectorRequirementWithMinValues{
					{Key: v1.CapacityTypeLabelKey, Operator: corev1.NodeSelectorOpIn, Values: []string{v1.CapacityTypeOnDemand}},
					{Key: "test-label", Operator: corev1.NodeSelectorOpGt, Values: []string{"2"}},
				},
				[]v1.NodeSelectorRequirementWithMinValues{
					{Key: v1.CapacityTypeLabelKey, Operator: corev1.NodeSelectorOpIn, Values: []string{v1.CapacityTypeOnDemand}},
					{Key: "test-label", Operator: corev1.NodeSelectorOpGt, Values: []string{"10"}},
				},
				map[string]string{
					v1.CapacityTypeLabelKey: v1.CapacityTypeOnDemand,
					"test-label":            "5",
				},
				true,
			),
			Entry(
				"should not return drifted if a nodeClaim is less then node requirement",
				[]v1.NodeSelectorRequirementWithMinValues{
					{Key: v1.CapacityTypeLabelKey, Operator: corev1.NodeSelectorOpIn, Values: []string{v1.CapacityTypeOnDemand}},
					{Key: "test-label", Operator: corev1.NodeSelectorOpLt, Values: []string{"5"}},
				},
				[]v1.NodeSelectorRequirementWithMinValues{
					{Key: v1.CapacityTypeLabelKey, Operator: corev1.NodeSelectorOpIn, Values: []string{v1.CapacityTypeOnDemand}},
					{Key: "test-label", Operator: corev1.NodeSelectorOpLt, Values: []string{"1"}},
				},
				map[string]string{
					v1.CapacityTypeLabelKey: v1.CapacityTypeOnDemand,
					"test-label":            "2",
				},
				true,
			),
		)
		It("should return drifted only on NodeClaims that are drifted from an updated nodePool", func() {
			nodePool.Spec.Template.Spec.Requirements = []v1.NodeSelectorRequirementWithMinValues{
				{Key: v1.CapacityTypeLabelKey, Operator: corev1.NodeSelectorOpIn, Values: []string{v1.CapacityTypeOnDemand}},
				{Key: corev1.LabelOSStable, Operator: corev1.NodeSelectorOpIn, Values: []string{string(corev1.Linux), string(corev1.Windows)}},
			}
			nodeClaim.Labels = lo.Assign(nodeClaim.Labels, map[string]string{
				v1.CapacityTypeLabelKey: v1.CapacityTypeOnDemand,
				corev1.LabelOSStable:    string(corev1.Linux),
			})
			nodeClaimTwo, _ := test.NodeClaimAndNode(v1.NodeClaim{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						v1.NodePoolLabelKey:            nodePool.Name,
						corev1.LabelInstanceTypeStable: it.Name,
						v1.CapacityTypeLabelKey:        v1.CapacityTypeOnDemand,
						corev1.LabelOSStable:           string(corev1.Windows),
					},
					Annotations: map[string]string{
						v1.NodePoolHashAnnotationKey: nodePool.Hash(),
					},
				},
				Status: v1.NodeClaimStatus{
					ProviderID: test.RandomProviderID(),
				},
			})
			nodeClaimTwo.StatusConditions().SetTrue(v1.ConditionTypeLaunched)
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim, nodeClaimTwo)

			ExpectObjectReconciled(ctx, env.Client, nodeClaimDisruptionController, nodeClaim)
			ExpectObjectReconciled(ctx, env.Client, nodeClaimDisruptionController, nodeClaimTwo)
			nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
			nodeClaimTwo = ExpectExists(ctx, env.Client, nodeClaimTwo)
			Expect(nodeClaim.StatusConditions().Get(v1.ConditionTypeDrifted)).To(BeNil())
			Expect(nodeClaimTwo.StatusConditions().Get(v1.ConditionTypeDrifted)).To(BeNil())

			// Removed Windows OS
			nodePool.Spec.Template.Spec.Requirements = []v1.NodeSelectorRequirementWithMinValues{
				{Key: v1.CapacityTypeLabelKey, Operator: corev1.NodeSelectorOpIn, Values: []string{v1.CapacityTypeOnDemand}},
				{Key: corev1.LabelOSStable, Operator: corev1.NodeSelectorOpIn, Values: []string{string(corev1.Linux)}},
			}
			ExpectApplied(ctx, env.Client, nodePool)

			ExpectObjectReconciled(ctx, env.Client, nodeClaimDisruptionController, nodeClaim)
			nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
			Expect(nodeClaim.StatusConditions().Get(v1.ConditionTypeDrifted)).To(BeNil())

			ExpectObjectReconciled(ctx, env.Client, nodeClaimDisruptionController, nodeClaimTwo)
			nodeClaimTwo = ExpectExists(ctx, env.Client, nodeClaimTwo)
			Expect(nodeClaimTwo.StatusConditions().Get(v1.ConditionTypeDrifted).IsTrue()).To(BeTrue())
		})

	})
	Context("NodePool Static Drift", func() {
		var nodePoolController *hash.Controller
		BeforeEach(func() {
			nodePoolController = hash.NewController(env.Client, cp)
			nodePool = &v1.NodePool{
				ObjectMeta: nodePool.ObjectMeta,
				Spec: v1.NodePoolSpec{
					Template: v1.NodeClaimTemplate{
						ObjectMeta: v1.ObjectMeta{
							Annotations: map[string]string{
								"keyAnnotation":  "valueAnnotation",
								"keyAnnotation2": "valueAnnotation2",
							},
							Labels: map[string]string{
								"keyLabel":  "valueLabel",
								"keyLabel2": "valueLabel2",
							},
						},
						Spec: v1.NodeClaimTemplateSpec{
							Requirements: nodePool.Spec.Template.Spec.Requirements,
							NodeClassRef: &v1.NodeClassReference{
								Group: "karpenter.test.sh",
								Kind:  "TestNodeClass",
								Name:  "default",
							},
							Taints: []corev1.Taint{
								{
									Key:    "keyvalue1",
									Effect: corev1.TaintEffectNoExecute,
								},
							},
							StartupTaints: []corev1.Taint{
								{
									Key:    "startupkeyvalue1",
									Effect: corev1.TaintEffectNoExecute,
								},
							},
							ExpireAfter:            v1.MustParseNillableDuration("5m"),
							TerminationGracePeriod: &metav1.Duration{Duration: 5 * time.Minute},
						},
					},
				},
			}
			nodeClaim.Annotations[v1.NodePoolHashAnnotationKey] = nodePool.Hash()
		})
		// We need to test each all the fields on the NodePool when we expect the field to be drifted
		// This will also test that the NodePool fields can be hashed.
		DescribeTable("should detect drift on changes to the static fields",
			func(changes v1.NodePool) {
				ExpectApplied(ctx, env.Client, nodePool, nodeClaim)
				ExpectObjectReconciled(ctx, env.Client, nodePoolController, nodePool)
				ExpectObjectReconciled(ctx, env.Client, nodeClaimDisruptionController, nodeClaim)
				nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
				Expect(nodeClaim.StatusConditions().Get(v1.ConditionTypeDrifted)).To(BeNil())

				nodePool = ExpectExists(ctx, env.Client, nodePool)
				Expect(mergo.Merge(nodePool, changes, mergo.WithOverride)).To(Succeed())
				ExpectApplied(ctx, env.Client, nodePool)

				ExpectObjectReconciled(ctx, env.Client, nodePoolController, nodePool)
				ExpectObjectReconciled(ctx, env.Client, nodeClaimDisruptionController, nodeClaim)
				nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
				Expect(nodeClaim.StatusConditions().Get(v1.ConditionTypeDrifted).IsTrue()).To(BeTrue())
			},
			Entry("Annotations", v1.NodePool{Spec: v1.NodePoolSpec{Template: v1.NodeClaimTemplate{ObjectMeta: v1.ObjectMeta{Annotations: map[string]string{"keyAnnotationTest": "valueAnnotationTest"}}}}}),
			Entry("Labels", v1.NodePool{Spec: v1.NodePoolSpec{Template: v1.NodeClaimTemplate{ObjectMeta: v1.ObjectMeta{Labels: map[string]string{"keyLabelTest": "valueLabelTest"}}}}}),
			Entry("Taints", v1.NodePool{Spec: v1.NodePoolSpec{Template: v1.NodeClaimTemplate{Spec: v1.NodeClaimTemplateSpec{Taints: []corev1.Taint{{Key: "keytest2taint", Effect: corev1.TaintEffectNoExecute}}}}}}),
			Entry("StartupTaints", v1.NodePool{Spec: v1.NodePoolSpec{Template: v1.NodeClaimTemplate{Spec: v1.NodeClaimTemplateSpec{StartupTaints: []corev1.Taint{{Key: "keytest2taint", Effect: corev1.TaintEffectNoExecute}}}}}}),
			Entry("NodeClassRef Name", v1.NodePool{Spec: v1.NodePoolSpec{Template: v1.NodeClaimTemplate{Spec: v1.NodeClaimTemplateSpec{NodeClassRef: &v1.NodeClassReference{Name: "testName"}}}}}),
			Entry("ExpireAfter", v1.NodePool{Spec: v1.NodePoolSpec{Template: v1.NodeClaimTemplate{Spec: v1.NodeClaimTemplateSpec{ExpireAfter: v1.MustParseNillableDuration("100m")}}}}),
			Entry("TerminationGracePeriod", v1.NodePool{Spec: v1.NodePoolSpec{Template: v1.NodeClaimTemplate{Spec: v1.NodeClaimTemplateSpec{TerminationGracePeriod: &metav1.Duration{Duration: 100 * time.Minute}}}}}),
		)
		It("should not return drifted if karpenter.sh/nodepool-hash annotation is not present on the NodePool", func() {
			nodePool.Annotations = map[string]string{}
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim)
			ExpectObjectReconciled(ctx, env.Client, nodeClaimDisruptionController, nodeClaim)
			nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
			Expect(nodeClaim.StatusConditions().Get(v1.ConditionTypeDrifted)).To(BeNil())
		})
		It("should not return drifted if karpenter.sh/nodepool-hash annotation is not present on the NodeClaim", func() {
			nodeClaim.Annotations = map[string]string{
				v1.NodePoolHashVersionAnnotationKey: v1.NodePoolHashVersion,
			}
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim)
			ExpectObjectReconciled(ctx, env.Client, nodeClaimDisruptionController, nodeClaim)
			nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
			Expect(nodeClaim.StatusConditions().Get(v1.ConditionTypeDrifted)).To(BeNil())
		})
		It("should not return drifted if the NodeClaim's karpenter.sh/nodepool-hash-version annotation does not match the NodePool's", func() {
			nodePool.Annotations = map[string]string{
				v1.NodePoolHashAnnotationKey:        "test-hash-1",
				v1.NodePoolHashVersionAnnotationKey: "test-version-1",
			}
			nodeClaim.Annotations = map[string]string{
				v1.NodePoolHashAnnotationKey:        "test-hash-2",
				v1.NodePoolHashVersionAnnotationKey: "test-version-2",
			}
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim)
			ExpectObjectReconciled(ctx, env.Client, nodeClaimDisruptionController, nodeClaim)
			nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
			Expect(nodeClaim.StatusConditions().Get(v1.ConditionTypeDrifted)).To(BeNil())
		})
		It("should not return drifted if karpenter.sh/nodepool-hash-version annotation is not present on the NodeClaim", func() {
			nodeClaim.Annotations = map[string]string{
				v1.NodePoolHashAnnotationKey: "test-hash-111111111",
			}
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim)
			ExpectObjectReconciled(ctx, env.Client, nodeClaimDisruptionController, nodeClaim)
			nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
			Expect(nodeClaim.StatusConditions().Get(v1.ConditionTypeDrifted)).To(BeNil())
		})
	})
	Context("Reserved Capacity", func() {
		const labelCapacityReservationType = "karpenter.test.sh/capacity-reservation-type"
		BeforeEach(func() {
			cloudprovider.ReservedCapacityLabels.Insert(labelCapacityReservationType)
			v1.WellKnownLabels.Insert(labelCapacityReservationType)
			for _, o := range it.Offerings {
				for label := range cloudprovider.ReservedCapacityLabels {
					o.Requirements.Add(scheduling.NewRequirement(label, corev1.NodeSelectorOpDoesNotExist))
				}
			}
			reservedOffering := &cloudprovider.Offering{
				Available:  true,
				Compatible: true,
				Requirements: scheduling.NewLabelRequirements(map[string]string{
					v1.CapacityTypeLabelKey:  v1.CapacityTypeReserved,
					corev1.LabelTopologyZone: "test-zone-1a",
				}),
				ReservationCapacity: 1,
			}
			for label := range cloudprovider.ReservedCapacityLabels {
				value := test.RandomName()
				reservedOffering.Requirements.Add(scheduling.NewRequirement(label, corev1.NodeSelectorOpIn, value))
				nodeClaim.Labels[label] = value
			}
			it.Offerings = append(it.Offerings, reservedOffering)
			nodeClaim.Labels[v1.CapacityTypeLabelKey] = v1.CapacityTypeReserved
		})
		AfterEach(func() {
			cloudprovider.ReservedCapacityLabels.Delete(labelCapacityReservationType)
			v1.WellKnownLabels.Delete(labelCapacityReservationType)
		})
		DescribeTable(
			"InstanceTypeNotFound",
			func(expectDrifted bool, includedCapacityTypes ...string) {
				it.Offerings = lo.Filter(it.Offerings, func(o *cloudprovider.Offering, _ int) bool {
					ct := o.Requirements.Get(v1.CapacityTypeLabelKey).Any()
					return slices.Contains(includedCapacityTypes, ct)
				})
				ExpectApplied(ctx, env.Client, nodePool, nodeClaim)
				env.Clock.Step(time.Hour * 2) // To move 2h past the creationTimestamp
				ExpectObjectReconciled(ctx, env.Client, nodeClaimDisruptionController, nodeClaim)

				nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
				Expect(nodeClaim.StatusConditions().Get(v1.ConditionTypeDrifted).IsTrue()).To(Equal(expectDrifted))
			},
			Entry("shouldn't drift when a matching instance type exists with reserved and on-demand offerings", false, v1.CapacityTypeReserved, v1.CapacityTypeOnDemand),
			Entry("shouldn't drift when a matching instance type exists with reserved offerings", false, v1.CapacityTypeReserved),
			Entry("shouldn't drift when a matching instance type exists with on-demand offerings", false, v1.CapacityTypeOnDemand),
			Entry("should drift when a matching instance type exists but the only offering is spot", true, v1.CapacityTypeSpot),
			Entry("should drift when a matching instance type exists but there are no compatible offerings", true),
		)
	})
	// Requirement-scoped DynamicResources: driver-mode labels are offering-level keys. A mode label on a NodeClaim means
	// the configuration it was launched in, and a missing label means the configuration is unknown.
	Context("Driver-mode labels", func() {
		var modeIT *cloudprovider.InstanceType
		BeforeEach(func() {
			v1.WellKnownLabels.Insert(fake.DriverModeGPULabelKey, fake.DriverModeNICLabelKey)
			DeferCleanup(func() { v1.WellKnownLabels.Delete(fake.DriverModeGPULabelKey, fake.DriverModeNICLabelKey) })
			modeIT = fake.DriverModeInstanceType("mode-it", 1, nil)
			cp.InstanceTypes = []*cloudprovider.InstanceType{modeIT}
			nodeClaim.Labels = lo.Assign(nodeClaim.Labels, map[string]string{
				corev1.LabelInstanceTypeStable: modeIT.Name,
				corev1.LabelTopologyZone:       "test-zone-1",
				v1.CapacityTypeLabelKey:        v1.CapacityTypeOnDemand,
			})
		})
		expectDrifted := func(drifted bool) {
			GinkgoHelper()
			ExpectApplied(ctx, env.Client, nodePool, nodeClaim)
			env.Clock.Step(time.Hour * 2)
			ExpectObjectReconciled(ctx, env.Client, nodeClaimDisruptionController, nodeClaim)
			nodeClaim = ExpectExists(ctx, env.Client, nodeClaim)
			if drifted {
				Expect(nodeClaim.StatusConditions().Get(v1.ConditionTypeDrifted).IsTrue()).To(BeTrue())
			} else {
				Expect(nodeClaim.StatusConditions().Get(v1.ConditionTypeDrifted)).To(BeNil())
			}
		}

		It("should not drift a NodeClaim labeled with a mode its instance type offers", func() {
			nodeClaim.Labels = lo.Assign(nodeClaim.Labels, map[string]string{
				fake.DriverModeGPULabelKey: fake.DriverModeDRA,
				fake.DriverModeNICLabelKey: fake.DriverModeDevicePlugin,
			})
			expectDrifted(false)
		})
		It("should not drift a NodeClaim without mode labels", func() {
			expectDrifted(false)
		})
		It("should not drift a labeled NodeClaim when its instance type's offerings omit the mode keys", func() {
			// e.g. after the provider stops offering a mode dimension (a gate turned off)
			cp.InstanceTypes = []*cloudprovider.InstanceType{fake.NewInstanceType(modeIT.Name)}
			nodeClaim.Labels = lo.Assign(nodeClaim.Labels, map[string]string{
				fake.DriverModeGPULabelKey: fake.DriverModeDRA,
				fake.DriverModeNICLabelKey: fake.DriverModeDevicePlugin,
			})
			expectDrifted(false)
		})
		It("should drift a labeled NodeClaim when its instance type's offerings declare the mode keys DoesNotExist", func() {
			// This is why providers omit mode keys on offerings where there's no choice, rather than declaring DoesNotExist.
			dneIT := fake.NewInstanceType(modeIT.Name)
			for _, o := range dneIT.Offerings {
				o.Requirements.Add(scheduling.NewRequirement(fake.DriverModeGPULabelKey, corev1.NodeSelectorOpDoesNotExist))
			}
			cp.InstanceTypes = []*cloudprovider.InstanceType{dneIT}
			nodeClaim.Labels = lo.Assign(nodeClaim.Labels, map[string]string{fake.DriverModeGPULabelKey: fake.DriverModeDRA})
			expectDrifted(true)
			Expect(nodeClaim.StatusConditions().Get(v1.ConditionTypeDrifted).Reason).To(Equal(string(disruption.InstanceTypeNotFound)))
		})
		It("should drift a NodeClaim without mode labels when its NodePool pins a mode", func() {
			nodePool.Spec.Template.Spec.Requirements = []v1.NodeSelectorRequirementWithMinValues{
				{Key: fake.DriverModeGPULabelKey, Operator: corev1.NodeSelectorOpIn, Values: []string{fake.DriverModeDRA}},
			}
			expectDrifted(true)
			Expect(nodeClaim.StatusConditions().Get(v1.ConditionTypeDrifted).Reason).To(Equal(string(disruption.RequirementsDrifted)))
		})
		It("should not drift a NodeClaim labeled with the mode its NodePool pins", func() {
			nodePool.Spec.Template.Spec.Requirements = []v1.NodeSelectorRequirementWithMinValues{
				{Key: fake.DriverModeGPULabelKey, Operator: corev1.NodeSelectorOpIn, Values: []string{fake.DriverModeDRA}},
			}
			nodeClaim.Labels = lo.Assign(nodeClaim.Labels, map[string]string{fake.DriverModeGPULabelKey: fake.DriverModeDRA})
			expectDrifted(false)
		})
	})
})
