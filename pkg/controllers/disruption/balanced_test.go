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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	v1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/controllers/disruption"
)

var _ = Describe("ScoreMove", func() {
	// RFC example pool: 10 nodes, eight m7i.xlarge ($4.84/day) and two m7i.2xlarge ($9.68/day).
	// Total NodePool cost = $58.08/day. 80 pods, total disruption cost = 90 (10 nodes * 1.0 + 80 pods * 1.0).
	var defaultTotals = disruption.NodePoolTotals{
		TotalCost:           58.08,
		TotalDisruptionCost: 90,
	}

	Context("when the move has clear savings", func() {
		It("should approve an oversized node consolidation", func() {
			savings := 7.26       // m7i.2xlarge - m7i.large = 9.68 - 2.42
			disruptionCost := 4.0 // 1.0 per-node + 3 pods with default cost
			result := disruption.ScoreMove(savings, disruptionCost, defaultTotals, v1.BalancedK)

			expectedSavingsFrac := savings / defaultTotals.TotalCost
			expectedDisruptionFrac := disruptionCost / defaultTotals.TotalDisruptionCost
			expectedScore := expectedSavingsFrac / expectedDisruptionFrac

			Expect(result.Approved()).To(BeTrue(), "score=%.2f", result.Score())
			Expect(result.Score()).To(BeNumerically("~", expectedScore, 0.02))
			Expect(result.SavingsFraction).To(BeNumerically("~", expectedSavingsFrac, 0.001))
			Expect(result.DisruptionFraction).To(BeNumerically("~", expectedDisruptionFrac, 0.001))
		})
	})

	Context("when the move is marginal or harmful", func() {
		It("should reject a marginal move", func() {
			savings := 2.42       // m7i.xlarge - m7i.large
			disruptionCost := 9.0 // 1.0 per-node + 8 pods
			result := disruption.ScoreMove(savings, disruptionCost, defaultTotals, v1.BalancedK)

			expectedScore := (savings / defaultTotals.TotalCost) / (disruptionCost / defaultTotals.TotalDisruptionCost)

			Expect(result.Approved()).To(BeFalse(), "score=%.2f", result.Score())
			Expect(result.Score()).To(BeNumerically("~", expectedScore, 0.01))
		})
	})

	Context("when the pool is uniform", func() {
		It("should approve a replace in a uniform pool", func() {
			uniformTotals := disruption.NodePoolTotals{
				TotalCost:           48.40,
				TotalDisruptionCost: 90, // 10 nodes + 80 pods
			}
			savings := 2.42       // m7i.xlarge - m7i.large
			disruptionCost := 9.0 // 1.0 per-node + 8 pods
			result := disruption.ScoreMove(savings, disruptionCost, uniformTotals, v1.BalancedK)

			expectedScore := (savings / uniformTotals.TotalCost) / (disruptionCost / uniformTotals.TotalDisruptionCost)

			Expect(result.Approved()).To(BeTrue(), "score=%.2f", result.Score())
			Expect(result.Score()).To(BeNumerically("~", expectedScore, 0.01))
		})
	})

	Context("scale invariance", func() {
		It("should produce the same score regardless of pool size", func() {
			savings := 7.26
			disruptionCost := 4.0

			result10 := disruption.ScoreMove(savings, disruptionCost, defaultTotals, v1.BalancedK)

			scaledTotals := disruption.NodePoolTotals{
				TotalCost:           580.80,
				TotalDisruptionCost: 900, // 100 nodes + 800 pods
			}
			result100 := disruption.ScoreMove(savings, disruptionCost, scaledTotals, v1.BalancedK)

			expectedScore := (savings / defaultTotals.TotalCost) / (disruptionCost / defaultTotals.TotalDisruptionCost)

			Expect(result10.Score()).To(BeNumerically("~", result100.Score(), 0.01))
			Expect(result10.Score()).To(BeNumerically("~", expectedScore, 0.02))
		})
	})

	Context("edge cases with zero values", func() {
		It("should approve with +Inf score when move disruption is zero and savings positive", func() {
			result := disruption.ScoreMove(4.84, 0.0, defaultTotals, v1.BalancedK)
			Expect(result.Approved()).To(BeTrue())
			Expect(math.IsInf(result.Score(), 1)).To(BeTrue())
		})

		It("should reject when both savings and disruption are zero", func() {
			result := disruption.ScoreMove(0.0, 0.0, defaultTotals, v1.BalancedK)
			Expect(result.Approved()).To(BeFalse())
		})

		It("should reject when nodepool cost is zero", func() {
			zeroTotals := disruption.NodePoolTotals{TotalCost: 0, TotalDisruptionCost: 90}
			result := disruption.ScoreMove(4.84, 5.0, zeroTotals, v1.BalancedK)
			Expect(result.Approved()).To(BeFalse())
		})

		It("should approve when move disruption is zero (division by zero guard)", func() {
			result := disruption.ScoreMove(4.84, 0.0, defaultTotals, v1.BalancedK)
			Expect(result.Approved()).To(BeTrue())
		})
	})

	Context("consolidation threshold tuning", func() {
		It("should approve a marginal move at k=3", func() {
			result := disruption.ScoreMove(2.42, 9.0, defaultTotals, 3)
			Expect(result.Approved()).To(BeTrue(), "k=3: score=%.2f, threshold=0.33", result.Score())
		})
	})
})
