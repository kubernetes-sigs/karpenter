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

package deviceallocation

import (
	"unique"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	"sigs.k8s.io/karpenter/pkg/cloudprovider"
)

// A negative in any dimension invalidates the whole contribution so the device fails closed. See #3209.
var _ = DescribeTable("hasNegativeCapacity",
	func(capacity map[resourcev1.QualifiedName]resource.Quantity, want bool) {
		Expect(hasNegativeCapacity(capacity)).To(Equal(want))
	},
	Entry("nil", nil, false),
	Entry("empty", map[resourcev1.QualifiedName]resource.Quantity{}, false),
	Entry("positive", map[resourcev1.QualifiedName]resource.Quantity{"memory": resource.MustParse("256Mi")}, false),
	Entry("zero is not negative", map[resourcev1.QualifiedName]resource.Quantity{"memory": resource.MustParse("0")}, false),
	Entry("negative", map[resourcev1.QualifiedName]resource.Quantity{"memory": resource.MustParse("-1")}, true),
	Entry("negative among positive dimensions", map[resourcev1.QualifiedName]resource.Quantity{
		"memory":      resource.MustParse("-128Mi"),
		"connections": resource.MustParse("3"),
	}, true),
)

// The folding rules are tested with constructed results, since the API server may reject a negative
// ConsumedCapacity in a future envtest (kubernetes/kubernetes#140563).
var _ = Describe("contributionsForResults", func() {
	id := func(device string) cloudprovider.DeviceID {
		return cloudprovider.DeviceID{Driver: unique.Make("driver"), Pool: unique.Make("pool"), Device: unique.Make(device)}
	}
	result := func(device string, capacity map[resourcev1.QualifiedName]resource.Quantity) resourcev1.DeviceRequestAllocationResult {
		return resourcev1.DeviceRequestAllocationResult{Driver: "driver", Pool: "pool", Device: device, Request: "req", ConsumedCapacity: capacity}
	}
	neg := map[resourcev1.QualifiedName]resource.Quantity{"memory": resource.MustParse("-1")}
	pos2 := map[resourcev1.QualifiedName]resource.Quantity{"memory": resource.MustParse("2")}
	pos3 := map[resourcev1.QualifiedName]resource.Quantity{"memory": resource.MustParse("3")}

	It("should flag the device invalid for a negative result", func() {
		got := contributionsForResults([]resourcev1.DeviceRequestAllocationResult{result("d0", neg)})
		Expect(got[id("d0")].InvalidConsumedCapacity).To(BeTrue())
	})
	It("should keep the invalid flag when a valid sibling result comes first", func() {
		got := contributionsForResults([]resourcev1.DeviceRequestAllocationResult{result("d0", pos2), result("d0", neg)})
		Expect(got[id("d0")].InvalidConsumedCapacity).To(BeTrue())
	})
	It("should keep the invalid flag when a valid result comes after it", func() {
		got := contributionsForResults([]resourcev1.DeviceRequestAllocationResult{result("d0", neg), result("d0", pos2)})
		Expect(got[id("d0")].InvalidConsumedCapacity).To(BeTrue())
	})
	It("should sum distinct shares of the same device", func() {
		got := contributionsForResults([]resourcev1.DeviceRequestAllocationResult{result("d0", pos2), result("d0", pos3)})
		Expect(got[id("d0")].InvalidConsumedCapacity).To(BeFalse())
		memory := got[id("d0")].ConsumedCapacity["memory"]
		Expect(memory.Cmp(resource.MustParse("5"))).To(Equal(0))
	})
	It("should flag only the malformed device", func() {
		got := contributionsForResults([]resourcev1.DeviceRequestAllocationResult{result("d0", neg), result("d1", pos2)})
		Expect(got[id("d0")].InvalidConsumedCapacity).To(BeTrue())
		Expect(got[id("d1")].InvalidConsumedCapacity).To(BeFalse())
		memory := got[id("d1")].ConsumedCapacity["memory"]
		Expect(memory.Cmp(resource.MustParse("2"))).To(Equal(0))
	})
})
