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
	"github.com/awslabs/operatorpkg/status"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/cloudprovider/fake"
	"sigs.k8s.io/karpenter/pkg/operator/options"
	"sigs.k8s.io/karpenter/pkg/scheduling"
	"sigs.k8s.io/karpenter/pkg/state/virtualpods"
	"sigs.k8s.io/karpenter/pkg/test"
	. "sigs.k8s.io/karpenter/pkg/test/expectations"
	"sigs.k8s.io/karpenter/pkg/test/v1alpha1"
)

var _ = Describe("Unsatisfiable", func() {
	var nodePool *v1.NodePool
	var nodeClass *v1alpha1.TestNodeClass

	pod := func(cpu string) *corev1.Pod {
		return test.UnschedulablePod(test.PodOptions{ResourceRequirements: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu)},
		}})
	}

	BeforeEach(func() {
		nodeClass = test.NodeClass(v1alpha1.TestNodeClass{})
		nodePool = test.NodePool()
		nodePool.Spec.Template.Spec.NodeClassRef.Name = nodeClass.Name
		nodePool.StatusConditions().SetTrue(status.ConditionReady)
		ExpectApplied(ctx, env.Client, nodeClass, nodePool)
	})

	It("should report a pod that selects a label no NodePool sets", func() {
		p := pod("1")
		p.Spec.NodeSelector = map[string]string{"testing/capacity-buffer": "true"}
		Expect(prov.Unsatisfiable(ctx, p, nil)).To(HaveField("Unsatisfiable", BeTrue()))
	})
	It("should not report a pod that fits only one of several NodePools", func() {
		nodePool.Spec.Template.Spec.Taints = []corev1.Taint{{Key: "dedicated", Effect: corev1.TaintEffectNoSchedule}}
		ExpectApplied(ctx, env.Client, nodePool)
		Expect(prov.Unsatisfiable(ctx, pod("1"), nil)).To(HaveField("Unsatisfiable", BeTrue()))

		other := test.NodePool()
		other.Spec.Template.Spec.NodeClassRef.Name = nodeClass.Name
		other.StatusConditions().SetTrue(status.ConditionReady)
		ExpectApplied(ctx, env.Client, other)
		Expect(prov.Unsatisfiable(ctx, pod("1"), nil)).To(HaveField("Unsatisfiable", BeFalse()))
	})
	It("should only reuse a previous result that's satisfiable and was checked against the current NodePools", func() {
		previous := prov.Unsatisfiable(ctx, pod("1"), nil)
		Expect(previous.Unsatisfiable).To(BeFalse())
		Expect(prov.Unsatisfiable(ctx, pod("1"), previous)).To(BeIdenticalTo(previous))

		for _, stale := range []*virtualpods.SatisfiabilityResult{
			{Unsatisfiable: true, NodePoolsHash: previous.NodePoolsHash},
			{Unknown: true, NodePoolsHash: previous.NodePoolsHash},
			{NodePoolsHash: "other"},
		} {
			Expect(prov.Unsatisfiable(ctx, pod("1"), stale)).ToNot(BeIdenticalTo(stale))
		}
	})
	It("should not modify the pod it checks", func() {
		ctx = options.ToContext(ctx, test.Options(test.OptionsFields{SchedulerConfig: &options.SchedulerConfiguration{
			PodTopologySpread: &options.PodTopologySpreadConfig{DefaultConstraints: []corev1.TopologySpreadConstraint{{
				MaxSkew:           1,
				TopologyKey:       corev1.LabelTopologyZone,
				WhenUnsatisfiable: corev1.DoNotSchedule,
			}}},
		}}))
		p := pod("1")
		p.Labels = lo.Assign(p.Labels, map[string]string{"app": "spread"})
		ExpectApplied(ctx, env.Client, test.Service(test.ServiceOptions{ObjectMeta: metav1.ObjectMeta{Namespace: p.Namespace}, Selector: map[string]string{"app": "spread"}}))
		unchanged := p.DeepCopy()
		prov.Unsatisfiable(ctx, p, nil)
		Expect(p).To(Equal(unchanged))
	})
	It("should still report a pod with topology spread that's bigger than every instance type", func() {
		p := pod("1000")
		p.Spec.TopologySpreadConstraints = []corev1.TopologySpreadConstraint{{
			MaxSkew:           1,
			TopologyKey:       corev1.LabelTopologyZone,
			WhenUnsatisfiable: corev1.DoNotSchedule,
			LabelSelector:     &metav1.LabelSelector{MatchLabels: map[string]string{"app": "spread"}},
		}}
		Expect(prov.Unsatisfiable(ctx, p, nil)).To(HaveField("Unsatisfiable", BeTrue()))
		Expect(p.Spec.TopologySpreadConstraints).To(HaveLen(1))
	})
	It("should still report a pod with pod affinity that's bigger than every instance type", func() {
		p := pod("1000")
		p.Spec.Affinity = &corev1.Affinity{PodAffinity: &corev1.PodAffinity{RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{{
			TopologyKey:   corev1.LabelTopologyZone,
			LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "cache"}},
		}}}}
		Expect(prov.Unsatisfiable(ctx, p, nil)).To(HaveField("Unsatisfiable", BeTrue()))
		Expect(p.Spec.Affinity.PodAffinity).ToNot(BeNil())
	})
	Context("minValues", func() {
		offering := func(available bool) *cloudprovider.Offering {
			return &cloudprovider.Offering{
				Available:    available,
				Compatible:   true,
				Price:        1,
				Requirements: scheduling.NewLabelRequirements(map[string]string{v1.CapacityTypeLabelKey: v1.CapacityTypeOnDemand, corev1.LabelTopologyZone: "test-zone-1"}),
			}
		}
		instanceType := func(name, cpu string, available bool) *cloudprovider.InstanceType {
			return fake.NewInstanceType(name, fake.WithResources(corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu)}), fake.WithOfferings(*offering(available)))
		}

		BeforeEach(func() {
			nodePool.Spec.Template.Spec.Requirements = []v1.NodeSelectorRequirementWithMinValues{
				{Key: corev1.LabelInstanceTypeStable, Operator: corev1.NodeSelectorOpExists, MinValues: new(3)},
			}
			ExpectApplied(ctx, env.Client, nodePool)
			cloudProvider.InstanceTypes = []*cloudprovider.InstanceType{
				instanceType("small", "1", true),
				instanceType("large-1", "4", true),
				instanceType("large-2", "4", true),
			}
		})

		It("should report a pod that fits fewer instance types than minValues", func() {
			Expect(prov.Unsatisfiable(ctx, pod("2"), nil)).To(HaveField("Unsatisfiable", BeTrue()))
		})
		It("should not report a pod that fits enough instance types", func() {
			Expect(prov.Unsatisfiable(ctx, pod("100m"), nil)).To(HaveField("Unsatisfiable", BeFalse()))
		})
		It("should not report a pod that fits fewer instance types than minValues when minValues is best effort", func() {
			ctx = options.ToContext(ctx, test.Options(test.OptionsFields{MinValuesPolicy: lo.ToPtr(options.MinValuesPolicyBestEffort)}))
			Expect(prov.Unsatisfiable(ctx, pod("2"), nil)).To(HaveField("Unsatisfiable", BeFalse()))
		})
		It("should not report a pod whose instance types only fall short of minValues because they're out of capacity", func() {
			cloudProvider.InstanceTypes = []*cloudprovider.InstanceType{
				instanceType("large-1", "4", true),
				instanceType("large-2", "4", false),
				instanceType("large-3", "4", false),
			}
			Expect(prov.Unsatisfiable(ctx, pod("2"), nil)).To(HaveField("Unsatisfiable", BeFalse()))
		})
	})
	It("should change the NodePools hash when a NodeClass or NodePool changes", func() {
		before := prov.Unsatisfiable(ctx, pod("1000"), nil).NodePoolsHash
		nodeClass.Spec.Tags = map[string]string{"changed": "true"}
		ExpectApplied(ctx, env.Client, nodeClass)
		afterNodeClass := prov.Unsatisfiable(ctx, pod("1000"), nil).NodePoolsHash
		Expect(afterNodeClass).ToNot(Equal(before))
		nodePool.Spec.Template.Labels = map[string]string{"changed": "true"}
		ExpectApplied(ctx, env.Client, nodePool)
		afterNodePool := prov.Unsatisfiable(ctx, pod("1000"), nil).NodePoolsHash
		Expect(afterNodePool).ToNot(Equal(afterNodeClass))
	})
	It("should change the NodePools hash when the NodeOverlays are reevaluated", func() {
		before := prov.Unsatisfiable(ctx, pod("1000"), nil).NodePoolsHash
		instanceTypeStore.IncrementVersion()
		Expect(prov.Unsatisfiable(ctx, pod("1000"), nil).NodePoolsHash).ToNot(Equal(before))
	})
	It("should change the NodePools hash when a NodeClass's status changes, but not only its conditions", func() {
		before := prov.Unsatisfiable(ctx, pod("1000"), nil).NodePoolsHash
		nodeClass.StatusConditions().SetFalse("Example", "Example", "")
		ExpectApplied(ctx, env.Client, nodeClass)
		Expect(prov.Unsatisfiable(ctx, pod("1000"), nil).NodePoolsHash).To(Equal(before))
		nodeClass.Status.CapacityReservations = []string{"reservation-1"}
		ExpectApplied(ctx, env.Client, nodeClass)
		Expect(prov.Unsatisfiable(ctx, pod("1000"), nil).NodePoolsHash).ToNot(Equal(before))
	})
})
