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

package disruption

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/cloudprovider/fake"
	pscheduling "sigs.k8s.io/karpenter/pkg/controllers/provisioning/scheduling"
)

var _ = Describe("replacementsMatch", func() {
	types := map[string]*cloudprovider.InstanceType{}
	for _, name := range []string{"a", "b", "c"} {
		types[name] = fake.NewInstanceType(name)
	}
	nodeClaim := func(names ...string) *pscheduling.NodeClaim {
		nc := &pscheduling.NodeClaim{}
		for _, n := range names {
			nc.InstanceTypeOptions = append(nc.InstanceTypeOptions, types[n])
		}
		return nc
	}
	replacement := func(names ...string) *Replacement { return &Replacement{NodeClaim: nodeClaim(names...)} }

	It("matches replacements to simulated NodeClaims in any order", func() {
		Expect(replacementsMatch(
			[]*Replacement{replacement("b"), replacement("a")},
			[]*pscheduling.NodeClaim{nodeClaim("a", "c"), nodeClaim("b", "c")},
		)).To(BeTrue())
	})
	It("reassigns an earlier match when a later replacement needs it", func() {
		// A greedy match would give the first simulated NodeClaim to "a" and leave nothing for "a,b".
		Expect(replacementsMatch(
			[]*Replacement{replacement("a"), replacement("a", "b")},
			[]*pscheduling.NodeClaim{nodeClaim("a", "b"), nodeClaim("a")},
		)).To(BeTrue())
	})
	It("fails when a replacement's types are no longer all schedulable", func() {
		Expect(replacementsMatch(
			[]*Replacement{replacement("a"), replacement("c")},
			[]*pscheduling.NodeClaim{nodeClaim("a"), nodeClaim("a", "b")},
		)).To(BeFalse())
	})
	It("doesn't let two replacements share one simulated NodeClaim", func() {
		Expect(replacementsMatch(
			[]*Replacement{replacement("a"), replacement("a")},
			[]*pscheduling.NodeClaim{nodeClaim("a"), nodeClaim("b")},
		)).To(BeFalse())
	})
})
