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
	"reflect"
	"slices"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/cloudprovider/fake"
	"sigs.k8s.io/karpenter/pkg/controllers/dynamicresources/deviceallocation"
	"sigs.k8s.io/karpenter/pkg/controllers/provisioning"
	"sigs.k8s.io/karpenter/pkg/controllers/provisioning/scheduling"
	"sigs.k8s.io/karpenter/pkg/events"
	"sigs.k8s.io/karpenter/pkg/operator/injection"
	"sigs.k8s.io/karpenter/pkg/state/virtualpods"
	"sigs.k8s.io/karpenter/pkg/test"
	. "sigs.k8s.io/karpenter/pkg/test/expectations"
)

var _ = Describe("AssumeAvailability for CapacityBuffer satisfiability", func() {
	var nodePool *v1.NodePool
	var small, large *cloudprovider.InstanceType

	unsatisfiable := func(p *corev1.Pod) bool {
		GinkgoHelper()
		s, err := prov.NewScheduler(ctx, []*corev1.Pod{p}, nil, nil, false, scheduling.AssumeAvailability)
		Expect(err).ToNot(HaveOccurred())
		results, err := s.Solve(injection.WithControllerName(ctx, "capacitybuffer"), []*corev1.Pod{p})
		Expect(err).ToNot(HaveOccurred())
		_, failed := results.PodErrors[p]
		return failed
	}

	BeforeEach(func() {
		cloudProvider.Reset()
		small = fake.NewInstanceType("small", fake.WithResources(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2"), corev1.ResourceMemory: resource.MustParse("64Gi")}))
		large = fake.NewInstanceType("large", fake.WithResources(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("16"), corev1.ResourceMemory: resource.MustParse("64Gi")}))
		cloudProvider.InstanceTypes = []*cloudprovider.InstanceType{small, large}
		nodePool = test.NodePool()
	})

	It("should copy every exported InstanceType field", func() {
		t := reflect.TypeFor[cloudprovider.InstanceType]()
		var exported []string
		for field := range t.Fields() {
			if field.IsExported() {
				exported = append(exported, field.Name)
			}
		}
		Expect(exported).To(ConsistOf("Name", "Requirements", "Offerings", "Capacity", "VolumeAttachmentLimits", "DynamicResources", "AttributeBindings", "Overhead"),
			"a new InstanceType field must also be copied by AssumeAvailability in NewScheduler")
	})
	It("should schedule a pod when every instance type is out of capacity", func() {
		for _, it := range []*cloudprovider.InstanceType{small, large} {
			for _, o := range it.Offerings {
				o.Available = false
			}
		}
		ExpectApplied(ctx, env.Client, nodePool)
		Expect(unsatisfiable(test.UnschedulablePod(test.PodOptions{ResourceRequirements: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("8")}}}))).To(BeFalse())
	})
	It("should fail a pod when only offerings that aren't Compatible would fit", func() {
		for _, o := range large.Offerings {
			o.Available = false
			o.Compatible = false
		}
		ExpectApplied(ctx, env.Client, nodePool)
		Expect(unsatisfiable(test.UnschedulablePod(test.PodOptions{ResourceRequirements: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("8")}}}))).To(BeTrue())
	})
	It("should only enforce NodePool limits of zero", func() {
		gpu := fake.NewInstanceType("gpu", fake.WithResources(corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("16"),
			corev1.ResourceMemory: resource.MustParse("64Gi"),
			"nvidia.com/gpu":      resource.MustParse("1"),
		}))
		cloudProvider.InstanceTypes = append(cloudProvider.InstanceTypes, gpu)

		nodePool.Spec.Limits = v1.Limits{corev1.ResourceCPU: resource.MustParse("0")}
		ExpectApplied(ctx, env.Client, nodePool)
		Expect(unsatisfiable(test.UnschedulablePod(test.PodOptions{ResourceRequirements: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")}}}))).To(BeTrue())

		nodePool.Spec.Limits = v1.Limits{"nvidia.com/gpu": resource.MustParse("0")}
		ExpectApplied(ctx, env.Client, nodePool)
		Expect(unsatisfiable(test.UnschedulablePod(test.PodOptions{ResourceRequirements: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), "nvidia.com/gpu": resource.MustParse("1")}}}))).To(BeTrue())
		Expect(unsatisfiable(test.UnschedulablePod(test.PodOptions{ResourceRequirements: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")}}}))).To(BeFalse())

		nodePool.Spec.Limits = v1.Limits{corev1.ResourceCPU: resource.MustParse("1"), "nvidia.com/gpu": resource.MustParse("1")}
		ExpectApplied(ctx, env.Client, nodePool)
		Expect(unsatisfiable(test.UnschedulablePod(test.PodOptions{ResourceRequirements: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m")}}}))).To(BeFalse())
		Expect(unsatisfiable(test.UnschedulablePod(test.PodOptions{ResourceRequirements: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), "nvidia.com/gpu": resource.MustParse("1")}}}))).To(BeFalse())
	})
	It("should ignore the capacity existing nodes use against the NodePool's limits", func() {
		nodePool.Spec.Limits = v1.Limits{corev1.ResourceCPU: resource.MustParse("16")}
		ExpectApplied(ctx, env.Client, nodePool)
		nodeClaim, node := test.NodeClaimAndNode(v1.NodeClaim{
			ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{v1.NodePoolLabelKey: nodePool.Name}},
			Spec:       v1.NodeClaimSpec{Taints: []corev1.Taint{{Key: "full", Effect: corev1.TaintEffectNoSchedule}}},
			Status: v1.NodeClaimStatus{
				Capacity:    corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("16"), corev1.ResourcePods: resource.MustParse("110")},
				Allocatable: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("16"), corev1.ResourcePods: resource.MustParse("110")},
			},
		})
		ExpectApplied(ctx, env.Client, nodeClaim, node)
		ExpectMakeNodeClaimsInitialized(ctx, env.Client, env.Clock, nodeClaim)
		ExpectMakeNodesInitialized(ctx, env.Client, env.Clock, node)
		ExpectReconcileSucceeded(ctx, nodeClaimStateController, client.ObjectKeyFromObject(nodeClaim))
		ExpectReconcileSucceeded(ctx, nodeStateController, client.ObjectKeyFromObject(node))

		p := test.UnschedulablePod(test.PodOptions{ResourceRequirements: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")}}})
		s, err := prov.NewScheduler(ctx, []*corev1.Pod{p}, slices.Collect(cluster.Nodes()), nil, false)
		Expect(err).ToNot(HaveOccurred())
		results, err := s.Solve(ctx, []*corev1.Pod{p})
		Expect(err).ToNot(HaveOccurred())
		Expect(results.PodErrors).To(HaveKey(p))

		Expect(unsatisfiable(test.UnschedulablePod(test.PodOptions{ResourceRequirements: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")}}}))).To(BeFalse())
	})
	It("should ignore DaemonSet overhead", func() {
		ExpectApplied(ctx, env.Client, nodePool, test.DaemonSet(test.DaemonSetOptions{PodOptions: test.PodOptions{
			ResourceRequirements: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4")}},
		}}))
		p := test.UnschedulablePod(test.PodOptions{ResourceRequirements: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("14")}}})
		s, err := prov.NewScheduler(ctx, []*corev1.Pod{p}, nil, nil, false)
		Expect(err).ToNot(HaveOccurred())
		results, err := s.Solve(ctx, []*corev1.Pod{p})
		Expect(err).ToNot(HaveOccurred())
		Expect(results.PodErrors).To(HaveKey(p))

		Expect(unsatisfiable(test.UnschedulablePod(test.PodOptions{ResourceRequirements: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("14")}}}))).To(BeFalse())
	})
	It("should not publish events", func() {
		nodePool.Spec.Template.Spec.Requirements = []v1.NodeSelectorRequirementWithMinValues{
			{Key: corev1.LabelInstanceTypeStable, Operator: corev1.NodeSelectorOpIn, Values: []string{"does-not-exist"}},
		}
		ExpectApplied(ctx, env.Client, nodePool)
		published := func(opts ...scheduling.Options) int {
			GinkgoHelper()
			recorder := record.NewFakeRecorder(10)
			withRecorder := provisioning.NewProvisioner(env.Client, events.NewRecorder(recorder), cloudProvider, cluster, env.Clock, deviceallocation.NewController(env.Client), virtualpods.NewVirtualPodCache(env.Client), nil, nil)
			_, err := withRecorder.NewScheduler(ctx, []*corev1.Pod{test.UnschedulablePod(test.PodOptions{ResourceRequirements: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")}}})}, nil, nil, false, opts...)
			Expect(err).ToNot(HaveOccurred())
			return len(recorder.Events)
		}
		Expect(published()).To(Equal(1))
		Expect(published(scheduling.AssumeAvailability)).To(BeZero())
	})
	Context("offering overrides", func() {
		var sandbox *cloudprovider.InstanceType
		BeforeEach(func() {
			sandbox = fake.NewInstanceType("sandbox", fake.WithResources(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("16"), corev1.ResourceMemory: resource.MustParse("64Gi")}))
			for _, o := range sandbox.Offerings {
				o.CapacityOverride = corev1.ResourceList{"example.com/sandbox": resource.MustParse("2")}
				o.Available = false
			}
			cloudProvider.InstanceTypes = []*cloudprovider.InstanceType{small, sandbox}
			ExpectApplied(ctx, env.Client, nodePool)
		})
		It("should schedule a pod that fits an override offering that's out of capacity", func() {
			Expect(unsatisfiable(test.UnschedulablePod(test.PodOptions{ResourceRequirements: corev1.ResourceRequirements{Requests: corev1.ResourceList{"example.com/sandbox": resource.MustParse("1")}}}))).To(BeFalse())
		})
		It("should fail a pod too big for every override offering", func() {
			Expect(unsatisfiable(test.UnschedulablePod(test.PodOptions{ResourceRequirements: corev1.ResourceRequirements{Requests: corev1.ResourceList{"example.com/sandbox": resource.MustParse("4")}}}))).To(BeTrue())
		})
	})
})
