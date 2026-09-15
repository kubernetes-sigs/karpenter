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
	"fmt"

	"github.com/awslabs/operatorpkg/status"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/cloudprovider/fake"
	"sigs.k8s.io/karpenter/pkg/controllers/provisioning/scheduling"
	"sigs.k8s.io/karpenter/pkg/operator/injection"
	"sigs.k8s.io/karpenter/pkg/test"
	. "sigs.k8s.io/karpenter/pkg/test/expectations"
)

var _ = Describe("Infeasible Pods", func() {
	var nodePool *v1.NodePool
	var small, large *cloudprovider.InstanceType

	newType := func(name, cpu string) *cloudprovider.InstanceType {
		return fake.NewInstanceType(name, fake.WithResources(corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse(cpu),
			corev1.ResourceMemory: resource.MustParse("64Gi"),
		}))
	}
	ice := func(it *cloudprovider.InstanceType) {
		for _, o := range it.Offerings {
			o.Available = false
		}
	}
	pod := func(cpu string, opts ...test.PodOptions) *corev1.Pod {
		o := test.PodOptions{ResourceRequirements: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu)},
		}}
		if len(opts) > 0 {
			o.NodeRequirements = opts[0].NodeRequirements
			o.Tolerations = opts[0].Tolerations
			o.TopologySpreadConstraints = opts[0].TopologySpreadConstraints
		}
		return test.UnschedulablePod(o)
	}
	solve := func(p *corev1.Pod) scheduling.Results {
		GinkgoHelper()
		s, err := prov.NewScheduler(ctx, []*corev1.Pod{p}, nil, nil, scheduling.ReportInfeasible(func(*corev1.Pod) bool { return true }))
		Expect(err).ToNot(HaveOccurred())
		results, err := s.Solve(injection.WithControllerName(ctx, "provisioner"), []*corev1.Pod{p})
		Expect(err).ToNot(HaveOccurred())
		Expect(results.PodErrors).To(HaveKey(p))
		return results
	}

	BeforeEach(func() {
		cloudProvider.Reset()
		small = newType("small", "2")
		large = newType("large", "16")
		cloudProvider.InstanceTypes = []*cloudprovider.InstanceType{small, large}
		nodePool = test.NodePool()
	})

	It("should report a pod bigger than every instance type", func() {
		ExpectApplied(ctx, env.Client, nodePool)
		p := pod("100")
		Expect(solve(p).InfeasiblePods.Has(p.UID)).To(BeTrue())
	})
	It("should report a pod whose requirements exclude every instance type", func() {
		ExpectApplied(ctx, env.Client, nodePool)
		p := pod("1", test.PodOptions{NodeRequirements: []corev1.NodeSelectorRequirement{
			{Key: corev1.LabelArchStable, Operator: corev1.NodeSelectorOpIn, Values: []string{v1.ArchitectureArm64}},
		}})
		Expect(solve(p).InfeasiblePods.Has(p.UID)).To(BeTrue())
	})
	It("should report a pod when only offerings that aren't Compatible would fit", func() {
		for _, o := range large.Offerings {
			o.Available = false
			o.Compatible = false
		}
		ExpectApplied(ctx, env.Client, nodePool)
		p := pod("8")
		Expect(solve(p).InfeasiblePods.Has(p.UID)).To(BeTrue())
	})
	It("should report a pod too big for the instance types that are out of capacity", func() {
		ice(large)
		ExpectApplied(ctx, env.Client, nodePool)
		p := pod("100")
		Expect(solve(p).InfeasiblePods.Has(p.UID)).To(BeTrue())
	})
	It("should report a pod whose requirements exclude the instance types that are out of capacity", func() {
		ice(large)
		ExpectApplied(ctx, env.Client, nodePool)
		p := pod("8", test.PodOptions{NodeRequirements: []corev1.NodeSelectorRequirement{
			{Key: corev1.LabelArchStable, Operator: corev1.NodeSelectorOpIn, Values: []string{v1.ArchitectureArm64}},
		}})
		Expect(solve(p).InfeasiblePods.Has(p.UID)).To(BeTrue())
	})
	It("should report a pod whose requirements conflict with the NodePool's", func() {
		nodePool.Spec.Template.Spec.Requirements = []v1.NodeSelectorRequirementWithMinValues{
			{Key: corev1.LabelArchStable, Operator: corev1.NodeSelectorOpIn, Values: []string{v1.ArchitectureAmd64}},
		}
		ExpectApplied(ctx, env.Client, nodePool)
		p := pod("1", test.PodOptions{NodeRequirements: []corev1.NodeSelectorRequirement{
			{Key: corev1.LabelArchStable, Operator: corev1.NodeSelectorOpIn, Values: []string{v1.ArchitectureArm64}},
		}})
		Expect(solve(p).InfeasiblePods.Has(p.UID)).To(BeTrue())
	})
	It("should report a pod that doesn't tolerate the NodePool's taint", func() {
		nodePool.Spec.Template.Spec.Taints = []corev1.Taint{{Key: "gpu", Value: "true", Effect: corev1.TaintEffectNoSchedule}}
		ExpectApplied(ctx, env.Client, nodePool)
		p := pod("1")
		Expect(solve(p).InfeasiblePods.Has(p.UID)).To(BeTrue())
	})
	It("should not treat a PreferNoSchedule taint as permanent", func() {
		nodePool.Spec.Template.Spec.Taints = []corev1.Taint{{Key: "gpu", Value: "true", Effect: corev1.TaintEffectPreferNoSchedule}}
		ExpectApplied(ctx, env.Client, nodePool)
		ice(large)
		p := pod("8")
		Expect(solve(p).InfeasiblePods.Has(p.UID)).To(BeFalse())
	})
	It("should not report a pod whose fitting instance types are out of capacity", func() {
		ice(large)
		ExpectApplied(ctx, env.Client, nodePool)
		p := pod("8")
		Expect(solve(p).InfeasiblePods.Has(p.UID)).To(BeFalse())
	})
	It("should not report a pod when its zone is out of capacity on the instance type that fits", func() {
		for _, o := range large.Offerings {
			if o.Zone() == "test-zone-1" {
				o.Available = false
			}
		}
		ExpectApplied(ctx, env.Client, nodePool)
		p := pod("8", test.PodOptions{NodeRequirements: []corev1.NodeSelectorRequirement{
			{Key: corev1.LabelTopologyZone, Operator: corev1.NodeSelectorOpIn, Values: []string{"test-zone-1"}},
		}})
		Expect(solve(p).InfeasiblePods.Has(p.UID)).To(BeFalse())
	})
	It("should report a pod that doesn't tolerate the taint of a NodePool that is entirely out of capacity", func() {
		nodePool.Spec.Template.Spec.Taints = []corev1.Taint{{Key: "gpu", Value: "true", Effect: corev1.TaintEffectNoSchedule}}
		ice(small)
		ice(large)
		ExpectApplied(ctx, env.Client, nodePool)
		p := pod("8")
		Expect(solve(p).InfeasiblePods.Has(p.UID)).To(BeTrue())
	})
	It("should not report a pod with topology spread constraints", func() {
		ExpectApplied(ctx, env.Client, nodePool)
		p := pod("100", test.PodOptions{TopologySpreadConstraints: []corev1.TopologySpreadConstraint{{
			MaxSkew:           1,
			TopologyKey:       corev1.LabelTopologyZone,
			WhenUnsatisfiable: corev1.DoNotSchedule,
			LabelSelector:     &metav1.LabelSelector{MatchLabels: map[string]string{"app": "buffer"}},
		}}})
		p.Labels["app"] = "buffer"
		Expect(solve(p).InfeasiblePods.Has(p.UID)).To(BeFalse())
	})
	It("should not report a pod when every instance type is out of capacity", func() {
		ice(small)
		ice(large)
		ExpectApplied(ctx, env.Client, nodePool)
		p := pod("8")
		Expect(solve(p).InfeasiblePods.Has(p.UID)).To(BeFalse())
	})
	It("should not report a pod when the NodePool's limits exclude the fitting instance types", func() {
		nodePool.Spec.Limits = v1.Limits{corev1.ResourceCPU: resource.MustParse("4")}
		ExpectApplied(ctx, env.Client, nodePool)
		p := pod("8")
		Expect(solve(p).InfeasiblePods.Has(p.UID)).To(BeFalse())
	})
	It("should not report the second pod when the NodePool's limits only have room for the first", func() {
		nodePool.Spec.Limits = v1.Limits{corev1.ResourceCPU: resource.MustParse("16")}
		ExpectApplied(ctx, env.Client, nodePool)
		pods := []*corev1.Pod{pod("10"), pod("10")}
		s, err := prov.NewScheduler(ctx, pods, nil, nil, scheduling.ReportInfeasible(func(*corev1.Pod) bool { return true }))
		Expect(err).ToNot(HaveOccurred())
		results, err := s.Solve(injection.WithControllerName(ctx, "provisioner"), pods)
		Expect(err).ToNot(HaveOccurred())
		Expect(results.NewNodeClaims).To(HaveLen(1))
		Expect(results.PodErrors).To(HaveLen(1))
		Expect(results.InfeasiblePods.Len()).To(BeZero())
	})
	It("should not report a pod when one NodePool is at its limits and another can't fit it", func() {
		nodePool.Spec.Limits = v1.Limits{corev1.ResourceCPU: resource.MustParse("0")}
		smallOnly := test.NodePool()
		smallOnly.Spec.Template.Spec.Requirements = []v1.NodeSelectorRequirementWithMinValues{
			{Key: corev1.LabelInstanceTypeStable, Operator: corev1.NodeSelectorOpIn, Values: []string{"small"}},
		}
		ExpectApplied(ctx, env.Client, nodePool, smallOnly)
		p := pod("8")
		Expect(solve(p).InfeasiblePods.Has(p.UID)).To(BeFalse())
	})
	It("should not report a pod when a NodePool's instance types couldn't be resolved", func() {
		broken := test.NodePool()
		cloudProvider.ErrorsForNodePool = map[string]error{broken.Name: fmt.Errorf("failed")}
		ExpectApplied(ctx, env.Client, nodePool, broken)
		p := pod("100")
		Expect(solve(p).InfeasiblePods.Has(p.UID)).To(BeFalse())
	})
	It("should not report a pod when a NodePool isn't ready", func() {
		nodePool.Spec.Template.Spec.Requirements = []v1.NodeSelectorRequirementWithMinValues{
			{Key: corev1.LabelInstanceTypeStable, Operator: corev1.NodeSelectorOpIn, Values: []string{"small"}},
		}
		notReady := test.NodePool()
		notReady.StatusConditions().SetFalse(status.ConditionReady, "NodePoolNotReady", "Node Pool Not Ready")
		ExpectApplied(ctx, env.Client, nodePool, notReady)
		p := pod("8")
		Expect(solve(p).InfeasiblePods.Has(p.UID)).To(BeFalse())
	})
	It("should only check the pods selected by ReportInfeasible", func() {
		ExpectApplied(ctx, env.Client, nodePool)
		p := pod("100")
		s, err := prov.NewScheduler(ctx, []*corev1.Pod{p}, nil, nil)
		Expect(err).ToNot(HaveOccurred())
		results, err := s.Solve(injection.WithControllerName(ctx, "provisioner"), []*corev1.Pod{p})
		Expect(err).ToNot(HaveOccurred())
		Expect(results.InfeasiblePods.Has(p.UID)).To(BeFalse())
	})
})
