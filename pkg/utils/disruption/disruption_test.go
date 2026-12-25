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
	"math"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/clock"
	fakeclock "k8s.io/utils/clock/testing"

	v1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/utils/disruption"
)

func TestDisruption(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Disruption Utils")
}

func newClaim(now time.Time, expireAfter string) *v1.NodeClaim {
	return &v1.NodeClaim{
		ObjectMeta: metav1.ObjectMeta{
			CreationTimestamp: metav1.NewTime(now),
		},
		Spec: v1.NodeClaimSpec{
			ExpireAfter: v1.MustParseNillableDuration(expireAfter),
		},
	}
}

var _ = Describe("LifetimeRemaining", func() {
	var now time.Time
	var clk clock.Clock
	var fake *fakeclock.FakeClock

	BeforeEach(func() {
		now = time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
		fake = fakeclock.NewFakeClock(now)
		clk = fake
	})

	// Regression: expireAfter: 0s is accepted by the CRD pattern
	// ^(([0-9]+(s|m|h))+|Never)$ and reaches LifetimeRemaining as a
	// non-nil zero duration. With age zero, dividing by it produced NaN,
	// which entered Candidate.DisruptionCost. The repair cost tie-break
	// compares with a plain <, where NaN breaks the strict weak ordering.
	DescribeTable("should return a finite value for boundary expireAfter values",
		func(expireAfter string, want float64) {
			got := disruption.LifetimeRemaining(clk, nil, newClaim(now, expireAfter))
			Expect(math.IsNaN(got)).To(BeFalse())
			Expect(math.IsInf(got, 0)).To(BeFalse())
			Expect(got).To(Equal(want))
		},
		Entry("0s", "0s", 0.0),
		Entry("0h", "0h", 0.0),
		Entry("Never", "Never", 1.0),
	)

	It("should preserve normal decay for a valid non-zero expireAfter", func() {
		claim := newClaim(now, "10h")
		Expect(disruption.LifetimeRemaining(clk, nil, claim)).To(Equal(1.0))

		fake.Step(5 * time.Hour)
		Expect(disruption.LifetimeRemaining(clk, nil, claim)).To(BeNumerically("~", 0.5, 1e-9))

		fake.Step(10 * time.Hour)
		Expect(disruption.LifetimeRemaining(clk, nil, claim)).To(Equal(0.0))
	})

	It("should keep the disruption cost finite when expireAfter is 0s", func() {
		remaining := disruption.LifetimeRemaining(clk, nil, newClaim(now, "0s"))
		cost := 3.0 * remaining
		Expect(math.IsNaN(cost)).To(BeFalse())
		Expect(cost).To(BeNumerically("<", 3.0))
	})
})
