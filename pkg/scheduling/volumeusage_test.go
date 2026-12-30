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

package scheduling

import (
	"fmt"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/util/sets"
)

var _ = Describe("VolumeUsage", func() {
	It("should only use fallback limits until the driver is published", func() {
		const driver = "fake.csi.provider"
		usage := NewVolumeUsage()
		volumes := Volumes{driver: sets.New("volume-a", "volume-b")}

		usage.AddFallbackLimit(driver, 1)
		Expect(usage.ExceedsLimits(volumes)).To(HaveOccurred())

		usage.AddLimit(driver, 2)
		usage.AddFallbackLimit(driver, 1)
		Expect(usage.ExceedsLimits(volumes)).To(Succeed())

		usage.AddUnbounded(driver)
		usage.AddFallbackLimit(driver, 1)
		Expect(usage.ExceedsLimits(Volumes{driver: sets.New("volume-a", "volume-b", "volume-c")})).To(Succeed())
	})

	It("should count overlapping and disjoint volumes without mutating state", func() {
		const ebs = "ebs.csi.aws.com"
		const efs = "efs.csi.aws.com"
		usage := NewVolumeUsage()
		usage.AddLimit(ebs, 2)
		usage.volumes = Volumes{ebs: sets.New("pvc-1", "pvc-2")}

		// Overlapping PVC stays within limit.
		Expect(usage.ExceedsLimits(Volumes{ebs: sets.New("pvc-2")})).To(Succeed())
		// Disjoint PVC exceeds limit.
		Expect(usage.ExceedsLimits(Volumes{ebs: sets.New("pvc-3")})).To(HaveOccurred())
		// Unbounded driver always passes.
		Expect(usage.ExceedsLimits(Volumes{efs: sets.New("pvc-1", "pvc-2", "pvc-3")})).To(Succeed())

		// Existing driver already over limit fails even when absent from incoming volumes.
		usage.AddLimit(ebs, 1)
		Expect(usage.ExceedsLimits(Volumes{efs: sets.New("pvc-1")})).To(HaveOccurred())
		Expect(usage.volumes).To(Equal(Volumes{ebs: sets.New("pvc-1", "pvc-2")}))
	})
})

func BenchmarkVolumeUsageExceedsLimits(b *testing.B) {
	const driver = "ebs.csi.aws.com"
	usage := NewVolumeUsage()
	usage.AddLimit(driver, 25)
	existing := sets.New[string]()
	for i := range 20 {
		existing.Insert(fmt.Sprintf("default/pvc-%d", i))
	}
	usage.volumes = Volumes{driver: existing}
	incoming := Volumes{driver: sets.New("default/pvc-new")}

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if err := usage.ExceedsLimits(incoming); err != nil {
			b.Fatal(err)
		}
	}
}
