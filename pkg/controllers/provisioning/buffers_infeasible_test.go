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
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/types"

	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/cloudprovider/fake"
	"sigs.k8s.io/karpenter/pkg/controllers/provisioning"
	"sigs.k8s.io/karpenter/pkg/operator/options"
	"sigs.k8s.io/karpenter/pkg/test"
	. "sigs.k8s.io/karpenter/pkg/test/expectations"
)

var _ = Describe("CapacityBuffer infeasibility", func() {
	var large *cloudprovider.InstanceType

	applyBuffer := func(cpu string) {
		GinkgoHelper()
		cb := test.ReadyBuffer("buffer", 3)
		virtualPodCache.GetAll(ctx)
		virtualPodCache.UpdateEntry(cb, corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name:      "app",
			Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu)}},
		}}}})
		DeferCleanup(func() { virtualPodCache.RemoveEntry(types.NamespacedName{Namespace: cb.Namespace, Name: cb.Name}) })
	}

	BeforeEach(func() {
		ctx = options.ToContext(ctx, test.Options(test.OptionsFields{FeatureGates: test.FeatureGates{CapacityBuffer: new(true)}}))
		large = fake.NewInstanceType("large", fake.WithResources(corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("16"),
			corev1.ResourceMemory: resource.MustParse("64Gi"),
		}))
		cloudProvider.InstanceTypes = []*cloudprovider.InstanceType{
			fake.NewInstanceType("small", fake.WithResources(corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("2"),
				corev1.ResourceMemory: resource.MustParse("64Gi"),
			})),
			large,
		}
		ExpectApplied(ctx, env.Client, test.NodePool())
	})

	It("should report every virtual pod of a buffer bigger than every instance type", func() {
		applyBuffer("100")
		results, err := prov.Schedule(ctx)
		Expect(err).ToNot(HaveOccurred())
		failed := lo.Filter(lo.Keys(results.PodErrors), func(p *corev1.Pod, _ int) bool { return provisioning.IsVirtualPod(p) })
		Expect(failed).To(HaveLen(3))
		for _, p := range failed {
			Expect(results.InfeasiblePods.Has(p.UID)).To(BeTrue())
		}
	})
	It("should not report the virtual pods of a buffer whose fitting instance type is out of capacity", func() {
		for _, o := range large.Offerings {
			o.Available = false
		}
		applyBuffer("8")
		results, err := prov.Schedule(ctx)
		Expect(err).ToNot(HaveOccurred())
		failed := lo.Filter(lo.Keys(results.PodErrors), func(p *corev1.Pod, _ int) bool { return provisioning.IsVirtualPod(p) })
		Expect(failed).To(HaveLen(3))
		Expect(results.InfeasiblePods.Len()).To(BeZero())
	})
})
