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
	"sort"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"

	v1 "sigs.k8s.io/karpenter/pkg/apis/v1"
)

// valueTestRequirements covers every operator, values that are and are not integers, and the bounded complements
// and empty requirements that only arise from intersecting two requirements.
func valueTestRequirements() []*Requirement {
	base := []*Requirement{
		NewRequirement("key", corev1.NodeSelectorOpExists),
		NewRequirement("key", corev1.NodeSelectorOpDoesNotExist),
		NewRequirement("key", corev1.NodeSelectorOpIn, "A"),
		NewRequirement("key", corev1.NodeSelectorOpIn, "A", "B"),
		NewRequirement("key", corev1.NodeSelectorOpIn, "1", "5", "9", "A"),
		NewRequirement("key", corev1.NodeSelectorOpNotIn, "A"),
		NewRequirement("key", corev1.NodeSelectorOpNotIn, "B", "5"),
		NewRequirement("key", corev1.NodeSelectorOpNotIn, "1", "9"),
		NewRequirement("key", corev1.NodeSelectorOpGt, "1"),
		NewRequirement("key", corev1.NodeSelectorOpGt, "4"),
		NewRequirement("key", corev1.NodeSelectorOpLt, "5"),
		NewRequirement("key", corev1.NodeSelectorOpLt, "1"),
		NewRequirement("key", v1.NodeSelectorOpGte, "5"),
		NewRequirement("key", v1.NodeSelectorOpLte, "5"),
		NewRequirement("key", v1.NodeSelectorOpLte, "1"),
	}
	requirements := append([]*Requirement{}, base...)
	for _, a := range base {
		for _, b := range base {
			requirements = append(requirements, a.Intersection(b))
		}
	}
	return requirements
}

func collectValues(forEach func(f func(string))) []string {
	values := []string{}
	forEach(func(value string) { values = append(values, value) })
	sort.Strings(values)
	return values
}

func sortedValues(requirement *Requirement) []string {
	values := requirement.Values()
	sort.Strings(values)
	return values
}

var _ = Describe("Requirement value iteration", func() {
	requirements := valueTestRequirements()

	It("ForEachValue should yield exactly the values of Values", func() {
		for _, requirement := range requirements {
			Expect(collectValues(requirement.ForEachValue)).To(Equal(sortedValues(requirement)), requirement.String())
		}
	})

	It("ForEachIntersectionValue should yield exactly the values of Intersection, each once", func() {
		for _, a := range requirements {
			for _, b := range requirements {
				got := collectValues(func(f func(string)) { a.ForEachIntersectionValue(b, f) })
				Expect(got).To(Equal(sortedValues(a.Intersection(b))), "%s ∩ %s", a, b)
			}
		}
	})
})
